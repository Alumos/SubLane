package upstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
)

func TestEvaluateEgressVerdictCustomAllowedRegionsAndProxyIgnored(t *testing.T) {
	blocked := []string{"CN", "RU", "IR", "KP", "SY", "CU"}

	// Case 1: Proxy configured, exit IP equals direct IP -> fatal proxy_ignored.
	r1 := EvaluateEgressVerdict(EgressReport{
		ProxyConfigured: true,
		Direct:          EgressTrace{OK: true, IP: "1.2.3.4", Loc: "US"},
		Proxied:         EgressTrace{OK: true, IP: "1.2.3.4", Loc: "US"},
	}, "", []string{"US"}, blocked)
	if r1.Verdict != "fatal" || !r1.ProxyIgnored || r1.Reason != "proxy_ignored" {
		t.Fatalf("expected fatal proxy_ignored, got %+v", r1)
	}

	// Case 2: Custom allowed regions = ["US", "JP"], proxy lands in SG -> fatal region_not_allowed:SG.
	r2 := EvaluateEgressVerdict(EgressReport{
		ProxyConfigured: true,
		Direct:          EgressTrace{OK: true, IP: "10.0.0.1", Loc: "CN"},
		Proxied:         EgressTrace{OK: true, IP: "5.6.7.8", Loc: "SG"},
	}, "", []string{"US", "JP"}, blocked)
	if r2.Verdict != "fatal" || r2.Reason != "region_not_allowed:SG" {
		t.Fatalf("expected fatal region_not_allowed:SG, got %+v", r2)
	}

	// Case 3: Custom allowed regions = ["US", "JP"], proxy lands in JP -> ok.
	r3 := EvaluateEgressVerdict(EgressReport{
		ProxyConfigured: true,
		Direct:          EgressTrace{OK: true, IP: "10.0.0.1", Loc: "CN"},
		Proxied:         EgressTrace{OK: true, IP: "5.6.7.9", Loc: "JP"},
	}, "", []string{"US", "JP"}, blocked)
	if r3.Verdict != "ok" {
		t.Fatalf("expected ok for JP in allowlist, got %+v", r3)
	}

	// Case 4: Strict allowed regions + unreachable proxy -> fail closed (fatal proxy_unreachable).
	r4 := EvaluateEgressVerdict(EgressReport{
		ProxyConfigured: true,
		Direct:          EgressTrace{OK: true, IP: "10.0.0.1", Loc: "US"},
		Proxied:         EgressTrace{OK: false, Err: "timeout"},
	}, "", []string{"US"}, blocked)
	if r4.Verdict != "fatal" || r4.Reason != "proxy_unreachable" {
		t.Fatalf("expected fail-closed fatal proxy_unreachable, got %+v", r4)
	}

	// Case 5: No allowlist, direct overseas VPS (US) -> warn (no_proxy), NOT fatal.
	r5 := EvaluateEgressVerdict(EgressReport{
		ProxyConfigured: false,
		Direct:          EgressTrace{OK: true, IP: "8.8.8.8", Loc: "US"},
	}, "", nil, blocked)
	if r5.Verdict != "warn" || r5.Reason != "no_proxy" {
		t.Fatalf("expected warn no_proxy for overseas direct, got %+v", r5)
	}

	// Case 6: No allowlist, risky region CN -> fatal.
	r6 := EvaluateEgressVerdict(EgressReport{
		ProxyConfigured: false,
		Direct:          EgressTrace{OK: true, IP: "114.114.114.114", Loc: "CN"},
	}, "", nil, blocked)
	if r6.Verdict != "fatal" || r6.Reason != "risky_region:CN" {
		t.Fatalf("expected fatal risky_region:CN, got %+v", r6)
	}
}

func TestEgressGuardBlocksWhenAccountRegionMismatches(t *testing.T) {
	guard := NewEgressGuard(&http.Client{}, DefaultEgressProbeURL)
	guard.RecordReport("socks5h://proxy:1080", EgressReport{
		ProxyKey:        "socks5h://proxy:1080",
		ProxyConfigured: true,
		Direct:          EgressTrace{OK: true, IP: "1.1.1.1", Loc: "CN"},
		Proxied:         EgressTrace{OK: true, IP: "2.2.2.2", Loc: "DE"},
		Observed:        EgressTrace{OK: true, IP: "2.2.2.2", Loc: "DE"},
		Conclusive:      true,
		Verdict:         "ok",
	})
	cfg := accounts.DefaultClaudeAntiBanConfig()
	// Account specifically restricts exit to US only -> DE must be hard-blocked with 503 egress_blocked.
	profile := accounts.ClientProfile{AllowedRegions: "US"}
	err := guard.Check("socks5h://proxy:1080", cfg, profile)
	var g *ClaudeGuardError
	if !errors.As(err, &g) || g.Status != http.StatusServiceUnavailable || g.Code != "egress_blocked" {
		t.Fatalf("expected 503 egress_blocked, got %v", err)
	}
	// When account allows DE, check passes.
	if err := guard.Check("socks5h://proxy:1080", cfg, accounts.ClientProfile{AllowedRegions: "US,DE"}); err != nil {
		t.Fatalf("expected DE to be allowed, got %v", err)
	}
}

