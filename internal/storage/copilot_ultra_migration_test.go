package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestMigration042PreservesForkAccountColumnsAndAllowsCopilotAndUltra(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")

	// Seed a database migrated up through 041_perf_indexes.sql with populated fork columns.
	rawDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (name TEXT PRIMARY KEY NOT NULL, applied_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "042_copilot_google_ultra.sql" {
			continue
		}
		if err := apply(ctx, rawDB, entry.Name()); err != nil {
			t.Fatalf("apply %s: %v", entry.Name(), err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO users(id,username,role,password_hash,enabled,created_at) VALUES(1,'owner','admin','hash',1,1);
		INSERT INTO tenants(id,name,owner_user_id,created_at) VALUES(1,'Default',1,1);
		INSERT INTO accounts(id,provider,name,account_id,email,plan,enabled,status,credential,expires_at,created_at,updated_at,tenant_id,client_profile,fingerprint_mode,fingerprint_seed,tls_fingerprint)
		VALUES('acc-claude','claude','Claude Main','acct-1','c@example.test','max',1,'ready',X'01',100,1,1,1,'{"source":"manual","os":"macOS"}','device','11111111-1111-4111-8111-111111111111',1);
	`); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Open runs 042_copilot_google_ultra.sql over the existing fork database.
	upgraded, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open upgrade failed: %v", err)
	}
	defer upgraded.Close()

	var profile, mode, seed string
	var tls int
	if err := upgraded.QueryRowContext(ctx, `SELECT client_profile, fingerprint_mode, fingerprint_seed, tls_fingerprint FROM accounts WHERE id='acc-claude'`).Scan(&profile, &mode, &seed, &tls); err != nil {
		t.Fatalf("fork columns lost after 042 migration: %v", err)
	}
	if profile != `{"source":"manual","os":"macOS"}` || mode != "device" || seed != "11111111-1111-4111-8111-111111111111" || tls != 1 {
		t.Fatalf("fork column values mutated: profile=%q mode=%q seed=%q tls=%d", profile, mode, seed, tls)
	}

	// Both copilot and google-ultra must now be accepted by the provider CHECK constraint.
	for _, provider := range []string{"copilot", "google-ultra"} {
		if _, err := upgraded.ExecContext(ctx, `
			INSERT INTO accounts(id,provider,name,account_id,enabled,status,credential,created_at,updated_at,tenant_id)
			VALUES(?,?,?,'sub-1',1,'ready',X'02',1,1,1)
		`, "acc-"+provider, provider, provider); err != nil {
			t.Fatalf("provider %s rejected after 042 migration: %v", provider, err)
		}
	}
}
