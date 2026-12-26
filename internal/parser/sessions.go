package parser

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/fabioconcina/claumon/internal/memory"
	"github.com/fabioconcina/claumon/internal/pricing"
)

// pricingTable is the shared pricing table, set via SetPricingTable.
// If nil, a zero-cost fallback is used (should not happen in practice).
var pricingTable *pricing.Table

type SessionSummary struct {
	ID                string    `json:"id"`
	Project           string    `json:"project"`
	Model             string    `json:"model"`
	Title             string    `json:"title"`
	StartTime         time.Time `json:"start_time"`
	LastActivity      time.Time `json:"last_activity"`
	InputTokens       int       `json:"input_tokens"`
	OutputTokens      int       `json:"output_tokens"`
	CacheReadTokens   int       `json:"cache_read_tokens"`
	CacheCreateTokens int       `json:"cache_create_tokens"`
	EstimatedCostUSD  float64   `json:"estimated_cost_usd"`
	MessageCount      int       `json:"message_count"`
	CWD               string    `json:"cwd"`
	HasFileEdits      bool      `json:"has_file_edits"`
	CacheEfficiency   float64   `json:"cache_efficiency"`
	WasteFlags        []string  `json:"waste_flags"`
	ContextLength     int       `json:"context_length"`
	IsRunning         bool      `json:"is_running"`
	IsStuck           bool      `json:"is_stuck"`
	PID               int       `json:"pid,omitempty"`
	IdleMinutes       float64   `json:"idle_minutes,omitempty"`
}

// SessionMessage represents a single parsed message from a session for the detail view.
type SessionMessage struct {
	Type        string     `json:"type"`
	Timestamp   time.Time  `json:"timestamp"`
	Model       string     `json:"model,omitempty"`
	Role        string     `json:"role"`
	Text        string     `json:"text"`
	TokensIn    int        `json:"tokens_in,omitempty"`
	TokensOut   int        `json:"tokens_out,omitempty"`
	CacheRead   int        `json:"cache_read,omitempty"`
	CacheCreate int        `json:"cache_create,omitempty"`
	ToolCalls   []ToolCall `json:"tool_calls,omitempty"`
	Thinking    string     `json:"thinking,omitempty"`
}

// ToolCall represents a single tool_use invocation from an assistant message,
// optionally paired with its matching tool_result from the following user message.
type ToolCall struct {
	ID      string          `json:"id,omitempty"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input,omitempty"`
	Result  string          `json:"result,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
}

type jsonlLine struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	CWD       string    `json:"cwd"`
	Message   *struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content,omitempty"`
		Usage   *usage          `json:"usage,omitempty"`
	} `json:"message,omitempty"`
	Title string `json:"title,omitempty"`
}

// maxLineBytes caps a JSONL line: Claude sessions can have very large
// tool-result lines.
const maxLineBytes = 10 * 1024 * 1024

// forEachEntry calls fn for every line of a session JSONL that parses, and
// skips the others. The returned error means reading stopped early, e.g. at a
// line over maxLineBytes; the entries before it have been passed to fn.
func forEachEntry(r io.Reader, fn func(entry *jsonlLine)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 256*1024), maxLineBytes)
	for scanner.Scan() {
		var entry jsonlLine
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		fn(&entry)
	}
	return scanner.Err()
}

// sessionIDFromPath returns the session ID a JSONL file is named after.
func sessionIDFromPath(path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

// roundCost rounds a USD cost to four decimals.
func roundCost(usd float64) float64 {
	return math.Round(usd*10000) / 10000
}

func ParseSessionFile(path string) (*SessionSummary, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening session file: %w", err)
	}
	defer f.Close()

	b := summaryBuilder{summary: &SessionSummary{ID: sessionIDFromPath(path)}}
	// A read error doesn't fail the session: everything before it is valid.
	_ = forEachEntry(f, b.add)
	return b.finish(), nil
}

// summaryBuilder accumulates a session's entries into its summary.
type summaryBuilder struct {
	summary      *SessionSummary
	firstUserMsg string
	responses    responseLog
}

