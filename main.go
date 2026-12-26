package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/fabioconcina/claumon/internal/api"
	"github.com/fabioconcina/claumon/internal/auth"
	"github.com/fabioconcina/claumon/internal/forecast"
	"github.com/fabioconcina/claumon/internal/memory"
	"github.com/fabioconcina/claumon/internal/parser"
	"github.com/fabioconcina/claumon/internal/pricing"
	"github.com/fabioconcina/claumon/internal/server"
	"github.com/fabioconcina/claumon/internal/service"
	"github.com/fabioconcina/claumon/internal/store"
	"github.com/fabioconcina/claumon/internal/updater"
	"github.com/fabioconcina/claumon/internal/watcher"
)

//go:embed web
var webFS embed.FS

type Config struct {
	Port               int                             `json:"port"`
	PollIntervalSecs   int                             `json:"poll_interval_seconds"`
	CredentialsPath    string                          `json:"credentials_path"`
	ClaudeDir          string                          `json:"claude_dir"`
	DBPath             string                          `json:"db_path"`
	RetentionDays      int                             `json:"retention_days"`
	PricingOverrides   map[string]pricing.ModelPricing `json:"pricing_overrides,omitempty"`
	StuckThresholdMins int                             `json:"stuck_threshold_minutes"`
	// Hostnames a reverse proxy forwards in the Host header. Loopback names
	// are always accepted; anything else is refused (DNS-rebinding guard).
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
}

func defaultConfig() Config {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Printf("[config] No home directory: %v (default paths are relative to the working directory)", err)
	}
	return Config{
		Port:             3131,
		PollIntervalSecs: 120,
		CredentialsPath:  filepath.Join(home, ".claude", ".credentials.json"),
		ClaudeDir:        filepath.Join(home, ".claude"),
		DBPath:           filepath.Join(home, ".claumon", "usage.db"),
		RetentionDays:    90,
	}
}

func loadConfig() Config {
	defaults := defaultConfig()
	cfg := defaults
	configPath := filepath.Join(filepath.Dir(cfg.DBPath), "config.json")

	data, err := os.ReadFile(configPath)
	if err != nil {
		return cfg
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Printf("[config] Failed to parse config file: %v (using defaults)", err)
		return cfg
	}

	// Re-apply defaults for zero values
	if cfg.Port == 0 {
		cfg.Port = defaults.Port
	}
	if cfg.PollIntervalSecs == 0 {
		cfg.PollIntervalSecs = defaults.PollIntervalSecs
	}
	if cfg.ClaudeDir == "" {
		cfg.ClaudeDir = defaults.ClaudeDir
	}
	if cfg.DBPath == "" {
		cfg.DBPath = defaults.DBPath
	}
	if cfg.RetentionDays == 0 {
		cfg.RetentionDays = defaults.RetentionDays
	}
	if cfg.StuckThresholdMins == 0 {
		cfg.StuckThresholdMins = 10
	}
	return cfg
}

var version = "dev"

