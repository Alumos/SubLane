package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/murongg/SubLane/internal/accounts"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

const (
	// Match real Claude Code CLI read-only usage paths verbatim. Query cedar_ember first
	// so banked limit-reset grants are observed within the same single GET without extra polling.
	claudeUsageURLPrimary = "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1"
	claudeUsageURLAlt     = "https://api.anthropic.com/api/oauth/usage?at_wall=1&skip_spend=1"
)

func (c *Client) fetchClaudeUsageRaw(ctx context.Context, endpoint string, credential accounts.Credential) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, ErrInput
	}
	request.Header.Set("Authorization", "Bearer "+credential.AccessToken)
	request.Header.Set("Anthropic-Version", "2023-06-01")
	request.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	request.Header.Set("User-Agent", claudeUserAgent(c.currentClaudeVersion()))
	request.Header.Set("Accept", "application/json")
	return c.subscriptionUsageResponse(request)
}

func (c *Client) claudeUsage(ctx context.Context, credential accounts.Credential) (Usage, error) {
	raw, err := c.fetchClaudeUsageRaw(ctx, claudeUsageURLPrimary, credential)
	if err != nil {
		// Only fall back to at_wall when cedar_ember is rejected as a bad request; never retry
		// 401/403/429/5xx to avoid amplifying auth or rate-limit pressure.
		var rejected *UpstreamError
		if errors.As(err, &rejected) && rejected.Status == http.StatusBadRequest {
			altRaw, altErr := c.fetchClaudeUsageRaw(ctx, claudeUsageURLAlt, credential)
			if altErr != nil {
				return Usage{}, altErr
			}
			usage, _, parseErr := parseClaudeUsagePayload(altRaw)
			return usage, parseErr
		}
		return Usage{}, err
	}
	usage, hasValue, err := parseClaudeUsagePayload(raw)
	if err != nil {
		return Usage{}, err
	}
	if !hasValue {
		if altRaw, altErr := c.fetchClaudeUsageRaw(ctx, claudeUsageURLAlt, credential); altErr == nil {
			if altUsage, altHasValue, parseErr := parseClaudeUsagePayload(altRaw); parseErr == nil && altHasValue {
				if altUsage.ResetCredits == nil && usage.ResetCredits != nil {
					altUsage.ResetCredits = usage.ResetCredits
				}
				if len(altUsage.ResetGrants) == 0 && len(usage.ResetGrants) > 0 {
					altUsage.ResetGrants = usage.ResetGrants
				}
				return altUsage, nil
			}
		}
	}
	return usage, nil
}