func (b *summaryBuilder) add(entry *jsonlLine) {
	s := b.summary
	if ts := entry.Timestamp; !ts.IsZero() {
		if s.StartTime.IsZero() || ts.Before(s.StartTime) {
			s.StartTime = ts
		}
		if ts.After(s.LastActivity) {
			s.LastActivity = ts
		}
	}
	if s.CWD == "" {
		s.CWD = entry.CWD
	}

	switch entry.Type {
	case "ai-title":
		if entry.Title != "" {
			s.Title = entry.Title
		}
	case "assistant":
		b.addAssistant(entry)
	case "user":
		s.MessageCount++
		if b.firstUserMsg == "" && entry.Message != nil {
			b.firstUserMsg = extractText(entry.Message.Content)
		}
	}
}

func (b *summaryBuilder) addAssistant(entry *jsonlLine) {
	if entry.Message == nil {
		return
	}
	s := b.summary
	s.MessageCount++
	if entry.Message.Model != "" {
		s.Model = entry.Message.Model
	}
	if u := entry.Message.Usage; u != nil {
		b.responses.add(entry)
		s.ContextLength = u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	}
	if !s.HasFileEdits {
		s.HasFileEdits = hasFileEditTool(entry.Message.Content)
	}
}

// finish fills in the totals and the metrics derived from them.
func (b *summaryBuilder) finish() *SessionSummary {
	s := b.summary
	total := b.responses.total()
	s.InputTokens = total.InputTokens
	s.OutputTokens = total.OutputTokens
	s.CacheReadTokens = total.CacheReadTokens
	s.CacheCreateTokens = total.CacheCreateTokens
	s.EstimatedCostUSD = roundCost(total.CostUSD)

	// Fallback title: first user message, stripped of XML tags, truncated
	if s.Title == "" && b.firstUserMsg != "" {
		s.Title = truncate(stripXMLTags(b.firstUserMsg), 80)
	}

	s.CacheEfficiency = cacheEfficiency(s)
	s.WasteFlags = detectWaste(s)
	return s
}

// SetPricingTable sets the shared pricing table used for cost estimation.
func SetPricingTable(t *pricing.Table) {
	pricingTable = t
}

// costFor returns the unrounded USD cost for the given token mix under the
// given model's pricing. cacheCreate counts all cache-write tokens and
// cacheCreate1h the part of them written with the 1-hour lifetime; the rest
// are priced as 5-minute writes. Returns 0 if pricing is unavailable.
func costFor(model string, in, out, cacheRead, cacheCreate, cacheCreate1h int) float64 {
	if pricingTable == nil {
		return 0
	}
	// normalizeModel only returns models the embedded price table has.
	p, _ := pricingTable.Get(normalizeModel(model))
	return float64(in)/1e6*p.Input +
		float64(out)/1e6*p.Output +
		float64(cacheRead)/1e6*p.CacheRead +
		float64(cacheCreate-cacheCreate1h)/1e6*p.CacheWrite5m +
		float64(cacheCreate1h)/1e6*p.CacheWrite1h
}

// normalizeModel maps a logged model ID to a key of the pricing table. Unknown
// models resolve to the latest model of their family, or to Sonnet.
func normalizeModel(model string) string {
	// Strip date suffixes like "claude-sonnet-4-6-20250514". Prefer the
	// longest matching key so "claude-fable-5-2" resolves to itself rather
	// than to the "claude-fable-5" prefix.
	best := ""
	for key := range pricingTable.Models() {
		if strings.HasPrefix(model, key) && len(key) > len(best) {
			best = key
		}
	}
	if best != "" {
		return best
	}
	// Try matching by family: pick the latest known model in each family
	switch {
	case strings.Contains(model, "fable"):
		return "claude-fable-5-2"
	case strings.Contains(model, "mythos"):
		return "claude-mythos-5-2"
	case strings.Contains(model, "opus"):
		return "claude-opus-5-6"
	case strings.Contains(model, "haiku"):
		return "claude-haiku-5-5"
	default:
		return "claude-sonnet-5-6"
	}
}

type sessionFile struct {
	path    string
	project string
	// parent is the ID of the session a subagent transcript belongs to;
	// empty for session files.
	parent  string
	modTime time.Time
	size    int64
}

