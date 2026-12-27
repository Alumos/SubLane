package gateway

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/pricing"
	"github.com/murongg/SubLane/internal/storage"
	"github.com/murongg/SubLane/internal/storage/db"
	"github.com/murongg/SubLane/internal/upstream"
	"github.com/murongg/SubLane/internal/vault"
)

func TestKeyUsageCostsAndStatisticsKeyAccountBreakdowns(t *testing.T) {
	ctx := context.Background()
	connection, err := storage.Open(ctx, filepath.Join(t.TempDir(), "usage-cost.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	// Seed user, group, account, and two API keys with ZERO allocation schemes.
	if _, err := connection.ExecContext(ctx, `
		INSERT INTO users(id,username,role,password_hash,enabled,created_at) VALUES(1,'admin','admin','hash',1,1);
		INSERT INTO tenants(id,name,owner_user_id,created_at) VALUES(1,'Default',1,1);
		INSERT INTO memberships(tenant_id,user_id,role,created_at) VALUES(1,1,'owner',1);
		INSERT INTO account_groups(id,tenant_id,name,created_at,updated_at) VALUES(1,1,'Main',1,1);
		INSERT INTO accounts(id,tenant_id,provider,name,account_id,email,plan,status,credential,created_at,updated_at)
			VALUES('acc-claude-1',1,'claude','Claude TW','cid-1','c1@example.com','max','ready',X'01',1,1),
			      ('acc-codex-1',1,'codex','Codex US','cid-2','c2@example.com','plus','ready',X'01',1,1);
	`); err != nil {
		t.Fatal(err)
	}
	h1, h2 := make([]byte, 32), make([]byte, 32)
	h1[0], h2[0] = 1, 2
	if _, err := connection.ExecContext(ctx, `
		INSERT INTO api_keys(id,user_id,group_id,name,prefix,token_hash,created_at)
		VALUES(10,1,1,'MacBook Claude','sl_aaaa',?,1),
		      (11,1,1,'CI Bot','sl_bbbb',?,1)
	`, h1, h2); err != nil {
		t.Fatal(err)
	}

	cipher, err := vault.Open(filepath.Join(t.TempDir(), "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	catalog := pricing.NewStatic(map[string]pricing.Price{
		"claude-sonnet-4": {Input: 3_000_000, Cached: 300_000, Output: 15_000_000, Source: "remote"},
		"gpt-5":           {Input: 2_000_000, Cached: 200_000, Output: 10_000_000, Source: "remote"},
	})
	svc := New(ctx, connection, accounts.New(connection, cipher), upstream.New(), catalog)
	defer svc.Close()

	now := time.Now().UTC().Truncate(time.Hour)
	svc.now = func() time.Time { return now.Add(5 * time.Minute) }

	// Record 2 requests: key 10 -> acc-claude-1 (1M input w/ 200k cached + 100k output),
	//                    key 11 -> acc-codex-1  (500k input + 50k output).
	// Expected key 10 cost: (800k * 3 + 200k * 0.3 + 100k * 15) = 2.4 + 0.06 + 1.5 = $3.96 = 3,960,000 micro-USD.
	// Expected key 11 cost: (500k * 2 + 50k * 10) = 1.0 + 0.5 = $1.50 = 1,500,000 micro-USD.
	in1, out1, cache1 := int64(1_000_000), int64(100_000), int64(200_000)
	in2, out2 := int64(500_000), int64(50_000)
	r1 := db.RecordRequestParams{
		UserID: 1, KeyID: 10, GroupID: 1, AccountID: "acc-claude-1", Provider: "claude",
		Model: "claude-sonnet-4", Transport: "http", Operation: "messages",
		StartedAt: now.Unix(), DurationMs: 420, Outcome: "success",
		InputTokens: &in1, OutputTokens: &out1, CachedTokens: &cache1,
	}
	r2 := db.RecordRequestParams{
		UserID: 1, KeyID: 11, GroupID: 1, AccountID: "acc-codex-1", Provider: "codex",
		Model: "gpt-5", Transport: "http", Operation: "responses",
		StartedAt: now.Unix(), DurationMs: 210, Outcome: "success",
		InputTokens: &in2, OutputTokens: &out2,
	}
	for _, r := range []db.RecordRequestParams{r1, r2} {
		tx, err := connection.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := recordStatistics(ctx, db.New(tx), r); err != nil {
			t.Fatal(err)
		}
		if err := recordAccountStatistics(ctx, tx, r); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Per-key lifetime cost summary without any allocation scheme.
	keyCosts, err := svc.KeyUsageCosts(ctx, 1, []int64{10, 11})
	if err != nil {
		t.Fatal(err)
	}
	if keyCosts[10].EstimatedCostMicroUSD != 3_960_000 || keyCosts[10].Requests != 1 {
		t.Fatalf("unexpected key 10 cost summary: %+v", keyCosts[10])
	}
	if keyCosts[11].EstimatedCostMicroUSD != 1_500_000 || keyCosts[11].Requests != 1 {
		t.Fatalf("unexpected key 11 cost summary: %+v", keyCosts[11])
	}

	// 2. Statistics totals + keys + accounts breakdowns with equivalent USD.
	stats, err := svc.Statistics(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Totals.EstimatedCostMicroUSD != 5_460_000 {
		t.Fatalf("expected totals cost 5460000, got %d", stats.Totals.EstimatedCostMicroUSD)
	}
	if len(stats.Keys) != 2 {
		t.Fatalf("expected 2 key breakdown rows, got %+v", stats.Keys)
	}
	if len(stats.Accounts) != 2 {
		t.Fatalf("expected 2 account breakdown rows, got %+v", stats.Accounts)
	}
	accByID := map[string]Statistic{}
	for _, a := range stats.Accounts {
		accByID[a.ID] = a
	}
	if accByID["acc-claude-1"].Name != "Claude TW" || accByID["acc-claude-1"].EstimatedCostMicroUSD != 3_960_000 {
		t.Fatalf("unexpected Claude TW account breakdown: %+v", accByID["acc-claude-1"])
	}
	if accByID["acc-codex-1"].Name != "Codex US" || accByID["acc-codex-1"].EstimatedCostMicroUSD != 1_500_000 {
		t.Fatalf("unexpected Codex US account breakdown: %+v", accByID["acc-codex-1"])
	}

	// 3. Personal key-filtered statistics keep matching account breakdown and omit keys unless requested.
	keyStats, err := svc.UserKeyStatistics(ctx, 1, 10, 7)
	if err != nil {
		t.Fatal(err)
	}
	if keyStats.Totals.EstimatedCostMicroUSD != 3_960_000 || len(keyStats.Keys) != 0 || len(keyStats.Accounts) != 1 || keyStats.Accounts[0].ID != "acc-claude-1" {
		t.Fatalf("unexpected key-filtered stats: totals=%+v keys=%+v accounts=%+v", keyStats.Totals, keyStats.Keys, keyStats.Accounts)
	}

	// 4. Personal statistics omit keys by default and include full cost-enriched keys when includeKeys=true.
	personalDefault, err := svc.PersonalStatistics(ctx, 1, 0, StatisticsPeriod{Days: 7}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(personalDefault.Keys) != 0 {
		t.Fatalf("expected personal default stats to omit keys, got %+v", personalDefault.Keys)
	}
	personalKeys, err := svc.PersonalStatistics(ctx, 1, 0, StatisticsPeriod{Days: 7}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(personalKeys.Keys) != 2 {
		t.Fatalf("expected 2 personal key rows with includeKeys=true, got %+v", personalKeys.Keys)
	}
	keyByID := map[string]Statistic{}
	for _, k := range personalKeys.Keys {
		keyByID[k.ID] = k
	}
	if keyByID["10"].EstimatedCostMicroUSD != 3_960_000 || keyByID["11"].EstimatedCostMicroUSD != 1_500_000 {
		t.Fatalf("unexpected personal key cost enrichment: %+v", personalKeys.Keys)
	}
}