func parseClaudeUsagePayload(raw []byte) (Usage, bool, error) {
	var payload map[string]json.RawMessage
	if json.Unmarshal(raw, &payload) != nil || payload == nil || len(payload) > 128 {
		return Usage{}, false, ErrResponse
	}
	result := Usage{Limits: []UsageLimit{}, UpdatedAt: time.Now().Unix()}
	main := UsageLimit{Windows: []UsageWindow{}}
	hasValue := false

	// Support Anthropic's newer limits[] array shape alongside the classic five_hour / seven_day map.
	if rawLimits, ok := payload["limits"]; ok && len(rawLimits) > 0 && string(rawLimits) != "null" {
		var items []struct {
			Kind        string          `json:"kind"`
			Utilization *float64        `json:"utilization"`
			Percent     *float64        `json:"percent"`
			UsedPercent *float64        `json:"used_percent"`
			PercentUsed *float64        `json:"percentUsed"`
			Status      string          `json:"status"`
			ResetsAt    json.RawMessage `json:"resets_at"`
		}
		if json.Unmarshal(rawLimits, &items) == nil && len(items) > 0 {
			for _, item := range items {
				pct := item.Utilization
				if pct == nil {
					pct = item.Percent
				}
				if pct == nil {
					pct = item.UsedPercent
				}
				if pct == nil {
					pct = item.PercentUsed
				}
				if pct == nil && strings.EqualFold(item.Status, "rejected") {
					full := 100.0
					pct = &full
				}
				if pct != nil {
					if *pct < 0 {
						return Usage{}, false, ErrResponse
					}
					v := *pct
					if strings.EqualFold(item.Status, "rejected") && v < 100 {
						v = 100
					}
					pct = &v
					hasValue = true
				}
				reset, err := subscriptionResetAt(item.ResetsAt)
				if err != nil {
					return Usage{}, false, err
				}
				kindName := strings.ToLower(strings.TrimSpace(item.Kind))
				switch {
				case kindName == "session" || kindName == "five_hour":
					seconds := int64(5 * 3600)
					main.Windows = append(main.Windows, UsageWindow{Kind: "primary", UsedPercent: pct, WindowSeconds: &seconds, ResetAt: reset})
				case kindName == "weekly_all" || kindName == "seven_day":
					seconds := int64(7 * 24 * 3600)
					main.Windows = append(main.Windows, UsageWindow{Kind: "secondary", UsedPercent: pct, WindowSeconds: &seconds, ResetAt: reset})
				case strings.HasPrefix(kindName, "weekly_") || strings.HasPrefix(kindName, "seven_day_"):
					seconds := int64(7 * 24 * 3600)
					name := strings.TrimPrefix(strings.TrimPrefix(kindName, "weekly_"), "seven_day_")
					result.Limits = append(result.Limits, UsageLimit{Name: name, Windows: []UsageWindow{{Kind: "secondary", UsedPercent: pct, WindowSeconds: &seconds, ResetAt: reset}}})
				}
			}
			if len(main.Windows) > 0 {
				result.Limits = append([]UsageLimit{main}, result.Limits...)
				applyClaudeResetGrants(&result, payload["cedar_ember"], result.UpdatedAt)
				return result, hasValue, nil
			}
		}
	}

	keys := []string{}
	for key := range payload {
		if key == "five_hour" || key == "seven_day" || strings.HasPrefix(key, "seven_day_") {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return Usage{}, false, ErrResponse
	}
	sort.Strings(keys)
	for _, key := range keys {
		var details *struct {
			Utilization *float64        `json:"utilization"`
			Status      string          `json:"status"`
			ResetsAt    json.RawMessage `json:"resets_at"`
		}
		if len(key) > 128 || json.Unmarshal(payload[key], &details) != nil {
			return Usage{}, false, ErrResponse
		}
		if details == nil {
			continue
		}
		pct := details.Utilization
		if pct != nil && *pct < 0 {
			return Usage{}, false, ErrResponse
		}
		if strings.EqualFold(details.Status, "rejected") {
			full := 100.0
			if pct == nil || *pct < 100 {
				pct = &full
			}
		}
		if pct != nil {
			hasValue = true
		}
		reset, err := subscriptionResetAt(details.ResetsAt)
		if err != nil {
			return Usage{}, false, err
		}
		seconds, kind := int64(7*24*3600), "secondary"
		if key == "five_hour" {
			seconds, kind = 5*3600, "primary"
		}
		window := UsageWindow{Kind: kind, UsedPercent: pct, WindowSeconds: &seconds, ResetAt: reset}
		if key == "five_hour" || key == "seven_day" {
			main.Windows = append(main.Windows, window)
		} else {
			result.Limits = append(result.Limits, UsageLimit{Name: strings.TrimPrefix(key, "seven_day_"), Windows: []UsageWindow{window}})
		}
	}
	if len(main.Windows) > 0 {
		result.Limits = append([]UsageLimit{main}, result.Limits...)
	}
	applyClaudeResetGrants(&result, payload["cedar_ember"], result.UpdatedAt)
	return result, hasValue, nil
}

// applyClaudeResetGrants extracts read-only banked limit-reset metadata from Anthropic's
// cedar_ember block. Malformed or absent cedar_ember metadata must never invalidate quota data.
func applyClaudeResetGrants(result *Usage, raw json.RawMessage, now int64) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return
	}
	var block struct {
		Eligible *bool `json:"eligible"`
		Grants   *[]struct {
			ID               string          `json:"id"`
			Label            string          `json:"label"`
			ResetsTotal      int64           `json:"resets_total"`
			ResetsLeft       int64           `json:"resets_left"`
			StartsAt         json.RawMessage `json:"starts_at"`
			EndsAt           json.RawMessage `json:"ends_at"`
			UsableNow        bool            `json:"usable_now"`
			UseRequiresLimit bool            `json:"use_requires_limit"`
			Paused           bool            `json:"paused"`
			Clears           json.RawMessage `json:"clears"`
		} `json:"grants"`
	}
	if json.Unmarshal(trimmed, &block) != nil {
		return
	}
	if block.Grants == nil && (block.Eligible == nil || !*block.Eligible) {
		return
	}
	if block.Eligible != nil && !*block.Eligible && (block.Grants == nil || len(*block.Grants) == 0) {
		return
	}
	var available int64
	grants := make([]ResetGrant, 0)
	if block.Grants != nil {
		limit := min(len(*block.Grants), 64)
		for i := range limit {
			item := (*block.Grants)[i]
			if item.ResetsLeft < 0 || item.ResetsTotal < 0 {
				continue
			}
			startsAt, err := subscriptionResetAt(item.StartsAt)
			if err != nil {
				startsAt = nil
			}
			endsAt, err := subscriptionResetAt(item.EndsAt)
			if err != nil {
				endsAt = nil
			}
			id := cleanBoundedText(item.ID, 256)
			if id == "" {
				id = "grant-" + strconv.Itoa(i+1)
			}
			grant := ResetGrant{
				ID:               id,
				Label:            cleanBoundedText(item.Label, 256),
				ResetsTotal:      max(item.ResetsTotal, item.ResetsLeft),
				ResetsLeft:       item.ResetsLeft,
				StartsAt:         startsAt,
				EndsAt:           endsAt,
				UsableNow:        item.UsableNow,
				UseRequiresLimit: item.UseRequiresLimit,
				Paused:           item.Paused,
				Clears:           parseGrantClears(item.Clears),
			}
			expired := grant.EndsAt != nil && *grant.EndsAt <= now
			if !grant.Paused && !expired && grant.ResetsLeft > 0 {
				available += grant.ResetsLeft
			}
			grants = append(grants, grant)
		}
	}
	sort.Slice(grants, func(i, j int) bool {
		a, b := grants[i], grants[j]
		aActive := !a.Paused && a.ResetsLeft > 0 && (a.EndsAt == nil || *a.EndsAt > now)
		bActive := !b.Paused && b.ResetsLeft > 0 && (b.EndsAt == nil || *b.EndsAt > now)
		if aActive != bActive {
			return aActive
		}
		if (a.EndsAt == nil) != (b.EndsAt == nil) {
			return a.EndsAt != nil
		}
		if a.EndsAt != nil && *a.EndsAt != *b.EndsAt {
			return *a.EndsAt < *b.EndsAt
		}
		return a.ID < b.ID
	})
	result.ResetCredits = &available
	if len(grants) > 0 {
		result.ResetGrants = grants
	}
}