// enumerateFiles walks claudeDir/projects/*/ for *.jsonl and returns their
// paths, decoded project names, and mtimes. Stat failures are skipped silently.
//
// It also returns the subagent transcripts: Claude Code writes the exchanges
// of the subagents a session runs to projects/<project>/<session ID>/subagents/*.jsonl.
// They are not sessions of their own: their API responses add tokens and cost
// to the parent session.
func enumerateFiles(claudeDir string) (sessions, subagents []sessionFile, err error) {
	projectsDir := filepath.Join(claudeDir, "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return nil, nil, fmt.Errorf("reading projects directory: %w", err)
	}

	for _, projEntry := range entries {
		if !projEntry.IsDir() {
			continue
		}
		projPath := filepath.Join(projectsDir, projEntry.Name())
		projName := memory.DecodePath(projEntry.Name())

		sessions = append(sessions, globSessionFiles(filepath.Join(projPath, "*.jsonl"), projName)...)
		for _, f := range globSessionFiles(filepath.Join(projPath, "*", "subagents", "*.jsonl"), projName) {
			f.parent = filepath.Base(filepath.Dir(filepath.Dir(f.path)))
			subagents = append(subagents, f)
		}
	}

	// Enumeration is the one place every discovery path passes through, so
	// piggyback cache eviction of deleted files here.
	all := make([]sessionFile, 0, len(sessions)+len(subagents))
	all = append(append(all, sessions...), subagents...)
	summaryCache.prune(sessions)
	subagentCache.prune(subagents)
	dailyCache.prune(all)
	hourlyCache.prune(all)

	return sessions, subagents, nil
}

// globSessionFiles returns the files matching pattern, tagged with project.
// Files that cannot be read are skipped.
func globSessionFiles(pattern, project string) []sessionFile {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil
	}
	var files []sessionFile
	for _, path := range matches {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		files = append(files, sessionFile{path: path, project: project, modTime: info.ModTime(), size: info.Size()})
	}
	return files
}

// subagentCache memoizes parseSubagentUsage results.
var subagentCache = newFileCache[usageTotal]()

// parseSubagentUsage sums the API responses of a subagent transcript.
func parseSubagentUsage(path string) (usageTotal, error) {
	f, err := os.Open(path)
	if err != nil {
		return usageTotal{}, fmt.Errorf("opening subagent file: %w", err)
	}
	defer f.Close()

	var responses responseLog
	_ = forEachEntry(f, func(entry *jsonlLine) { // keep what was read before an error
		if entry.Type == "assistant" {
			responses.add(entry)
		}
	})
	return responses.total(), nil
}

// subagentsByParent groups subagent transcripts by the ID of their parent session.
func subagentsByParent(subagents []sessionFile) map[string][]sessionFile {
	out := map[string][]sessionFile{}
	for _, f := range subagents {
		out[f.parent] = append(out[f.parent], f)
	}
	return out
}

// addSubagents adds the tokens and cost of a session's subagent transcripts
// to its summary and recomputes the metrics derived from the totals. Subagent
// lines are not counted as session messages.
func addSubagents(s *SessionSummary, subagents []sessionFile) {
	if len(subagents) == 0 {
		return
	}
	cost := s.EstimatedCostUSD
	for _, f := range subagents {
		u, err := subagentCache.get(f, parseSubagentUsage)
		if err != nil {
			continue
		}
		s.InputTokens += u.InputTokens
		s.OutputTokens += u.OutputTokens
		s.CacheReadTokens += u.CacheReadTokens
		s.CacheCreateTokens += u.CacheCreateTokens
		cost += u.CostUSD
	}
	s.EstimatedCostUSD = roundCost(cost)
	s.CacheEfficiency = cacheEfficiency(s)
	s.WasteFlags = detectWaste(s)
}

// summaryCache memoizes ParseSessionFile results. Summaries are stored by
// value and copied out on every hit because callers mutate them (Project,
// process-status enrichment).
var summaryCache = newFileCache[SessionSummary]()

// parseSummaryByValue adapts ParseSessionFile to the value semantics the
// summary cache stores.
func parseSummaryByValue(path string) (SessionSummary, error) {
	s, err := ParseSessionFile(path)
	if err != nil {
		return SessionSummary{}, err
	}
	return *s, nil
}

