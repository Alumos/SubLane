package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/auth"
	"github.com/murongg/SubLane/internal/storage"
	"github.com/murongg/SubLane/internal/vault"
)

func TestAccountSummaryExcludesPausedProviders(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	connection, err := storage.Open(ctx, filepath.Join(dir, "synthetic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	identity, err := auth.New(connection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identity.Setup(ctx, "synthetic-admin", "synthetic-password", "Synthetic workspace"); err != nil {
		t.Fatal(err)
	}
	cipher, err := vault.Open(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	legacy := accounts.New(connection, cipher)
	if _, err := legacy.Authorize(ctx, "Synthetic Claude", accounts.Credential{Provider: "claude", AccountID: "synthetic-claude", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", ExpiresAt: time.Now().Add(time.Hour).Unix()}, ""); err != nil {
		t.Fatal(err)
	}
	service := accounts.New(connection, cipher)
	service.RestrictToCodex()
	summary, err := accountSummary(ctx, service)
	if err != nil || summary["accounts_total"] != 1 || summary["accounts_enabled"] != 0 || summary["status"] != "not_configured" {
		t.Fatal("paused provider counted as ready", summary, err)
	}
}

func TestAccountManagementIsAdministratorOnlyAndNeverReturnsTokens(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := storage.Open(ctx, filepath.Join(dir, "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	identity, err := auth.New(db)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := vault.Open(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	h := New(Options{Auth: identity, Accounts: accounts.New(db, cipher), Ping: db.PingContext})
	origin := "http://example.test"
	setup := request(h, "POST", "/api/auth/setup", origin, map[string]string{"username": "owner-test", "password": "owner pass 42", "workspace_name": "Synthetic workspace"}, nil)
	owner := setup.Result().Cookies()[0]
	input := map[string]string{"username": "member-test", "password": "member pass 42"}
	if result := request(h, "POST", "/api/members", origin, input, owner); result.Code != 201 {
		t.Fatal(result.Code)
	}
	login := request(h, "POST", "/api/auth/login", origin, input, nil)
	member := login.Result().Cookies()[0]
	imported := map[string]string{"name": "Synthetic subscription", "auth_json": `{"access_token":"synthetic-secret-access","refresh_token":"synthetic-secret-refresh","account_id":"upstream-test"}`}
	if result := request(h, "POST", "/api/accounts/import", origin, imported, member); result.Code != 403 {
		t.Fatal("member imported account")
	}
	if result := request(h, "GET", "/api/accounts", "", nil, nil); result.Code != 401 {
		t.Fatal("anonymous accounts listing")
	}
	created := request(h, "POST", "/api/accounts/import", origin, imported, owner)
	if created.Code != 201 {
		t.Fatalf("create: %d", created.Code)
	}
	var account accounts.Account
	if json.Unmarshal(created.Body.Bytes(), &account) != nil || account.ID == "" {
		t.Fatal("invalid metadata")
	}
	listed := request(h, "GET", "/api/accounts", "", nil, owner)
	if listed.Code != 200 || strings.Contains(listed.Body.String(), "synthetic-secret") || strings.Contains(listed.Body.String(), "refresh_token") {
		t.Fatal("account metadata leaked credentials")
	}
	if result := request(h, "PATCH", "/api/accounts/"+account.ID, origin, map[string]bool{"enabled": false}, owner); result.Code != 200 {
		t.Fatal("cannot disable")
	}
	if result := request(h, "DELETE", "/api/accounts/"+account.ID, origin, map[string]string{}, member); result.Code != 403 {
		t.Fatal("member deleted account")
	}
	if result := request(h, "DELETE", "/api/accounts/"+account.ID, origin, map[string]string{}, owner); result.Code != 204 {
		t.Fatalf("delete: %d", result.Code)
	}
	if result := request(h, "POST", "/api/accounts/import", "https://other.example.test", imported, owner); result.Code != 403 {
		t.Fatal("origin protection lost")
	}
}

func TestAccountCategoryAndReorderEndpoints(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := storage.Open(ctx, filepath.Join(dir, "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	identity, err := auth.New(db)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := vault.Open(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	h := New(Options{Auth: identity, Accounts: accounts.New(db, cipher), Ping: db.PingContext})
	origin := "http://example.test"
	setup := request(h, "POST", "/api/auth/setup", origin, map[string]string{"username": "owner-test", "password": "owner pass 42", "workspace_name": "Synthetic workspace"}, nil)
	owner := setup.Result().Cookies()[0]
	input := map[string]string{"username": "member-test", "password": "member pass 42"}
	if result := request(h, "POST", "/api/members", origin, input, owner); result.Code != 201 {
		t.Fatal(result.Code)
	}
	member := request(h, "POST", "/api/auth/login", origin, input, nil).Result().Cookies()[0]
	importOne := func(name, acctID string) accounts.Account {
		t.Helper()
		payload := map[string]string{
			"name":      name,
			"auth_json": `{"tokens":{"access_token":"synthetic-secret-` + acctID + `","refresh_token":"synthetic-refresh-` + acctID + `","account_id":"` + acctID + `"}}`,
		}
		res := request(h, "POST", "/api/accounts/import", origin, payload, owner)
		if res.Code != 201 {
			t.Fatalf("import %s: %d %s", name, res.Code, res.Body.String())
		}
		var acc accounts.Account
		if err := json.Unmarshal(res.Body.Bytes(), &acc); err != nil {
			t.Fatal(err)
		}
		return acc
	}
	first := importOne("Alpha", "acct-alpha")
	second := importOne("Beta", "acct-beta")

	// Member cannot update category or reorder.
	if res := request(h, "PATCH", "/api/accounts/"+first.ID, origin, map[string]string{"category": "Work"}, member); res.Code != 403 {
		t.Fatalf("member set category: %d", res.Code)
	}
	if res := request(h, "PUT", "/api/accounts/order", origin, map[string]any{"account_ids": []string{first.ID, second.ID}}, member); res.Code != 403 {
		t.Fatalf("member reordered accounts: %d", res.Code)
	}

	// Owner sets category without changing enabled state.
	catRes := request(h, "PATCH", "/api/accounts/"+first.ID, origin, map[string]string{"category": "Work"}, owner)
	if catRes.Code != 200 {
		t.Fatalf("set category failed: %d %s", catRes.Code, catRes.Body.String())
	}
	var updated accounts.Account
	if err := json.Unmarshal(catRes.Body.Bytes(), &updated); err != nil || updated.Category != "Work" || !updated.Enabled {
		t.Fatalf("unexpected updated account: %+v err=%v", updated, err)
	}

	// Owner reorders accounts and listing reflects new order.
	orderRes := request(h, "PUT", "/api/accounts/order", origin, map[string]any{"account_ids": []string{first.ID, second.ID}}, owner)
	if orderRes.Code != 200 {
		t.Fatalf("reorder failed: %d %s", orderRes.Code, orderRes.Body.String())
	}
	listed := request(h, "GET", "/api/accounts", "", nil, owner)
	var listBody struct {
		Accounts []accounts.Account `json:"accounts"`
	}
	if listed.Code != 200 || json.Unmarshal(listed.Body.Bytes(), &listBody) != nil || len(listBody.Accounts) != 2 {
		t.Fatalf("unexpected list: %d %s", listed.Code, listed.Body.String())
	}
	if listBody.Accounts[0].ID != first.ID || listBody.Accounts[1].ID != second.ID || listBody.Accounts[0].Category != "Work" {
		t.Fatalf("order/category not persisted: %+v", listBody.Accounts)
	}
}
