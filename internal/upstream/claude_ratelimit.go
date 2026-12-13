package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	claudeFullPercent        = 99.5
	claudeDefaultDisableSec  = int64(5 * 3600)      // 5h fallback when no reset header is given
	claudeMaxUnknownResetSec = int64(6 * 3600)      // 6h cap when the binding window is unknown
	claudeMaxWindowResetSec  = int64(7 * 24 * 3600) // 7d cap when a specific window is confirmed full
)

var claudeExhaustionPhrases = []string{
	"credit balance is too low",
	"credit_balance_low",
	"usage credits are required",
	"extra usage is required",
	"usage limit reached",
	"reached your specified",
	"out of credits",
	"insufficient credit",
}

// ClaudeRateLimit holds real-time observations parsed from anthropic-ratelimit-unified-* headers.
type ClaudeRateLimit struct {
	UnifiedStatus         string
	Status5h              string
	Status7d              string
	Util5h                *float64 // 0..100 percent
	Util7d                *float64 // 0..100 percent
	Reset5h               int64    // unix seconds
	Reset7d               int64    // unix seconds
	RepresentativeClaim   string
	OverageDisabledReason string
}

func parseHeaderFloatPercent(raw string) *float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0 {
		return nil
	}
	if v <= 1.0 {
		v *= 100.0
	}
	return &v
}

func parseHeaderUnix(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if sec, err := strconv.ParseInt(raw, 10, 64); err == nil && sec > 0 {
		return sec
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.Unix()
	}
	return 0
}

// ObserveClaudeRateLimit extracts Anthropic's unified ratelimit headers from any HTTP response.
func ObserveClaudeRateLimit(h http.Header) (ClaudeRateLimit, bool) {
	if h == nil {
		return ClaudeRateLimit{}, false
	}
	rl := ClaudeRateLimit{
		UnifiedStatus:         strings.ToLower(strings.TrimSpace(h.Get("Anthropic-Ratelimit-Unified-Status"))),
		Status5h:              strings.ToLower(strings.TrimSpace(h.Get("Anthropic-Ratelimit-Unified-5h-Status"))),
		Status7d:              strings.ToLower(strings.TrimSpace(h.Get("Anthropic-Ratelimit-Unified-7d-Status"))),
		Util5h:                parseHeaderFloatPercent(h.Get("Anthropic-Ratelimit-Unified-5h-Utilization")),
		Util7d:                parseHeaderFloatPercent(h.Get("Anthropic-Ratelimit-Unified-7d-Utilization")),
		Reset5h:               parseHeaderUnix(h.Get("Anthropic-Ratelimit-Unified-5h-Reset")),
		Reset7d:               parseHeaderUnix(h.Get("Anthropic-Ratelimit-Unified-7d-Reset")),
		RepresentativeClaim:   strings.ToLower(strings.TrimSpace(h.Get("Anthropic-Ratelimit-Unified-Representative-Claim"))),
		OverageDisabledReason: strings.TrimSpace(h.Get("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason")),
	}
	observed := rl.UnifiedStatus != "" || rl.Status5h != "" || rl.Status7d != "" ||
		rl.Util5h != nil || rl.Util7d != nil || rl.Reset5h > 0 || rl.Reset7d > 0 ||
		rl.RepresentativeClaim != "" || rl.OverageDisabledReason != ""
	return rl, observed
}

// ClaudeQuotaFromHeaders converts live anthropic-ratelimit-unified-* headers into a Usage snapshot
// so SubLane's quota-aware scheduler reacts immediately without waiting for the 2m usage poll.
func ClaudeQuotaFromHeaders(h http.Header, now time.Time) (Usage, bool) {
	rl, ok := ObserveClaudeRateLimit(h)
	if !ok {
		return Usage{}, false
	}
	var windows []UsageWindow
	if rl.Util5h != nil || rl.Reset5h > 0 || rl.Status5h == "rejected" {
		pct := rl.Util5h
		if rl.Status5h == "rejected" && (pct == nil || *pct < 100) {
			full := 100.0
			pct = &full
		}
		sec := int64(5 * 3600)
		var reset *int64
		if rl.Reset5h > 0 {
			r := rl.Reset5h
			reset = &r
		}
		windows = append(windows, UsageWindow{Kind: "primary", UsedPercent: pct, WindowSeconds: &sec, ResetAt: reset})
	}
	if rl.Util7d != nil || rl.Reset7d > 0 || rl.Status7d == "rejected" {
		pct := rl.Util7d
		if rl.Status7d == "rejected" && (pct == nil || *pct < 100) {
			full := 100.0
			pct = &full
		}
		sec := int64(7 * 24 * 3600)
		var reset *int64
		if rl.Reset7d > 0 {
			r := rl.Reset7d
			reset = &r
		}
		windows = append(windows, UsageWindow{Kind: "secondary", UsedPercent: pct, WindowSeconds: &sec, ResetAt: reset})
	}
	if len(windows) == 0 {
		return Usage{}, false
	}
	return Usage{
		Limits:    []UsageLimit{{Windows: windows}},
		UpdatedAt: now.Unix(),
	}, true
}

type windowState struct {
	name     string
	pct      *float64
	rejected bool
	resetAt  int64
}