// runSubcommand runs the subcommand named on the command line, if any, and
// reports whether there was one.
func runSubcommand() bool {
	if len(os.Args) < 2 {
		return false
	}
	switch os.Args[1] {
	case "version":
		fmt.Println(version)
	case "update":
		runUpdate()
	case "service":
		runService()
	case "diagnostics":
		runDiagnostics()
	case "bench":
		runBench()
	default:
		return false
	}
	return true
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	if runSubcommand() {
		return
	}

	openBrowser := flag.Bool("open", false, "Open dashboard in browser on startup")
	portOverride := flag.Int("port", 0, "override dashboard port (default from config)")
	dbOverride := flag.String("db", "", "override DB path (e.g. a copy, to run a test instance without touching the real DB)")
	flag.Parse()
	cfg := loadConfig()
	if *portOverride != 0 {
		cfg.Port = *portOverride
	}
	if *dbOverride != "" {
		cfg.DBPath = *dbOverride
	}

	log.Printf("[startup] claumon starting — port=%d claude_dir=%s", cfg.Port, cfg.ClaudeDir)

	// Load pricing table (embedded → cache → remote → config overrides)
	pricingTable := pricing.Load(cfg.PricingOverrides)
	parser.SetPricingTable(pricingTable)
	log.Printf("[pricing] loaded pricing for %d models", len(pricingTable.Models()))

	// Load credentials with auto-reload support
	provider := auth.NewProvider(cfg.ClaudeDir, cfg.CredentialsPath)
	creds := provider.Credentials()

	// Open SQLite store
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("[startup] failed to open database: %v", err)
	}
	defer st.Close()
	log.Printf("[startup] database opened at %s", cfg.DBPath)

	// Setup HTTP server
	webContent, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatalf("[startup] failed to load the embedded dashboard: %v", err)
	}
	srv := server.New(cfg.ClaudeDir, st, webContent, cfg.AllowedHosts)
	srv.Handlers.AuthProvider = provider
	srv.Handlers.Version = version
	srv.Handlers.UpdateCommand = updater.UpdateCommand(service.RestartCommand())
	srv.Handlers.SubscriptionType = creds.SubscriptionType
	srv.Handlers.RateLimitTier = creds.RateLimitTier
	srv.Handlers.StuckThreshold = time.Duration(cfg.StuckThresholdMins) * time.Minute

	// Forecast service: prior + calibration cached, refit daily. The fit only
	// reads completed past sessions, so we can kick it off immediately; on a
	// fresh DB it's a no-op and the first poll's forecast will simply be
	// suppressed until history accumulates. On a large DB the fit takes long
	// enough that the first poll can beat it, so fcReady tells the poller to
	// re-attach the forecast instead of waiting a full interval.
	fcSvc := forecast.NewService(&storeAdapter{st: st}, forecast.DefaultConfig())
	srv.Handlers.Forecast = fcSvc
	fcReady := make(chan struct{})
	go func() {
		fcSvc.RefitAll(time.Now())
		close(fcReady)
	}()

	// Context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start SSE broker
	go srv.Broker.Run(ctx)

	// Start usage poller (provider handles credential reload on expiry)
	if provider.HasToken() {
		interval := time.Duration(cfg.PollIntervalSecs) * time.Second
		p := &poller{
			client: api.NewClient(provider), provider: provider, st: st, broker: srv.Broker, handlers: srv.Handlers, forecast: fcSvc,
			interval: interval, backoff: interval, lastAuthOK: true,
		}
		go p.run(ctx, fcReady)
	}

	startWatcher(ctx, cfg, st, srv)

	// Check GitHub for a newer release shortly after startup, then daily.
	go checkUpdates(ctx, version, srv.Handlers, srv.Broker)

	go runDailyMaintenance(ctx, cfg, st, pricingTable, fcSvc)

	// Historical backfill and initial prune (runs once at startup, in background)
	go func() {
		backfillHistory(cfg.ClaudeDir, st)
		pruneOldData(cfg, st)
	}()

	// Initial daily aggregate
	updateDailyAggregate(cfg.ClaudeDir, st)

	// HTTP server
	httpServer := &http.Server{
		// The dashboard exposes local session details and process-control
		// endpoints, so never publish it to the LAN implicitly. Remote access can
		// still be provided deliberately through an authenticated tunnel or
		// reverse proxy.
		Addr:    fmt.Sprintf("127.0.0.1:%d", cfg.Port),
		Handler: srv.Mux,
	}

	dashboardURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
	go func() {
		log.Printf("[startup] dashboard available at %s", dashboardURL)
		if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[startup] HTTP server error: %v", err)
		}
	}()

	if *openBrowser {
		// Small delay to let the server start, then open browser
		go func() {
			time.Sleep(300 * time.Millisecond)
			if err := openURL(dashboardURL); err != nil {
				log.Printf("[browser] Failed to open: %v", err)
			}
		}()
	}

	// Wait for shutdown signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	log.Printf("[shutdown] stopping...")
	cancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("[shutdown] HTTP server did not stop cleanly: %v", err)
	}
	log.Printf("[shutdown] bye")
}

// startWatcher pushes live updates to the dashboard when session or memory
// files change. Without a watcher the dashboard still works, so a failure is
// only logged.
func startWatcher(ctx context.Context, cfg Config, st *store.Store, srv *server.Server) {
	w, err := watcher.New(cfg.ClaudeDir)
	if err != nil {
		log.Printf("[watcher] Failed to start: %v", err)
		return
	}

	w.OnSessionChange(func(path string) {
		log.Printf("[watcher] Session changed: %s", filepath.Base(path))
		if sessions, err := parser.DiscoverTodaySessions(cfg.ClaudeDir); err != nil {
			log.Printf("[watcher] Could not list today's sessions: %v", err)
		} else {
			parser.EnrichSessionsWithProcessStatus(sessions, cfg.ClaudeDir, srv.Handlers.StuckThreshold)
			srv.Broker.SendJSON("sessions", sessions)
		}
		updateDailyAggregate(cfg.ClaudeDir, st)
	})

	w.OnMemoryChange(func(path string) {
		log.Printf("[watcher] Memory changed: %s", filepath.Base(path))
		srv.Handlers.RefreshMemories()
		srv.Broker.SendJSON("memory_changed", map[string]string{"path": path})
	})

	go func() {
		if err := w.Start(ctx); err != nil {
			log.Printf("[watcher] Stopped with an error: %v", err)
		}
	}()
}

