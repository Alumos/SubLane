package accounts

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/murongg/SubLane/internal/audit"
	"github.com/murongg/SubLane/internal/storage"
	"github.com/murongg/SubLane/internal/vault"
)

func TestSetClaudeAntiBanAndShareDeviceWithAuditActor(t *testing.T) {
	ctx := audit.WithActor(context.Background(), audit.Actor{
		ID:       1,
		TenantID: 1,
		Username: "admin",
		Role:     "admin",
		Source:   "user",
	})
	dir := t.TempDir()
	connection, err := storage.Open(ctx, filepath.Join(dir, "synthetic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	seedInitialTenant(t, connection)
	cipher, err := vault.Open(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	service := New(connection, cipher)

	cfg := DefaultClaudeAntiBanConfig()
	cfg.AllowedRegions = []string{"TW"}
	cfg.DeviceIDMode = "per-account"
	saved, err := service.SetClaudeAntiBan(ctx, cfg)
	if err != nil {
		t.Fatalf("SetClaudeAntiBan failed with audit actor: %v", err)
	}
	if len(saved.AllowedRegions) != 1 || saved.AllowedRegions[0] != "TW" {
		t.Fatalf("unexpected allowed regions: %+v", saved.AllowedRegions)
	}
	loaded, err := service.ClaudeAntiBan(ctx)
	if err != nil || len(loaded.AllowedRegions) != 1 || loaded.AllowedRegions[0] != "TW" {
		t.Fatalf("reloaded config mismatch: %+v %v", loaded, err)
	}

	// Verify ShareClaudeAccountDevice also succeeds with audit recording.
	account, err := service.ImportProvider(ctx, "claude", "TW Claude", []byte(`{"access_token":"tok","refresh_token":"ref","email":"tw@example.com","account_uuid":"acct-1"}`), "")
	if err != nil {
		t.Fatal(err)
	}
	shared, err := service.ShareClaudeAccountDevice(ctx, account.ID)
	if err != nil {
		t.Fatalf("ShareClaudeAccountDevice failed with audit actor: %v", err)
	}
	if shared.DeviceIDMode != "shared" || len(shared.SharedDeviceID) != 64 {
		t.Fatalf("unexpected shared device config: %+v", shared)
	}
}
