package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/calnode/calnode/internal/db"
)

// A payment and its refund job that are saved together while an export is running are both
// in the document or both missing. The export is held between bookings and jobs by a lock
// on notes, which it reads after the one and before the other.
func TestExportWorkspace_readsOneSnapshot(t *testing.T) {
	p := newRefundPlatform(t)
	p.mux.HandleFunc("POST /v1/platform/workspaces/{id}/export", p.h.Platform((*Handler).ExportWorkspace))
	p.booking(t, "bk", "cancelled", "pending", "")

	blocker := p.begin(t)
	defer blocker.Rollback() //nolint:errcheck
	txExec(t, blocker, `LOCK TABLE notes IN ACCESS EXCLUSIVE MODE`)

	rec, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/v1/platform/workspaces/acme/export", nil)
		req.Header.Set("Authorization", "Bearer "+refundPlatformToken)
		p.mux.ServeHTTP(rec, req)
	}()
	waitForLockWait(t, p.platform, done, "FROM notes")

	write := p.begin(t)
	txExec(t, write, `UPDATE bookings SET payment_status = 'paid', stripe_payment_intent_id = 'pi_1' WHERE id = 'bk'`)
	txExec(t, write, `INSERT INTO jobs (id, workspace_id, type, payload, run_at, status, attempts, max_attempts)
		VALUES ('stripe.refund:bk', 'acme', 'stripe.refund', '{"booking_id":"bk"}', '2020-01-01T00:00:00Z', 'pending', 0, 10)`)
	if err := write.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	<-done
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d %s", rec.Code, rec.Body.String())
	}
	var doc workspaceExport
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	var payment any
	for _, table := range doc.Tables {
		if table.Table == "bookings" {
			payment = table.Rows[0]["payment_status"]
		}
	}
	if payment != "pending" || doc.RowCounts["jobs"] != 0 {
		t.Errorf("export has payment_status %v and %d jobs; want pending and none, as when it started",
			payment, doc.RowCounts["jobs"])
	}
}

// The same on SQLite: a second connection commits between two tables of one export.
func TestExport_readsOneSnapshotOnSQLite(t *testing.T) {
	ctx := context.Background()
	url := "sqlite://" + filepath.Join(t.TempDir(), "export.db")
	open := func() *db.DB {
		d, err := db.OpenDB(url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		return d
	}
	database := open()
	if err := database.Migrate(); err != nil {
		t.Fatal(err)
	}
	mustExec(t, database, `INSERT INTO users (id, email, name, iana_timezone) VALUES ('host', 'h@example.com', 'H', 'UTC')`)
	mustExec(t, database, `INSERT INTO event_types (id, user_id, slug, name, duration_minutes) VALUES ('et', 'host', 'et', 'E', 30)`)
	mustExec(t, database, `INSERT INTO bookings (id, event_type_id, host_id, start_at, end_at, status, payment_status)
		VALUES ('bk', 'et', 'host', '2099-01-01T10:00:00Z', '2099-01-01T10:30:00Z', 'cancelled', 'pending')`)

	h := New(database, slog.New(slog.DiscardHandler))
	tx, err := h.beginExport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	bookings, err := exportTable(ctx, tx, "bookings", "default")
	if err != nil || len(bookings) != 1 {
		t.Fatalf("bookings = %v, %v; want one", bookings, err)
	}
	mustExec(t, open(), `INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
		VALUES ('stripe.refund:bk', 'stripe.refund', '{}', '2020-01-01T00:00:00Z', 'pending', 0, 10)`)
	if jobs, err := exportTable(ctx, tx, "jobs", "default"); err != nil || len(jobs) != 0 {
		t.Errorf("jobs = %v, %v; want none: the write came after the export began", jobs, err)
	}
}