// runDailyMaintenance refreshes pricing, prunes old data and refits the
// forecast once a day until ctx is done.
func runDailyMaintenance(ctx context.Context, cfg Config, st *store.Store, pricingTable *pricing.Table, fcSvc *forecast.Service) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pricing.RefreshAsync(pricingTable, cfg.PricingOverrides)
			pruneOldData(cfg, st)
			fcSvc.RefitAll(time.Now())
		}
	}
}

// pruneOldData drops usage history past the retention period and memory
// deletions past the trash retention.
func pruneOldData(cfg Config, st *store.Store) {
	if err := st.Prune(cfg.RetentionDays); err != nil {
		log.Printf("[prune] Error: %v", err)
	}
	removed, err := memory.PruneTrash(cfg.ClaudeDir, time.Now())
	if err != nil {
		log.Printf("[trash] prune failed: %v", err)
		return
	}
	if removed > 0 {
		log.Printf("[trash] permanently removed %d expired entrie(s)", removed)
	}
}

// checkUpdates polls GitHub for the latest release shortly after startup and
// then once a day. When the running build is behind, it records the status on
// the handlers (for /api/info) and broadcasts an SSE event so live pages light
// up the update badge without a reload. Best-effort: failures are logged and
// ignored, matching the pricing fetch.
func checkUpdates(ctx context.Context, current string, handlers *server.Handlers, broker *server.SSEBroker) {
	check := func() {
		rel, err := updater.CheckLatest()
		if err != nil {
			log.Printf("[update] check failed: %v", err)
			return
		}
		if !updater.NeedsUpdate(current, rel.TagName) {
			return
		}
		handlers.SetUpdateStatus(rel.TagName, true)
		broker.SendJSON("update_available", map[string]string{
			"latest":  rel.TagName,
			"current": current,
			"command": handlers.UpdateCommand,
		})
		log.Printf("[update] newer version available: %s (current %s)", rel.TagName, current)
	}

	// Small delay so startup isn't blocked on a network round-trip.
	select {
	case <-ctx.Done():
		return
	case <-time.After(15 * time.Second):
	}
	check()

	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

// run polls usage until ctx is done. fcReady is closed once the startup refit
// has finished.
func (p *poller) run(ctx context.Context, fcReady <-chan struct{}) {
	// Resume the poll cadence across restarts rather than always polling a few
	// seconds after start. The poller's backoff is in-memory only, so without
	// this a burst of restarts each fires an immediate poll and trips the usage
	// API's rate limiter (429). If a recent snapshot exists, defer the first
	// poll to its next interval boundary; a short floor still applies so the
	// dashboard comes up promptly on a cold start.
	initialDelay := 5 * time.Second
	if last, ok, err := p.st.LatestSnapshotTime(); err != nil {
		log.Printf("[poll] Could not read last snapshot time: %v", err)
	} else if ok {
		if wait := time.Until(last.Add(p.interval)); wait > initialDelay {
			initialDelay = wait
			log.Printf("[poll] Last snapshot %v ago; first poll in %v to resume cadence",
				time.Since(last).Round(time.Second), initialDelay.Round(time.Second))
		}
	}

	select {
	case <-ctx.Done():
		return
	case <-time.After(initialDelay):
	}
	p.fetch(ctx)
	next := time.After(p.backoff)
	for {
		select {
		case <-ctx.Done():
			return
		case <-fcReady:
			fcReady = nil // fires once; a nil channel blocks forever
			p.refreshForecast()
		case <-next:
			p.fetch(ctx)
			next = time.After(p.backoff)
		}
	}
}

// usageFetcher is the part of *api.Client the poller needs, so tests can poll
// without the network.
type usageFetcher interface {
	FetchUsage(ctx context.Context) (*api.UsageResponse, error)
}

// poller fetches usage at a fixed interval, stores and broadcasts it, and backs
// off on errors.
type poller struct {
	client      usageFetcher
	provider    *auth.Provider
	st          *store.Store
	broker      *server.SSEBroker
	handlers    *server.Handlers
	forecast    *forecast.Service
	interval    time.Duration
	backoff     time.Duration
	lastAuthOK  bool
	authWaiting bool
	lastUsage   *api.UsageResponse // last successful fetch, for refreshForecast
}

// refreshForecast re-attaches forecasts to the last fetched usage once the
// startup refit has finished, so a first poll that beat the refit doesn't
// leave the dashboard without a forecast until the next interval. If that
// poll already carried one, this just recomputes it. No API call.
func (p *poller) refreshForecast() {
	if p.lastUsage == nil {
		return
	}
	evt := buildUsageEvent(p.lastUsage)
	attachForecasts(evt, p.lastUsage, p.forecast)
	if _, ok := evt["forecast"]; !ok {
		return
	}
	p.broker.SendJSON("usage", evt)
	p.handlers.ReplaceLatestUsage(evt)
	log.Printf("[forecast] attached to the latest usage after the startup refit")
}

const authWaitBackoff = 30 * time.Second

// enterAuthWait flips the poller into the "waiting for credentials" state.
// Idempotent: repeated calls don't relog.
func (p *poller) enterAuthWait() {
	if !p.authWaiting {
		log.Printf("[poll] Auth expired, waiting for credentials to refresh (checking every 30s)")
		p.handlers.SetPollError("auth expired — waiting for credentials to refresh")
		p.authWaiting = true
	}
	p.backoff = authWaitBackoff
}

// authOK reports whether the provider currently holds a usable token.
func (p *poller) authOK() bool {
	status, _ := p.provider.Status()
	return status == auth.AuthOK
}

func (p *poller) fetch(ctx context.Context) {
	// When auth is expired, don't hit the API — just try reloading credentials
	if !p.authOK() {
		if err := p.provider.Reload(); err != nil || !p.authOK() {
			p.enterAuthWait()
			p.lastAuthOK = broadcastAuthStatus(p.provider, p.broker, p.lastAuthOK)
			return
		}
		log.Printf("[poll] Auth recovered, resuming API polling")
		p.authWaiting = false
	}

	usage, err := p.fetchAndBroadcast(ctx)
	p.lastAuthOK = broadcastAuthStatus(p.provider, p.broker, p.lastAuthOK)
	if err == nil {
		p.lastUsage = usage
		p.backoff = p.interval
		p.authWaiting = false
		return
	}

	var authErr *api.AuthError
	if errors.As(err, &authErr) {
		// API authoritatively rejected the token. Force-mark expired so the
		// next poll cycle skips the API instead of triggering another 401
		// (and eventually a 429 rate limit).
		p.provider.MarkExpired(authErr.Message)
		p.enterAuthWait()
		return
	}
	p.handlers.SetPollError(err.Error())
	p.backoff = retryBackoff(err, min(p.backoff*2, 10*time.Minute))
	log.Printf("[poll] Backing off to %v", p.backoff)
}

func broadcastAuthStatus(provider *auth.Provider, broker *server.SSEBroker, lastAuthOK bool) bool {
	status, msg := provider.Status()
	isOK := status == auth.AuthOK

	// Always broadcast when not OK so the frontend stays informed
	if isOK != lastAuthOK {
		if isOK {
			log.Printf("[auth] Credentials recovered")
		} else {
			log.Printf("[auth] %s", msg)
		}
	}
	if !isOK || isOK != lastAuthOK {
		broker.SendJSON("auth_status", map[string]string{"status": status, "message": msg})
	}

	return isOK
}

// retryBackoff returns the Retry-After duration from a RateLimitError if it exceeds
// the default backoff, otherwise returns the default.
func retryBackoff(err error, defaultBackoff time.Duration) time.Duration {
	var rle *api.RateLimitError
	if errors.As(err, &rle) && rle.RetryAfter > defaultBackoff {
		return rle.RetryAfter
	}
	return defaultBackoff
}

func (p *poller) fetchAndBroadcast(ctx context.Context) (*api.UsageResponse, error) {
	usage, err := p.client.FetchUsage(ctx)
	if err != nil {
		log.Printf("[poll] Usage fetch error: %v", err)
		return nil, err
	}

	// Save snapshot
	if err := p.st.SaveUsageSnapshot(usage.SessionPercent, usage.WeeklyPercent, usage.SessionResetAt, usage.WeeklyResetAt, usage.Raw); err != nil {
		log.Printf("[poll] Failed to save usage snapshot: %v", err)
	}

	// Broadcast to SSE clients
	evt := buildUsageEvent(usage)
	attachForecasts(evt, usage, p.forecast)
	p.broker.SendJSON("usage", evt)
	p.handlers.SetLatestUsage(evt)
	log.Printf("[poll] Usage: session=%.1f%% weekly=%.1f%%", usage.SessionPercent, usage.WeeklyPercent)
	return usage, nil
}

// attachForecasts runs the forecast service against the current usage payload
// and folds the per-gauge results into evt under the "forecast" key. Empty on
// the first few polls until the daily refit lands and history exists.
func attachForecasts(evt map[string]any, usage *api.UsageResponse, fcSvc *forecast.Service) {
	now := time.Now()
	thresholds := []float64{forecast.UIThresholdPct}
	out := map[string]forecast.Payload{}

	if usage.SessionResetAt != "" {
		if res, ok := fcSvc.ForecastFor(forecast.GaugeSession, usage.SessionResetAt, usage.SessionPercent, now, thresholds); ok {
			out["session"] = res.ToPayload(thresholds)
		}
	}
	if usage.WeeklyResetAt != "" {
		if res, ok := fcSvc.ForecastFor(forecast.GaugeWeekly, usage.WeeklyResetAt, usage.WeeklyPercent, now, thresholds); ok {
			out["weekly"] = res.ToPayload(thresholds)
		}
	}
	if len(out) > 0 {
		evt["forecast"] = out
	}
}

// storeAdapter bridges *store.Store to the forecast.Store interface so the
// forecast package doesn't import internal/store directly.
type storeAdapter struct{ st *store.Store }

func (a *storeAdapter) GetWindowSnapshots(gauge, resetAt string, since time.Time) ([]forecast.Snapshot, error) {
	rows, err := a.st.GetWindowSnapshots(gauge, resetAt, since)
	if err != nil {
		return nil, err
	}
	return toForecastSnapshots(rows), nil
}

func (a *storeAdapter) GetCompletedSessions(gauge string, before time.Time, limit int) ([]forecast.StoreSession, error) {
	rows, err := a.st.GetCompletedSessions(gauge, before, limit)
	if err != nil {
		return nil, err
	}
	out := make([]forecast.StoreSession, len(rows))
	for i, r := range rows {
		out[i] = forecast.StoreSession{
			ResetAt:   r.ResetAt,
			UFinal:    r.UFinal,
			Snapshots: toForecastSnapshots(r.Snapshots),
		}
	}
	return out, nil
}

func toForecastSnapshots(rows []store.ForecastSnapshot) []forecast.Snapshot {
	out := make([]forecast.Snapshot, len(rows))
	for i, r := range rows {
		out[i] = forecast.Snapshot(r)
	}
	return out
}

func buildUsageEvent(usage *api.UsageResponse) map[string]any {
	evt := map[string]any{
		"session_pct":      usage.SessionPercent,
		"weekly_pct":       usage.WeeklyPercent,
		"session_reset":    formatDuration(usage.SessionResetDuration()),
		"weekly_reset":     formatDuration(usage.WeeklyResetDuration()),
		"session_reset_at": usage.SessionResetAt,
		"weekly_reset_at":  usage.WeeklyResetAt,
	}
	addWindow := func(name string, pct *float64, resetAt string) {
		if pct != nil {
			evt[name+"_pct"] = *pct
			evt[name+"_reset"] = formatDuration(api.ParseResetDuration(resetAt))
		}
	}
	addWindow("weekly_sonnet", usage.WeeklySonnetPct, usage.WeeklySonnetReset)
	addWindow("weekly_opus", usage.WeeklyOpusPct, usage.WeeklyOpusReset)
	addWindow("weekly_design", usage.WeeklyDesignPct, usage.WeeklyDesignReset)
	if len(usage.WeeklyScoped) > 0 {
		scoped := make([]map[string]any, 0, len(usage.WeeklyScoped))
		for _, s := range usage.WeeklyScoped {
			scoped = append(scoped, map[string]any{
				"name":  s.Name,
				"pct":   s.Percent,
				"reset": formatDuration(api.ParseResetDuration(s.ResetAt)),
			})
		}
		evt["weekly_scoped"] = scoped
	}
	if usage.ExtraUsageEnabled {
		evt["extra_usage_enabled"] = true
		if usage.ExtraUsageLimit != nil {
			evt["extra_usage_limit"] = *usage.ExtraUsageLimit
		}
		if usage.ExtraUsageUsed != nil {
			evt["extra_usage_used"] = *usage.ExtraUsageUsed
		}
	}
	return evt
}

func formatDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if h > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}

