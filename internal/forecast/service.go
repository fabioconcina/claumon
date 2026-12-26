package forecast

import (
	"log"
	"sync"
	"time"
)

// SessionDuration is the fixed 5-hour Claude session window.
const SessionDuration = 5 * time.Hour

// WeeklyDuration is the 7-day weekly window.
const WeeklyDuration = 7 * 24 * time.Hour

// GaugeKind is "session" or "weekly".
type GaugeKind string

const (
	GaugeSession GaugeKind = "session"
	GaugeWeekly  GaugeKind = "weekly"
)

// Store is the minimal interface the service needs from the persistence
// layer. Defined here so the forecast package doesn't import internal/store
// directly (and so tests can stub it out).
type Store interface {
	GetWindowSnapshots(gauge, resetAt string, since time.Time) ([]Snapshot, error)
	GetCompletedSessions(gauge string, before time.Time, limit int) ([]StoreSession, error)
}

// StoreSession mirrors store.ForecastSession. Kept separate so this package
// has no upward dependency on internal/store.
type StoreSession struct {
	ResetAt   time.Time
	UFinal    float64
	Snapshots []Snapshot
}

// SessionsFromStore converts one gauge's stored windows to the model's input.
func SessionsFromStore(gauge GaugeKind, stored []StoreSession) []Session {
	hours := durationFor(gauge).Hours()
	sessions := make([]Session, len(stored))
	for i, s := range stored {
		sessions[i] = Session{Reset: s.ResetAt, DurationHours: hours, UFinal: s.UFinal, Snapshots: s.Snapshots}
	}
	return sessions
}

// State is the per-gauge fitted state: prior on r and calibration on path
// noise. It's regenerated daily.
type State struct {
	Prior       Prior
	Calibration Calibration
	FitAt       time.Time
}

// Service owns the per-gauge fitted state and produces forecasts on demand.
// The state is fit at startup and re-fit by Refit (typically called daily).
type Service struct {
	st  Store
	cfg Config

	mu     sync.RWMutex
	states map[GaugeKind]State
}

// NewService constructs a service. Call Refit before the first forecast to
// populate prior + calibration; ForecastFor returns (_, false) for any gauge
// that has not been fit yet.
func NewService(st Store, cfg Config) *Service {
	return &Service{
		st:     st,
		cfg:    cfg.withDefaults(),
		states: make(map[GaugeKind]State),
	}
}

// Refit refreshes the prior and calibration for one gauge from the store.
// Returns false when there is not enough history to fit.
func (s *Service) Refit(gauge GaugeKind, now time.Time) bool {
	stored, err := s.st.GetCompletedSessions(string(gauge), now, 200)
	if err != nil {
		log.Printf("[forecast] %s: load completed sessions: %v", gauge, err)
		return false
	}
	// FitPrior only needs UFinal and DurationHours; CalibrateSigmaSession
	// applies its own <3-snapshot filter internally. Keep all sessions here so
	// the prior gets the widest possible sample.
	sessions := SessionsFromStore(gauge, stored)
	prior, cal, ok := Fit(sessions, s.cfg)
	if !ok {
		log.Printf("[forecast] %s: prior fit skipped (%d usable sessions)", gauge, len(sessions))
		return false
	}

	s.mu.Lock()
	s.states[gauge] = State{Prior: prior, Calibration: cal, FitAt: now}
	s.mu.Unlock()
	log.Printf("[forecast] %s: refit - sessions=%d mu0=%.4f tau0^2=%.2e sigma^2=%.2e barTau^2=%.2e",
		gauge, prior.NSessions, prior.Mu0, prior.Tau0Sq, cal.SigmaSessionSq, cal.BarTauSq)
	return true
}

// RefitAll refits every gauge. Best-effort; failures are logged.
func (s *Service) RefitAll(now time.Time) {
	for _, g := range []GaugeKind{GaugeSession, GaugeWeekly} {
		s.Refit(g, now)
	}
}

// State returns a copy of the fitted state for one gauge.
func (s *Service) State(gauge GaugeKind) (State, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st, ok := s.states[gauge]
	return st, ok
}

// ForecastFor produces a forecast for one gauge at the given moment. It pulls
// the recent snapshot window from the store, runs Run, and returns the
// result. Returns ok=false when there is no fitted state, no open window, or
// no recent snapshots.
func (s *Service) ForecastFor(gauge GaugeKind, resetAt string, uNowPct float64, now time.Time, thresholdsPct []float64) (Result, bool) {
	reset, err := time.Parse(time.RFC3339, resetAt)
	if err != nil || !reset.After(now) {
		return Result{}, false
	}
	state, ok := s.State(gauge)
	if !ok {
		return Result{}, false
	}

	since := now.Add(-2 * s.cfg.TauRecent) // small slack so the recency filter sees enough points
	snaps, err := s.st.GetWindowSnapshots(string(gauge), resetAt, since)
	if err != nil {
		log.Printf("[forecast] %s: load window snapshots: %v", gauge, err)
		return Result{}, false
	}
	// The caller writes the current snapshot to the store before invoking
	// ForecastFor, so it's already in `snaps` (at CURRENT_TIMESTAMP, ~ms
	// behind `now`). We don't append uNowPct again to avoid double-weighting
	// the present in the OLS fit.
	uNow := uNowPct / 100.0

	in := Input{
		Now:         now,
		Reset:       reset,
		UNow:        uNow,
		Snapshots:   snaps,
		Prior:       state.Prior,
		Calibration: state.Calibration,
		Thresholds:  pctSliceToFraction(thresholdsPct),
	}
	return Run(in, s.cfg)
}