func TestEgressGuardPreflightBlocksDownProxyDriftAndRecovers(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var mode atomic.Int32 // 0=ok(US), 1=down, 2=drift(SG)
	var proxiedHits atomic.Int32

	client := &http.Client{
		Transport: stubProbeRoundTripper(func(r *http.Request) (*http.Response, error) {
			addr, _ := r.Context().Value(proxyContextKey{}).(string)
			if addr == "" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("ip=10.0.0.1\nloc=CN\n")),
					Header:     make(http.Header),
				}, nil
			}
			proxiedHits.Add(1)
			switch mode.Load() {
			case 1:
				return nil, errors.New("connection refused")
			case 2:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("ip=198.51.100.88\nloc=SG\ncolo=SIN\n")),
					Header:     make(http.Header),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("ip=198.51.100.77\nloc=US\ncolo=SJC\n")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}

	guard := NewEgressGuard(client, DefaultEgressProbeURL)
	guard.SetPreflightLive(true)
	guard.now = func() time.Time { return now }

	cfg := accounts.DefaultClaudeAntiBanConfig()
	profile := accounts.ClientProfile{AllowedRegions: "US"}
	proxyURL := "socks5h://127.0.0.1:41001"

	// 1. First session triggers real-time probe and succeeds (US).
	if err := guard.EnsureFreshCheck(context.Background(), proxyURL, proxyURL, cfg, profile); err != nil {
		t.Fatalf("first pre-flight should pass: %v", err)
	}
	if proxiedHits.Load() != 1 {
		t.Fatalf("expected 1 proxied probe, got %d", proxiedHits.Load())
	}

	// 2. Within 30s freshness window, subsequent turns reuse cached verdict without extra probes.
	now = now.Add(15 * time.Second)
	if err := guard.EnsureFreshCheck(context.Background(), proxyURL, proxyURL, cfg, profile); err != nil {
		t.Fatalf("cached pre-flight should pass: %v", err)
	}
	if proxiedHits.Load() != 1 {
		t.Fatalf("expected cached reuse (still 1 probe), got %d", proxiedHits.Load())
	}

	// 3. Proxy goes down and cache expires (>30s): next session must fail closed before connecting.
	mode.Store(1)
	now = now.Add(20 * time.Second) // total +35s
	err := guard.EnsureFreshCheck(context.Background(), proxyURL, proxyURL, cfg, accounts.ClientProfile{})
	var gErr *ClaudeGuardError
	if !errors.As(err, &gErr) || gErr.Code != "egress_blocked" || !strings.Contains(gErr.Detail, "proxy_unreachable") {
		t.Fatalf("expected proxy_unreachable block on down node, got %v", err)
	}

	// 4. Proxy comes back in disallowed region (SG) after 6s (>5s fail window): still blocked.
	mode.Store(2)
	now = now.Add(6 * time.Second)
	err = guard.EnsureFreshCheck(context.Background(), proxyURL, proxyURL, cfg, profile)
	if !errors.As(err, &gErr) || gErr.Code != "egress_blocked" || !strings.Contains(gErr.Detail, "region_not_allowed:SG") {
		t.Fatalf("expected region_not_allowed:SG block on drift, got %v", err)
	}

	// 5. Proxy returns to US after 6s: pre-flight immediately unblocks the session.
	mode.Store(0)
	now = now.Add(6 * time.Second)
	if err := guard.EnsureFreshCheck(context.Background(), proxyURL, proxyURL, cfg, profile); err != nil {
		t.Fatalf("expected recovery after node returned to US, got %v", err)
	}
}