// parseSessionFileCached is a cached ParseSessionFile for callers that have a
// bare path rather than an enumeration entry. The returned summary is a copy.
func parseSessionFileCached(path string) (SessionSummary, error) {
	info, err := os.Stat(path)
	if err != nil {
		return SessionSummary{}, fmt.Errorf("reading session file info: %w", err)
	}
	return summaryCache.get(
		sessionFile{path: path, modTime: info.ModTime(), size: info.Size()},
		parseSummaryByValue)
}

// parseSessionFiles parses each file and returns the non-empty summaries with
// project tagged and the usage of their subagent transcripts added.
func parseSessionFiles(files []sessionFile, subagents map[string][]sessionFile) []*SessionSummary {
	var sessions []*SessionSummary
	for _, f := range files {
		val, err := summaryCache.get(f, parseSummaryByValue)
		if err != nil || val.MessageCount == 0 {
			continue
		}
		s := val // copy out of the cache before mutating
		s.Project = f.project
		addSubagents(&s, subagents[s.ID])
		sessions = append(sessions, &s)
	}
	return sessions
}

func DiscoverSessions(claudeDir string) ([]*SessionSummary, error) {
	files, subagents, err := enumerateFiles(claudeDir)
	if err != nil {
		return nil, err
	}
	return parseSessionFiles(files, subagentsByParent(subagents)), nil
}

// DiscoverRecentSessions returns at most limit sessions, sorted by file modification time.
// This avoids parsing all JSONL files by only parsing the most recently modified ones.
func DiscoverRecentSessions(claudeDir string, limit int) ([]*SessionSummary, error) {
	files, subagents, err := enumerateFiles(claudeDir)
	if err != nil {
		return nil, err
	}
	// Sort by modification time descending (most recent first)
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.After(files[j].modTime)
	})
	if len(files) > limit {
		files = files[:limit]
	}
	return parseSessionFiles(files, subagentsByParent(subagents)), nil
}

// DiscoverTodaySessions returns only sessions with activity today.
func DiscoverTodaySessions(claudeDir string) ([]*SessionSummary, error) {
	all, err := DiscoverSessions(claudeDir)
	if err != nil {
		return nil, err
	}

	today := time.Now().Truncate(24 * time.Hour)
	var result []*SessionSummary
	for _, s := range all {
		if s.LastActivity.After(today) || s.StartTime.After(today) {
			result = append(result, s)
		}
	}
	return result, nil
}

// ParseSessionDetail returns the full message timeline for a session.
func ParseSessionDetail(path string) ([]SessionMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening session file: %w", err)
	}
	defer f.Close()

	var messages []SessionMessage
	err = forEachEntry(f, func(entry *jsonlLine) {
		if entry.Message == nil {
			return
		}
		switch entry.Type {
		case "user":
			attachToolResults(messages, extractToolResults(entry.Message.Content))
			if msg, ok := userMessage(entry); ok {
				messages = append(messages, msg)
			}
		case "assistant":
			if msg, ok := assistantMessage(entry); ok {
				messages = append(messages, msg)
			}
		}
	})
	if err != nil {
		return nil, fmt.Errorf("scanning session detail: %w", err)
	}
	return messages, nil
}

// attachToolResults pairs tool results with the tool calls of the most recent
// assistant message.
func attachToolResults(messages []SessionMessage, results map[string]toolResult) {
	if len(results) == 0 {
		return
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "assistant" {
			continue
		}
		calls := messages[i].ToolCalls
		for j := range calls {
			if r, ok := results[calls[j].ID]; ok {
				calls[j].Result = r.Text
				calls[j].IsError = r.IsError
			}
		}
		return
	}
}

// userMessage converts a user entry. ok is false when it has no user-visible
// text, e.g. because it only carries tool results.
func userMessage(entry *jsonlLine) (msg SessionMessage, ok bool) {
	if hasOnlyToolResults(entry.Message.Content) {
		return SessionMessage{}, false
	}
	msg = SessionMessage{
		Type:      "user",
		Timestamp: entry.Timestamp,
		Role:      "user",
		Text:      extractText(entry.Message.Content),
	}
	return msg, msg.Text != ""
}

