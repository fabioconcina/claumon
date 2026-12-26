package forecast

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Diagnostics summarises forecaster calibration over past completed sessions.
// Same replay loop as calibration.go but instead of fitting sigma we score
// the forecast each replay point produced against what actually happened.
type Diagnostics struct {
	ModelVersion string
	NSessions    int
	NReplays     int
	// Forecast at reset
	CoverageF80 float64 // fraction of replays where u_final fell in [F-, F+]
	MAEFpct     float64 // mean absolute error of F (in percentage points)
	BiasFpct    float64 // mean(F - u_final), pct points; +ve = over-predicting
	// Spread sanity check: if mean_e2 / mean_predicted_variance >> 1, the
	// 80% CI is too narrow; if << 1, it's too wide. Calibrated model -> ~1.
	MeanE2         float64 // mean of (u_final - F)^2 across replays
	MeanPredVar    float64 // mean of sigma_F^2 used by the forecast at each replay
	UnderspreadX   float64 // MeanE2 / MeanPredVar; 1.0 means calibrated
	MeanEffRateVar float64 // mean of EffectiveRateVar(tau_post^2, bar_tau^2)
	MeanTauPostSq  float64 // mean of the conjugate tau_post^2 (pre-floor)
	BarTauSq       float64 // calibration's bar tau^2 (the floor value)
	// ETA
	NETAFinite    int     // replays where the forecast emitted a finite median ETA AND threshold was crossed in reality
	MAEEtaMin     float64 // mean abs error of MC median ETA vs actual crossing time, minutes
	BiasEtaMin    float64 // mean(eta_median - actual_crossing), minutes
	CoverageEta80 float64 // fraction with finite ETA CI where actual crossing was in [lower, upper]
	NETACovered   int     // denominator for CoverageEta80
	// Per-horizon coverage of F80 (binned by remaining hours at replay)
	HorizonBins []HorizonBin
}

// HorizonBin reports per-remaining-horizon F80 coverage so we can see whether
// miscalibration is concentrated at long or short horizons.
type HorizonBin struct {
	HoursLow    float64
	HoursHigh   float64
	N           int
	CoverageF80 float64
}

// Score replays the forecaster across past sessions and computes calibration
// metrics. forecastsPerSession (default 6) and minHorizon (default 30 min)
// match CalibrateSigmaSession. thresholdPct is the threshold whose ETA we
// score (default 100 if zero).
func Score(sessions []Session, prior Prior, cal Calibration, cfg Config, forecastsPerSession int, minHorizon time.Duration, thresholdPct float64) Diagnostics {
	cfg = cfg.withDefaults()
	if thresholdPct <= 0 {
		thresholdPct = 100
	}
	threshold := thresholdPct / 100

	t := scoreTally{bins: []HorizonBin{ // 4 horizon bins, log-ish
		{HoursLow: 0, HoursHigh: 0.5},
		{HoursLow: 0.5, HoursHigh: 1.5},
		{HoursLow: 1.5, HoursHigh: 3.5},
		{HoursLow: 3.5, HoursHigh: math.Inf(1)},
	}}
	t.binCovered = make([]int, len(t.bins))

	for _, s := range sessions {
		if len(s.Snapshots) < 3 || s.DurationHours <= 0 {
			continue
		}
		t.sessions++

		// Did this session actually cross the threshold? If so, when?
		tCross, crossed := firstCrossing(s.Snapshots, threshold)

		for _, p := range replaySession(s, prior, cfg, forecastsPerSession, minHorizon) {
			t.addForecast(p, s.UFinal, cal)
			// Score the ETA only when the crossing was still ahead.
			if crossed && tCross.After(p.at) {
				t.addETA(EstimateETA(p.at, s.Reset, p.u, p.post, cal, threshold, cfg), tCross)
			}
		}
	}

	d := t.diagnostics()
	d.BarTauSq = cal.BarTauSq
	return d
}

// scoreTally accumulates the errors of replayed forecasts.
type scoreTally struct {
	sessions, replays int
	covered           int
	sumAbsErr, sumErr float64 // percentage points
	sumE2             float64 // fraction units
	sumPredVar        float64
	sumEffRateVar     float64
	sumTauPostSq      float64

	bins       []HorizonBin
	binCovered []int

	etaErrors    []float64 // signed, minutes
	etaCoverable int       // ETAs with both bounds finite
	etaCovered   int
}

// addForecast scores the utilization forecast of one replay point.
func (t *scoreTally) addForecast(p replayPoint, uFinal float64, cal Calibration) {
	rateVar := EffectiveRateVar(p.post.TauPostSq, cal.BarTauSq)
	fc := ProjectForecast(p.u, p.post.RHat, rateVar, cal.SigmaSessionSq, p.deltaH)

	t.replays++
	e := fc.F - uFinal
	t.sumErr += e * 100
	t.sumAbsErr += math.Abs(e * 100)
	// Track e^2 (in fraction units) and the model's variance for the
	// underspread ratio. SigmaF is the unclipped sqrt of the sum of
	// rate-uncertainty and path-noise terms; squaring it gives the
	// model variance the CI was built from.
	t.sumE2 += e * e
	t.sumPredVar += fc.SigmaF * fc.SigmaF
	t.sumEffRateVar += rateVar
	t.sumTauPostSq += p.post.TauPostSq

	covered := uFinal >= fc.Lower-1e-9 && uFinal <= fc.Upper+1e-9
	if covered {
		t.covered++
	}
	for i, b := range t.bins {
		if p.deltaH >= b.HoursLow && p.deltaH < b.HoursHigh {
			t.bins[i].N++
			if covered {
				t.binCovered[i]++
			}
			break
		}
	}
}

