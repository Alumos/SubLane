package upstream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
)

func TestClaudeAttributionFingerprintMatchesClaudeGateAlgorithm(t *testing.T) {
	// Text length > 20: indices 4, 7, 20 are 'o', 'w', '3'.
	msg := "hello, world! 0123453xyz"
	messages := json.RawMessage(`[{"role":"user","content":"` + msg + `"}]`)
	ver := "2.1.293"
	got := ClaudeAttributionFingerprint(messages, ver)
	// Expected: sha256("59cf53e54c78" + msg[4]+msg[7]+msg[20] + ver)[:3]
	sum := sha256.Sum256([]byte("59cf53e54c78" + string([]byte{msg[4], msg[7], msg[20]}) + ver))
	want := hex.EncodeToString(sum[:])[:3]
	if got != want {
		t.Fatalf("fingerprint mismatch: got %q want %q", got, want)
	}

	// Short message pads OOB indices with '0'.
	shortMessages := json.RawMessage(`[{"role":"user","isMeta":true,"content":"ignored meta message long enough"},{"role":"user","content":"hi"}]`)
	gotShort := ClaudeAttributionFingerprint(shortMessages, ver)
	sumShort := sha256.Sum256([]byte("59cf53e54c78000" + ver))
	wantShort := hex.EncodeToString(sumShort[:])[:3]
	if gotShort != wantShort {
		t.Fatalf("short/isMeta fingerprint mismatch: got %q want %q", gotShort, wantShort)
	}
}

