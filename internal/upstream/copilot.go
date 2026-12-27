package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/copilot"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func (c *Client) beginCopilot(ctx context.Context) (DeviceAuthorization, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	code, err := copilot.StartDeviceFlow(ctx, c.http)
	if err != nil {
		return DeviceAuthorization{}, sdkError(err)
	}
	if code.VerificationURI != "https://github.com/login/device" || len(code.DeviceCode) == 0 || len(code.DeviceCode) > 16384 || len(code.UserCode) == 0 || len(code.UserCode) > 128 || code.ExpiresIn <= 0 || code.ExpiresIn > 1800 || code.Interval < 0 || code.Interval > 60 {
		return DeviceAuthorization{}, ErrResponse
	}
	return DeviceAuthorization{DeviceCode: code.DeviceCode, UserCode: code.UserCode, URL: code.VerificationURI, ExpiresIn: int64(code.ExpiresIn), Interval: int64(max(5, code.Interval))}, nil
}

// Poll just once per session-authorized attempt. The SDK's CLI poller owns its own loop.
func (c *Client) exchangeCopilot(ctx context.Context, code string) (accounts.Credential, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	form := url.Values{"client_id": {"Iv1.b507a08c87ecfe98"}, "device_code": {code}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://github.com/login/oauth/access_token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token struct {
		Access string `json:"access_token"`
		Error  string `json:"error"`
	}
	if err := c.githubJSON(req, &token); err != nil {
		return accounts.Credential{}, err
	}
	switch token.Error {
	case "slow_down", "authorization_pending":
		return accounts.Credential{}, &DevicePendingError{SlowDown: token.Error == "slow_down"}
	case "access_denied":
		return accounts.Credential{}, ErrDeviceDenied
	case "expired_token":
		return accounts.Credential{}, ErrDeviceExpired
	case "":
	default:
		return accounts.Credential{}, ErrResponse
	}
	if token.Access == "" || len(token.Access) > 16384 {
		return accounts.Credential{}, ErrResponse
	}
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user", nil)
	req.Header.Set("Authorization", "Bearer "+token.Access)
	var user struct {
		ID int64 `json:"id"`
	}
	if err := c.githubJSON(req, &user); err != nil {
		return accounts.Credential{}, err
	}
	if user.ID <= 0 {
		return accounts.Credential{}, ErrResponse
	}
	return c.copilotToken(ctx, accounts.Credential{Provider: "copilot", AccountID: strconv.FormatInt(user.ID, 10), RefreshToken: token.Access})
}

func (c *Client) githubJSON(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return ErrUpstream
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return &UpstreamError{Status: res.StatusCode, RetryAfter: res.Header.Get("Retry-After")}
	}
	raw, err := readBounded(res.Body, 128<<10)
	if err != nil || json.Unmarshal(raw, out) != nil {
		return ErrResponse
	}
	return nil
}

func (c *Client) copilotToken(ctx context.Context, cred accounts.Credential) (accounts.Credential, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	token, err := copilot.Exchange(ctx, c.http, cred.RefreshToken)
	if err != nil {
		var status copilot.HTTPError
		if errors.As(err, &status) && status.StatusCode() == 401 {
			return accounts.Credential{}, accounts.ErrReauthorize
		}
		return accounts.Credential{}, sdkError(err)
	}
	base, err := token.API()
	if err != nil {
		return accounts.Credential{}, ErrResponse
	}
	raw, _ := json.Marshal(base)
	cred.Metadata = map[string]json.RawMessage{"base_url": raw}
	cred.AccessToken, cred.ExpiresAt = token.Value, token.ExpiresAt
	return cred, nil
}

func (c *Client) copilotCatalog(ctx context.Context, cred accounts.Credential, fusion bool) (*copilot.Catalog, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var base string
	if json.Unmarshal(cred.Metadata["base_url"], &base) != nil || !copilot.TrustedAPI(base) {
		return nil, ErrInput
	}
	raw, err := copilot.FetchModels(ctx, c.http, base, cred.AccessToken)
	if err != nil {
		return nil, sdkError(err)
	}
	catalog, err := copilot.ParseCatalog(raw, time.Now())
	if err != nil {
		return nil, ErrResponse
	}
	if fusion {
		// Optional tier discovery needs only the execution token. Missing metadata grants no tiers.
		if meta, err := copilot.FetchAutoMetadata(ctx, c.http, base, cred.AccessToken, ""); err == nil {
			catalog = catalog.WithAuto(meta)
		}
	}
	return catalog, nil
}

func (c *Client) copilotModels(ctx context.Context, cred accounts.Credential) ([]Model, error) {
	catalog, err := c.copilotCatalog(ctx, cred, true)
	if err != nil {
		return nil, err
	}
	models := []Model{}
	for _, route := range catalog.Routes() {
		if route.Info.SupportsDecisions {
			continue
		}
		models = append(models, Model{ID: route.Info.ID, Object: "model", OwnedBy: "copilot"})
	}
	for _, tier := range copilot.FusionModels {
		if catalog.HasTier(tier.Tier) {
			models = append(models, Model{ID: strings.TrimPrefix(tier.Model, copilot.ModelPrefix), Object: "model", OwnedBy: "copilot"})
		}
	}
	return models, nil
}

func (c *Client) prepareCopilot(ctx context.Context, cred accounts.Credential, auth *core.Auth, req *exec.Request) error {
	// The public snapshot omits endpoint decisions. Never fall back to SDK presets after revocation.
	model := CatalogModelID(req.Model)
	tier := copilot.ModelTier(copilot.ModelPrefix + model)
	catalog, err := c.copilotCatalog(ctx, cred, tier != "")
	if err != nil {
		return err
	}
	auth.CopilotCatalog = catalog
	if tier != "" {
		if !catalog.HasTier(tier) {
			return ErrInput
		}
		req.Model = copilot.ModelPrefix + req.Model
	} else if route, ok := catalog.Route(model); !ok || route.Info.SupportsDecisions {
		return ErrInput
	}
	return nil
}
