package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type UltraOptions struct {
	ClientID, ClientSecret, ClientVersion string
}

func (o UltraOptions) configure(cfg *sdkconfig.Config) {
	cfg.GoogleUltra.ClientID = o.ClientID
	cfg.GoogleUltra.ClientSecret = o.ClientSecret
	cfg.GoogleUltra.ClientVersion = o.ClientVersion
}

func (c *Client) UltraEnabled() bool {
	return c.ultra.ClientID != "" && c.ultra.ClientSecret != "" && c.ultra.ClientVersion != ""
}

// Keep the SDK's verifier and OIDC nonce private to this single-use browser attempt.
type UltraLogin struct {
	URL    string
	login  *sdkauth.BrowserLogin
	state  string
	client *Client
}

func (c *Client) BeginUltra(ctx context.Context, state string) (*UltraLogin, error) {
	if !c.UltraEnabled() {
		return nil, accounts.ErrProviderDisabled
	}
	cfg := &sdkconfig.Config{}
	c.ultra.configure(cfg)
	login, err := sdkauth.BeginBrowserLogin(ctx, cfg, "google-ultra", state, true)
	if err != nil {
		return nil, ErrUpstream
	}
	return &UltraLogin{URL: login.URL, login: login, state: state, client: c}, nil
}

func (l *UltraLogin) Complete(ctx context.Context, code string) (accounts.Credential, error) {
	cfg := &sdkconfig.Config{}
	l.client.ultra.configure(cfg)
	record, err := sdkauth.CompleteBrowserLogin(ctx, cfg, l.login.SessionProvider, l.state, code, l.login.SessionData, l.client.http)
	if err != nil || record == nil {
		return accounts.Credential{}, ErrUpstream
	}
	field := func(k string) string { v, _ := record.Metadata[k].(string); return v }
	expires, err := time.Parse(time.RFC3339, field("expired"))
	if err != nil || !expires.After(time.Now()) || field("refresh_token") == "" || field("account_id") == "" {
		return accounts.Credential{}, ErrResponse
	}
	proof, err := json.Marshal(record.Metadata["dpop"])
	if err != nil || record.Metadata["dpop"] == nil {
		return accounts.Credential{}, ErrResponse
	}
	return accounts.Credential{Provider: "google-ultra", AccessToken: field("access_token"), RefreshToken: field("refresh_token"), AccountID: field("account_id"), Email: field("email"), ExpiresAt: expires.Unix(), Metadata: map[string]json.RawMessage{"dpop": proof}}, nil
}

func (c *Client) ultraModels() ([]Model, error) {
	if !c.UltraEnabled() {
		return nil, accounts.ErrProviderDisabled
	}
	// Per-user quota tokens have no list-models API. Match the pinned executor's catalog.
	models := []Model{}
	for _, info := range sdkauth.DefaultOAuthModels("google-ultra") {
		if info != nil && info.ID != "" {
			models = append(models, Model{ID: info.ID, Object: "model", OwnedBy: "google-ultra"})
		}
	}
	if len(models) == 0 {
		return nil, ErrResponse
	}
	return models, nil
}

func (c *Client) ultraUsage(ctx context.Context, cred accounts.Credential) (Usage, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://generativelanguage.googleapis.com/v1alpha:getUsagePerUserQuota", nil)
	req.Header.Set("Authorization", "Bearer "+cred.AccessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.ultra.ClientVersion)
	raw, err := c.subscriptionUsageResponse(req)
	if err != nil {
		return Usage{}, err
	}
	var payload struct {
		Remaining    *float64   `json:"remainingPercentage"`
		RemainingAlt *float64   `json:"remaining_percentage"`
		Reset        *time.Time `json:"resetTime"`
		ResetAlt     *time.Time `json:"reset_time"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return Usage{}, ErrResponse
	}
	if payload.Remaining == nil {
		payload.Remaining = payload.RemainingAlt
	}
	if payload.Reset == nil {
		payload.Reset = payload.ResetAlt
	}
	w := UsageWindow{Kind: "monthly"}
	if reset := payload.Reset; reset != nil {
		if reset.Unix() < 0 {
			return Usage{}, ErrResponse
		}
		w.ResetAt = new(reset.Unix())
	}
	// Proto3 omits a zero percentage. Only a valid reset time distinguishes that from an empty response.
	if p := payload.Remaining; p != nil {
		if *p < 0 || *p > 100 {
			return Usage{}, ErrResponse
		}
		w.UsedPercent = new(100 - *p)
	} else if w.ResetAt != nil {
		w.UsedPercent = new(100.0)
	} else {
		return Usage{}, ErrResponse
	}
	return Usage{UpdatedAt: time.Now().Unix(), Limits: []UsageLimit{{Windows: []UsageWindow{w}}}}, nil
}
