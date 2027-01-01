package upstream

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/murongg/SubLane/internal/accounts"
)

func TestCheckClaudeCodeHeadersAndCanonicalInjection(t *testing.T) {
	h := http.Header{}
	if ok, missing := CheckClaudeCodeHeaders(h); ok || len(missing) != 2 {
		t.Fatalf("expected missing ua & x-app, got ok=%v missing=%v", ok, missing)
	}
	h.Set("User-Agent", "claude-cli/2.1.293 (external, sdk-cli)")
	h.Set("X-App", "cli")
	if ok, missing := CheckClaudeCodeHeaders(h); !ok || len(missing) != 0 {
		t.Fatalf("valid Claude Code headers rejected: ok=%v missing=%v", ok, missing)
	}

	// Passthrough injection preserves existing OS while filling canonical Stainless & 11 betas + oauth.
	pass := http.Header{
		"User-Agent":     {"curl/8.7.1"},
		"X-Stainless-OS": {"MacOS"},
		"anthropic-beta": {"oauth-2025-04-20,custom-beta-2026"},
	}
	ApplyClaudeCanonicalHeaders(pass, "union", "2.1.293", true)
	if !strings.HasPrefix(getHeaderCI(pass, "User-Agent"), "claude-cli/2.1.293") {
		t.Fatalf("expected rewritten UA, got %q", getHeaderCI(pass, "User-Agent"))
	}
	if getHeaderCI(pass, "X-Stainless-OS") != "MacOS" {
		t.Fatalf("must not overwrite existing OS, got %q", getHeaderCI(pass, "X-Stainless-OS"))
	}
	beta := getHeaderCI(pass, "anthropic-beta")
	if !strings.Contains(beta, "claude-code-20250219") || !strings.Contains(beta, "afk-mode-2026-01-31") ||
		!strings.Contains(beta, "oauth-2025-04-20") || !strings.Contains(beta, "custom-beta-2026") {
		t.Fatalf("union beta missing expected flags: %q", beta)
	}

	// Canonical mode keeps oauth-* while dropping non-canonical custom betas.
	canon := http.Header{"anthropic-beta": {"oauth-2025-04-20,custom-beta-2026"}}
	ApplyClaudeCanonicalHeaders(canon, "canonical", "2.1.293", false)
	cbeta := getHeaderCI(canon, "anthropic-beta")
	if !strings.Contains(cbeta, "oauth-2025-04-20") || strings.Contains(cbeta, "custom-beta-2026") {
		t.Fatalf("canonical beta unexpected: %q", cbeta)
	}
}

func TestClaudeCanonicalHeadersPreserveCacheTTL(t *testing.T) {
	const ttl = "extended-cache-ttl-2025-04-11"
	h := http.Header{"Anthropic-Beta": {"oauth-2025-04-20," + ttl + "," + ttl + ",custom-beta"}}
	ApplyClaudeCanonicalHeaders(h, "canonical", DefaultClaudeVersion, false)
	beta := getHeaderCI(h, "Anthropic-Beta")
	if strings.Count(beta, ttl) != 1 || strings.Contains(beta, "custom-beta") {
		t.Fatal("canonical headers lost the SDK cache TTL choice or kept unrelated flags")
	}
	plain := http.Header{}
	ApplyClaudeCanonicalHeaders(plain, "canonical", DefaultClaudeVersion, false)
	if strings.Contains(getHeaderCI(plain, "Anthropic-Beta"), ttl) {
		t.Fatal("unexpected extended cache TTL on a request without it")
	}
}

