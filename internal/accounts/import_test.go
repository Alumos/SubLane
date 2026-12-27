package accounts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/murongg/SubLane/internal/storage"
	"github.com/murongg/SubLane/internal/vault"
)

func syntheticJWT(t *testing.T, payload map[string]any) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return header + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func TestParseImportSupportsCPAAndSub2FormatsAcrossProviders(t *testing.T) {
	accessJWT := syntheticJWT(t, map[string]any{
		"sub": "user-sub-1",
		"exp": int64(1893456000),
		"https://api.openai.com/profile": map[string]any{
			"email": "access-only@example.test",
		},
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "org-jwt-1",
			"chatgpt_user_id":    "user-jwt-1",
			"chatgpt_plan_type":  "plus",
		},
	})

	t.Run("CPA codex with unix expired and plan_type", func(t *testing.T) {
		raw := []byte(`{
			"type": "codex",
			"email": "cpa@example.test",
			"account_id": "org-cpa-1",
			"access_token": "synthetic-access",
			"refresh_token": "rt_cpa_1",
			"plan_type": "team",
			"expired": 1893456000
		}`)
		parsed, err := ParseImport("codex", raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.Provider != "codex" || parsed.Format != "cpa" || parsed.NeedsRefresh {
			t.Fatalf("unexpected metadata: %+v", parsed)
		}
		if parsed.Credential.AccountID != "org-cpa-1" || parsed.Credential.Plan != "team" || parsed.Credential.ExpiresAt != 1893456000 || parsed.Name != "cpa@example.test" {
			t.Fatalf("unexpected credential: %+v", parsed.Credential)
		}
	})

	t.Run("Sub2 openai oauth with nested credentials and chatgpt_account_id", func(t *testing.T) {
		raw := []byte(`{
			"name": "Team Seat 1",
			"platform": "openai",
			"type": "oauth",
			"email": "sub2@example.test",
			"credentials": {
				"access_token": "synthetic-sub2-access",
				"refresh_token": "rt_sub2_1",
				"chatgpt_account_id": "org-sub2-1",
				"plan_type": "pro",
				"expires_at": 1893456000000
			}
		}`)
		parsed, err := ParseImport("", raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.Provider != "codex" || parsed.Format != "sub2" || parsed.NeedsRefresh || parsed.Name != "Team Seat 1" {
			t.Fatalf("unexpected parsed: %+v", parsed)
		}
		if parsed.Credential.AccountID != "org-sub2-1" || parsed.Credential.Plan != "pro" || parsed.Credential.ExpiresAt != 1893456000 {
			t.Fatalf("unexpected credential: %+v", parsed.Credential)
		}
	})

	t.Run("Sub2 codex extracts claims from access_token JWT when id_token is absent", func(t *testing.T) {
		raw, _ := json.Marshal(map[string]any{
			"platform": "openai",
			"type":     "oauth",
			"credentials": map[string]any{
				"access_token":  accessJWT,
				"refresh_token": "rt_jwt_1",
			},
		})
		parsed, err := ParseImport("codex", raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.NeedsRefresh || parsed.Credential.AccountID != "org-jwt-1" || parsed.Credential.Email != "access-only@example.test" || parsed.Credential.Plan != "plus" || parsed.Credential.ExpiresAt != 1893456000 {
			t.Fatalf("JWT claims not extracted: %+v", parsed.Credential)
		}
	})

	t.Run("Sub2 claude oauth with anthropic platform", func(t *testing.T) {
		raw := []byte(`{
			"name": "Claude Max",
			"platform": "anthropic",
			"type": "oauth",
			"credentials": {
				"access_token": "sk-ant-oat01-synthetic",
				"refresh_token": "sk-ant-ort01-synthetic",
				"email": "claude@example.test",
				"account_uuid": "acct-uuid-1",
				"organization_uuid": "org-uuid-1",
				"expires_at": "2030-01-01T00:00:00Z"
			}
		}`)
		parsed, err := ParseImport("", raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed.Provider != "claude" || parsed.Format != "sub2" || parsed.NeedsRefresh {
			t.Fatalf("unexpected parsed: %+v", parsed)
		}
		if parsed.Credential.AccountID != "acct-uuid-1:org-uuid-1" || parsed.Credential.Email != "claude@example.test" {
			t.Fatalf("unexpected claude identity: %+v", parsed.Credential)
		}
	})

	t.Run("Sub2 antigravity and grok oauth", func(t *testing.T) {
		agRaw := []byte(`{"platform":"antigravity","type":"oauth","credentials":{"access_token":"ag-a","refresh_token":"ag-r","email":"ag@example.test","project_id":"proj-1"}}`)
		ag, err := ParseImport("", agRaw)
		if err != nil || ag.Provider != "antigravity" || ag.Credential.AccountID != "ag@example.test" || ag.NeedsRefresh {
			t.Fatalf("antigravity parse failed: %+v, %v", ag, err)
		}
		grokRaw := []byte(`{"platform":"grok","type":"oauth","credentials":{"access_token":"g-a","refresh_token":"g-r","sub":"grok-sub-1","email":"g@example.test"}}`)
		grok, err := ParseImport("", grokRaw)
		if err != nil || grok.Provider != "xai" || grok.Credential.AccountID != "grok-sub-1" || grok.NeedsRefresh {
			t.Fatalf("grok parse failed: %+v, %v", grok, err)
		}
	})

	t.Run("Partial refresh-token-only import sets NeedsRefresh", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			provider string
			raw      string
		}{
			{"codex rt only", "codex", `{"type":"codex","email":"rt@example.test","refresh_token":"rt_only_1"}`},
			{"sub2 claude missing email and access", "claude", `{"platform":"anthropic","type":"oauth","name":"Claude RT","credentials":{"refresh_token":"sk-ant-ort01-only"}}`},
			{"sub2 antigravity rt only", "antigravity", `{"platform":"antigravity","type":"oauth","credentials":{"refresh_token":"ag_rt_only"}}`},
		} {
			parsed, err := ParseImport("", []byte(tc.raw))
			if err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			if parsed.Provider != tc.provider || !parsed.NeedsRefresh || parsed.Credential.RefreshToken == "" {
				t.Fatalf("%s expected NeedsRefresh: %+v", tc.name, parsed)
			}
			// Strict ParseFor must still reject incomplete credentials.
			if _, err := ParseFor(tc.provider, []byte(tc.raw)); !errors.Is(err, ErrInput) {
				t.Fatalf("%s strict ParseFor should reject partial input: %v", tc.name, err)
			}
		}
	})

	t.Run("Rejects Sub2 API key accounts", func(t *testing.T) {
		for _, raw := range []string{
			`{"platform":"openai","type":"api_key","credentials":{"api_key":"sk-proj-synthetic"}}`,
			`{"platform":"anthropic","type":"apikey","credentials":{"access_token":"a","refresh_token":"r"}}`,
			`{"platform":"openai","type":"oauth","credentials":{"api_key":"sk-leak","refresh_token":"rt_1"}}`,
		} {
			if _, err := ParseImport("", []byte(raw)); !errors.Is(err, ErrInput) {
				t.Fatalf("API key payload was accepted: %s (%v)", raw, err)
			}
		}
	})
}

func TestParseImportBatchHandlesSub2EnvelopeAndMixedEntries(t *testing.T) {
	bundle := []byte(`{
		"type": "sub2api-data",
		"proxies": [{"id": 1, "name": "US-1"}],
		"accounts": [
			{
				"name": "Codex One",
				"platform": "openai",
				"type": "oauth",
				"credentials": {"access_token": "a1", "refresh_token": "r1", "chatgpt_account_id": "org-1"}
			},
			{
				"name": "Ignored API Key",
				"platform": "openai",
				"type": "api_key",
				"credentials": {"api_key": "sk-secret"}
			},
			{
				"name": "Claude RT Only",
				"platform": "anthropic",
				"type": "oauth",
				"credentials": {"refresh_token": "sk-ant-ort01-2"}
			}
		]
	}`)
	candidates, err := ParseImportBatch("", bundle)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(candidates) != 3 {
		t.Fatalf("expected 3 candidates, got %d", len(candidates))
	}
	if candidates[0].Err != nil || candidates[0].Provider != "codex" || candidates[0].NeedsRefresh || candidates[0].Name != "Codex One" {
		t.Fatalf("unexpected first candidate: %+v", candidates[0])
	}
	if !errors.Is(candidates[1].Err, ErrInput) || candidates[1].Name != "Ignored API Key" {
		t.Fatalf("expected API key entry to fail cleanly: %+v", candidates[1])
	}
	if candidates[2].Err != nil || candidates[2].Provider != "claude" || !candidates[2].NeedsRefresh {
		t.Fatalf("unexpected third candidate: %+v", candidates[2])
	}
}

func TestImportProviderWithRefresherCompletesPartialCredential(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	conn, err := storage.Open(ctx, filepath.Join(dir, "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	seedInitialTenant(t, conn)
	cipher, err := vault.Open(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	service := New(conn, cipher)

	raw := []byte(`{"platform":"openai","type":"oauth","email":"partial@example.test","credentials":{"refresh_token":"rt_partial_1"}}`)

	// Without a refresher, partial credentials must fail cleanly.
	if _, err := service.ImportProvider(ctx, "codex", "Partial", raw, ""); !errors.Is(err, ErrInput) {
		t.Fatalf("expected ErrInput without refresher, got %v", err)
	}

	called := 0
	account, refreshed, err := service.ImportProviderWithRefresher(ctx, "codex", "", raw, "", "", func(ctx context.Context, partial Credential) (Credential, error) {
		called++
		if partial.RefreshToken != "rt_partial_1" {
			t.Fatalf("unexpected refresh token: %q", partial.RefreshToken)
		}
		return Credential{
			AccessToken:  "fresh-access-1",
			RefreshToken: "rt_rotated_1",
			AccountID:    "org-completed-1",
			Email:        "partial@example.test",
			Plan:         "plus",
			ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		}, nil
	})
	if err != nil {
		t.Fatalf("import with refresher failed: %v", err)
	}
	if called != 1 || !refreshed || account.Status != "ready" || account.Name != "partial@example.test" || account.Plan != "plus" {
		t.Fatalf("unexpected imported account: %+v refreshed=%v called=%d", account, refreshed, called)
	}
}
