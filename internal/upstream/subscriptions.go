package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

const (
	claudeUsageURLPrimary = "https://api.anthropic.com/api/oauth/usage?at_wall=1&skip_spend=1"
	claudeUsageURLAlt     = "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1"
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
		return Usage{}, err
	}
	usage, hasValue, err := parseClaudeUsagePayload(raw)
	if err != nil {
		return Usage{}, err
	}
	if !hasValue {
		if altRaw, altErr := c.fetchClaudeUsageRaw(ctx, claudeUsageURLAlt, credential); altErr == nil {
			if altUsage, altHasValue, parseErr := parseClaudeUsagePayload(altRaw); parseErr == nil && altHasValue {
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
	return result, hasValue, nil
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
