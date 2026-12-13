package upstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/murongg/SubLane/internal/accounts"
)

func TestOrderedRequestConnReordersHeadersAndPreservesKeepAlive(t *testing.T) {
	clientSide, serverSide := net.Pipe()
	defer serverSide.Close()

	wrapped := newOrderedRequestConn(clientSide, claudeCodeHeaderOrder)
	done := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(serverSide)
		done <- string(raw)
	}()

	req1 := "POST /v1/messages?beta=true HTTP/1.1\r\n" +
		"Host: api.anthropic.com\r\n" +
		"Content-Length: 4\r\n" +
		"X-App: cli\r\n" +
		"Anthropic-Version: 2023-06-01\r\n" +
		"X-Stainless-Os: MacOS\r\n" +
		"User-Agent: claude-cli/2.1.293 (external, cli)\r\n" +
		"Authorization: Bearer tok\r\n" +
		"Accept: application/json\r\n" +
		"\r\n" +
		"body"
	req2 := "GET /v1/models HTTP/1.1\r\n" +
		"Host: api.anthropic.com\r\n" +
		"Authorization: Bearer tok2\r\n" +
		"Accept: application/json\r\n" +
		"\r\n"

	if _, err := wrapped.Write([]byte(req1)); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.Write([]byte(req2)); err != nil {
		t.Fatal(err)
	}
	_ = wrapped.Close()

	got := <-done
	parts := strings.Split(got, "body")
	if len(parts) != 2 {
		t.Fatalf("unexpected wire payload: %q", got)
	}
	h1 := parts[0]
	// Verify exact wire order & casing for request 1.
	wantSeq := []string{
		"Accept: application/json\r\n",
		"Authorization: Bearer tok\r\n",
		"User-Agent: claude-cli/2.1.293 (external, cli)\r\n",
		"X-Stainless-OS: MacOS\r\n",
		"anthropic-version: 2023-06-01\r\n",
		"x-app: cli\r\n",
		"Host: api.anthropic.com\r\n",
		"Content-Length: 4\r\n",
	}
	pos := -1
	for _, line := range wantSeq {
		idx := strings.Index(h1, line)
		if idx < 0 {
			t.Fatalf("missing wire header %q in:\n%s", line, h1)
		}
		if idx <= pos {
			t.Fatalf("header %q out of order in:\n%s", line, h1)
		}
		pos = idx
	}
	// Verify second request on the same keep-alive socket was reordered too.
	h2 := parts[1]
	if strings.Index(h2, "Accept: application/json") > strings.Index(h2, "Authorization: Bearer tok2") ||
		strings.Index(h2, "Authorization: Bearer tok2") > strings.Index(h2, "Host: api.anthropic.com") {
		t.Fatalf("second keep-alive request not reordered:\n%s", h2)
	}
}

func TestApplyClaudeWireHeadersDeduplicatesOSAndEnforcesBetaAndContentLength(t *testing.T) {
	// Simulate SDK setting non-canonical "X-Stainless-OS" before RoundTrip runs.
	body := io.NopCloser(strings.NewReader(`{"model":"claude-sonnet-4-5"}`))
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", body)
	req.ContentLength = -1
	req.Header["X-Stainless-OS"] = []string{"MacOS"}
	req.Header.Set("X-Stainless-Os", "Linux")

	got := applyClaudeWireHeaders(req, accounts.ClientProfile{OS: "Windows", Arch: "x64"})
	osCount := 0
	for k, vals := range got.Header {
		if strings.EqualFold(k, "x-stainless-os") {
			osCount++
			if k != "X-Stainless-OS" || len(vals) != 1 || vals[0] != "Windows" {
				t.Fatalf("unexpected OS header %q=%v", k, vals)
			}
		}
	}
	if osCount != 1 {
		t.Fatalf("expected exactly 1 X-Stainless-OS header, got %d (%v)", osCount, got.Header)
	}
	if got.URL.Query().Get("beta") != "true" {
		t.Fatalf("expected beta=true query param, got %q", got.URL.RawQuery)
	}
	if got.ContentLength != int64(len(`{"model":"claude-sonnet-4-5"}`)) {
		t.Fatalf("expected explicit ContentLength, got %d", got.ContentLength)
	}
}

func TestParseClaudeUsagePayloadSupportsLimitsArrayAndRejectedStatus(t *testing.T) {
	raw := []byte(`{"limits":[{"kind":"session","percent":42.5,"resets_at":"2026-12-13T18:00:00Z"},{"kind":"weekly_all","percent":100,"status":"rejected","resets_at":"2026-12-19T00:00:00Z"},{"kind":"weekly_opus","used_percent":12,"resets_at":"2026-12-19T00:00:00Z"}]}`)
	usage, hasValue, err := parseClaudeUsagePayload(raw)
	if err != nil || !hasValue {
		t.Fatalf("parse failed: hasValue=%v err=%v", hasValue, err)
	}
	if len(usage.Limits) != 2 || len(usage.Limits[0].Windows) != 2 {
		t.Fatalf("unexpected limits shape: %+v", usage.Limits)
	}
	if *usage.Limits[0].Windows[0].UsedPercent != 42.5 || *usage.Limits[0].Windows[1].UsedPercent != 100 {
		t.Fatalf("unexpected percentages: %+v", usage.Limits[0].Windows)
	}
	if usage.Limits[1].Name != "opus" || *usage.Limits[1].Windows[0].UsedPercent != 12 {
		t.Fatalf("unexpected opus limit: %+v", usage.Limits[1])
	}
}

func TestClaudeOAuthTokenRequestStripsGoUserAgentAndMaps403ToEgressBlocked(t *testing.T) {
	var seenUA []string
	var seenHasUA bool
	client := &Client{http: &http.Client{Transport: usageTransport(func(r *http.Request) (*http.Response, error) {
		seenUA, seenHasUA = r.Header["User-Agent"]
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewReader([]byte(`{"error":"Request not allowed"}`))),
		}, nil
	})}}
	_, err := client.providerTokens(context.Background(), "claude", "", "", "", accounts.Credential{
		Provider:     "claude",
		RefreshToken: "rt-test",
	})
	if !errors.Is(err, ErrOAuthEgressBlocked) {
		t.Fatalf("expected ErrOAuthEgressBlocked, got %v", err)
	}
	if !seenHasUA || len(seenUA) != 0 {
		t.Fatalf("expected explicit empty User-Agent slice to suppress Go-http-client, got has=%v vals=%v", seenHasUA, seenUA)
	}
}