// addETA scores one ETA against the actual crossing time. ETAs without a
// median (threshold judged unreachable) are not scorable.
func (t *scoreTally) addETA(eta *ETA, tCross time.Time) {
	if eta == nil || eta.Median == nil {
		return
	}
	t.etaErrors = append(t.etaErrors, eta.Median.Sub(tCross).Minutes())
	if eta.Lower != nil && eta.Upper != nil {
		t.etaCoverable++
		if !tCross.Before(*eta.Lower) && !tCross.After(*eta.Upper) {
			t.etaCovered++
		}
	}
}

func (t *scoreTally) diagnostics() Diagnostics {
	d := Diagnostics{
		ModelVersion: ModelVersion,
		NSessions:    t.sessions,
		NReplays:     t.replays,
		NETAFinite:   len(t.etaErrors),
		NETACovered:  t.etaCoverable,
		HorizonBins:  t.bins,
	}
	if t.replays > 0 {
		n := float64(t.replays)
		d.CoverageF80 = float64(t.covered) / n
		d.MAEFpct = t.sumAbsErr / n
		d.BiasFpct = t.sumErr / n
		d.MeanE2 = t.sumE2 / n
		d.MeanPredVar = t.sumPredVar / n
		if d.MeanPredVar > 0 {
			d.UnderspreadX = d.MeanE2 / d.MeanPredVar
		}
		d.MeanEffRateVar = t.sumEffRateVar / n
		d.MeanTauPostSq = t.sumTauPostSq / n
	}
	if len(t.etaErrors) > 0 {
		abs := make([]float64, len(t.etaErrors))
		for i, e := range t.etaErrors {
			abs[i] = math.Abs(e)
		}
		d.MAEEtaMin = mean(abs)
		d.BiasEtaMin = mean(t.etaErrors)
	}
	if t.etaCoverable > 0 {
		d.CoverageEta80 = float64(t.etaCovered) / float64(t.etaCoverable)
	}
	for i := range d.HorizonBins {
		if n := d.HorizonBins[i].N; n > 0 {
			d.HorizonBins[i].CoverageF80 = float64(t.binCovered[i]) / float64(n)
		}
	}
	return d
}

// firstCrossing returns the time at which the snapshot series first reaches
// threshold (linear interpolation between adjacent snapshots).
func firstCrossing(snaps []Snapshot, threshold float64) (time.Time, bool) {
	for i, b := range snaps {
		if b.U < threshold {
			continue
		}
		if i == 0 {
			return b.Time, true
		}
		a := snaps[i-1] // below threshold, so b.U > a.U
		frac := (threshold - a.U) / (b.U - a.U)
		return a.Time.Add(time.Duration(frac * float64(b.Time.Sub(a.Time)))), true
	}
	return time.Time{}, false
}

// Report formats the diagnostics for terminal display.
func (d Diagnostics) Report() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Forecast diagnostics (model %s)\n", d.ModelVersion)
	fmt.Fprintf(&b, "  sessions replayed:   %d\n", d.NSessions)
	fmt.Fprintf(&b, "  forecast points:     %d\n", d.NReplays)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "F at reset:")
	fmt.Fprintf(&b, "  80%% CI coverage:    %s (want ~80%%)\n", pct(d.CoverageF80))
	fmt.Fprintf(&b, "  MAE:                 %.2f pp\n", d.MAEFpct)
	fmt.Fprintf(&b, "  bias (F - u*):       %+.2f pp\n", d.BiasFpct)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "Spread sanity (mean across replays):")
	fmt.Fprintf(&b, "  mean e^2:            %.3e\n", d.MeanE2)
	fmt.Fprintf(&b, "  mean predicted var:  %.3e\n", d.MeanPredVar)
	fmt.Fprintf(&b, "  underspread ratio:   %.2fx (1.0 = calibrated; >1 under-spread)\n", d.UnderspreadX)
	fmt.Fprintf(&b, "  mean tau_post^2:     %.3e (conjugate, pre-floor)\n", d.MeanTauPostSq)
	fmt.Fprintf(&b, "  bar tau^2 floor:     %.3e (from calibration b_hat)\n", d.BarTauSq)
	fmt.Fprintf(&b, "  mean effective rateVar: %.3e (max of the two)\n", d.MeanEffRateVar)
	if len(d.HorizonBins) > 0 {
		fmt.Fprintln(&b, "  per-horizon coverage:")
		for _, h := range d.HorizonBins {
			if h.N == 0 {
				continue
			}
			hi := fmt.Sprintf("%.1fh", h.HoursHigh)
			if math.IsInf(h.HoursHigh, 1) {
				hi = "inf"
			}
			fmt.Fprintf(&b, "    [%.1f, %s)  n=%4d  cov=%s\n", h.HoursLow, hi, h.N, pct(h.CoverageF80))
		}
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "ETA (MC median vs actual crossing):")
	if d.NETAFinite == 0 {
		fmt.Fprintln(&b, "  no scorable ETA points (no sessions crossed threshold post-replay)")
	} else {
		fmt.Fprintf(&b, "  scorable replays:    %d\n", d.NETAFinite)
		fmt.Fprintf(&b, "  MAE:                 %.1f min\n", d.MAEEtaMin)
		fmt.Fprintf(&b, "  bias (eta - actual): %+.1f min (positive = late)\n", d.BiasEtaMin)
		if d.NETACovered > 0 {
			fmt.Fprintf(&b, "  80%% CI coverage:    %s (n=%d with finite bounds)\n", pct(d.CoverageEta80), d.NETACovered)
		}
	}
	return b.String()
}

func pct(f float64) string { return fmt.Sprintf("%.1f%%", f*100) }