func TestDetectClaudeExhaustionThreeTierResetDecision(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	reset5h := now.Add(2 * time.Hour).Unix()
	reset7d := now.Add(4 * 24 * time.Hour).Unix()

	// Tier 1: Both 5h and 7d resets present; 7d is 100% full in cached snapshot while 429 headers omit util.
	// Must seal until 7d reset (NOT prematurely unseal at 5h!).
	h := http.Header{
		"Anthropic-Ratelimit-Unified-Status":                  {"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Reset":                {strings.TrimSpace(time.Unix(reset5h, 0).UTC().Format(time.RFC3339))},
		"Anthropic-Ratelimit-Unified-7d-Reset":                {strings.TrimSpace(time.Unix(reset7d, 0).UTC().Format(time.RFC3339))},
		"Anthropic-Ratelimit-Unified-Overage-Disabled-Reason": {"overage_not_provisioned"},
	}
	full7d := 100.0
	half5h := 50.0
	cached := &Usage{Limits: []UsageLimit{{Windows: []UsageWindow{
		{Kind: "primary", UsedPercent: &half5h, ResetAt: &reset5h},
		{Kind: "secondary", UsedPercent: &full7d, ResetAt: &reset7d},
	}}}}
	exhausted, resetAt, reason := DetectClaudeExhaustion(429, h, nil, cached, now)
	if !exhausted || resetAt != reset7d || !strings.Contains(reason, "overage_not_provisioned") {
		t.Fatalf("Tier 1 failed: exhausted=%v resetAt=%d (want %d) reason=%q", exhausted, resetAt, reset7d, reason)
	}

	// Tier 3: billing_error phrase without known full window -> earliest reset capped at 6h.
	farReset := now.Add(24 * time.Hour).Unix()
	h3 := http.Header{"Anthropic-Ratelimit-Unified-7d-Reset": {time.Unix(farReset, 0).UTC().Format(time.RFC3339)}}
	exhausted, resetAt, _ = DetectClaudeExhaustion(400, h3, []byte(`{"error":{"type":"billing_error","message":"Your credit balance is too low"}}`), nil, now)
	if !exhausted || resetAt != now.Unix()+claudeMaxUnknownResetSec {
		t.Fatalf("Tier 3 cap failed: exhausted=%v resetAt=%d want=%d", exhausted, resetAt, now.Unix()+claudeMaxUnknownResetSec)
	}
}

func TestGateFirstByteDetectsEmptyStreamAndPreservesNonEmptyStream(t *testing.T) {
	emptyResp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(bytes.NewReader(nil)),
	}
	if _, err := GateFirstByte(emptyResp); !errors.Is(err, ErrStreamHeadFailed) {
		t.Fatalf("expected ErrStreamHeadFailed on empty SSE stream, got %v", err)
	}

	okPayload := "event: message_start\ndata: {}\n\n"
	okResp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(okPayload)),
	}
	gated, err := GateFirstByte(okResp)
	if err != nil {
		t.Fatalf("unexpected error on valid SSE stream: %v", err)
	}
	raw, _ := io.ReadAll(gated.Body)
	_ = gated.Body.Close()
	if string(raw) != okPayload {
		t.Fatalf("first-byte gate altered payload: got %q want %q", string(raw), okPayload)
	}
}

func TestClaudeTokenNeedsRefreshAndKeepalive(t *testing.T) {
	now := int64(1_700_000_000)
	// Missing expires_at -> needs refresh
	if !accounts.ClaudeTokenNeedsRefresh(0, now-100, now, 600, 604800) {
		t.Fatal("missing expires_at must trigger refresh")
	}
	// Idle > 7d -> needs refresh (keepalive)
	if !accounts.ClaudeTokenNeedsRefresh(now+86400, now-604801, now, 600, 604800) {
		t.Fatal("7-day idle must trigger keepalive refresh")
	}
	// Within 10m lead window -> needs refresh
	if !accounts.ClaudeTokenNeedsRefresh(now+300, now-100, now, 600, 604800) {
		t.Fatal("within lead window must trigger refresh")
	}
	// Fresh token -> no refresh
	if accounts.ClaudeTokenNeedsRefresh(now+3600, now-100, now, 600, 604800) {
		t.Fatal("fresh token should not refresh")
	}
}

func TestSubscriptionResetAtParsesNaiveISOAsUTC(t *testing.T) {
	want := time.Date(2026, 10, 11, 8, 30, 0, 0, time.UTC).Unix()
	for _, raw := range []string{
		`"2026-10-11T08:30:00Z"`,
		`"2026-10-11T08:30:00"`,
		`"2026-10-11 08:30:00"`,
		`"2026-10-11T08:30"`,
	} {
		got, err := subscriptionResetAt([]byte(raw))
		if err != nil || got == nil || *got != want {
			t.Fatalf("subscriptionResetAt(%s) = %v, %v (want %d)", raw, got, err, want)
		}
	}
}

func TestEgressProxyKeyRedactsCredentialsAndFailsClosed(t *testing.T) {
	key := EgressProxyKey("socks5h://alice:supersecret@proxy.example.com:1080")
	if strings.Contains(key, "alice") || strings.Contains(key, "supersecret") {
		t.Fatalf("EgressProxyKey leaked credentials: %q", key)
	}
	if !strings.HasPrefix(key, "socks5h://proxy.example.com:1080#") {
		t.Fatalf("unexpected redacted key format: %q", key)
	}
	key2 := EgressProxyKey("socks5h://bob:othersecret@proxy.example.com:1080")
	if key == key2 {
		t.Fatalf("distinct credentials collapsed to same key: %q", key)
	}
	// Unproxied probe failure must fail closed when custom allowedRegions is configured.
	r := EvaluateEgressVerdict(EgressReport{
		ProxyConfigured: false,
		Direct:          EgressTrace{OK: false, Err: "timeout"},
	}, "", []string{"US"}, nil)
	if r.Verdict != "fatal" {
		t.Fatalf("expected fatal on failed probe with allowedRegions, got %+v", r)
	}
}

func TestPeekedBodyReadReturnsEOFAfterClose(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	resp := &http.Response{StatusCode: 200, Body: pr}
	wrapped, overloaded := detectCodexOverload(resp)
	if overloaded {
		t.Fatal("unexpected overload on idle stream")
	}
	_ = wrapped.Body.Close()
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := wrapped.Body.Read(buf)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected non-nil error after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peekedBody.Read deadlocked after Close")
	}
}
