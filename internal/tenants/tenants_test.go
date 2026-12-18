package tenants

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/murongg/SubLane/internal/storage"
)

func TestCreateCapsOwnedWorkspacesAtTen(t *testing.T) {
	ctx := context.Background()
	connection, err := storage.Open(ctx, filepath.Join(t.TempDir(), "synthetic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.ExecContext(ctx, "INSERT INTO users(id,username,role,password_hash,enabled,created_at) VALUES(2,'synthetic-owner','member','synthetic-hash',1,1)"); err != nil {
		t.Fatal(err)
	}
	service := New(connection)
	for i := 0; i < 10; i++ {
		if _, err := service.Create(ctx, 2, "Workspace "+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := service.List(ctx, 2)
	if err != nil || len(listed) != 10 {
		t.Fatalf("owned workspaces: count=%d err=%v", len(listed), err)
	}
	if _, err := service.Create(ctx, 2, "Eleventh workspace"); !errors.Is(err, ErrWorkspaceLimit) {
		t.Fatalf("eleventh workspace should be rejected: %v", err)
	}
}

func TestMembershipIsScopedToTenant(t *testing.T) {
	ctx := context.Background()
	connection, err := storage.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for _, id := range []int64{2, 3} {
		_, err = connection.ExecContext(ctx,
			"INSERT INTO users(id,username,role,password_hash,enabled,created_at) VALUES(?,?,'member','synthetic-hash',1,1)",
			id, "member-"+strconv.FormatInt(id, 10))
		if err != nil {
			t.Fatal(err)
		}
	}
	service := New(connection)
	if _, err := service.Create(ctx, 2, "Bad\nname"); err != ErrInput {
		t.Fatalf("control character accepted in workspace name: %v", err)
	}
	if _, err := service.Create(ctx, 3, "这是一个长度合理的中文工作空间名称示例示例示例"); err != nil {
		t.Fatalf("valid non-ASCII workspace name rejected: %v", err)
	}
	alpha, err := service.Create(ctx, 2, "Alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := service.Create(ctx, 3, "Beta")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.AddMember(ctx, 2, alpha.ID, 3, RoleMember); err != nil {
		t.Fatal(err)
	}
	if err := service.AddMember(ctx, 2, alpha.ID, 2, RoleMember); err != ErrForbidden {
		t.Fatalf("owner membership was changed through AddMember: %v", err)
	}
	if err := service.AddMember(ctx, 2, beta.ID, 2, RoleMember); err != ErrForbidden {
		t.Fatalf("non-member actor added a member across tenants: %v", err)
	}
	listed, err := service.List(ctx, 2)
	if err != nil || len(listed) != 1 || listed[0].ID != alpha.ID {
		t.Fatalf("workspace list leaked another tenant: %+v, %v", listed, err)
	}

	checks := []struct {
		tenant int64
		user   int64
		role   Role
		ok     bool
	}{
		{alpha.ID, 2, RoleOwner, true},
		{alpha.ID, 3, RoleMember, true},
		{beta.ID, 3, RoleOwner, true},
		{beta.ID, 2, "", false},
	}
	for _, check := range checks {
		member, ok, err := service.Membership(ctx, check.tenant, check.user)
		if err != nil {
			t.Fatal(err)
		}
		if ok != check.ok || member.Role != check.role {
			t.Fatalf("membership tenant=%d user=%d: got (%+v, %v), want (%q, %v)", check.tenant, check.user, member, ok, check.role, check.ok)
		}
	}
	if err := service.Suspend(ctx, alpha.ID); err != nil {
		t.Fatal(err)
	}
	_, ok, err := service.Membership(ctx, alpha.ID, 3)
	if err != nil || ok {
		t.Fatalf("suspended tenant should deny membership: ok=%v err=%v", ok, err)
	}
	_, ok, err = service.Membership(ctx, beta.ID, 3)
	if err != nil || !ok {
		t.Fatalf("suspending another tenant affected beta: ok=%v err=%v", ok, err)
	}
}

func TestMemberListIncludesOwnerWithoutAllowingOwnerChanges(t *testing.T) {
	ctx := context.Background()
	connection, err := storage.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for _, id := range []int64{2, 3} {
		if _, err := connection.ExecContext(ctx,
			"INSERT INTO users(id,username,role,password_hash,enabled,created_at) VALUES(?,?,'member','synthetic-hash',1,1)",
			id, "synthetic-"+strconv.FormatInt(id, 10)); err != nil {
			t.Fatal(err)
		}
	}
	service := New(connection)
	workspace, err := service.Create(ctx, 2, "Synthetic workspace")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.AddMember(ctx, 2, workspace.ID, 3, RoleMember); err != nil {
		t.Fatal(err)
	}
	page, err := service.ListMembers(ctx, workspace.ID, 0)
	if err != nil || len(page.Members) != 2 || page.Total != 2 || page.Members[0].ID != 3 || page.Members[1].ID != 2 || page.Members[1].Role != RoleOwner {
		t.Fatalf("workspace roster omitted owner: %+v, %v", page, err)
	}
	if _, err := service.SetMemberEnabled(ctx, 2, workspace.ID, 2, false); err != ErrNotFound {
		t.Fatalf("owner status changed from roster: %v", err)
	}
	if _, err := service.SetMemberRole(ctx, 2, workspace.ID, 3, RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetMemberRole(ctx, 3, workspace.ID, 2, RoleMember); err != ErrForbidden {
		t.Fatalf("owner role changed from roster: %v", err)
	}
}

func TestRenameAndDeleteWorkspaceCascade(t *testing.T) {
	ctx := context.Background()
	connection, err := storage.Open(ctx, filepath.Join(t.TempDir(), "cascade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for _, u := range []struct {
		id   int64
		name string
		role string
	}{{1, "owner1", "admin"}, {2, "owner2", "member"}, {3, "admin3", "member"}, {4, "member4", "member"}} {
		if _, err := connection.ExecContext(ctx,
			"INSERT INTO users(id,username,role,password_hash,enabled,created_at) VALUES(?,?,?,'hash',1,1)",
			u.id, u.name, u.role); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := connection.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := CreateInitial(ctx, tx, 1, 1, "Default Studio"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	service := New(connection)
	ws, err := service.Create(ctx, 2, "Extra Workspace")
	if err != nil {
		t.Fatal(err)
	}
	if !ws.CanManage || !ws.CanDelete || ws.Role != RoleOwner {
		t.Fatalf("unexpected created workspace flags: %+v", ws)
	}
	if err := service.AddMember(ctx, 2, ws.ID, 3, RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := service.AddMember(ctx, 2, ws.ID, 4, RoleMember); err != nil {
		t.Fatal(err)
	}

	// Member cannot rename; admin and owner can rename (including workspace 1).
	if _, err := service.Rename(ctx, 4, ws.ID, "Member Rename"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("member rename should fail with ErrForbidden, got %v", err)
	}
	if _, err := service.Rename(ctx, 3, ws.ID, "Renamed by Admin"); err != nil {
		t.Fatalf("admin rename failed: %v", err)
	}
	renamed, err := service.Rename(ctx, 2, ws.ID, "Renamed by Owner")
	if err != nil || renamed.Name != "Renamed by Owner" || !renamed.CanDelete {
		t.Fatalf("owner rename unexpected result: %+v err=%v", renamed, err)
	}
	defaultRenamed, err := service.Rename(ctx, 1, 1, "Primary Workspace")
	if err != nil || defaultRenamed.Name != "Primary Workspace" || defaultRenamed.CanDelete {
		t.Fatalf("default workspace rename unexpected: %+v err=%v", defaultRenamed, err)
	}

	// Default workspace 1 can never be deleted.
	if _, err := service.Delete(ctx, 1, 1); !errors.Is(err, ErrDefaultWorkspace) {
		t.Fatalf("deleting workspace 1 should return ErrDefaultWorkspace, got %v", err)
	}
	// Non-owner (even workspace admin) cannot delete.
	if _, err := service.Delete(ctx, 3, ws.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("admin delete should return ErrForbidden, got %v", err)
	}

	// Populate child rows across dependent tables to exercise every FK constraint.
	tokenHash := make([]byte, 32)
	tokenHash[0] = 1
	stmts := []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO proxies(id,tenant_id,name,address,created_at,updated_at) VALUES('prx-del',?,'TW',X'01',1,1)", []any{ws.ID}},
		{"INSERT INTO accounts(id,tenant_id,provider,name,account_id,email,plan,status,credential,proxy_id,created_at,updated_at) VALUES('acc-del',?,'claude','c1','cid','e@x.com','pro','ready',X'01','prx-del',1,1)", []any{ws.ID}},
		{"INSERT INTO account_groups(id,tenant_id,name,created_at,updated_at) VALUES(50,?,'Pool',1,1)", []any{ws.ID}},
		{"INSERT INTO group_accounts(group_id,account_id) VALUES(50,'acc-del')", nil},
		{"INSERT INTO api_keys(id,user_id,group_id,name,prefix,token_hash,created_at) VALUES(70,2,50,'k1','sl_1234',?,1)", []any{tokenHash}},
		{"INSERT INTO allocation_schemes(id,group_id,name,enabled,created_at) VALUES(80,50,'Plan',1,1)", nil},
		{"INSERT INTO allocation_revisions(id,scheme_id,effective_at,accounting_anchor_at,config) VALUES(81,80,1,1,'{}')", nil},
		{"INSERT INTO allocation_keys(key_id,scheme_id) VALUES(70,80)", nil},
		{"INSERT INTO allocation_entries(request_id,scheme_id,revision_id,user_id,account_id,model,mode,window_start,reset_at,started_at,state,cost) VALUES('req-1',80,81,2,'acc-del','claude-sonnet-4','amount',1,100,1,'settled',100)", nil},
		{"INSERT INTO usage_daily(day,user_id,group_id,provider,model,requests,key_id) VALUES(86400,2,50,'claude','claude-sonnet-4',1,70)", nil},
		{"INSERT INTO usage_hourly(tenant_id,hour,user_id,requests,input_tokens,output_tokens,input_reported,output_reported,key_id) VALUES(?,3600,2,1,10,5,1,1,70)", []any{ws.ID}},
		{"INSERT INTO usage_minutes(tenant_id,minute,user_id,group_id,provider,model,requests,key_id) VALUES(?,60,2,50,'claude','claude-sonnet-4',1,70)", []any{ws.ID}},
		{"INSERT INTO request_records(user_id,key_id,group_id,transport,operation,started_at,duration_ms,outcome) VALUES(2,70,50,'http','messages',100,10,'success')", nil},
		{"INSERT INTO audit_events(tenant_id,actor_id,actor_name,actor_role,source,action,resource,resource_id,outcome,created_at) VALUES(?,2,'owner2','admin','user','account.create','account','acc-del','success',1)", []any{ws.ID}},
		{"INSERT INTO settings(key,value) VALUES('claude.antiban.tenant.' || ?,'{}')", []any{ws.ID}},
		{"INSERT INTO settings(key,value) VALUES('proxy.ai_exits.tenant.' || ?,'{}')", []any{ws.ID}},
	}
	for _, st := range stmts {
		if _, err := connection.ExecContext(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed %q failed: %v", st.sql, err)
		}
	}

	proxyIDs, err := service.Delete(ctx, 2, ws.ID)
	if err != nil {
		t.Fatalf("owner delete failed: %v", err)
	}
	if len(proxyIDs) != 1 || proxyIDs[0] != "prx-del" {
		t.Fatalf("expected deleted proxy ID [prx-del], got %v", proxyIDs)
	}
	if _, err := service.Delete(ctx, 2, ws.ID); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Fatalf("second delete should return ErrWorkspaceNotFound, got %v", err)
	}
	// Verify default workspace 1 is intact.
	list1, err := service.List(ctx, 1)
	if err != nil || len(list1) != 1 || list1[0].Name != "Primary Workspace" {
		t.Fatalf("workspace 1 damaged after deleting workspace %d: %+v err=%v", ws.ID, list1, err)
	}
}

func TestPeerAdminCannotDemoteAnotherAdmin(t *testing.T) {
	ctx := context.Background()
	connection, err := storage.Open(ctx, filepath.Join(t.TempDir(), "peer-admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for _, id := range []int64{2, 3, 4} {
		if _, err := connection.ExecContext(ctx,
			"INSERT INTO users(id,username,role,password_hash,enabled,created_at) VALUES(?,?,'member','synthetic-hash',1,1)",
			id, "user-"+strconv.FormatInt(id, 10)); err != nil {
			t.Fatal(err)
		}
	}
	service := New(connection)
	ws, err := service.Create(ctx, 2, "Team")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.AddMember(ctx, 2, ws.ID, 3, RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := service.AddMember(ctx, 2, ws.ID, 4, RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetMemberRole(ctx, 3, ws.ID, 4, RoleMember); !errors.Is(err, ErrForbidden) {
		t.Fatalf("peer admin demoted another admin via SetMemberRole: %v", err)
	}
	if err := service.AddMember(ctx, 3, ws.ID, 4, RoleMember); !errors.Is(err, ErrForbidden) {
		t.Fatalf("peer admin demoted another admin via AddMember: %v", err)
	}
	// Owner can still demote an admin.
	if _, err := service.SetMemberRole(ctx, 2, ws.ID, 4, RoleMember); err != nil {
		t.Fatalf("owner should be able to demote admin: %v", err)
	}
}