func toStoreAggregate(date string, a parser.SessionAggregate) store.DailyAggregate {
	return store.DailyAggregate{
		Date:              date,
		InputTokens:       a.InputTokens,
		OutputTokens:      a.OutputTokens,
		CacheReadTokens:   a.CacheReadTokens,
		CacheCreateTokens: a.CacheCreateTokens,
		CostUSD:           a.CostUSD,
		SessionCount:      a.SessionCount,
		MessageCount:      a.MessageCount,
	}
}

func updateDailyAggregate(claudeDir string, st *store.Store) {
	daily, err := parser.DiscoverDailyAggregates(claudeDir)
	if err != nil {
		log.Printf("[aggregate] Failed to compute daily aggregates: %v", err)
		return
	}
	today := time.Now().Format(time.DateOnly)
	if err := st.UpsertDailyAggregate(toStoreAggregate(today, daily[today])); err != nil {
		log.Printf("[aggregate] Failed to upsert daily aggregate: %v", err)
	}
}

func backfillHistory(claudeDir string, st *store.Store) {
	log.Printf("[backfill] Scanning all sessions for historical data...")

	daily, err := parser.DiscoverDailyAggregates(claudeDir)
	if err != nil {
		log.Printf("[backfill] Error computing daily aggregates: %v", err)
		return
	}

	count := 0
	for date, agg := range daily {
		if err := st.UpsertDailyAggregate(toStoreAggregate(date, agg)); err != nil {
			log.Printf("[backfill] Failed to upsert aggregate for %s: %v", date, err)
			continue
		}
		count++
	}

	log.Printf("[backfill] Done: %d days", count)
}

