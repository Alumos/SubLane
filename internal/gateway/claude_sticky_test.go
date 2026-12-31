package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/groups"
	"github.com/murongg/SubLane/internal/upstream"
)

func claudePool(t *testing.T, transport http.RoundTripper) *Service {
	t.Helper()
	s, ids := providerGateway(t, transport)
	ctx := t.Context()
	second, err := s.accounts.Authorize(ctx, "Synthetic Claude", accounts.Credential{
		Provider: "claude", AccountID: "second", AccessToken: "synthetic-second", RefreshToken: "synthetic-refresh", ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.accounts.SaveCatalog(ctx, second.ID, 0, []string{"synthetic-model"}, s.now().Unix(), upstream.CatalogSource("claude")); err != nil {
		t.Fatal(err)
	}
	_, err = groups.New(s.db).Save(ctx, 1, groups.Input{Name: "Default", Enabled: true, AccountIDs: []string{ids["claude"], second.ID}, Routing: &groups.Routing{Preference: "protocol", SessionSticky: true, QuotaFailover: true}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const claudeOpening = `{"model":"synthetic-model","max_tokens":128,"messages":[{"role":"user","content":"Synthetic opening"}]}`

func claudeTurn(t *testing.T, s *Service, headers http.Header, body string) string {
	t.Helper()
	x, err := s.Open(t.Context(), 1, 1, []byte(body), headers, Messages)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Body.Close()
	raw, err := io.ReadAll(x.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.AcceptMessage(raw); err != nil {
		t.Fatal(err)
	}
	return x.entry.record.AccountID
}

func claudeReply(r *http.Request) *http.Response {
	if r.URL.Path == "/v1/messages/count_tokens" {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"input_tokens":3}`))}
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"msg_synthetic","type":"message","role":"assistant","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`))}
}

func TestClaudeCountFollowsMessagesWithoutCreatingBindings(t *testing.T) {
	type identity struct {
		second  bool
		session string
	}
	var seen []identity
	s := claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
		id := identity{second: r.Header.Get("Authorization") == "Bearer synthetic-second"}
		for k, v := range r.Header {
			if strings.EqualFold(k, "X-Claude-Code-Session-Id") {
				id.session = v[0]
			}
		}
		seen = append(seen, id)
		return claudeReply(r), nil
	}))
	count := func(h http.Header) {
		t.Helper()
		resp, err := s.CountTokens(t.Context(), 1, 1, []byte(claudeOpening), h)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	count(nil)
	var rows int
	if err := s.db.QueryRow("SELECT count(*) FROM account_affinity").Scan(&rows); err != nil || rows != 0 {
		t.Fatal("count created affinity", rows, err)
	}
	for _, h := range []http.Header{nil, {"X-Claude-Code-Session-Id": {"synthetic-session"}}} {
		claudeTurn(t, s, h, claudeOpening)
		count(h)
	}
	if len(seen) != 5 || seen[1].second == seen[3].second {
		t.Fatal("expected messages on two different resources")
	}
	for _, i := range []int{1, 3} {
		if seen[i].session == "" || seen[i] != seen[i+1] {
			t.Errorf("count diverged from message %d", i)
		}
	}
}

func TestClaudeStickyFallbackIgnoresBillingChanges(t *testing.T) {
	opening := func(cch, system string) string {
		var input map[string]json.RawMessage
		if err := json.Unmarshal([]byte(claudeOpening), &input); err != nil {
			t.Fatal(err)
		}
		input["system"] = json.RawMessage(`[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.293.abc; cc_entrypoint=cli; cch=` + cch + `;"},{"type":"text","text":"` + system + `"}]`)
		return messageSession(input, Messages)
	}
	first := opening("12345", "Alpha")
	if first == "" || first != opening("abcde", "Alpha") || first == opening("12345", "Beta") {
		t.Fatal("fallback should use the stable system instruction and opening")
	}
}

func TestClaudeFailoverPreservesReadableTurns(t *testing.T) {
	for _, headers := range []http.Header{nil, {"X-Claude-Code-Session-Id": {"synthetic-session"}}} {
		var sent string
		s := claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			sent = string(raw)
			return claudeReply(r), nil
		}))
		first := claudeTurn(t, s, headers, claudeOpening)
		s.health[first].CooldownUntil = s.now().Add(time.Hour).Unix()
		next := `{"model":"synthetic-model","max_tokens":128,"messages":[{"role":"user","content":"Synthetic opening"},{"role":"assistant","content":[{"type":"thinking","thinking":"internal","signature":"old-signature"}]},{"role":"user","content":"follow-up"}]}`
		count, err := s.CountTokens(t.Context(), 1, 1, []byte(next), headers)
		if err != nil {
			t.Fatal(err)
		}
		count.Body.Close()
		if strings.Contains(sent, "old-signature") || boundAccount(t, s) != first {
			t.Error("count fallback leaked foreign state or moved a binding")
		}
		second := claudeTurn(t, s, headers, next)
		if first == second {
			t.Fatal("expected a replacement account")
		}
		for i := range 2 {
			if i > 0 && claudeTurn(t, s, headers, next) != second {
				t.Fatal("replacement did not stick")
			}
			if strings.Contains(sent, "old-signature") || strings.Contains(sent, `"content":[]`) || !strings.Contains(sent, "follow-up") {
				t.Error("foreign state or empty turn after account move")
			}
		}
	}
}

func TestClaudeFailoverRejectsProviderState(t *testing.T) {
	for _, body := range []string{`{"container":"synthetic","messages":[]}`, `{"messages":[{"role":"assistant","content":[{"type":"compaction","content":"opaque"}]}]}`} {
		var input map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &input); err != nil {
			t.Fatal(err)
		}
		if newQuotaFailover(input, Messages).Movable {
			t.Error("provider state marked portable")
		}
	}
}

func TestClaudeConcurrentOpeningSharesAccount(t *testing.T) {
	s := claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
		return claudeReply(r), nil
	}))
	const turns = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	var selected [turns]string
	for i := range turns {
		wg.Go(func() {
			<-start
			h := http.Header{"X-Claude-Code-Session-Id": {"synthetic-shared"}}
			body := strings.Replace(claudeOpening, `"messages":`, fmt.Sprintf(`"metadata":{"user_id":"agent-%d"},"messages":`, i), 1)
			x, err := s.Open(t.Context(), 1, 1, []byte(body), h, Messages)
			if err != nil {
				t.Error(err)
				return
			}
			selected[i] = x.entry.record.AccountID
			x.Body.Close()
		})
	}
	close(start)
	wg.Wait()
	for _, id := range selected {
		if id == "" || id != selected[0] {
			t.Fatal("concurrent agents split one conversation")
		}
	}
}
