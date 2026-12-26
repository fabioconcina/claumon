package parser

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeTestFiles writes each file (path relative to base, one JSONL line per
// element) and creates parent directories as needed.
func writeTestFiles(t *testing.T, base string, files map[string][]string) {
	t.Helper()
	for rel, lines := range files {
		path := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		var data []byte
		for _, l := range lines {
			data = append(data, l...)
			data = append(data, '\n')
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// subagentFixture returns the lines of a session s1 on a Sonnet model and of
// one of its subagent transcripts on a Haiku model, all timestamped at the
// given local time.
func subagentFixture(at time.Time) (session, subagent []string) {
	ts := func(offset time.Duration) string { return at.Add(offset).Format(time.RFC3339) }
	session = []string{
		fmt.Sprintf(`{"type":"user","timestamp":%q,"sessionId":"s1","message":{"role":"user","content":"hello"}}`, ts(0)),
		fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":"s1","message":{"id":"msg_main","model":"claude-sonnet-5-5","role":"assistant","usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":1000,"cache_creation_input_tokens":1}}}`, ts(time.Second)),
	}
	subagent = []string{
		fmt.Sprintf(`{"type":"user","timestamp":%q,"sessionId":"s1","isSidechain":true,"message":{"role":"user","content":"look this up"}}`, ts(2*time.Second)),
		// Two content blocks of the same response repeat its usage: counted once.
		fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":"s1","isSidechain":true,"message":{"id":"msg_sub","model":"claude-haiku-5-5","role":"assistant","usage":{"input_tokens":7,"output_tokens":3,"cache_read_input_tokens":50,"cache_creation_input_tokens":5}}}`, ts(3*time.Second)),
		fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":"s1","isSidechain":true,"message":{"id":"msg_sub","model":"claude-haiku-5-5","role":"assistant","usage":{"input_tokens":7,"output_tokens":3,"cache_read_input_tokens":50,"cache_creation_input_tokens":5}}}`, ts(3*time.Second)),
	}
	return session, subagent
}

func TestSubagentTranscriptsAddToTotals(t *testing.T) {
	// Noon today, local time: HourlyTokensToday only reports the current day,
	// and noon is the same day in UTC for DiscoverTodaySessions.
	now := time.Now()
	at := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.Local)
	date := at.Format(time.DateOnly)

	session, subagent := subagentFixture(at)
	claude := t.TempDir()
	writeTestFiles(t, claude, map[string][]string{
		"projects/-p/s1.jsonl":                       session,
		"projects/-p/s1/subagents/agent-a.jsonl":     subagent,
		"projects/-p/s1/subagents/agent-a.meta.json": {`{"agentType":"Explore"}`},
	})

	mainCost := costFor("claude-sonnet-5-5", 100, 10, 1000, 1, 0)
	subCost := costFor("claude-haiku-5-5", 7, 3, 50, 5, 0)
	wantCost := math.Round((mainCost+subCost)*10000) / 10000
	if allSonnet := math.Round((mainCost+costFor("claude-sonnet-5-5", 7, 3, 50, 5, 0))*10000) / 10000; allSonnet == wantCost {
		t.Fatalf("fixture cannot tell the subagent's model from the session's: both cost %v", wantCost)
	}

	for _, discover := range []struct {
		name string
		fn   func() ([]*SessionSummary, error)
	}{
		{"DiscoverSessions", func() ([]*SessionSummary, error) { return DiscoverSessions(claude) }},
		{"DiscoverRecentSessions", func() ([]*SessionSummary, error) { return DiscoverRecentSessions(claude, 1) }},
		{"DiscoverTodaySessions", func() ([]*SessionSummary, error) { return DiscoverTodaySessions(claude) }},
	} {
		t.Run(discover.name, func(t *testing.T) {
			sessions, err := discover.fn()
			if err != nil {
				t.Fatal(err)
			}
			if len(sessions) != 1 || sessions[0].ID != "s1" {
				t.Fatalf("sessions = %+v, want only s1 (a subagent is not a session)", sessions)
			}
			s := sessions[0]
			if s.InputTokens != 107 || s.OutputTokens != 13 || s.CacheReadTokens != 1050 || s.CacheCreateTokens != 6 {
				t.Errorf("tokens in/out/read/create = %d/%d/%d/%d, want 107/13/1050/6",
					s.InputTokens, s.OutputTokens, s.CacheReadTokens, s.CacheCreateTokens)
			}
			if s.MessageCount != 2 {
				t.Errorf("messages = %d, want 2 (subagent lines are not session messages)", s.MessageCount)
			}
			if s.EstimatedCostUSD != wantCost {
				t.Errorf("cost = %v, want %v (subagent priced at its own model)", s.EstimatedCostUSD, wantCost)
			}
			if want := cacheEfficiency(s); s.CacheEfficiency != want {
				t.Errorf("cache efficiency = %v, want %v (computed on the totals)", s.CacheEfficiency, want)
			}
			if s.Model != "claude-sonnet-5-5" {
				t.Errorf("model = %q, want the session's own model", s.Model)
			}
		})
	}

	t.Run("DiscoverDailyAggregates", func(t *testing.T) {
		daily, err := DiscoverDailyAggregates(claude)
		if err != nil {
			t.Fatal(err)
		}
		d := daily[date]
		if d.InputTokens != 107 || d.OutputTokens != 13 || d.CacheReadTokens != 1050 || d.CacheCreateTokens != 6 {
			t.Errorf("tokens in/out/read/create = %d/%d/%d/%d, want 107/13/1050/6",
				d.InputTokens, d.OutputTokens, d.CacheReadTokens, d.CacheCreateTokens)
		}
		if d.MessageCount != 2 || d.SessionCount != 1 {
			t.Errorf("messages/sessions = %d/%d, want 2/1", d.MessageCount, d.SessionCount)
		}
		if math.Abs(d.CostUSD-wantCost) > 0.0001 {
			t.Errorf("cost = %v, want %v", d.CostUSD, wantCost)
		}
	})

	t.Run("HourlyTokensToday", func(t *testing.T) {
		hours, err := HourlyTokensToday(claude)
		if err != nil {
			t.Fatal(err)
		}
		if want := 107 + 13 + 1050 + 6; hours[12] != want {
			t.Errorf("tokens in hour 12 = %d, want %d", hours[12], want)
		}
	})
}

func TestSubagentWithoutSessionFile(t *testing.T) {
	// The session file is gone but its subagent transcript remains: its
	// tokens still count in the daily totals, for the parent session, and no
	// session row is made from the subagent.
	at := time.Date(2026, 3, 20, 12, 0, 0, 0, time.Local)
	_, subagent := subagentFixture(at)
	claude := t.TempDir()
	writeTestFiles(t, claude, map[string][]string{
		"projects/-p/s1/subagents/agent-a.jsonl": subagent,
	})

	sessions, err := DiscoverSessions(claude)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 {
		t.Errorf("sessions = %+v, want none", sessions)
	}
	daily, err := DiscoverDailyAggregates(claude)
	if err != nil {
		t.Fatal(err)
	}
	if d := daily["2026-03-20"]; d.InputTokens != 7 || d.SessionCount != 1 || d.MessageCount != 0 {
		t.Errorf("daily input/sessions/messages = %d/%d/%d, want 7/1/0", d.InputTokens, d.SessionCount, d.MessageCount)
	}
}

func TestEnumerateFilesSubagents(t *testing.T) {
	claude := t.TempDir()
	writeTestFiles(t, claude, map[string][]string{
		"projects/-p/s1.jsonl":                                  {`{}`},
		"projects/-p/s1/subagents/agent-a.jsonl":                {`{}`},
		"projects/-p/s1/subagents/agent-a.meta.json":            {`{}`},
		"projects/-p/s1/subagents/model-calls/calls.jsonl":      {`{}`},
		"projects/-p/s2/subagents/agent-b.jsonl":                {`{}`},
		"projects/-q/s3/tool-results/not-a-subagent-dump.jsonl": {`{}`},
	})

	sessions, subagents, err := enumerateFiles(claude)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || filepath.Base(sessions[0].path) != "s1.jsonl" || sessions[0].parent != "" {
		t.Errorf("sessions = %+v, want only s1.jsonl with no parent", sessions)
	}
	got := map[string]string{}
	for _, f := range subagents {
		got[filepath.Base(f.path)] = f.parent
	}
	want := map[string]string{"agent-a.jsonl": "s1", "agent-b.jsonl": "s2"}
	if len(got) != len(want) || got["agent-a.jsonl"] != "s1" || got["agent-b.jsonl"] != "s2" {
		t.Errorf("subagents (file -> parent) = %v, want %v", got, want)
	}
}