func TestApplyClaudeAttributionInjectsAndRewritesWithResignedCCH(t *testing.T) {
	// Case 1: Inject when missing, converting string system into block array.
	raw := []byte(`{"model":"claude-sonnet-4-5","system":"Be helpful","messages":[{"role":"user","content":"hello world from sublane test"}]}`)
	out, changed := ApplyClaudeAttribution(raw, "2.1.300", "cli", true, true, "req_abc123")
	if !changed {
		t.Fatal("expected attribution header injection")
	}
	var parsed struct {
		System []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"system"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil || len(parsed.System) != 2 {
		t.Fatalf("unexpected system shape: err=%v sys=%+v", err, parsed.System)
	}
	if !strings.HasPrefix(parsed.System[0].Text, "x-anthropic-billing-header: cc_version=2.1.300.") ||
		!strings.Contains(parsed.System[0].Text, "cc_entrypoint=cli;") ||
		!strings.Contains(parsed.System[0].Text, "cc_is_subagent=true;") ||
		!strings.Contains(parsed.System[0].Text, "cc_prev_req=req_abc123;") {
		t.Fatalf("unexpected injected header: %q", parsed.System[0].Text)
	}

	// Case 2: Monotonic version rewrite updates cc_version + recomputes 3-char fp + keeps entrypoint.
	signed := ResignClaudeCCH(out)
	if strings.Contains(string(signed), "cch=00000;") {
		t.Fatalf("expected non-placeholder CCH signature, got %s", string(signed))
	}
	rewritten, changed := ApplyClaudeAttribution(signed, "2.1.310", "cli", true, false, "")
	if !changed {
		t.Fatal("expected cc_version rewrite")
	}
	rewritten = ResignClaudeCCH(rewritten)
	if !strings.Contains(string(rewritten), "cc_version=2.1.310.") || !strings.Contains(string(rewritten), "cc_entrypoint=cli;") {
		t.Fatalf("version rewrite failed: %s", string(rewritten))
	}
	// Verify ResignClaudeCCH is idempotent.
	if string(ResignClaudeCCH(rewritten)) != string(rewritten) {
		t.Fatal("ResignClaudeCCH should be idempotent")
	}
}

func TestRewriteClaudeUserIDPreservesKeyOrderAndUnknownKeys(t *testing.T) {
	raw := []byte(`{"model":"claude-sonnet-4-5","metadata":{"user_id":"{\"session_id\":\"s-1\",\"ti\":7,\"device_id\":\"old\",\"account_uuid\":\"acc-old\",\"tk\":\"abc\"}"}}`)
	out, changed := RewriteClaudeUserID(raw, ClaudeUserIDOptions{
		Mode:        "full",
		DeviceID:    strings.Repeat("a", 64),
		AccountUUID: "acc-new",
		SessionID:   "s-new",
	})
	if !changed {
		t.Fatal("expected metadata.user_id rewrite")
	}
	var parsed struct {
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	want := `{"device_id":"` + strings.Repeat("a", 64) + `","account_uuid":"acc-new","session_id":"s-1","ti":7,"tk":"abc"}`
	if parsed.Metadata.UserID != want {
		t.Fatalf("user_id key order mismatch:\ngot:  %s\nwant: %s", parsed.Metadata.UserID, want)
	}
}

func TestClaudeSessionStoreIdleWindowAndAccountIsolation(t *testing.T) {
	store := NewClaudeSessionStore()
	now := time.Unix(1_700_000_000, 0)
	store.now = func() time.Time { return now }

	s1 := store.Derive("key:1", "acc-a", 3600)
	s2 := store.Derive("key:1", "acc-b", 3600)
	if s1 == s2 {
		t.Fatal("different accounts must never share a derived session ID")
	}
	// Active dialogue refreshes idle timer without rotating.
	now = now.Add(30 * time.Minute)
	if got := store.Derive("key:1", "acc-a", 3600); got != s1 {
		t.Fatalf("active dialogue rotated prematurely: %s vs %s", got, s1)
	}
	now = now.Add(45 * time.Minute)
	if got := store.Derive("key:1", "acc-a", 3600); got != s1 {
		t.Fatalf("sliding idle window should keep session alive: %s vs %s", got, s1)
	}
	// Idle longer than TTL starts a new session.
	now = now.Add(61 * time.Minute)
	if got := store.Derive("key:1", "acc-a", 3600); got == s1 {
		t.Fatal("expected rotation after idle timeout")
	}
}

func TestPickMonotonicVersionNeverRegresses(t *testing.T) {
	if use, upd := accounts.PickMonotonicVersion("2.1.300", "2.1.290"); use != "2.1.300" || upd {
		t.Fatalf("version regressed: use=%q upd=%v", use, upd)
	}
	if use, upd := accounts.PickMonotonicVersion("2.1.300", "2.1.305"); use != "2.1.305" || !upd {
		t.Fatalf("version failed to upgrade: use=%q upd=%v", use, upd)
	}
	if got := RewriteClaudeUAVersion("claude-cli/2.1.290 (external, sdk-cli)", "2.1.300"); got != "claude-cli/2.1.300 (external, sdk-cli)" {
		t.Fatalf("UA rewrite failed: %q", got)
	}
}

func TestResignClaudeCCHAnchorsOnBillingHeaderNotUserMessage(t *testing.T) {
	// After map serialization, "messages" precedes "system" alphabetically.
	// A user message containing literal "cch=abcde;" must never be mutated by ResignClaudeCCH.
	raw := []byte(`{"messages":[{"role":"user","content":"debug log cch=abcde; do not touch"}],"model":"claude-sonnet-4-5","system":[{"text":"x-anthropic-billing-header: cc_version=2.1.300.123; cc_entrypoint=cli; cch=00000;","type":"text"}]}`)
	signed := ResignClaudeCCH(raw)
	if !strings.Contains(string(signed), `"content":"debug log cch=abcde; do not touch"`) {
		t.Fatalf("user message text was corrupted: %s", string(signed))
	}
	if strings.Contains(string(signed), "cch=00000;") {
		t.Fatalf("billing header cch placeholder was not signed: %s", string(signed))
	}
	// Idempotent re-signing keeps identical bytes.
	if string(ResignClaudeCCH(signed)) != string(signed) {
		t.Fatalf("ResignClaudeCCH was not idempotent")
	}
}