// exitf prints an error to stderr and exits with status 1.
func exitf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

func runUpdate() {
	fmt.Printf("claumon %s — checking for updates...\n", version)

	rel, err := updater.CheckLatest()
	if err != nil {
		exitf("Error: %v", err)
	}

	if !updater.NeedsUpdate(version, rel.TagName) {
		fmt.Printf("Already up to date (%s)\n", version)
		return
	}

	fmt.Printf("New version available: %s → %s\n", version, rel.TagName)
	if updater.InstalledViaHomebrew() {
		exitf("claumon was installed with Homebrew; update it with: %s", updater.BrewCommand(service.RestartCommand()))
	}
	newVersion, err := updater.Update(rel)
	if err != nil {
		exitf("Update failed: %v", err)
	}

	fmt.Printf("Updated to %s\n", newVersion)

	// Restart service if installed
	if status, err := service.Status(); err != nil || status != "not installed" {
		fmt.Print("Restarting service... ")
		if err := service.Restart(); err != nil {
			fmt.Fprintf(os.Stderr, "failed: %v\n", err)
			fmt.Println("Run 'claumon service restart' manually.")
		} else {
			fmt.Println("done")
		}
	}
}

func runService() {
	if len(os.Args) < 3 {
		fmt.Println("Usage: claumon service <install|uninstall|status|restart>")
		os.Exit(1)
	}
	action := os.Args[2]

	switch action {
	case "install":
		execPath, err := os.Executable()
		if err != nil {
			exitf("Error resolving executable path: %v", err)
		}
		cfg := loadConfig()
		if err := service.Install(execPath); err != nil {
			exitf("Install failed: %v", err)
		}
		fmt.Printf("claumon %s — service installed and started (port %d)\n", version, cfg.Port)
		fmt.Printf("Dashboard: http://127.0.0.1:%d\n", cfg.Port)
		fmt.Println()
		fmt.Println("claumon will start automatically on login.")
		fmt.Println("To stop:   claumon service uninstall")

	case "uninstall":
		if err := service.Uninstall(); err != nil {
			exitf("Uninstall failed: %v", err)
		}
		fmt.Println("Service stopped and removed from startup.")

	case "status":
		status, err := service.Status()
		if err != nil {
			exitf("Error: %v", err)
		}
		fmt.Printf("Service: %s\n", status)

	case "restart":
		if err := service.Restart(); err != nil {
			exitf("Restart failed: %v", err)
		}
		fmt.Println("Service restarted")

	default:
		exitf("Unknown action: %s\nUsage: claumon service <install|uninstall|status|restart>", action)
	}
}

func openURL(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Run()
	case "linux":
		return exec.Command("xdg-open", url).Run()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Run()
	default:
		return fmt.Errorf("unsupported platform %s", runtime.GOOS)
	}
}
