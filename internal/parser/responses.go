package parser

import "time"

// usage is the token usage Claude Code logs on each assistant line.
type usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	// CacheCreation splits CacheCreationInputTokens by cache lifetime.
	CacheCreation *struct {
		Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation,omitempty"`
}

// cacheCreate1h returns how many of the cache-write tokens used the 1-hour
// lifetime, which costs more than the default 5 minutes. Lines without the
// split count as all 5-minute writes.
func (u *usage) cacheCreate1h() int {
	if u.CacheCreation == nil {
		return 0
	}
	return max(0, min(u.CacheCreation.Ephemeral1hInputTokens, u.CacheCreationInputTokens))
}

// apiResponse is the token usage of one assistant API response.
type apiResponse struct {
	Time          time.Time
	Model         string
	Input         int
	Output        int
	CacheRead     int
	CacheCreate   int // all cache writes
	CacheCreate1h int // the part of CacheCreate written with the 1-hour lifetime
}

// cost returns the unrounded USD cost at the model that produced the response.
func (r apiResponse) cost() float64 {
	return costFor(r.Model, r.Input, r.Output, r.CacheRead, r.CacheCreate, r.CacheCreate1h)
}

// usageTotal is the summed token usage and cost of a set of API responses.
type usageTotal struct {
	InputTokens       int
	OutputTokens      int
	CacheReadTokens   int
	CacheCreateTokens int
	CostUSD           float64 // unrounded
}

// responseLog collects one entry per assistant API response in a session
// file. Claude Code writes a separate JSONL line for each content block of a
// response (text, thinking, each tool_use), and every one of those lines
// repeats the response's full usage, so summing lines overcounts. Lines are
// deduplicated by message ID; the last line wins. Lines without an ID are
// kept as-is.
type responseLog struct {
	entries []apiResponse
	index   map[string]int
}

// total sums the collected responses. Each one is priced at its own model: a
// session can switch models, and subagents often run on a different model than
// their parent session.
func (l *responseLog) total() usageTotal {
	var t usageTotal
	for _, r := range l.entries {
		t.InputTokens += r.Input
		t.OutputTokens += r.Output
		t.CacheReadTokens += r.CacheRead
		t.CacheCreateTokens += r.CacheCreate
		t.CostUSD += r.cost()
	}
	return t
}

func (l *responseLog) add(entry *jsonlLine) {
	if entry.Message == nil || entry.Message.Usage == nil {
		return
	}
	u := entry.Message.Usage
	r := apiResponse{
		Time:          entry.Timestamp,
		Model:         entry.Message.Model,
		Input:         u.InputTokens,
		Output:        u.OutputTokens,
		CacheRead:     u.CacheReadInputTokens,
		CacheCreate:   u.CacheCreationInputTokens,
		CacheCreate1h: u.cacheCreate1h(),
	}
	id := entry.Message.ID
	if id == "" {
		l.entries = append(l.entries, r)
		return
	}
	if l.index == nil {
		l.index = map[string]int{}
	}
	if i, ok := l.index[id]; ok {
		l.entries[i] = r
		return
	}
	l.index[id] = len(l.entries)
	l.entries = append(l.entries, r)
}
