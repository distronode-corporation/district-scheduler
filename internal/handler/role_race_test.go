package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
)

// These tests interleave a handler with a concurrent transaction by holding a row
// lock on the target: the handler reads the committed state, then its write waits on the
// lock, and the competing transaction commits underneath it. That needs a pool with more
// than one connection, so they run on PostgreSQL only (CI's postgres job).

// An admin removing a member must not remove them if, meanwhile, the member was made
// the workspace owner.
func TestDeleteUser_doesNotRemoveAMemberPromotedToOwnerMeanwhile(t *testing.T) {
	if dbtest.PostgresDSN() == "" {
		t.Skipf("%s is not set; this interleaving needs PostgreSQL", dbtest.DSNEnv)
	}
	h, database, _, ownerID := setupWorkspaceWithDB(t)
	adminKey := "race-admin-key"
	database.Exec(`INSERT INTO users (id,email,name,iana_timezone,is_admin,is_owner) VALUES ('u2','a@example.com','Admin','UTC',1,0)`)
	database.Exec(`INSERT INTO api_keys (id,user_id,name,key_hash,created_at) VALUES ('k2','u2','t',?,'2024-01-01')`, sha256HexForTest(adminKey))
	database.Exec(`INSERT INTO users (id,email,name,iana_timezone,is_admin) VALUES ('u3','m@example.com','Member','UTC',0)`)

	ctx := context.Background()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `UPDATE users SET is_owner = 0 WHERE id = ?`, ownerID); err != nil {
		t.Fatalf("demote: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET is_owner = 1, is_admin = 1 WHERE id = 'u3'`); err != nil {
		t.Fatalf("promote: %v", err)
	}

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := authReq(http.MethodDelete, "/v1/users/u3", "", adminKey)
		req.SetPathValue("id", "u3")
		h.RequireAuth(h.DeleteUser)(rec, req)
	}()
	waitForBlockedWrite(t, database, done, `DELETE FROM users WHERE id = `)
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	<-done

	var n int
	scanRow(t, database.QueryRow(`SELECT COUNT(*) FROM users WHERE id = 'u3'`), &n)
	if n != 1 {
		t.Fatalf("the new owner was deleted (status %d): the workspace has no owner", rec.Code)
	}
	if rec.Code != http.StatusConflict {
		t.Errorf("status %d; want 409 for a delete refused because the member changed", rec.Code)
	}
}

