//go:build benchtools

package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/fabioconcina/claumon/internal/forecast"
	"github.com/fabioconcina/claumon/internal/store"
)

// runDiagnostics replays the forecaster across past completed sessions and
// prints calibration metrics (80% CI coverage, MAE of F, ETA accuracy).
// Useful for deciding whether a model change actually improves accuracy.
func runDiagnostics() {
	fs := flag.NewFlagSet("diagnostics", flag.ExitOnError)
	gauge := fs.String("gauge", "session", "gauge to score: session or weekly")
	limit := fs.Int("limit", 200, "max completed sessions to replay (0 = all)")
	perSession := fs.Int("per-session", 6, "forecast points per session")
	threshold := fs.Float64("threshold", 100.0, "threshold percent for ETA scoring")
	_ = fs.Parse(os.Args[2:])

	cfg := loadConfig()
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if *gauge != "session" && *gauge != "weekly" {
		log.Fatalf("gauge must be session or weekly, got %q", *gauge)
	}

	stored, err := (&storeAdapter{st: st}).GetCompletedSessions(*gauge, time.Now(), *limit)
	if err != nil {
		log.Fatalf("load sessions: %v", err)
	}
	if len(stored) < 2 {
		log.Fatalf("need at least 2 completed sessions, found %d", len(stored))
	}
	sessions := forecast.SessionsFromStore(forecast.GaugeKind(*gauge), stored)

	// Fit prior and calibration just as the live service does on refit.
	fcCfg := forecast.DefaultConfig()
	prior, cal, ok := forecast.Fit(sessions, fcCfg)
	if !ok {
		log.Fatalf("FitPrior: not enough usable sessions")
	}

	fmt.Printf("gauge=%s sessions=%d mu0=%.4f tau0Sq=%.2e sigmaSessionSq=%.2e barTauSq=%.2e\n\n",
		*gauge, prior.NSessions, prior.Mu0, prior.Tau0Sq, cal.SigmaSessionSq, cal.BarTauSq)

	d := forecast.Score(sessions, prior, cal, fcCfg, *perSession, forecast.DefaultReplayMinHorizon, *threshold)
	fmt.Print(d.Report())
}