// assistantMessage converts an assistant entry. ok is false when there is
// nothing to show, e.g. thinking-only entries: Claude Code persists only the
// signature, not the thinking text.
func assistantMessage(entry *jsonlLine) (msg SessionMessage, ok bool) {
	m := entry.Message
	msg = SessionMessage{
		Type:      "assistant",
		Timestamp: entry.Timestamp,
		Role:      "assistant",
		Model:     m.Model,
		Text:      extractText(m.Content),
		ToolCalls: extractToolCalls(m.Content),
		Thinking:  extractThinking(m.Content),
	}
	if u := m.Usage; u != nil {
		msg.TokensIn = u.InputTokens
		msg.TokensOut = u.OutputTokens
		msg.CacheRead = u.CacheReadInputTokens
		msg.CacheCreate = u.CacheCreationInputTokens
	}
	return msg, msg.Text != "" || len(msg.ToolCalls) > 0 || msg.Thinking != ""
}

// FindSessionFile finds the JSONL file for a session ID.
func FindSessionFile(claudeDir, sessionID string) string {
	projectsDir := filepath.Join(claudeDir, "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(projectsDir, e.Name(), sessionID+".jsonl")
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

// ParseSessionFileDaily parses a session JSONL and buckets each assistant
// message's token usage by its own timestamp's local date. The returned map
// is keyed by "YYYY-MM-DD". Both user and assistant messages contribute to
// MessageCount on their own date. SessionCount is left at 0 (set by caller).
func ParseSessionFileDaily(path string) (map[string]*SessionAggregate, error) {
	return parseFileDaily(path, true)
}

// parseSubagentFileDaily is ParseSessionFileDaily for a subagent transcript:
// its responses add tokens and cost, but its lines are not session messages.
func parseSubagentFileDaily(path string) (map[string]*SessionAggregate, error) {
	return parseFileDaily(path, false)
}

func parseFileDaily(path string, countMessages bool) (map[string]*SessionAggregate, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening session file: %w", err)
	}
	defer f.Close()

	buckets := map[string]*SessionAggregate{}
	var responses responseLog
	getBucket := func(date string) *SessionAggregate {
		b := buckets[date]
		if b == nil {
			b = &SessionAggregate{}
			buckets[date] = b
		}
		return b
	}

	_ = forEachEntry(f, func(entry *jsonlLine) { // keep what was read before an error
		if entry.Timestamp.IsZero() || entry.Message == nil {
			return
		}
		if entry.Type != "assistant" && entry.Type != "user" {
			return
		}
		if countMessages {
			getBucket(localDate(entry.Timestamp)).MessageCount++
		}
		if entry.Type == "assistant" {
			responses.add(entry)
		}
	})

	for _, r := range responses.entries {
		b := getBucket(localDate(r.Time))
		b.InputTokens += r.Input
		b.OutputTokens += r.Output
		b.CacheReadTokens += r.CacheRead
		b.CacheCreateTokens += r.CacheCreate
		b.CostUSD += r.cost()
	}

	for _, b := range buckets {
		b.CostUSD = roundCost(b.CostUSD)
	}
	return buckets, nil
}

// localDate returns the local calendar date of t as "YYYY-MM-DD", the key every
// per-day bucket uses.
func localDate(t time.Time) string {
	return t.Local().Format(time.DateOnly)
}

// hourlyCache memoizes parseSessionFileHourly results.
var hourlyCache = newFileCache[map[string][24]int]()

// parseSessionFileHourly buckets a session's assistant token totals (input +
// output + cache read + cache create) by local date and hour. The returned map
// is keyed by "YYYY-MM-DD".
func parseSessionFileHourly(path string) (map[string][24]int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening session file: %w", err)
	}
	defer f.Close()

	buckets := map[string][24]int{}
	var responses responseLog
	_ = forEachEntry(f, func(entry *jsonlLine) { // keep what was read before an error
		if entry.Type == "assistant" && !entry.Timestamp.IsZero() {
			responses.add(entry)
		}
	})
	for _, r := range responses.entries {
		date := localDate(r.Time)
		hours := buckets[date]
		hours[r.Time.Local().Hour()] += r.Input + r.Output + r.CacheRead + r.CacheCreate
		buckets[date] = hours
	}
	return buckets, nil
}

