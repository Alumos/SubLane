package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/audit"
	"github.com/murongg/SubLane/internal/storage"
	"github.com/murongg/SubLane/internal/upstream"
	"github.com/murongg/SubLane/internal/vault"
)

type stubEgressRoundTripper func(*http.Request) (*http.Response, error)

func (f stubEgressRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestClaudeAntiBanSaveAndEgressCheckProbesWorkspaceProxiesWithoutDirectNoise(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := storage.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO users(id,username,role,password_hash,enabled,created_at) VALUES(1,'admin','admin','h',1,1); INSERT INTO tenants(id,name,owner_user_id,created_at) VALUES(1,'Default',1,1);`); err != nil {
		t.Fatal(err)
	}
	cipher, err := vault.Open(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	acctSvc := accounts.New(db, cipher)
	acctSvc.SetProxyRuntime(
		func(_ context.Context, _, _ string) (string, error) {
			return "socks5h://127.0.0.1:41009", nil
		},
		nil,
	)

	// Add a TW SS proxy before any Claude account is bound to it.
	proxy, err := acctSvc.CreateProxy(ctx, "TW SS", "ss://YWVzLTI1Ni1nY206c2VjcmV0@tw.example.com:8388#TW-SS")
	if err != nil {
		t.Fatal(err)
	}

	guard := upstream.NewEgressGuard(&http.Client{
		Transport: stubEgressRoundTripper(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("ip=198.51.100.22\nloc=TW\ncolo=TPE\nwarp=off\n")),
				Header:     make(http.Header),
			}, nil
		}),
	}, upstream.DefaultEgressProbeURL)
	guard.RecordReport("socks5h://127.0.0.1:41009", upstream.EgressReport{
		ProxyKey:        "socks5h://127.0.0.1:41009",
		ProxyConfigured: true,
		Direct:          upstream.EgressTrace{OK: true, IP: "203.0.113.5", Loc: "JP", Colo: "NRT"},
		Proxied:         upstream.EgressTrace{OK: true, IP: "198.51.100.22", Loc: "TW", Colo: "TPE"},
		Observed:        upstream.EgressTrace{OK: true, IP: "198.51.100.22", Loc: "TW", Colo: "TPE"},
		Conclusive:      true,
		Verdict:         "ok",
		CheckedAt:       1_700_000_000,
	})

	router := chi.NewRouter()
	(&claudeAntiBanHTTP{accounts: acctSvc, egress: guard}).register(router)

	// 1. PUT / with AllowedRegions=["TW"] and real audit actor must succeed (200).
	cfg := accounts.DefaultClaudeAntiBanConfig()
	cfg.AllowedRegions = []string{"TW"}
	rawCfg, _ := json.Marshal(cfg)
	putReq := httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(rawCfg))
	putReq.Header.Set("Content-Type", "application/json")
	putReq = putReq.WithContext(audit.WithActor(putReq.Context(), audit.Actor{
		ID:       1,
		TenantID: 1,
		Username: "admin",
		Role:     "admin",
		Source:   "user",
	}))
	putRec := httptest.NewRecorder()
	router.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT / expected 200, got %d: %s", putRec.Code, putRec.Body.String())
	}

	var putResp struct {
		Config accounts.ClaudeAntiBanConfig     `json:"config"`
		Egress map[string]upstream.EgressReport `json:"egress"`
	}
	if err := json.Unmarshal(putRec.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	if len(putResp.Config.AllowedRegions) != 1 || putResp.Config.AllowedRegions[0] != "TW" {
		t.Fatalf("saved allowed_regions mismatch: %+v", putResp.Config.AllowedRegions)
	}
	// Direct (JP VPS) must NOT appear when proxies exist and no Claude account runs direct.
	if _, hasDirect := putResp.Egress["direct"]; hasDirect {
		t.Fatalf("unexpected direct VPS report when workspace has TW proxy and no direct Claude accounts: %+v", putResp.Egress)
	}
	twRep, ok := putResp.Egress["proxy:"+proxy.ID]
	if !ok || twRep.ProxyName != "TW SS" || twRep.Verdict != "ok" || twRep.Observed.Loc != "TW" {
		t.Fatalf("expected named TW SS proxy report with verdict=ok, got: %+v", putResp.Egress)
	}
}
