package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/auth"
	"github.com/murongg/SubLane/internal/gateway"
	"github.com/murongg/SubLane/internal/storage"
	"github.com/murongg/SubLane/internal/upstream"
	"github.com/murongg/SubLane/internal/vault"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testJWT(t *testing.T, payload map[string]any) string {
	t.Helper()
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return h + "." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func TestBatchImportAndTokenCompletionEndpoints(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	conn, err := storage.Open(ctx, filepath.Join(dir, "batch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	identity, err := auth.New(conn)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := vault.Open(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	acctSvc := accounts.New(conn, cipher)

	idToken := testJWT(t, map[string]any{
		"email": "refreshed@example.test",
		"sub":   "sub-refreshed",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "org-refreshed",
			"chatgpt_user_id":    "user-refreshed",
			"chatgpt_plan_type":  "plus",
		},
	})
	var refreshCalls atomic.Int32
	var claudeTokenCalls atomic.Int32
	provider := upstream.NewWithOptions(upstream.Options{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/cdn-cgi/trace" {
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ip=1.2.3.4\nloc=CN\n"))}, nil
			}
			if r.URL.Host == "platform.claude.com" && r.URL.Path == "/v1/oauth/token" {
				claudeTokenCalls.Add(1)
				return &http.Response{StatusCode: 500, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
			if r.URL.Host == "auth.openai.com" && r.URL.Path == "/oauth/token" {
				refreshCalls.Add(1)
				body, _ := json.Marshal(map[string]any{
					"access_token":  "fresh-codex-access",
					"refresh_token": "rt_rotated",
					"id_token":      idToken,
					"expires_in":    3600,
				})
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}
			return &http.Response{StatusCode: 404, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}),
	})
	defer provider.Close()
	provider.EgressGuard().SetPreflightLive(true)
	gw := gateway.New(ctx, conn, acctSvc, provider)
	defer gw.Close()

	h := New(Options{Auth: identity, Accounts: acctSvc, Gateway: gw, Ping: conn.PingContext})
	origin := "http://example.test"
	setup := request(h, "POST", "/api/auth/setup", origin, map[string]string{
		"username": "owner-test", "password": "owner pass 42", "workspace_name": "Synthetic workspace",
	}, nil)
	owner := setup.Result().Cookies()[0]

	// 1) Single import with refresh_token-only Sub2 JSON completes token via upstream refresh.
	single := request(h, "POST", "/api/accounts/import", origin, map[string]string{
		"provider":  "codex",
		"name":      "Refreshed Seat",
		"auth_json": `{"platform":"openai","type":"oauth","credentials":{"refresh_token":"rt_missing_access"}}`,
	}, owner)
	if single.Code != 201 {
		t.Fatalf("single partial import failed: %d %s", single.Code, single.Body.String())
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 refresh call, got %d", refreshCalls.Load())
	}
	var created accounts.Account
	if err := json.Unmarshal(single.Body.Bytes(), &created); err != nil || created.Status != "ready" || created.Email != "refreshed@example.test" || created.Plan != "plus" {
		t.Fatalf("unexpected single import result: %+v", created)
	}

	// 2) Batch import of a Sub2 export bundle: 1 new CPA/Sub2 codex, 1 duplicate skipped, 1 invalid API key failed.
	bundle := `{
		"accounts": [
			{
				"name": "Second Seat",
				"platform": "openai",
				"type": "oauth",
				"credentials": {
					"access_token": "synthetic-access-2",
					"refresh_token": "rt_2",
					"chatgpt_account_id": "org-second",
					"email": "second@example.test",
					"plan_type": "team",
					"expires_at": 1893456000
				}
			},
			{
				"name": "Duplicate Seat",
				"platform": "openai",
				"type": "oauth",
				"credentials": {
					"access_token": "synthetic-access-2",
					"refresh_token": "rt_2",
					"chatgpt_account_id": "org-second"
				}
			},
			{
				"name": "API Key Row",
				"platform": "openai",
				"type": "api_key",
				"credentials": {"api_key": "sk-secret-never-return"}
			},
			{
				"name": "Claude Sub2",
				"platform": "anthropic",
				"type": "oauth",
				"credentials": {
					"access_token": "sk-ant-oat01-batch",
					"refresh_token": "sk-ant-ort01-batch",
					"email": "claude-batch@example.test",
					"account_uuid": "acct-batch-1",
					"organization_uuid": "org-batch-1"
				}
			}
		]
	}`
	batch := request(h, "POST", "/api/accounts/import/batch", origin, map[string]string{
		"auth_json": bundle,
	}, owner)
	if batch.Code != 200 {
		t.Fatalf("batch import failed: %d %s", batch.Code, batch.Body.String())
	}
	if strings.Contains(batch.Body.String(), "sk-secret-never-return") || strings.Contains(batch.Body.String(), "rt_2") {
		t.Fatal("batch import response leaked credential material")
	}
	var summary struct {
		Imported int `json:"imported"`
		Skipped  int `json:"skipped"`
		Failed   int `json:"failed"`
		Results  []struct {
			Index    int    `json:"index"`
			Status   string `json:"status"`
			Provider string `json:"provider"`
			Error    string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(batch.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Imported != 2 || summary.Skipped != 1 || summary.Failed != 1 || len(summary.Results) != 4 {
		t.Fatalf("unexpected batch summary: %+v", summary)
	}
	if summary.Results[0].Status != "imported" || summary.Results[1].Status != "skipped" || summary.Results[1].Error != "account_exists" || summary.Results[2].Status != "failed" || summary.Results[3].Status != "imported" || summary.Results[3].Provider != "claude" {
		t.Fatalf("unexpected batch item statuses: %+v", summary.Results)
	}

	// 3) Partial Claude import runs egress guard before sending any refresh token upstream.
	cfg := accounts.DefaultClaudeAntiBanConfig()
	cfg.EgressGuardMode = "block"
	cfg.AllowedRegions = []string{"US"}
	if _, err := acctSvc.SetClaudeAntiBan(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	blocked := request(h, "POST", "/api/accounts/import", origin, map[string]string{
		"provider":  "claude",
		"name":      "Blocked Claude RT",
		"auth_json": `{"platform":"anthropic","type":"oauth","credentials":{"refresh_token":"sk-ant-ort01-blocked"}}`,
	}, owner)
	if blocked.Code != 503 || !strings.Contains(blocked.Body.String(), `"egress_blocked"`) {
		t.Fatalf("expected egress_blocked for disallowed Claude region, got %d %s", blocked.Code, blocked.Body.String())
	}
	if claudeTokenCalls.Load() != 0 {
		t.Fatalf("Claude refresh token leaked despite egress block: calls=%d", claudeTokenCalls.Load())
	}
}