// HourlyTokensToday returns a 24-element slice where index i holds the total
// tokens (input + output + cache read + cache create) from assistant messages
// whose timestamp fell in local hour i on the current local day. Messages from
// other days are skipped, even if they belong to a session that was also
// active today.
func HourlyTokensToday(claudeDir string) ([24]int, error) {
	var hours [24]int
	sessions, subagents, err := enumerateFiles(claudeDir)
	if err != nil {
		return hours, err
	}
	today := localDate(time.Now())
	for _, sf := range append(sessions, subagents...) {
		buckets, err := hourlyCache.get(sf, parseSessionFileHourly)
		if err != nil {
			continue
		}
		for i, v := range buckets[today] {
			hours[i] += v
		}
	}
	return hours, nil
}

// dailyCache memoizes ParseSessionFileDaily results. Returned bucket maps are
// shared with the cache; callers must treat them as read-only.
var dailyCache = newFileCache[map[string]*SessionAggregate]()

// DiscoverDailyAggregates walks all session files and returns aggregates
// bucketed by message timestamp (local date). SessionCount on each entry is
// the number of distinct session files that contributed any message on that
// date. Subagent transcripts add their tokens and cost to the day, and count
// toward their parent session.
func DiscoverDailyAggregates(claudeDir string) (map[string]SessionAggregate, error) {
	sessions, subagents, err := enumerateFiles(claudeDir)
	if err != nil {
		return nil, err
	}

	type acc struct {
		agg      SessionAggregate
		sessions map[string]bool
	}
	perDay := map[string]*acc{}

	for _, f := range append(sessions, subagents...) {
		parse, sid := ParseSessionFileDaily, sessionIDFromPath(f.path)
		if f.parent != "" {
			parse, sid = parseSubagentFileDaily, f.parent
		}
		buckets, err := dailyCache.get(f, parse)
		if err != nil {
			continue
		}
		for date, b := range buckets {
			a := perDay[date]
			if a == nil {
				a = &acc{sessions: map[string]bool{}}
				perDay[date] = a
			}
			a.agg.InputTokens += b.InputTokens
			a.agg.OutputTokens += b.OutputTokens
			a.agg.CacheReadTokens += b.CacheReadTokens
			a.agg.CacheCreateTokens += b.CacheCreateTokens
			a.agg.CostUSD += b.CostUSD
			a.agg.MessageCount += b.MessageCount
			a.sessions[sid] = true
		}
	}

	out := make(map[string]SessionAggregate, len(perDay))
	for date, a := range perDay {
		a.agg.SessionCount = len(a.sessions)
		a.agg.CostUSD = roundCost(a.agg.CostUSD)
		out[date] = a.agg
	}
	return out, nil
}

// SessionAggregate holds aggregated token counts and cost across sessions.
type SessionAggregate struct {
	InputTokens       int     `json:"input_tokens"`
	OutputTokens      int     `json:"output_tokens"`
	CacheReadTokens   int     `json:"cache_read_tokens"`
	CacheCreateTokens int     `json:"cache_create_tokens"`
	CostUSD           float64 `json:"cost_usd"`
	SessionCount      int     `json:"session_count"`
	MessageCount      int     `json:"message_count"`
}