func parseGrantClears(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var list []string
	if json.Unmarshal(trimmed, &list) == nil {
		out := make([]string, 0, min(len(list), 16))
		for _, item := range list {
			if len(out) >= 16 {
				break
			}
			if cleaned := cleanBoundedText(item, 64); cleaned != "" {
				out = append(out, cleaned)
			}
		}
		return out
	}
	var single string
	if json.Unmarshal(trimmed, &single) == nil {
		if cleaned := cleanBoundedText(single, 64); cleaned != "" {
			return []string{cleaned}
		}
	}
	return nil
}

func cleanBoundedText(value string, maxLen int) string {
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value))
	if len(value) > maxLen {
		value = value[:maxLen]
	}
	return value
}

func (c *Client) antigravityUsage(ctx context.Context, credential accounts.Credential) (Usage, error) {
	input := map[string]string{}
	if value, ok := credential.Metadata["project_id"]; ok {
		var project string
		if json.Unmarshal(value, &project) != nil || len(project) > 256 {
			return Usage{}, ErrInput
		}
		if project != "" {
			input["project"] = project
		}
	}
	body, _ := json.Marshal(input)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels", bytes.NewReader(body))
	if err != nil {
		return Usage{}, ErrInput
	}
	request.Header.Set("Authorization", "Bearer "+credential.AccessToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", sdkauth.AntigravityUserAgent())
	raw, err := c.subscriptionUsageResponse(request)
	if err != nil {
		return Usage{}, err
	}
	var payload struct {
		Models map[string]struct {
			Internal bool `json:"isInternal"`
			Quota    *struct {
				Remaining *float64        `json:"remainingFraction"`
				ResetTime json.RawMessage `json:"resetTime"`
			} `json:"quotaInfo"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.Models == nil || len(payload.Models) > 512 {
		return Usage{}, ErrResponse
	}
	ids := make([]string, 0, len(payload.Models))
	visible := 0
	for id, model := range payload.Models {
		if id == "" || len(id) > 128 {
			return Usage{}, ErrResponse
		}
		ids = append(ids, id)
		if !model.Internal {
			visible++
		}
	}
	if visible > 128 {
		return Usage{}, ErrResponse
	}
	sort.Strings(ids)
	result := Usage{Limits: []UsageLimit{}, UpdatedAt: time.Now().Unix()}
	for _, id := range ids {
		window := UsageWindow{Kind: "model"}
		if quota := payload.Models[id].Quota; quota != nil {
			if quota.Remaining != nil {
				if *quota.Remaining < 0 || *quota.Remaining > 1 {
					return Usage{}, ErrResponse
				}
				used := (1 - *quota.Remaining) * 100
				window.UsedPercent = &used
			}
			window.ResetAt, err = subscriptionResetAt(quota.ResetTime)
			if err != nil {
				return Usage{}, err
			}
		}
		// Model quotas describe this model only; they must not become an account-wide rejection.
		result.Limits = append(result.Limits, UsageLimit{Name: id, Hidden: payload.Models[id].Internal, Windows: []UsageWindow{window}})
	}
	return result, nil
}

// Read metadata only: generation probes consume quota and do not measure remaining allowance.
func (c *Client) subscriptionUsageResponse(request *http.Request) ([]byte, error) {
	response, err := c.http.Do(request)
	if err != nil {
		if request.Context().Err() != nil {
			return nil, request.Context().Err()
		}
		return nil, ErrUpstream
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, &UpstreamError{Status: response.StatusCode, RetryAfter: response.Header.Get("Retry-After")}
	}
	raw, err := readBounded(response.Body, 2<<20)
	if err != nil {
		return nil, ErrResponse
	}
	return raw, nil
}

var naiveUTCLayouts = []string{
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04",
	"2006-01-02 15:04",
}

func subscriptionResetAt(raw json.RawMessage) (*int64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	value := string(raw)
	if raw[0] == '"' {
		if json.Unmarshal(raw, &value) != nil {
			return nil, ErrResponse
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, nil
		}
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			reset := parsed.Unix()
			if reset < 0 {
				return nil, ErrResponse
			}
			return &reset, nil
		}
		// Upstream reset timestamps without a timezone suffix are UTC; parse in UTC so container TZ
		// never shifts quota reset windows.
		for _, layout := range naiveUTCLayouts {
			if parsed, err := time.ParseInLocation(layout, value, time.UTC); err == nil {
				reset := parsed.Unix()
				if reset < 0 {
					return nil, ErrResponse
				}
				return &reset, nil
			}
		}
	}
	reset, err := strconv.ParseInt(value, 10, 64)
	if err != nil || reset < 0 {
		return nil, ErrResponse
	}
	if reset >= 1_000_000_000_000 {
		reset /= 1000
	}
	if reset > 253402300799 {
		return nil, ErrResponse
	}
	return &reset, nil
}
