package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/fabioconcina/claumon/internal/auth"
)

// UsageResponse represents the parsed OAuth usage data.
type UsageResponse struct {
	SessionPercent    float64
	WeeklyPercent     float64
	SessionResetAt    string
	WeeklyResetAt     string
	WeeklySonnetPct   *float64
	WeeklySonnetReset string
	WeeklyOpusPct     *float64
	WeeklyOpusReset   string
	WeeklyDesignPct   *float64
	WeeklyDesignReset string
	ExtraUsageEnabled bool
	ExtraUsageLimit   *float64
	ExtraUsageUsed    *float64
	WeeklyScoped      []ScopedWeeklyLimit
	Raw               json.RawMessage
}

// ScopedWeeklyLimit is a per-model weekly limit from the "limits" array.
type ScopedWeeklyLimit struct {
	Name    string // model display_name, e.g. "Fable"
	Percent float64
	ResetAt string // RFC3339
}

// rawWindow is one usage window of the API response.
type rawWindow struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    *string `json:"resets_at"`
}

// optional returns the window's percent and reset time, or nil and "" when the
// plan doesn't have this window.
func (w *rawWindow) optional() (pct *float64, resetAt string) {
	if w == nil {
		return nil, ""
	}
	return &w.Utilization, deref(w.ResetsAt)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type rawUsageResponse struct {
	FiveHour       *rawWindow `json:"five_hour"`
	SevenDay       *rawWindow `json:"seven_day"`
	SevenDaySonnet *rawWindow `json:"seven_day_sonnet"`
	SevenDayOpus   *rawWindow `json:"seven_day_opus"`
	SevenDayDesign *rawWindow `json:"seven_day_omelette"`
	ExtraUsage     *struct {
		IsEnabled    bool     `json:"is_enabled"`
		MonthlyLimit *float64 `json:"monthly_limit"`
		UsedCredits  *float64 `json:"used_credits"`
		Utilization  *float64 `json:"utilization"`
	} `json:"extra_usage"`
	Limits []struct {
		Kind     string  `json:"kind"`
		Percent  float64 `json:"percent"`
		ResetsAt *string `json:"resets_at"`
		Scope    *struct {
			Model *struct {
				DisplayName string `json:"display_name"`
			} `json:"model"`
		} `json:"scope"`
	} `json:"limits"`
}

// AuthError indicates an authentication failure that persists after credential reload.
type AuthError struct {
	StatusCode int
	Message    string
}

func (e *AuthError) Error() string { return e.Message }

// RateLimitError indicates a 429 response with an optional Retry-After duration.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("usage API rate limited (429), retry after %v", e.RetryAfter)
	}
	return "usage API rate limited (429)"
}

type Client struct {
	provider   *auth.Provider
	httpClient *http.Client
	logOnce    sync.Once
}

func NewClient(provider *auth.Provider) *Client {
	return &Client{
		provider: provider,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

const usageURL = "https://api.anthropic.com/api/oauth/usage"

func (c *Client) FetchUsage(ctx context.Context) (*UsageResponse, error) {
	token := c.provider.GetToken()
	resp, body, err := c.doUsageRequest(ctx, token)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp, body, err = c.retryWithReloadedToken(ctx, token)
		if err != nil {
			return nil, err
		}
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &RateLimitError{RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("usage API returned %d: %s", resp.StatusCode, string(body))
	}

	// Log the raw response once for debugging/discovery
	c.logOnce.Do(func() {
		log.Printf("[api] Raw usage response: %s", string(body))
	})

	var raw rawUsageResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("parsing usage response: %w", err)
	}

	return mapUsageResponse(raw, body), nil
}

// retryWithReloadedToken reloads the credentials after a 401 and repeats the
// request once. It returns an AuthError when there is no newer token or the API
// rejects that one too.
func (c *Client) retryWithReloadedToken(ctx context.Context, rejected string) (*http.Response, []byte, error) {
	log.Printf("[api] Got 401, attempting credential reload...")
	if err := c.provider.Reload(); err != nil {
		return nil, nil, &AuthError{StatusCode: http.StatusUnauthorized, Message: fmt.Sprintf("auth expired and credential reload failed: %v", err)}
	}
	token := c.provider.GetToken()
	if token == rejected {
		return nil, nil, &AuthError{StatusCode: http.StatusUnauthorized, Message: "auth expired (credentials on disk are also expired)"}
	}
	resp, body, err := c.doUsageRequest(ctx, token)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, nil, &AuthError{StatusCode: http.StatusUnauthorized, Message: "still unauthorized after credential reload"}
	}
	// Reset logOnce so we log the first successful response with new credentials
	c.logOnce = sync.Once{}
	return resp, body, nil
}

// parseRetryAfter reads a Retry-After header given in seconds. Anything else
// counts as absent (0).
func parseRetryAfter(header string) time.Duration {
	var secs int
	if _, err := fmt.Sscan(header, &secs); err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

func (c *Client) doUsageRequest(ctx context.Context, token string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, usageURL, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching usage: %w", err)
	}

	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("reading response: %w", err)
	}

	return resp, body, nil
}

func mapUsageResponse(raw rawUsageResponse, body []byte) *UsageResponse {
	usage := &UsageResponse{
		Raw: json.RawMessage(body),
	}

	if raw.FiveHour != nil {
		usage.SessionPercent = raw.FiveHour.Utilization
		usage.SessionResetAt = deref(raw.FiveHour.ResetsAt)
	}
	if raw.SevenDay != nil {
		usage.WeeklyPercent = raw.SevenDay.Utilization
		usage.WeeklyResetAt = deref(raw.SevenDay.ResetsAt)
	}
	usage.WeeklySonnetPct, usage.WeeklySonnetReset = raw.SevenDaySonnet.optional()
	usage.WeeklyOpusPct, usage.WeeklyOpusReset = raw.SevenDayOpus.optional()
	usage.WeeklyDesignPct, usage.WeeklyDesignReset = raw.SevenDayDesign.optional()
	for _, l := range raw.Limits {
		if l.Kind != "weekly_scoped" || l.Scope == nil || l.Scope.Model == nil || l.Scope.Model.DisplayName == "" {
			continue
		}
		usage.WeeklyScoped = append(usage.WeeklyScoped, ScopedWeeklyLimit{
			Name:    l.Scope.Model.DisplayName,
			Percent: l.Percent,
			ResetAt: deref(l.ResetsAt),
		})
	}
	if raw.ExtraUsage != nil {
		usage.ExtraUsageEnabled = raw.ExtraUsage.IsEnabled
		usage.ExtraUsageLimit = raw.ExtraUsage.MonthlyLimit
		usage.ExtraUsageUsed = raw.ExtraUsage.UsedCredits
	}

	return usage
}

// SessionResetDuration parses the session reset time and returns duration until reset.
func (u *UsageResponse) SessionResetDuration() time.Duration {
	return ParseResetDuration(u.SessionResetAt)
}

// WeeklyResetDuration parses the weekly reset time and returns duration until reset.
func (u *UsageResponse) WeeklyResetDuration() time.Duration {
	return ParseResetDuration(u.WeeklyResetAt)
}

// ParseResetDuration parses an RFC3339 timestamp and returns the duration until that time.
func ParseResetDuration(s string) time.Duration {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0
	}
	d := time.Until(t)
	if d < 0 {
		return 0
	}
	return d
}
