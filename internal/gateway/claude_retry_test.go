package gateway

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/murongg/SubLane/internal/allocations"
)

func claudeRejection(status int) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}, "Retry-After": {"120"}},
		Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"api_error","message":"synthetic"}}`)),
	}
}

func TestClaudeFirstRejectionMovesOnce(t *testing.T) {
	for _, status := range []int{403, 429, 500, 502, 503, 504, 529} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var accounts []bool
			s := claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
				accounts = append(accounts, r.Header.Get("Authorization") == "Bearer synthetic-second")
				if len(accounts) == 1 {
					return claudeRejection(status), nil
				}
				return claudeReply(r), nil
			}))
			h := http.Header{"X-Claude-Code-Session-Id": {"synthetic-retry"}}
			id := claudeTurn(t, s, h, claudeOpening)
			if len(accounts) != 2 || accounts[0] == accounts[1] || boundAccount(t, s) != id {
				t.Fatal("missing account switch")
			}
			ids, err := s.queries.ListGroupAccounts(t.Context(), 1)
			if err != nil || len(ids) != 2 {
				t.Fatal("expected two Claude accounts", err)
			}
			for _, key := range ids {
				state := s.health[key]
				if state.InFlight != 0 || key == id && state.Failures != 0 || key != id && state.CooldownUntil <= s.now().Unix() {
					t.Fatal("incorrect lease or cooldown after switch")
				}
			}
			page, err := s.Requests(t.Context(), RequestFilter{})
			if err != nil || len(page.Requests) != 1 || page.Requests[0].Outcome != "success" || page.Requests[0].AccountID != id {
				t.Fatal("expected one successful request", err)
			}
			if claudeTurn(t, s, h, claudeOpening) != id || len(accounts) != 3 {
				t.Fatal("replacement did not stick")
			}
		})
	}
}

func TestClaudeFirstRejectionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status, calls int
		extra         string
	}{
		{"disabled", 429, 1, ""},
		{"no retries", 429, 1, ""},
		{"invalid input", 400, 1, ""},
		{"opaque", 429, 1, `,"container":"synthetic"`},
		{"both unavailable", 429, 2, ""},
		{"no alternative", 429, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return claudeRejection(tc.status), nil
			}))
			switch tc.name {
			case "disabled":
				strictBinding(t, s, 1)
			case "no retries":
				s.policy.Retries = 0
			case "no alternative":
				ids, err := s.queries.ListGroupAccounts(t.Context(), 1)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.accounts.SetEnabled(t.Context(), ids[0], false); err != nil {
					t.Fatal(err)
				}
			}
			x, err := s.Open(t.Context(), 1, 1, []byte(strings.TrimSuffix(claudeOpening, "}")+tc.extra+"}"), nil, Messages)
			if err != nil {
				t.Fatal(err)
			}
			x.Body.Close()
			if calls != tc.calls || x.StatusCode != tc.status || x.Header.Get("Retry-After") != "120" {
				t.Fatalf("calls=%d status=%d retry=%q", calls, x.StatusCode, x.Header.Get("Retry-After"))
			}
		})
	}
}

func claudeAllowanceKey(t *testing.T, s *Service) int64 {
	t.Helper()
	ctx := t.Context()
	if err := s.SetMemberLimits(ctx, 1, 1, 1); err != nil {
		t.Fatal(err)
	}
	scheme, err := s.Allocations().SaveScheme(ctx, 0, allocations.SchemeInput{
		Name: "Synthetic retry", GroupID: 1, Enabled: true,
		Config: allocations.Config{Mode: "tokens", Period: "day", Members: []allocations.Share{{UserID: 1, Limit: 100}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	key, err := s.db.Exec(`INSERT INTO api_keys(user_id,group_id,name,prefix,token_hash,created_at) VALUES(1,1,'synthetic','sl_test',randomblob(32),1)`)
	if err != nil {
		t.Fatal(err)
	}
	keyID, _ := key.LastInsertId()
	if _, err = s.db.Exec(`INSERT INTO allocation_keys(key_id,scheme_id) VALUES(?,?)`, keyID, scheme.ID); err != nil {
		t.Fatal(err)
	}
	return keyID
}

func TestClaudeFirstRejectionTransfersAllowance(t *testing.T) {
	ctx := t.Context()
	calls := 0
	s := claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return claudeRejection(429), nil
		}
		return claudeReply(r), nil
	}))
	ctx = WithRequestIdentity(ctx, claudeAllowanceKey(t, s), "http")
	x, err := s.Open(ctx, 1, 1, []byte(claudeOpening), nil, Messages)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Body.Close()
	raw, err := io.ReadAll(x.Body)
	if err != nil || x.AcceptMessage(raw) != nil || calls != 2 {
		t.Fatal("retry with reserved allowance failed", err, calls)
	}
	if s.memberActive[1] != 1 || s.health[x.entry.record.AccountID].InFlight != 1 {
		t.Fatal("replacement lost lease")
	}
	x.Body.Close()
	row, err := s.queries.GetAllocationEntry(ctx, RequestID(ctx))
	if err != nil || row.State != "settled" || row.Cost != 4 || row.AccountID != x.entry.record.AccountID || s.memberActive[1] != 0 {
		t.Fatal("incorrect settlement", err)
	}
}

func TestClaudeFirstRejectionRechecksKey(t *testing.T) {
	var s *Service
	calls := 0
	s = claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if _, err := s.db.Exec("UPDATE api_keys SET revoked_at=1 WHERE id=42"); err != nil {
			t.Error(err)
		}
		return claudeRejection(429), nil
	}))
	if _, err := s.db.Exec(`INSERT INTO api_keys(id,user_id,group_id,name,prefix,token_hash,created_at) VALUES(42,1,1,'synthetic','sl_test',randomblob(32),1)`); err != nil {
		t.Fatal(err)
	}
	ctx := WithRequestIdentity(t.Context(), 42, "http")
	x, err := s.Open(ctx, 1, 1, []byte(claudeOpening), nil, Messages)
	if err != nil {
		t.Fatal(err)
	}
	x.Body.Close()
	if x.StatusCode != 429 || calls != 1 || boundAccount(t, s) != x.entry.record.AccountID {
		t.Fatal("revoked key was replayed")
	}
}

func TestClaudeFirstRejectionStream(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			calls := 0
			s := claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if !partial && calls == 1 {
					return claudeRejection(529), nil
				}
				body := `data: {"type":"message_start","message":{"type":"message","id":"msg_synthetic","role":"assistant","content":[],"usage":{"input_tokens":3,"cache_read_input_tokens":7,"output_tokens":0}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"synthetic output"}}