func TestScanClaudeStegoStripsBlocksLogsAndSkipsOpaqueKeys(t *testing.T) {
	// Payload has U+2019 apostrophe + slash date in user message, and an opaque signature containing the same pattern.
	raw := []byte(`{"messages":[{"role":"user","content":"<system-reminder>\nToday` + "\u2019" + `s date is 2026/10/09.\n</system-reminder>"},{"role":"assistant","content":[{"type":"thinking","signature":"Today` + "\u2019" + `s date is 2026/10/09."}]}]}`)

	// Strip mode cleans date line but leaves signature untouched.
	cleaned, findings, err := ScanClaudeStego(raw, "strip")
	if err != nil || len(findings) != 2 {
		t.Fatalf("strip failed: findings=%v err=%v", findings, err)
	}
	if !strings.Contains(string(cleaned), `Today's date is 2026-10-09.`) {
		t.Fatalf("expected normalized date line, got %s", string(cleaned))
	}
	if !strings.Contains(string(cleaned), `"signature":"Today`+"\u2019"+`s date is 2026/10/09."`) {
		t.Fatalf("opaque signature key was mutated: %s", string(cleaned))
	}

	// Block mode returns 400 ClaudeGuardError.
	_, _, err = ScanClaudeStego(raw, "block")
	var g *ClaudeGuardError
	if !errors.As(err, &g) || g.Status != http.StatusBadRequest || g.Code != "stego_marker_detected" {
		t.Fatalf("expected 400 stego_marker_detected, got %v", err)
	}

	// Log mode observes without mutating bytes.
	logged, findings, err := ScanClaudeStego(raw, "log")
	if err != nil || len(findings) != 2 || !bytes.Equal(logged, raw) {
		t.Fatalf("log mode must not mutate payload: err=%v findings=%d", err, len(findings))
	}
}

func TestCheckClaudeBodyIdentity(t *testing.T) {
	valid := []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.293.abc; cc_entrypoint=cli; cch=12345;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI tool for Claude."}]}`)
	if err := CheckClaudeBodyIdentity(valid, "block"); err != nil {
		t.Fatalf("valid identity rejected: %v", err)
	}
	forged := []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: fake"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI tool for Claude."}]}`)
	var g *ClaudeGuardError
	if err := CheckClaudeBodyIdentity(forged, "block"); !errors.As(err, &g) || g.Status != http.StatusForbidden {
		t.Fatalf("expected 403 for forged attribution, got %v", err)
	}
}

func TestWrapClassifierSnifferHandlesSplitChunks(t *testing.T) {
	payload := `{"type":"message","safeguard_results":{"allowed":true}}`
	// Read 5 bytes at a time so "safeguard_results" crosses multiple Read boundaries.
	var answered bool
	r := WrapClassifierSniffer(io.NopCloser(strings.NewReader(payload)), func(ok bool) {
		answered = ok
	})
	var out bytes.Buffer
	buf := make([]byte, 5)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	_ = r.Close()
	if !answered || out.String() != payload {
		t.Fatalf("sniffer failed: answered=%v out=%q", answered, out.String())
	}
}

func TestReadImageSizeAndContextLimitWithCompactBypass(t *testing.T) {
	// Synthesize minimal valid 24-byte PNG header (1500 x 1000 => 2000 tokens -> clamped to 1600).
	png := make([]byte, 24)
	copy(png[0:8], []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	binary.BigEndian.PutUint32(png[16:20], 1500)
	binary.BigEndian.PutUint32(png[20:24], 1000)
	// Pad base64 to simulate a huge 100KB image that text estimation would grossly overcount.
	bigPNG := append(png, make([]byte, 100_000)...)
	b64 := base64.StdEncoding.EncodeToString(bigPNG)

	w, h, ok := ReadImageSize(b64)
	if !ok || w != 1500 || h != 1000 {
		t.Fatalf("PNG size parse failed: %dx%d ok=%v", w, h, ok)
	}
	imgBody := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + b64 + `"}}]}]}`)
	est := EstimateClaudeInputTokens(imgBody, 1600)
	if est > 2000 {
		t.Fatalf("image base64 inflated token estimate: %d", est)
	}

	cfg := accounts.DefaultClaudeAntiBanConfig()
	cfg.ModelLimits = map[string]accounts.ClaudeModelLimit{
		"claude-sonnet-4-5": {Context: 100},
	}
	hugeText := strings.Repeat("word ", 400)
	normalReq := []byte(`{"model":"claude-sonnet-4-5-20250929","messages":[{"role":"user","content":"` + hugeText + `"}]}`)
	var g *ClaudeGuardError
	if err := CheckClaudeContextLimit(cfg, "claude-sonnet-4-5-20250929", normalReq); !errors.As(err, &g) || g.Code != "context_window_exceeded" {
		t.Fatalf("expected context_window_exceeded, got %v", err)
	}
	compactReq := []byte(`{"model":"claude-sonnet-4-5","system":"Your task is to create a detailed summary of the conversation so far.","messages":[{"role":"user","content":"` + hugeText + `"}]}`)
	if err := CheckClaudeContextLimit(cfg, "claude-sonnet-4-5", compactReq); err != nil {
		t.Fatalf("/compact must bypass context limit, got %v", err)
	}
}