// SampleFor produces the materials for the forecast visualization modal:
// re-runs MC with trajectories collected, fetches observed snapshots back to
// the window start, and packages everything into a SamplePayload ready for
// JSON encoding.
//
// maxTraj caps how many trajectories are returned; maxSteps caps the length
// of each. When a trajectory is longer than maxSteps, it's strided so the
// reported StepHours stays an integer multiple of the MC's step. CrossingsH
// always covers the full K (it's small) so the histogram is unaffected.
func (s *Service) SampleFor(gauge GaugeKind, resetAt string, uNowPct float64, now time.Time, thresholdPct float64, maxTraj, maxSteps int) (SamplePayload, bool) {
	reset, err := time.Parse(time.RFC3339, resetAt)
	if err != nil || !reset.After(now) {
		return SamplePayload{}, false
	}
	state, ok := s.State(gauge)
	if !ok {
		return SamplePayload{}, false
	}

	dur := durationFor(gauge)
	tStart := reset.Add(-dur)
	uNow := uNowPct / 100.0

	// Observed snapshots back to window start, plus a bit of slack so the
	// recency window has data to fit OLS on.
	since := tStart
	if rec := now.Add(-2 * s.cfg.TauRecent); rec.Before(since) {
		since = rec
	}
	snaps, err := s.st.GetWindowSnapshots(string(gauge), resetAt, since)
	if err != nil {
		log.Printf("[forecast] %s: sample load snapshots: %v", gauge, err)
		return SamplePayload{}, false
	}
	post := EstimatePosterior(filterRecent(snaps, now, s.cfg.TauRecent), state.Prior)
	deltaT := reset.Sub(now).Hours()
	rateVar := EffectiveRateVar(post.TauPostSq, state.Calibration.BarTauSq)
	fc := ProjectForecast(uNow, post.RHat, rateVar, state.Calibration.SigmaSessionSq, deltaT)

	threshold := thresholdPct / 100.0
	mc, ok := SampleMC(now, reset, uNow, post, state.Calibration, threshold, s.cfg)
	if !ok {
		return SamplePayload{}, false
	}
	// Mirror Run: replace ProjectForecast's analytic z-interval with the
	// monotone MC terminal p10/p90 so the modal footer's 80% CI matches the
	// gauge line instead of showing the symmetric Gaussian interval.
	applyTerminalCI(&fc, mc.Terminal)
	eta := summarizeETA(now, mc)

	// Histogram (CrossingsH) uses the full sample; only the drawn paths are thinned.
	traj, stride := thinSteps(thinPaths(mc.Trajectories, maxTraj), maxSteps)

	obs := make([]ObservedPoint, 0, len(snaps))
	for _, sn := range snaps {
		if sn.Time.Before(tStart) || sn.Time.After(now) {
			continue
		}
		obs = append(obs, ObservedPoint{TimeISO: sn.Time.UTC().Format(time.RFC3339), U: sn.U})
	}

	out := SamplePayload{
		ModelVersion: ModelVersion,
		TStartISO:    tStart.UTC().Format(time.RFC3339),
		TNowISO:      now.UTC().Format(time.RFC3339),
		TResetISO:    reset.UTC().Format(time.RFC3339),
		UNow:         uNow,
		F:            fc.F,
		CILo:         fc.Lower,
		CIHi:         fc.Upper,
		ThresholdPct: thresholdPct,
		StepHours:    mc.StepHours * float64(stride),
		Observed:     obs,
		Trajectories: traj,
		CrossingsH:   mc.CrossingsH,
		PInf:         mc.PInf,
		NTraj:        mc.NTraj,
		ETA:          etaToPayload(thresholdPct, eta),
	}
	return out, true
}

// thinPaths returns at most maxPaths of the paths, uniformly strided.
// maxPaths <= 0 means no limit.
func thinPaths(paths [][]float64, maxPaths int) [][]float64 {
	if maxPaths <= 0 || len(paths) <= maxPaths {
		return paths
	}
	stride := len(paths) / maxPaths
	out := make([][]float64, maxPaths)
	for i := range out {
		out[i] = paths[i*stride]
	}
	return out
}

// thinSteps shortens equally long paths to about maxSteps steps (<= 0 means no
// limit) and returns the stride used: long horizons (weekly) have ~600 steps
// at 5-min resolution, which explodes the payload. The returned points are
// uniformly spaced, so the effective step stays a clean integer multiple of
// the MC step. The frontend places point j at tNow + j*step, so a final
// unaligned point is dropped.
func thinSteps(paths [][]float64, maxSteps int) ([][]float64, int) {
	if maxSteps <= 0 || len(paths) == 0 || len(paths[0]) <= maxSteps+1 {
		return paths, 1
	}
	steps := len(paths[0]) - 1
	stride := (steps + maxSteps - 1) / maxSteps // ceil(steps/maxSteps)
	out := make([][]float64, len(paths))
	for i, p := range paths {
		thinned := make([]float64, 0, maxSteps+1)
		for j := 0; j <= steps; j += stride {
			thinned = append(thinned, p[j])
		}
		out[i] = thinned
	}
	return out, stride
}

func pctSliceToFraction(pcts []float64) []float64 {
	out := make([]float64, len(pcts))
	for i, p := range pcts {
		out[i] = p / 100.0
	}
	return out
}

func durationFor(g GaugeKind) time.Duration {
	switch g {
	case GaugeWeekly:
		return WeeklyDuration
	default:
		return SessionDuration
	}
}