// contentBlock represents a single block in a Claude message content array.
type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Name      string          `json:"name,omitempty"`
	ID        string          `json:"id,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

// parseContentBlocks parses message content as either a string or array of blocks.
// Returns nil if content is empty or unparseable.
func parseContentBlocks(content json.RawMessage) []contentBlock {
	if len(content) == 0 {
		return nil
	}

	// Try as string first
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return []contentBlock{{Type: "text", Text: s}}
	}

	// Try as array of content blocks
	var blocks []contentBlock
	if err := json.Unmarshal(content, &blocks); err == nil {
		return blocks
	}
	return nil
}

func extractText(content json.RawMessage) string {
	return joinBlocks(content, func(b contentBlock) string {
		if b.Type != "text" {
			return ""
		}
		return b.Text
	})
}

// joinBlocks joins the non-empty strings pick returns for each content block.
func joinBlocks(content json.RawMessage, pick func(contentBlock) string) string {
	var parts []string
	for _, b := range parseContentBlocks(content) {
		if s := pick(b); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

func extractThinking(content json.RawMessage) string {
	return joinBlocks(content, func(b contentBlock) string {
		if b.Type != "thinking" {
			return ""
		}
		return b.Thinking
	})
}

func extractToolCalls(content json.RawMessage) []ToolCall {
	blocks := parseContentBlocks(content)
	var calls []ToolCall
	for _, b := range blocks {
		if b.Type == "tool_use" && b.Name != "" {
			calls = append(calls, ToolCall{
				ID:    b.ID,
				Name:  b.Name,
				Input: b.Input,
			})
		}
	}
	return calls
}

// toolResult is an intermediate struct used when pairing tool_result blocks
// from user messages back to their originating tool_use calls.
type toolResult struct {
	Text    string
	IsError bool
}

// extractToolResults returns tool_result blocks keyed by their tool_use_id.
// Result content may be a plain string or an array of text blocks — both are
// normalized to a single string and truncated to avoid bloating the API payload.
func extractToolResults(content json.RawMessage) map[string]toolResult {
	blocks := parseContentBlocks(content)
	if len(blocks) == 0 {
		return nil
	}
	out := map[string]toolResult{}
	for _, b := range blocks {
		if b.Type != "tool_result" || b.ToolUseID == "" {
			continue
		}
		text := normalizeResultContent(b.Content)
		if len(text) > 4096 {
			text = text[:4096] + "\n\n… (truncated)"
		}
		out[b.ToolUseID] = toolResult{Text: text, IsError: b.IsError}
	}
	return out
}

// normalizeResultContent handles the two shapes tool_result.content can take:
// a bare string, or an array of {type:"text", text:"..."} blocks.
func normalizeResultContent(raw json.RawMessage) string {
	return joinBlocks(raw, func(b contentBlock) string { return b.Text })
}

// hasOnlyToolResults reports whether a content payload contains tool_result
// blocks and nothing else worth displaying as a user message bubble.
func hasOnlyToolResults(content json.RawMessage) bool {
	blocks := parseContentBlocks(content)
	if len(blocks) == 0 {
		return false
	}
	sawToolResult := false
	for _, b := range blocks {
		switch b.Type {
		case "tool_result":
			sawToolResult = true
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				return false
			}
		default:
			return false
		}
	}
	return sawToolResult
}

var (
	xmlTagRe      = regexp.MustCompile(`<[^>]+>`)
	fullTagLineRe = regexp.MustCompile(`(?m)^<\w[^>]*>.*?</\w+>\s*`)
)

// stripXMLTags removes XML/HTML tags and their content when the tag wraps the entire
// line (like <ide_opened_file>...</ide_opened_file>), then removes any remaining tags.
func stripXMLTags(s string) string {
	s = fullTagLineRe.ReplaceAllString(s, "")
	s = xmlTagRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// fileEditTools are tool names that indicate the session produced file changes.
var fileEditTools = map[string]bool{
	"Write": true, "Edit": true, "NotebookEdit": true,
	"write": true, "edit": true,
}

// hasFileEditTool checks if a message's content blocks contain a file-editing tool_use.
func hasFileEditTool(content json.RawMessage) bool {
	for _, b := range parseContentBlocks(content) {
		if b.Type == "tool_use" && fileEditTools[b.Name] {
			return true
		}
	}
	return false
}

// cacheEfficiency returns the fraction of input context served from existing cache.
// Computed as cache_read / (input + cache_read + cache_create).
// Returns 0 if there is no input context.
func cacheEfficiency(s *SessionSummary) float64 {
	total := s.InputTokens + s.CacheReadTokens + s.CacheCreateTokens
	if total == 0 {
		return 0
	}
	ratio := float64(s.CacheReadTokens) / float64(total)
	return math.Round(ratio*1000) / 1000
}

const (
	wasteMinTokens     = 50_000
	wasteMinMessages   = 10
	wasteLowEfficiency = 0.5
)

// detectWaste flags sessions with low cache efficiency or high token
// usage without any file edits.
func detectWaste(s *SessionSummary) []string {
	totalTokens := s.InputTokens + s.OutputTokens + s.CacheReadTokens + s.CacheCreateTokens
	var flags []string

	if s.CacheEfficiency <= wasteLowEfficiency && totalTokens >= wasteMinTokens {
		flags = append(flags, "low_cache_efficiency")
	}

	if !s.HasFileEdits && totalTokens >= wasteMinTokens && s.MessageCount >= wasteMinMessages {
		flags = append(flags, "no_file_edits")
	}

	if flags == nil {
		flags = []string{}
	}
	return flags
}

func truncate(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-1] + "…"
}