`
				if partial {
					body += `data: {"type":"error","error":{"type":"overloaded_error"}}

`
				} else {
					body += `data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

data: {"type":"message_stop"}

`
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}))
			raw := strings.TrimSuffix(claudeOpening, "}") + `,"stream":true}`
			x, err := s.Open(t.Context(), 1, 1, []byte(raw), nil, Messages)
			if err != nil {
				t.Fatal(err)
			}
			defer x.Body.Close()
			parts := 0
			err = x.Events(func(raw []byte) error {
				if strings.Contains(string(raw), "synthetic output") {
					parts++
				}
				return nil
			})
			x.Body.Close()
			if parts != 1 || partial && (err == nil || calls != 1) || !partial && (err != nil || calls != 2) {
				t.Fatalf("calls=%d outputs=%d err=%v", calls, parts, err)
			}
			if !partial && (x.entry.record.CachedTokens == nil || *x.entry.record.CachedTokens != 7) {
				t.Fatal("lost replacement cache usage")
			}
		})
	}
}

func TestClaudeFirstRejectionKeepsForeignStateOffReplacement(t *testing.T) {
	var bodies []string
	s := claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		bodies = append(bodies, string(data))
		if len(bodies) == 2 {
			return claudeRejection(429), nil
		}
		return claudeReply(r), nil
	}))
	h := http.Header{"X-Claude-Code-Session-Id": {"synthetic-shared"}}
	first := claudeTurn(t, s, h, claudeOpening)
	next := `{"model":"synthetic-model","max_tokens":128,"messages":[{"role":"user","content":"Synthetic opening"},{"role":"assistant","content":[{"type":"thinking","thinking":"internal","signature":"old-signature"},{"type":"text","text":"readable"}]},{"role":"user","content":"follow-up"}]}`
	second := claudeTurn(t, s, h, next)
	if first == second || claudeTurn(t, s, h, next) != second || len(bodies) != 4 {
		t.Fatal("failed to retain new binding")
	}
	if !strings.Contains(bodies[1], "old-signature") {
		t.Fatal("missing original signature")
	}
	for _, body := range bodies[2:] {
		if strings.Contains(body, "old-signature") || !strings.Contains(body, "readable") {
			t.Fatal("foreign state crossed accounts or readable history was lost")
		}
	}
}

func TestClaudeFirstRejectionReservationRollback(t *testing.T) {
	var s *Service
	var first string
	calls := 0
	s = claudePool(t, transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if err := s.db.QueryRow("SELECT account_id FROM account_affinity").Scan(&first); err != nil {
			t.Error(err)
		}
		// Fail the replacement insert after selection has staged its binding update.
		if _, err := s.db.Exec(`CREATE TRIGGER fail_replacement BEFORE INSERT ON allocation_entries
            BEGIN SELECT RAISE(ABORT,'synthetic reservation failure'); END`); err != nil {
			t.Error(err)
		}
		return claudeRejection(429), nil
	}))
	ctx := WithRequestIdentity(t.Context(), claudeAllowanceKey(t, s), "http")
	x, err := s.Open(ctx, 1, 1, []byte(claudeOpening), nil, Messages)
	if err != nil {
		t.Fatal(err)
	}
	x.Body.Close()
	if calls != 1 || x.StatusCode != 429 || boundAccount(t, s) != first {
		t.Fatal("failed reservation moved conversation")
	}
	row, err := s.queries.GetAllocationEntry(ctx, RequestID(ctx))
	if err != nil || row.State != "settled" || row.Cost != 0 || row.AccountID != first {
		t.Fatal("rejected reservation was lost or charged", err)
	}
}