func collectClaudeWindows(rl ClaudeRateLimit, cached *Usage) []windowState {
	byName := map[string]*windowState{}
	upsert := func(name string, pct *float64, rejected bool, resetAt int64, overwrite bool) {
		ws := byName[name]
		if ws == nil {
			ws = &windowState{name: name}
			byName[name] = ws
		}
		if pct != nil && (overwrite || ws.pct == nil) {
			v := *pct
			ws.pct = &v
		}
		if rejected {
			ws.rejected = true
		}
		if resetAt > 0 && (overwrite || ws.resetAt == 0) {
			ws.resetAt = resetAt
		}
	}
	// Seed from cached usage snapshot first, then overlay live response headers.
	if cached != nil {
		for _, lim := range cached.Limits {
			for _, w := range lim.Windows {
				name := "five_hour"
				if lim.Name != "" {
					name = "seven_day_" + strings.ToLower(lim.Name)
				} else if w.Kind == "secondary" {
					name = "seven_day"
				}
				var reset int64
				if w.ResetAt != nil {
					reset = *w.ResetAt
				}
				rejected := w.UsedPercent != nil && *w.UsedPercent >= claudeFullPercent
				upsert(name, w.UsedPercent, rejected, reset, false)
			}
		}
	}
	if rl.Util5h != nil || rl.Reset5h > 0 || rl.Status5h != "" {
		upsert("five_hour", rl.Util5h, rl.Status5h == "rejected", rl.Reset5h, true)
	}
	if rl.Util7d != nil || rl.Reset7d > 0 || rl.Status7d != "" {
		upsert("seven_day", rl.Util7d, rl.Status7d == "rejected", rl.Reset7d, true)
	}
	out := make([]windowState, 0, len(byName))
	for _, ws := range byName {
		out = append(out, *ws)
	}
	return out
}

// DetectClaudeExhaustion distinguishes true Claude plan/quota exhaustion from transient 429 rate
// limits and computes the exact seal recovery timestamp using ClaudeGate's 3-tier decision tree:
//  1. Confirmed full (>= 99.5% or rejected) windows -> max(reset), capped at 7 days.
//  2. Upstream representative-claim window -> that window's reset, capped at 7 days.
//  3. Unknown binding window -> min(reset) across known windows (fallback 5h), capped at 6 hours.
func DetectClaudeExhaustion(status int, h http.Header, errBody []byte, cached *Usage, now time.Time) (bool, int64, string) {
	rl, _ := ObserveClaudeRateLimit(h)
	exhausted := false
	baseReason := ""

	if len(errBody) > 0 {
		var parsed struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(errBody, &parsed) == nil && strings.EqualFold(parsed.Error.Type, "billing_error") {
			exhausted = true
			baseReason = "billing_error"
		}
		lowerBody := strings.ToLower(string(errBody))
		if !exhausted {
			for _, phrase := range claudeExhaustionPhrases {
				if strings.Contains(lowerBody, phrase) {
					exhausted = true
					baseReason = "quota_phrase"
					break
				}
			}
		}
	}
	if !exhausted && status == http.StatusTooManyRequests && rl.UnifiedStatus == "rejected" {
		exhausted = true
		baseReason = "unified_rejected"
	}
	if !exhausted {
		return false, 0, ""
	}

	nowSec := now.Unix()
	windows := collectClaudeWindows(rl, cached)
	var resetAt int64

	// Tier 1: confirmed full (>=99.5%) or rejected window -> take LATEST reset (cap 7d) so a
	// 7-day exhaustion is never prematurely unsealed by the 5-hour window.
	var maxFull int64
	for _, w := range windows {
		isFull := w.rejected || (w.pct != nil && *w.pct >= claudeFullPercent)
		if isFull && w.resetAt > nowSec && w.resetAt > maxFull {
			maxFull = w.resetAt
		}
	}
	if maxFull > 0 {
		resetAt = min(maxFull, nowSec+claudeMaxWindowResetSec)
	}

	// Tier 2: upstream representative-claim identifies the binding window (cap 7d).
	if resetAt == 0 && rl.RepresentativeClaim != "" {
		claim := rl.RepresentativeClaim
		if strings.HasPrefix(claim, "five_hour") {
			claim = "five_hour"
		}
		for _, w := range windows {
			if w.name == claim && w.resetAt > nowSec {
				resetAt = min(w.resetAt, nowSec+claudeMaxWindowResetSec)
				break
			}
		}
	}

	// Tier 3: unknown window -> probe at earliest reset (fallback 5h), capped at 6h.
	if resetAt == 0 {
		var minReset int64
		for _, w := range windows {
			if w.resetAt > nowSec && (minReset == 0 || w.resetAt < minReset) {
				minReset = w.resetAt
			}
		}
		if minReset > 0 {
			resetAt = min(minReset, nowSec+claudeMaxUnknownResetSec)
		} else {
			resetAt = nowSec + claudeDefaultDisableSec
		}
	}

	if rl.OverageDisabledReason != "" {
		baseReason = baseReason + ":" + rl.OverageDisabledReason
	}
	return true, resetAt, baseReason
}

// ErrStreamHeadFailed indicates an upstream SSE stream closed or errored before emitting its
// first byte, allowing the gateway to safely retry on another account before sending HTTP 200.
var ErrStreamHeadFailed = errors.New("stream_head_failed")

// GateFirstByte peeks the first non-empty byte from an upstream SSE response body before the
// caller commits HTTP 200 response headers downstream. If the stream fails or ends empty before
// byte 1, it closes the body and returns ErrStreamHeadFailed.
func GateFirstByte(resp *http.Response) (*http.Response, error) {
	if resp == nil || resp.Body == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp, nil
	}
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return resp, nil
	}
	var first [1]byte
	for {
		n, err := resp.Body.Read(first[:])
		if n > 0 {
			orig := resp.Body
			resp.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(first[:n]), orig),
				Closer: orig,
			}
			return resp, nil
		}
		if err != nil {
			_ = resp.Body.Close()
			return nil, ErrStreamHeadFailed
		}
	}
}
