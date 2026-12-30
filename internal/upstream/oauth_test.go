package upstream

import (
	"context"
	"encoding/json"
	"github.com/murongg/SubLane/internal/accounts"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestProviderOAuthUsesBoundedPinnedEndpoints(t *testing.T) {
	for _, provider := range []string{"claude", "antigravity"} {
		t.Run(provider, func(t *testing.T) {
			client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
				var body string
				switch r.URL.Host {
				case "platform.claude.com", "oauth2.googleapis.com":
					if provider == "antigravity" && r.PostFormValue("code_verifier") != "synthetic-verifier" {
						t.Error("Antigravity token exchange lost the session's PKCE verifier")
					}
					body = `{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","expires_in":3600,"account":{"uuid":"synthetic-account","email_address":"member@example.test"},"organization":{"uuid":"synthetic-organization"}}`
				case "www.googleapis.com":
					body = `{"email":"member@example.test"}`
				default:
					t.Errorf("unexpected OAuth endpoint %s", r.URL.Host)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			}))
			defer client.Close()
			raw, err := client.AuthorizationURLFor(provider, "synthetic-state", "synthetic-challenge")
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(raw)
			if u.Query().Get("state") != "synthetic-state" || u.Query().Get("redirect_uri") == "" {
				t.Fatal("OAuth state or redirect missing")
			}
			if u.Query().Get("code_challenge") != "synthetic-challenge" || u.Query().Get("code_challenge_method") != "S256" {
				t.Error("OAuth PKCE challenge missing")
			}
			credential, err := client.ExchangeFor(context.Background(), provider, "synthetic-code", "synthetic-state", "synthetic-verifier")
			if err != nil || credential.Kind() != provider || credential.Email != "member@example.test" {
				t.Fatal("provider exchange failed", err)
			}
		})
	}
}