// Transferring ownership to a member who is removed meanwhile must not commit the
// demotion of the current owner: the workspace would be left with no owner.
func TestTransferOwnership_rollsBackWhenTheTargetVanishesMeanwhile(t *testing.T) {
	if dbtest.PostgresDSN() == "" {
		t.Skipf("%s is not set; this interleaving needs PostgreSQL", dbtest.DSNEnv)
	}
	h, database, ownerKey, ownerID := setupWorkspaceWithDB(t)
	database.Exec(`INSERT INTO users (id,email,name,iana_timezone,is_admin) VALUES ('u3','m@example.com','Member','UTC',0)`)

	ctx := context.Background()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = 'u3'`); err != nil {
		t.Fatalf("delete: %v", err)
	}

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := authReq(http.MethodPost, "/v1/users/u3/transfer-ownership", "", ownerKey)
		req.SetPathValue("id", "u3")
		h.RequireAuth(h.TransferOwnership)(rec, req)
	}()
	waitForBlockedWrite(t, database, done, `UPDATE users SET is_owner = 1, is_admin = 1 WHERE id = `)
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	<-done

	var isOwner int
	scanRow(t, database.QueryRow(`SELECT is_owner FROM users WHERE id = ?`, ownerID), &isOwner)
	if isOwner != 1 {
		t.Errorf("owner was demoted although the transfer target is gone (status %d)", rec.Code)
	}
	if rec.Code != http.StatusNotFound {
		t.Errorf("status %d; want 404 for a transfer to a user who no longer exists", rec.Code)
	}
}

// A member archived while ownership is being transferred to them must not become the
// owner: nobody could sign in as them.
func TestTransferOwnership_rollsBackWhenTheTargetIsArchivedMeanwhile(t *testing.T) {
	if dbtest.PostgresDSN() == "" {
		t.Skipf("%s is not set; this interleaving needs PostgreSQL", dbtest.DSNEnv)
	}
	h, database, ownerKey, ownerID := setupWorkspaceWithDB(t)
	database.Exec(`INSERT INTO users (id,email,name,iana_timezone,is_admin) VALUES ('u3','m@example.com','Member','UTC',0)`)

	rec := raceAgainst(t, database,
		[]string{`UPDATE users SET archived_at = '2026-01-01T00:00:00Z' WHERE id = 'u3'`},
		`UPDATE users SET is_owner = 1, is_admin = 1 WHERE id = `,
		func(rec *httptest.ResponseRecorder) {
			req := authReq(http.MethodPost, "/v1/users/u3/transfer-ownership", "", ownerKey)
			req.SetPathValue("id", "u3")
			h.RequireAuth(h.TransferOwnership)(rec, req)
		})

	if rec.Code != http.StatusConflict {
		t.Errorf("status %d; want 409 for a transfer to a member archived meanwhile", rec.Code)
	}
	var callerIsOwner, targetIsOwner int
	scanRow(t, database.QueryRow(`SELECT is_owner FROM users WHERE id = ?`, ownerID), &callerIsOwner)
	scanRow(t, database.QueryRow(`SELECT is_owner FROM users WHERE id = 'u3'`), &targetIsOwner)
	if callerIsOwner != 1 || targetIsOwner != 0 {
		t.Errorf("caller is_owner=%d, archived target is_owner=%d; want 1 and 0", callerIsOwner, targetIsOwner)
	}
}

// Of two transfers at the same time the first stands, and the second is told that the owner has
// changed.
func TestTransferOwnership_conflictsWithOneThatFinishedMeanwhile(t *testing.T) {
	if dbtest.PostgresDSN() == "" {
		t.Skipf("%s is not set; this interleaving needs PostgreSQL", dbtest.DSNEnv)
	}
	h, database, ownerKey, ownerID := setupWorkspaceWithDB(t)
	for _, stmt := range []string{
		`INSERT INTO users (id,email,name,iana_timezone,is_admin) VALUES ('u2','a@example.com','First','UTC',0)`,
		`INSERT INTO users (id,email,name,iana_timezone,is_admin) VALUES ('u3','m@example.com','Second','UTC',0)`,
	} {
		if _, err := database.Exec(stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	rec := raceAgainst(t, database,
		[]string{
			`UPDATE users SET is_owner = 0 WHERE id = '` + ownerID + `'`,
			`UPDATE users SET is_owner = 1, is_admin = 1 WHERE id = 'u2'`,
		},
		`UPDATE users SET is_owner = 0 WHERE id = `,
		func(rec *httptest.ResponseRecorder) {
			req := authReq(http.MethodPost, "/v1/users/u3/transfer-ownership", "", ownerKey)
			req.SetPathValue("id", "u3")
			h.RequireAuth(h.TransferOwnership)(rec, req)
		})

	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "owner has changed") {
		t.Errorf("status %d, body %s; want 409 that says the owner has changed", rec.Code, rec.Body.String())
	}
	var owners, targetIsAdmin int
	scanRow(t, database.QueryRow(`SELECT COUNT(*) FROM users WHERE is_owner = 1 AND id = 'u2'`), &owners)
	scanRow(t, database.QueryRow(`SELECT is_admin + is_owner FROM users WHERE id = 'u3'`), &targetIsAdmin)
	if owners != 1 || targetIsAdmin != 0 {
		t.Errorf("first target is owner=%d, second target has %d roles; want 1 and 0", owners, targetIsAdmin)
	}
}

// The same pair the other way round: a member made owner while being archived stays
// active, and keeps their event types.
func TestArchiveUser_doesNotArchiveAMemberPromotedToOwnerMeanwhile(t *testing.T) {
	if dbtest.PostgresDSN() == "" {
		t.Skipf("%s is not set; this interleaving needs PostgreSQL", dbtest.DSNEnv)
	}
	h, database, ownerKey, ownerID := setupWorkspaceWithDB(t)
	database.Exec(`INSERT INTO users (id,email,name,iana_timezone,is_admin) VALUES ('u3','m@example.com','Member','UTC',0)`)
	database.Exec(`INSERT INTO event_types (id,user_id,slug,name,duration_minutes,is_active) VALUES ('et1','u3','et-slug','E',30,1)`)

	rec := raceAgainst(t, database,
		[]string{
			`UPDATE users SET is_owner = 0 WHERE id = '` + ownerID + `'`,
			`UPDATE users SET is_owner = 1, is_admin = 1 WHERE id = 'u3'`,
		},
		`UPDATE users SET archived_at = `,
		func(rec *httptest.ResponseRecorder) {
			req := authReq(http.MethodPost, "/v1/users/u3/archive", "", ownerKey)
			req.SetPathValue("id", "u3")
			h.RequireAuth(h.ArchiveUser)(rec, req)
		})

	if rec.Code != http.StatusConflict {
		t.Errorf("status %d; want 409 for archiving a member made owner meanwhile", rec.Code)
	}
	var archived, active int
	scanRow(t, database.QueryRow(`SELECT COUNT(*) FROM users WHERE id = 'u3' AND archived_at IS NOT NULL`), &archived)
	scanRow(t, database.QueryRow(`SELECT is_active FROM event_types WHERE id = 'et1'`), &active)
	if archived != 0 || active != 1 {
		t.Errorf("new owner archived=%d, event type is_active=%d; want 0 and 1", archived, active)
	}
}

// Two admins archiving the same member: the second is refused, so archived_by, which says who
// may restore the member, keeps the first one.
func TestArchiveUser_keepsWhoArchivedAMemberMeanwhile(t *testing.T) {
	rec, database, ownerID := archiveRace(t, func(ownerID string) []string {
		return []string{`UPDATE users SET archived_at = '2026-01-01T00:00:00Z', archived_by = '` + ownerID + `' WHERE id = 'u3'`}
	})
	if rec.Code != http.StatusConflict {
		t.Errorf("status %d; want 409 for a member archived meanwhile", rec.Code)
	}
	var at, by string
	scanRow(t, database.QueryRow(`SELECT archived_at, archived_by FROM users WHERE id = 'u3'`), &at, &by)
	if at != "2026-01-01T00:00:00Z" || by != ownerID {
		t.Errorf("archived_at %q by %q; want the first archive, by %q", at, by, ownerID)
	}
}

// Only the owner archives an admin, also when the member became one meanwhile.
func TestArchiveUser_doesNotArchiveAMemberMadeAdminMeanwhile(t *testing.T) {
	rec, database, _ := archiveRace(t, func(string) []string {
		return []string{`UPDATE users SET is_admin = 1 WHERE id = 'u3'`}
	})
	if rec.Code != http.StatusConflict {
		t.Errorf("status %d; want 409 for a member made admin meanwhile", rec.Code)
	}
	var archived int
	scanRow(t, database.QueryRow(`SELECT COUNT(*) FROM users WHERE id = 'u3' AND archived_at IS NOT NULL`), &archived)
	if archived != 0 {
		t.Error("an admin who is not the owner archived another admin")
	}
}

// archiveRace has the admin u2 archive the member u3 while competing commits underneath.
func archiveRace(t *testing.T, competing func(ownerID string) []string) (*httptest.ResponseRecorder, *db.DB, string) {
	t.Helper()
	if dbtest.PostgresDSN() == "" {
		t.Skipf("%s is not set; this interleaving needs PostgreSQL", dbtest.DSNEnv)
	}
	h, database, _, ownerID := setupWorkspaceWithDB(t)
	adminKey := "race-admin-key"
	for _, stmt := range []string{
		`INSERT INTO users (id,email,name,iana_timezone,is_admin,is_owner) VALUES ('u2','a@example.com','Admin','UTC',1,0)`,
		`INSERT INTO api_keys (id,user_id,name,key_hash,created_at) VALUES ('k2','u2','t','` + sha256HexForTest(adminKey) + `','2024-01-01')`,
		`INSERT INTO users (id,email,name,iana_timezone,is_admin) VALUES ('u3','m@example.com','Member','UTC',0)`,
	} {
		if _, err := database.Exec(stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	rec := raceAgainst(t, database, competing(ownerID), `UPDATE users SET archived_at = `,
		func(rec *httptest.ResponseRecorder) {
			req := authReq(http.MethodPost, "/v1/users/u3/archive", "", adminKey)
			req.SetPathValue("id", "u3")
			h.RequireAuth(h.ArchiveUser)(rec, req)
		})
	return rec, database, ownerID
}

// The platform's archive route has the same owner rule, so it has the same race.
func TestPostgres_PlatformMembers_archiveLeavesAMemberPromotedToOwnerMeanwhile(t *testing.T) {
	routes, _, _, platform := memberAPI(t)
	ownerID := provisionTenancy(t, routes, platform, "arch3")
	if _, err := platform.Exec(
		`INSERT INTO users (id, workspace_id, email, name) VALUES ('arch3-m', 'arch3', 'm@arch3.example', 'Member')`); err != nil {
		t.Fatalf("insert member: %v", err)
	}

	rec := raceAgainst(t, platform,
		[]string{
			`UPDATE users SET is_owner = 0 WHERE id = '` + ownerID + `'`,
			`UPDATE users SET is_owner = 1, is_admin = 1 WHERE id = 'arch3-m'`,
		},
		`UPDATE users SET archived_at = `,
		func(rec *httptest.ResponseRecorder) {
			req := httptest.NewRequest(http.MethodPost, "/v1/platform/workspaces/arch3/users/arch3-m/archive", nil)
			req.SetPathValue("id", "arch3")
			req.SetPathValue("uid", "arch3-m")
			req.Header.Set("Authorization", "Bearer "+platformToken)
			routes["archive"](rec, req)
		})

	if rec.Code != http.StatusConflict {
		t.Errorf("status %d; want 409 for archiving a member made owner meanwhile", rec.Code)
	}
	var archived int
	scanRow(t, platform.QueryRow(`SELECT COUNT(*) FROM users WHERE id = 'arch3-m' AND archived_at IS NOT NULL`), &archived)
	if archived != 0 {
		t.Error("the new owner was archived: the workspace has no owner who can sign in")
	}
}

// A member removed or archived meanwhile is not in the workspace any more, which the
// platform's archive route answers with 404, not with the owner's 409.
func TestPostgres_PlatformMembers_archiveOfAMemberGoneMeanwhileIsNotFound(t *testing.T) {
	for name, tc := range map[string]struct {
		competing string
		wantKept  int
	}{
		"removed":  {`DELETE FROM users WHERE id = 'arch4-m'`, 0},
		"archived": {`UPDATE users SET archived_at = '2026-01-01T00:00:00Z' WHERE id = 'arch4-m'`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			routes, _, _, platform := memberAPI(t)
			provisionTenancy(t, routes, platform, "arch4")
			if _, err := platform.Exec(
				`INSERT INTO users (id, workspace_id, email, name) VALUES ('arch4-m', 'arch4', 'm@arch4.example', 'Member')`); err != nil {
				t.Fatalf("insert member: %v", err)
			}

			rec := raceAgainst(t, platform, []string{tc.competing}, `UPDATE users SET archived_at = `,
				func(rec *httptest.ResponseRecorder) {
					req := httptest.NewRequest(http.MethodPost, "/v1/platform/workspaces/arch4/users/arch4-m/archive", nil)
					req.SetPathValue("id", "arch4")
					req.SetPathValue("uid", "arch4-m")
					req.Header.Set("Authorization", "Bearer "+platformToken)
					routes["archive"](rec, req)
				})

			if rec.Code != http.StatusNotFound {
				t.Errorf("status %d, body %s; want 404", rec.Code, rec.Body.String())
			}
			var kept int
			scanRow(t, platform.QueryRow(
				`SELECT COUNT(*) FROM users WHERE id = 'arch4-m' AND archived_at = '2026-01-01T00:00:00Z'`), &kept)
			if kept != tc.wantKept {
				t.Errorf("%d rows with the earlier archive's time; want %d", kept, tc.wantKept)
			}
		})
	}
}

// A hand-off claiming owner on an ownerless workspace must not promote a member who is
// archived meanwhile.
func TestSSOHandoff_doesNotPromoteAMemberArchivedMeanwhile(t *testing.T) {
	if dbtest.PostgresDSN() == "" {
		t.Skipf("%s is not set; this interleaving needs PostgreSQL", dbtest.DSNEnv)
	}
	h, database := newSSOHandler(t)
	claims := ssoClaimSet()
	claims["role"] = "owner"
	if _, err := database.Exec(
		`INSERT INTO users (id,email,name,iana_timezone) VALUES ('u3',?,'Member','UTC')`, claims["sub"]); err != nil {
		t.Fatalf("insert member: %v", err)
	}
	target := "/v1/auth/sso?token=" + ssoToken(t, ssoSecret, claims)

	rec := raceAgainst(t, database,
		[]string{`UPDATE users SET archived_at = '2026-01-01T00:00:00Z' WHERE id = 'u3'`},
		`UPDATE users SET is_owner = 1, is_admin = 1 WHERE workspace_id = `,
		func(rec *httptest.ResponseRecorder) {
			h.SSOHandoff(rec, httptest.NewRequest(http.MethodGet, target, nil))
		})

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status %d; want 401, the answer for an archived member", rec.Code)
	}
	var isOwner int
	scanRow(t, database.QueryRow(`SELECT is_owner FROM users WHERE id = 'u3'`), &isOwner)
	if isOwner != 0 {
		t.Error("an archived member was made the workspace owner")
	}
}

// scanRow fails the test when a row cannot be read: its zero values could look like the
// result the test wants.
func scanRow(t *testing.T, row *db.Row, dest ...any) {
	t.Helper()
	if err := row.Scan(dest...); err != nil {
		t.Fatalf("read the result: %v", err)
	}
}

// raceAgainst runs competing in an open transaction, starts call, waits until its write
// (named by statementPrefix) reaches the held row, then commits underneath it.
func raceAgainst(t *testing.T, database *db.DB, competing []string, statementPrefix string, call func(*httptest.ResponseRecorder)) *httptest.ResponseRecorder {
	t.Helper()
	tx, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback() //nolint:errcheck
	for _, stmt := range competing {
		if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("competing write: %v", err)
		}
	}

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		call(rec)
	}()
	waitForBlockedWrite(t, database, done, statementPrefix)
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	<-done
	return rec
}

// waitForBlockedWrite returns once a backend is running the handler's contested write,
// named by the start of its statement text. A backend waiting on the held row lock is
// also `active`, so this covers both "about to block" and "blocked". Every test has its own
// schema in one database, so only a backend with a lock in this schema counts: another
// package may run the same statement at that moment. It fails the test if
// the handler finishes first, or if the write is never seen in 30s: either way the
// interleaving under test was not reached, and the assertions after the commit would
// pass on ordinary precondition checks alone.
func waitForBlockedWrite(t *testing.T, database *db.DB, done <-chan struct{}, statementPrefix string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatal("the handler finished before its write reached the held row, so the race was not exercised")
		default:
		}
		var running int
		if err := database.QueryRow(`
			SELECT COUNT(*) FROM pg_stat_activity a
			WHERE a.datname = current_database() AND a.state = 'active' AND a.query LIKE ?
			AND EXISTS (SELECT 1 FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
				WHERE l.pid = a.pid AND c.relnamespace = current_schema()::text::regnamespace)`,
			statementPrefix+"%").Scan(&running); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if running > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("in 30s no backend ran %q, so the race was not exercised", statementPrefix)
}
