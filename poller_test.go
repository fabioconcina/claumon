package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fabioconcina/claumon/internal/api"
	"github.com/fabioconcina/claumon/internal/auth"
	"github.com/fabioconcina/claumon/internal/forecast"
	"github.com/fabioconcina/claumon/internal/server"
	"github.com/fabioconcina/claumon/internal/store"
)

type fakeFetcher struct {
	usage *api.UsageResponse
	err   error
	calls int
}

func (f *fakeFetcher) FetchUsage(context.Context) (*api.UsageResponse, error) {
	f.calls++
	return f.usage, f.err
}

// A poll outcome decides how long to wait and whether auth is still good.
func TestPollerFetch(t *testing.T) {
	const interval = 2 * time.Minute
	tests := []struct {
		name        string
		fetcher     fakeFetcher
		wantBackoff time.Duration
		wantAuthOK  bool
		wantSaved   bool
	}{
		{"success", fakeFetcher{usage: &api.UsageResponse{SessionPercent: 12}}, interval, true, true},
		{"error doubles the wait", fakeFetcher{err: errors.New("boom")}, 2 * interval, true, false},
		{"rate limit honors Retry-After", fakeFetcher{err: &api.RateLimitError{RetryAfter: time.Hour}}, time.Hour, true, false},
		{"rejected token waits for credentials", fakeFetcher{err: &api.AuthError{StatusCode: 401, Message: "expired"}}, authWaitBackoff, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			creds := filepath.Join(dir, "creds.json")
			if err := os.WriteFile(creds, []byte(`{"claudeAiOauth":{"accessToken":"test"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(filepath.Join(dir, "usage.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			svc := forecast.NewService(&storeAdapter{st: st}, forecast.DefaultConfig())
			p := &poller{
				client: &tt.fetcher, provider: auth.NewProvider(dir, creds), st: st,
				broker: server.NewBroker(), handlers: server.NewHandlers(dir, st), forecast: svc,
				interval: interval, backoff: interval, lastAuthOK: true,
			}

			p.fetch(t.Context())

			if p.backoff != tt.wantBackoff {
				t.Errorf("backoff = %v, want %v", p.backoff, tt.wantBackoff)
			}
			if p.authOK() != tt.wantAuthOK {
				t.Errorf("authOK = %v, want %v", p.authOK(), tt.wantAuthOK)
			}
			if _, saved, err := st.LatestSnapshotTime(); err != nil || saved != tt.wantSaved {
				t.Errorf("snapshot saved = %v (err %v), want %v", saved, err, tt.wantSaved)
			}

			// Without valid credentials the next poll must not reach the API.
			p.fetch(t.Context())
			if wantCalls := map[bool]int{true: 2, false: 1}[tt.wantAuthOK]; tt.fetcher.calls != wantCalls {
				t.Errorf("API calls after two polls = %d, want %d", tt.fetcher.calls, wantCalls)
			}
		})
	}
}