func TestAntigravityRefreshRotatesRejectedUnexpiredToken(t *testing.T) {
	calls := 0
	client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "cloudcode-pa.googleapis.com" && r.URL.Path == "/v1internal:loadCodeAssist" {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}
		calls++
		if r.URL.Host != "oauth2.googleapis.com" {
			t.Errorf("unexpected refresh host %s", r.URL.Host)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"synthetic-new","refresh_token":"synthetic-next","expires_in":3600}`))}, nil
	}))
	defer client.Close()
	old := accounts.Credential{Provider: "antigravity", AccessToken: "synthetic-old", RefreshToken: "synthetic-refresh", AccountID: "member@example.test", Email: "member@example.test", ExpiresAt: time.Now().Add(time.Hour).Unix(), Metadata: map[string]json.RawMessage{"project_id": json.RawMessage(`"synthetic-project"`)}}
	fresh, err := client.Refresh(context.Background(), old)
	if err != nil || calls != 1 || fresh.AccessToken != "synthetic-new" {
		t.Fatal("rejected access token was not rotated", calls, err)
	}
}

func TestAntigravityExchangeUsesVerifiedUserInfo(t *testing.T) {
	profileCalls := 0
	client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","expires_in":3600,"account":{"email_address":"wrong@example.test"}}`
		if r.URL.Host == "www.googleapis.com" {
			profileCalls++
			body = `{"email":"verified@example.test"}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	defer client.Close()
	credential, err := client.ExchangeFor(context.Background(), "antigravity", "synthetic-code", "synthetic-state", "synthetic-verifier")
	if err != nil || credential.Email != "verified@example.test" || profileCalls != 1 {
		t.Fatal("identity did not come from userinfo", err)
	}
}

func TestClaudeOAuthUsesOfficialEndpointsTLSFingerprintAndRefreshScope(t *testing.T) {
	if got := RedirectURI("claude"); got != "https://platform.claude.com/oauth/code/callback" {
		t.Fatalf("unexpected claude redirect URI: %q", got)
	}

	var tokenBodies []map[string]string
	var tokenHasTLS []bool
	var tokenHadAuth []bool
	var profileHasTLS bool
	client := NewWithTransport(usageTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "platform.claude.com":
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]string
			_ = json.Unmarshal(raw, &payload)
			tokenBodies = append(tokenBodies, payload)
			tokenHasTLS = append(tokenHasTLS, hasTLSFingerprint(r.Context()))
			tokenHadAuth = append(tokenHadAuth, r.Header.Get("Authorization") != "")
			if payload["grant_type"] == "authorization_code" {
				return &http.Response{
					StatusCode: 200,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"at-initial","refresh_token":"rt-initial","expires_in":3600,"scope":"user:profile user:inference user:sessions:claude_code"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"at-refreshed","refresh_token":"rt-refreshed","expires_in":3600,"account":{"uuid":"acct-1","email_address":"member@example.test"},"organization":{"uuid":"org-1"}}`)),
			}, nil
		case "api.anthropic.com":
			profileHasTLS = hasTLSFingerprint(r.Context())
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"acct-1","email_address":"member@example.test"},"organization":{"uuid":"org-1","organization_type":"claude_max"}}`)),
			}, nil
		default:
			t.Fatalf("unexpected OAuth host %s", r.URL.Host)
			return nil, nil
		}
	}))
	defer client.Close()

	authURL, err := client.AuthorizationURLFor("claude", "state-1", "challenge-1")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Host != "claude.com" || parsed.Path != "/cai/oauth/authorize" {
		t.Fatalf("unexpected Claude authorize URL: %s", authURL)
	}
	if parsed.Query().Get("redirect_uri") != "https://platform.claude.com/oauth/code/callback" {
		t.Fatalf("unexpected redirect_uri: %s", parsed.Query().Get("redirect_uri"))
	}
	if strings.Contains(parsed.Query().Get("scope"), "org:create_api_key") {
		t.Fatalf("unexpected privileged scope in authorize URL: %s", parsed.Query().Get("scope"))
	}

	cred, err := client.ExchangeFor(context.Background(), "claude", "code-1", "state-1", "verifier-1")
	if err != nil {
		t.Fatal(err)
	}
	if cred.Email != "member@example.test" || cred.Plan != "max" {
		t.Fatalf("expected email and plan from profile, got email=%q plan=%q", cred.Email, cred.Plan)
	}
	if !profileHasTLS {
		t.Fatal("expected /api/oauth/profile request to opt into Claude uTLS fingerprint")
	}
	var savedScope string
	if json.Unmarshal(cred.Metadata["scope"], &savedScope) != nil || savedScope != "user:profile user:inference user:sessions:claude_code" {
		t.Fatalf("expected token scope persisted in metadata, got %q", string(cred.Metadata["scope"]))
	}

	refreshed, err := client.Refresh(context.Background(), cred)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.AccessToken != "at-refreshed" {
		t.Fatalf("expected refreshed token, got %q", refreshed.AccessToken)
	}
	// Refresh with no stored scope falls back to least-privilege default scopes.
	legacy := cred
	legacy.Metadata = map[string]json.RawMessage{
		"account_uuid":      cred.Metadata["account_uuid"],
		"organization_uuid": cred.Metadata["organization_uuid"],
	}
	if _, err := client.Refresh(context.Background(), legacy); err != nil {
		t.Fatal(err)
	}

	if len(tokenBodies) != 3 {
		t.Fatalf("expected 3 token calls, got %d", len(tokenBodies))
	}
	if tokenBodies[0]["redirect_uri"] != "https://platform.claude.com/oauth/code/callback" {
		t.Fatalf("exchange redirect_uri mismatch: %+v", tokenBodies[0])
	}
	if tokenBodies[1]["scope"] != "user:profile user:inference user:sessions:claude_code" {
		t.Fatalf("refresh did not preserve saved scope: %+v", tokenBodies[1])
	}
	if tokenBodies[2]["scope"] != claudeDefaultScopes {
		t.Fatalf("legacy refresh did not fall back to default scopes: %+v", tokenBodies[2])
	}
	for i := range tokenBodies {
		if !tokenHasTLS[i] {
			t.Fatalf("token call %d missing Claude uTLS fingerprint context", i)
		}
		if tokenHadAuth[i] {
			t.Fatalf("token call %d unexpectedly included Authorization header", i)
		}
	}
}
