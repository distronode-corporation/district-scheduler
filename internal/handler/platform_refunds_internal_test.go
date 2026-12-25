package handler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
)

const refundPlatformToken = "refund-platform-token"

// refundPlatform is a multi-tenant instance with one workspace, "acme", holding one event
// type, and "other", holding nothing but itself. PostgreSQL only, like every platform test.
type refundPlatform struct {
	h        *Handler
	platform *db.DB
	mux      *http.ServeMux
	log      *bytes.Buffer
}

func newRefundPlatform(t *testing.T) *refundPlatform {
	t.Helper()
	app, platform := dbtest.RequireTenantPair(t)
	p := &refundPlatform{platform: platform, mux: http.NewServeMux(), log: &bytes.Buffer{}}
	p.h = New(app, slog.New(slog.NewJSONHandler(p.log, nil)))
	p.h.SetMultiTenant(true)
	p.h.SetPlatformToken(refundPlatformToken)
	p.mux.HandleFunc("DELETE /v1/platform/workspaces/{id}", p.h.Platform((*Handler).DeleteWorkspace))
	p.mux.HandleFunc("POST /v1/platform/workspaces/{id}/refunds/{bookingId}/retry", p.h.Platform((*Handler).RetryRefund))
	p.mux.HandleFunc("POST /v1/platform/workspaces/{id}/refunds/{bookingId}/returned", p.h.Platform((*Handler).ReturnRefund))
	for _, ws := range []string{"acme", "other"} {
		p.exec(t, `INSERT INTO workspaces (id, slug, public_host) VALUES (?, ?, ?)`, ws, ws, ws+".example")
	}
	p.exec(t, `INSERT INTO users (id, workspace_id, email, name, iana_timezone) VALUES ('host', 'acme', 'h@acme.example', 'H', 'UTC')`)
	p.exec(t, `INSERT INTO api_keys (id, workspace_id, user_id, name, key_hash, created_at) VALUES ('key', 'acme', 'host', 'k', 'x', '2024-01-01')`)
	p.exec(t, `INSERT INTO event_types (id, workspace_id, user_id, slug, name, duration_minutes) VALUES ('et', 'acme', 'host', 'et', 'E', 30)`)
	return p
}

func (p *refundPlatform) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := p.platform.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

const insertRefundBooking = `INSERT INTO bookings (id, workspace_id, event_type_id, host_id, start_at, end_at, status,
	payment_status, stripe_payment_intent_id, amount_paid_cents, amount_paid_currency, created_at, updated_at)
	VALUES (?, 'acme', 'et', 'host', ?, ?, ?, ?, ?, 5000, 'usd', '2020-01-01T00:00:00Z', '2020-01-01T00:00:00Z')`

func refundBookingArgs(id, status, paymentStatus, intent string) []any {
	return []any{id, "2020-02-01T10:00:00Z/" + id, "2020-02-01T10:30:00Z", status, paymentStatus, intent}
}

func (p *refundPlatform) booking(t *testing.T, id, status, paymentStatus, intent string) {
	t.Helper()
	p.exec(t, insertRefundBooking, refundBookingArgs(id, status, paymentStatus, intent)...)
}

// clear empties the workspace for the next case of a table.
func (p *refundPlatform) clear(t *testing.T) {
	t.Helper()
	p.exec(t, `DELETE FROM jobs`)
	p.exec(t, `DELETE FROM bookings`)
}

func (p *refundPlatform) job(t *testing.T, bookingID, status string, attempts int, lastError string) {
	t.Helper()
	p.exec(t, `INSERT INTO jobs (id, workspace_id, type, payload, run_at, status, attempts, max_attempts, last_error, finished_at, locked_until)
		VALUES (?, 'acme', 'stripe.refund', ?, '2020-01-01T00:00:00Z', ?, ?, 10, ?, '2020-01-01T00:00:00Z', '2020-01-01T00:00:00Z')`,
		"stripe.refund:"+bookingID, `{"booking_id":"`+bookingID+`"}`, status, attempts, lastError)
}

func (p *refundPlatform) do(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/v1/platform/workspaces/"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+refundPlatformToken)
	rec := httptest.NewRecorder()
	p.mux.ServeHTTP(rec, req)
	return rec
}

func (p *refundPlatform) paymentStatus(t *testing.T, id string) string {
	t.Helper()
	var s string
	if err := p.platform.QueryRow(`SELECT payment_status FROM bookings WHERE id = ?`, id).Scan(&s); err != nil {
		t.Fatalf("read booking %s: %v", id, err)
	}
	return s
}

func (p *refundPlatform) count(t *testing.T, query string) int {
	t.Helper()
	var n int
	if err := p.platform.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

type refundRefusal struct {
	Error   string           `json:"error"`
	Message string           `json:"message"`
	Count   int              `json:"count"`
	Refunds []map[string]any `json:"refunds"`
}

func decodeRefusal(t *testing.T, rec *httptest.ResponseRecorder) refundRefusal {
	t.Helper()
	var out refundRefusal
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

// Every state a refund can be in keeps the workspace, and is named in the refusal.
func TestDeleteWorkspace_refusedWhileARefundIsUnfinished(t *testing.T) {
	const secretish = `stripe: POST /v1/refunds returned 401: Invalid API Key provided: sk_live_****abcd for ch_123`
	cases := []struct {
		name, paymentStatus, job string
		attempts                 int
		rawError                 string
		state, lastError         string
	}{
		{"never queued", "paid", "", 0, "", "not_queued", ""},
		{"claimed, never queued", "refunding", "", 0, "", "not_queued", ""},
		{"job finished without refunding", "paid", "done", 1, "", "not_queued", ""},
		{"queued", "refunding", "pending", 0, "", "waiting", ""},
		{"to be retried", "paid", "pending", 3, "stripe: request: Post https://api.stripe.com: EOF", "retrying", "Stripe could not be reached"},
		{"running", "refunding", "running", 1, "recovered after crash", "retrying", "the attempt was interrupted"},
		{"failed for good", "paid", "failed", 10, secretish, "failed", "Stripe returned HTTP 401"},
		{"failed, payments off", "paid", "failed", 10, "stripe refund: payments not configured", "failed", "payments are not configured"},
		{"failed, unknown error", "refunding", "failed", 10, `pq: secret detail`, "failed", "see the server log"},
	}
	p := newRefundPlatform(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p.clear(t)
			p.booking(t, "bk", "cancelled", tc.paymentStatus, "pi_1")
			if tc.job != "" {
				p.job(t, "bk", tc.job, tc.attempts, tc.rawError)
			}
			rec := p.do(http.MethodDelete, "acme", "")
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d; want 409 — %s", rec.Code, rec.Body.String())
			}
			out := decodeRefusal(t, rec)
			if out.Error != "unfinished_refunds" || out.Message == "" || out.Count != 1 || len(out.Refunds) != 1 {
				t.Fatalf("refusal = %+v", out)
			}
			want := map[string]any{"booking_id": "bk", "amount_paid_cents": 5000.0, "amount_paid_currency": "usd", "state": tc.state}
			if tc.lastError != "" {
				want["last_error"] = tc.lastError
			}
			if got, w := fmt.Sprint(out.Refunds[0]), fmt.Sprint(want); got != w {
				t.Errorf("refund = %s; want exactly %s", got, w)
			}
			if n := p.count(t, `SELECT COUNT(*) FROM bookings WHERE id = 'bk'`); n != 1 {
				t.Error("the refused delete removed the booking")
			}
		})
	}
}

// What is not owed back does not keep the workspace, and another workspace's refund does
// not either.
func TestDeleteWorkspace_allowedWithNothingOwed(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "paid-and-on", "confirmed", "paid", "pi_1")
	p.booking(t, "refunded", "cancelled", "refunded", "pi_2")
	p.job(t, "refunded", "failed", 10, "stripe: request: EOF")
	p.booking(t, "free", "cancelled", "none", "")
	p.booking(t, "open-checkout", "confirmed", "pending", "")
	p.booking(t, "released-hold", "cancelled", "pending", "")
	p.booking(t, "no-intent", "cancelled", "paid", "")

	if rec := p.do(http.MethodDelete, "nope", ""); rec.Code != http.StatusNotFound {
		t.Errorf("unknown workspace: %d; want 404", rec.Code)
	}
	rec := p.do(http.MethodDelete, "acme", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"recording_object_keys":[]}` {
		t.Fatalf("delete = %d %q; want 200 and no recording keys", rec.Code, rec.Body.String())
	}
	if n := p.count(t, `SELECT (SELECT COUNT(*) FROM bookings) + (SELECT COUNT(*) FROM jobs)`); n != 0 {
		t.Errorf("%d rows survive the cascade", n)
	}
}

func TestDeleteWorkspace_anotherWorkspacesRefundDoesNotBlock(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	if rec := p.do(http.MethodDelete, "other", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete other = %d — %s; want 200", rec.Code, rec.Body.String())
	}
}

func TestDeleteWorkspace_refusalListIsBounded(t *testing.T) {
	p := newRefundPlatform(t)
	for i := range unfinishedRefundListLimit + 3 {
		p.booking(t, fmt.Sprintf("bk-%03d", i), "cancelled", "paid", "pi")
	}
	out := decodeRefusal(t, p.do(http.MethodDelete, "acme", ""))
	if out.Count != unfinishedRefundListLimit+3 || len(out.Refunds) != unfinishedRefundListLimit {
		t.Errorf("count %d, listed %d; want %d and %d", out.Count, len(out.Refunds), unfinishedRefundListLimit+3, unfinishedRefundListLimit)
	}
	if out.Refunds[0]["booking_id"] != "bk-000" {
		t.Errorf("first listed = %v; want a stable order", out.Refunds[0]["booking_id"])
	}
}

// waitForLockWait returns once a backend waits for a lock in a statement containing
// fragment, and fails if done closes first: then nothing was interleaved.
func waitForLockWait(t *testing.T, database *db.DB, done <-chan struct{}, fragment string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("finished without waiting for a lock in %q", fragment)
		default:
		}
		var n int
		if err := database.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND wait_event_type = 'Lock' AND query LIKE ?`, "%"+fragment+"%").Scan(&n); err != nil {
			t.Fatalf("pg_stat_activity: %v", err)
		}
		if n > 0 {
			return
		}
	}
	t.Fatalf("no backend waited for a lock in %q within 30s", fragment)
}

func (p *refundPlatform) deleteAsync() (*httptest.ResponseRecorder, <-chan struct{}) {
	rec, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodDelete, "/v1/platform/workspaces/acme", nil)
		req.Header.Set("Authorization", "Bearer "+refundPlatformToken)
		p.mux.ServeHTTP(rec, req)
	}()
	return rec, done
}

func (p *refundPlatform) begin(t *testing.T) *db.Tx {
	t.Helper()
	tx, err := p.platform.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() }) //nolint:errcheck
	return tx
}

func txExec(t *testing.T, tx *db.Tx, query string, args ...any) {
	t.Helper()
	if _, err := tx.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// The change is in flight when the delete arrives: the delete waits for it and then sees
// it. The refund-claim case also inserts its job while the delete waits, which deadlocks
// if the delete holds the workspaces row already.
func TestDeleteWorkspace_seesARefundCommittedWhileItWaited(t *testing.T) {
	cases := []struct {
		name          string
		seed          bool
		before, after string
		waits         string
	}{
		{"a cancel", true, `UPDATE bookings SET status = 'cancelled' WHERE id = 'bk'`, ``, "FROM bookings WHERE workspace_id"},
		{"a cancel that claims its refund", true,
			`UPDATE bookings SET status = 'cancelled', payment_status = 'refunding' WHERE id = 'bk'`,
			`INSERT INTO jobs (id, workspace_id, type, payload, run_at, status) VALUES ('stripe.refund:bk', 'acme', 'stripe.refund', '{}', '2099-01-01T00:00:00Z', 'pending')`,
			"FROM bookings WHERE workspace_id"},
		{"a new booking", false, ``, ``, "FROM workspaces WHERE id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newRefundPlatform(t)
			if tc.seed {
				p.booking(t, "bk", "confirmed", "paid", "pi_1")
			}
			tx := p.begin(t)
			if tc.seed {
				txExec(t, tx, tc.before)
			} else {
				txExec(t, tx, insertRefundBooking, refundBookingArgs("bk", "cancelled", "paid", "pi_1")...)
			}
			rec, done := p.deleteAsync()
			waitForLockWait(t, p.platform, done, tc.waits)
			if tc.after != "" {
				txExec(t, tx, tc.after)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			<-done
			if rec.Code != http.StatusConflict {
				t.Fatalf("delete = %d — %s; want 409", rec.Code, rec.Body.String())
			}
			if got := p.count(t, `SELECT COUNT(*) FROM bookings WHERE id = 'bk'`); got != 1 {
				t.Fatal("the booking was deleted while its refund was owed")
			}
		})
	}
}

// The delete is past its check when the cancel arrives. Holding a row of api_keys stops
// the cascade before it reaches bookings (it runs in constraint order, api_keys first), so
// only the locks taken for the check can be what the cancel waits for. "inserted
// meanwhile" is a booking committed after the first pass over bookings.
func TestDeleteWorkspace_noCancelBetweenTheCheckAndTheDelete(t *testing.T) {
	for _, name := range []string{"existing booking", "inserted meanwhile"} {
		t.Run(name, func(t *testing.T) {
			p := newRefundPlatform(t)
			hold := p.begin(t)
			txExec(t, hold, `SELECT 1 FROM api_keys WHERE id = 'key' FOR UPDATE`)

			var rec *httptest.ResponseRecorder
			var deleted <-chan struct{}
			if name == "existing booking" {
				p.booking(t, "bk", "confirmed", "paid", "pi_1")
				rec, deleted = p.deleteAsync()
			} else {
				insert := p.begin(t)
				txExec(t, insert, insertRefundBooking, refundBookingArgs("bk", "confirmed", "paid", "pi_1")...)
				rec, deleted = p.deleteAsync()
				waitForLockWait(t, p.platform, deleted, "FROM workspaces WHERE id")
				if err := insert.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			waitForLockWait(t, p.platform, deleted, "DELETE FROM workspaces")

			var cancelled int64
			cancelDone := make(chan struct{})
			go func() {
				defer close(cancelDone)
				res, err := p.platform.Exec(`UPDATE bookings SET status = 'cancelled', payment_status = 'refunding' WHERE id = 'bk'`)
				if err != nil {
					t.Errorf("cancel: %v", err)
					return
				}
				cancelled, _ = res.RowsAffected()
			}()
			waitForLockWait(t, p.platform, cancelDone, "UPDATE bookings SET status = 'cancelled'")
			if err := hold.Rollback(); err != nil {
				t.Fatal(err)
			}
			<-deleted
			<-cancelDone
			if rec.Code != http.StatusOK || cancelled != 0 {
				t.Fatalf("delete = %d, cancelled rows = %d; want 200 and 0", rec.Code, cancelled)
			}
		})
	}
}

// A booking is made after the delete's first pass, and its payment arrives before the
// second: the payment holds the booking and needs the workspace to queue its refund, the
// delete holds the workspace. The delete gives way. deadlock_timeout makes the payment the
// one PostgreSQL would end if both waited.
func TestDeleteWorkspace_givesWayToAPaymentForANewBooking(t *testing.T) {
	p := newRefundPlatform(t)
	var maySet bool
	if err := p.platform.QueryRowContext(context.Background(),
		`SELECT has_parameter_privilege('deadlock_timeout', 'SET')`).Scan(&maySet); err != nil {
		t.Fatal(err)
	}
	if !maySet {
		t.Skip("SKIP: the platform role may not set deadlock_timeout, which this interleaving needs")
	}
	hold := p.begin(t)
	txExec(t, hold, `SELECT 1 FROM workspaces WHERE id = 'acme' FOR KEY SHARE`)
	rec, done := p.deleteAsync()
	waitForLockWait(t, p.platform, done, "FROM workspaces WHERE id")

	p.booking(t, "bk", "cancelled", "pending", "")
	payment := p.begin(t)
	txExec(t, payment, `SET LOCAL deadlock_timeout = '10ms'`)
	txExec(t, payment, `UPDATE bookings SET payment_status = 'paid', stripe_payment_intent_id = 'pi_1' WHERE id = 'bk'`)
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	for waiting := 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
		select {
		case <-done:
			waiting = 1
		default:
			if err := p.platform.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()
				  AND wait_event_type = 'Lock' AND query LIKE '%FROM bookings WHERE workspace_id%'`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
	}
	txExec(t, payment, `INSERT INTO jobs (id, workspace_id, type, payload, run_at, status)
		VALUES ('stripe.refund:bk', 'acme', 'stripe.refund', '{}', '2099-01-01T00:00:00Z', 'pending')`)
	if err := payment.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "workspace_busy") {
		t.Fatalf("delete = %d — %s; want 409 workspace_busy", rec.Code, rec.Body.String())
	}
	again, done := p.deleteAsync()
	<-done
	if again.Code != http.StatusConflict || !strings.Contains(again.Body.String(), "unfinished_refunds") {
		t.Fatalf("second delete = %d — %s; want 409 unfinished_refunds", again.Code, again.Body.String())
	}
}

const refundWho = `{"actor":"ops@platform.example","reason":"card closed"}`

func TestRetryRefund_whatEachStateAllows(t *testing.T) {
	cases := []struct {
		name, status, paymentStatus, intent, job string
		want                                     string // "" is 200, else the error code
	}{
		{"failed for good", "cancelled", "paid", "pi", "failed", ""},
		{"never queued", "cancelled", "paid", "pi", "", ""},
		{"finished without refunding", "cancelled", "paid", "pi", "done", ""},
		{"interrupted last attempt", "cancelled", "refunding", "pi", "failed", ""},
		{"queued", "cancelled", "paid", "pi", "pending", "refund_in_progress"},
		{"running", "cancelled", "refunding", "pi", "running", "refund_in_progress"},
		{"running, claim reverted", "cancelled", "paid", "pi", "running", "refund_in_progress"},
		{"already refunded", "cancelled", "refunded", "pi", "failed", "no_unfinished_refund"},
		{"not cancelled", "confirmed", "paid", "pi", "", "no_unfinished_refund"},
		{"no payment intent", "cancelled", "paid", "", "", "no_unfinished_refund"},
		{"never paid", "cancelled", "pending", "", "", "no_unfinished_refund"},
	}
	p := newRefundPlatform(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p.clear(t)
			p.booking(t, "bk", tc.status, tc.paymentStatus, tc.intent)
			if tc.job != "" {
				p.job(t, "bk", tc.job, 10, "stripe: request: EOF")
			}
			rec := p.do(http.MethodPost, "acme/refunds/bk/retry", refundWho)
			var jobStatus string
			var attempts int
			var lastError, finished sql.NullString
			err := p.platform.QueryRow(`SELECT status, attempts, last_error, finished_at FROM jobs WHERE id = 'stripe.refund:bk'`).
				Scan(&jobStatus, &attempts, &lastError, &finished)
			if err != nil && err != sql.ErrNoRows {
				t.Fatal(err)
			}
			if got := p.paymentStatus(t, "bk"); got != tc.paymentStatus {
				t.Errorf("payment_status moved to %q", got)
			}
			if tc.want != "" {
				if rec.Code != http.StatusConflict || decodeRefusal(t, rec).Error != tc.want {
					t.Errorf("retry = %d %s; want 409 %s", rec.Code, rec.Body.String(), tc.want)
				}
				if jobStatus != tc.job {
					t.Errorf("a refused retry changed the job to %q", jobStatus)
				}
				return
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("retry = %d %s; want 200", rec.Code, rec.Body.String())
			}
			if jobStatus != "pending" || attempts != 0 || lastError.Valid || finished.Valid {
				t.Errorf("retried job: %s, %d attempts, error %v, finished %v; want a fresh pending job", jobStatus, attempts, lastError, finished)
			}
		})
	}
}

func TestUnfinishedRefundRoutes_refuseBadRequests(t *testing.T) {
	for _, route := range []string{"retry", "returned"} {
		t.Run(route, func(t *testing.T) { refusesBadRequests(t, route) })
	}
}

func refusesBadRequests(t *testing.T, route string) {
	p := newRefundPlatform(t)
	who := map[string]string{"retry": refundWho, "returned": returnedWho}[route]
	p.booking(t, "bk", "cancelled", "paid", "pi")
	p.job(t, "bk", "failed", 10, "x")
	long := strings.Repeat("a", 501)
	cases := []struct {
		name, path, body string
		want             int
	}{
		{"no body", "acme/refunds/bk/", ``, 400},
		{"not JSON", "acme/refunds/bk/", `retry it`, 400},
		{"no actor", "acme/refunds/bk/", `{"reason":"r"}`, 400},
		{"blank actor", "acme/refunds/bk/", `{"actor":" \n","reason":"r"}`, 400},
		{"no reason", "acme/refunds/bk/", `{"actor":"a"}`, 400},
		{"actor not a string", "acme/refunds/bk/", `{"actor":1,"reason":"r"}`, 400},
		{"long actor", "acme/refunds/bk/", `{"actor":"` + long + `","reason":"r"}`, 400},
		{"long reason", "acme/refunds/bk/", `{"actor":"a","reason":"` + long + `"}`, 400},
		{"huge body", "acme/refunds/bk/", `{"actor":"a","reason":"` + strings.Repeat("a", 9<<10) + `"}`, 400},
		{"another workspace's booking", "other/refunds/bk/", who, 404},
		{"unknown booking", "acme/refunds/nope/", who, 404},
		{"SQL in the id", "acme/refunds/bk'%20OR%20'1'='1/", who, 404},
	}
	for _, tc := range cases {
		if rec := p.do(http.MethodPost, tc.path+route, tc.body); rec.Code != tc.want {
			t.Errorf("%s: %d %s; want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/platform/workspaces/acme/refunds/bk/"+route, strings.NewReader(who))
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	p.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d; want 401", rec.Code)
	}
	if got := p.paymentStatus(t, "bk"); got != "paid" {
		t.Errorf("a refused request moved payment_status to %q", got)
	}
	if n := p.count(t, `SELECT COUNT(*) FROM jobs WHERE status = 'failed'`); n != 1 {
		t.Error("a refused request changed the job")
	}
	if n := p.count(t, `SELECT COUNT(*) FROM refunds_returned_outside`); n != 0 {
		t.Errorf("refused requests wrote %d records", n)
	}
}

func TestRetryRefund_logsItsValuesOnOneLine(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	p.job(t, "bk", "failed", 10, "stripe: request: EOF")
	rec := p.do(http.MethodPost, "acme/refunds/bk/retry", `{"actor":" ops\nteam ","reason":"card\r\nclosed\rtoday"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry = %d %s; want 200", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`"actor":"ops team"`, `"reason":"card  closed today"`} {
		if !strings.Contains(p.log.String(), want) {
			t.Errorf("log = %s; want %s", p.log.String(), want)
		}
	}
}

// The way out, end to end: a refund fails for good, blocks the delete, and is retried.
func TestRetryRefund_unblocksTheDelete(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	p.job(t, "bk", "failed", 10, "stripe: request: EOF")
	var calls atomic.Int32
	refundTestClient(t, p.h.workspaceForJob("acme"), func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"id":"re_1","status":"succeeded"}`))
	})
	if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusConflict {
		t.Fatalf("delete before = %d; want 409", rec.Code)
	}
	if rec := p.do(http.MethodPost, "acme/refunds/bk/retry", refundWho); rec.Code != http.StatusOK {
		t.Fatalf("retry = %d — %s", rec.Code, rec.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatal("retry called Stripe itself")
	}
	var line map[string]any
	for _, l := range strings.Split(p.log.String(), "\n") {
		if strings.Contains(l, "refund by hand") {
			_ = json.Unmarshal([]byte(l), &line)
		}
	}
	if line["actor"] != "ops@platform.example" || line["reason"] != "card closed" || line["booking_id"] != "bk" ||
		line["workspace_id"] != "acme" || line["time"] == nil {
		t.Errorf("log line = %v; want who, when, why and which booking", line)
	}
	if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusConflict {
		t.Fatalf("delete while the retry waits = %d; want 409", rec.Code)
	}
	if err := p.h.JobStripeRefund(context.Background(), "acme", `{"booking_id":"bk"}`); err != nil {
		t.Fatalf("job: %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("Stripe called %d times; want 1", calls.Load())
	}
	if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete after = %d — %s; want 200", rec.Code, rec.Body.String())
	}
}

// There is no job to lock yet, and the worker's sweep queues one while the retry waits to
// insert its own: the sweep's job stays as it is.
func TestRetryRefund_leavesAJobTheSweepQueuedMeanwhile(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	tx := p.begin(t)
	txExec(t, tx, `INSERT INTO jobs (id, workspace_id, type, payload, run_at, status, attempts, max_attempts)
		VALUES ('stripe.refund:bk', 'acme', 'stripe.refund', '{"booking_id":"bk"}', '2030-01-01T00:00:00Z', 'pending', 0, 10)`)
	var rec *httptest.ResponseRecorder
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec = p.do(http.MethodPost, "acme/refunds/bk/retry", refundWho)
	}()
	waitForLockWait(t, p.platform, done, "INSERT INTO jobs")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "refund_in_progress") {
		t.Fatalf("retry = %d — %s; want 409 refund_in_progress", rec.Code, rec.Body.String())
	}
	if n := p.count(t, `SELECT COUNT(*) FROM jobs WHERE run_at = '2030-01-01T00:00:00Z'`); n != 1 {
		t.Error("the retry replaced the job the sweep queued")
	}
	if strings.Contains(p.log.String(), "refund by hand") {
		t.Error("a refused retry was logged as made")
	}
}

// A worker claims the job while a retry waits for it: the retry must see it running.
func TestRetryRefund_refusedWhenAWorkerClaimsTheJobMeanwhile(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	p.job(t, "bk", "failed", 10, "x")
	tx := p.begin(t)
	txExec(t, tx, `UPDATE jobs SET status = 'running' WHERE id = 'stripe.refund:bk'`)
	var rec *httptest.ResponseRecorder
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec = p.do(http.MethodPost, "acme/refunds/bk/retry", refundWho)
	}()
	waitForLockWait(t, p.platform, done, "FROM jobs WHERE workspace_id")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if rec.Code != http.StatusConflict || p.count(t, `SELECT COUNT(*) FROM jobs WHERE status = 'running'`) != 1 {
		t.Fatalf("retry = %d — %s; want 409 and the job untouched", rec.Code, rec.Body.String())
	}
}

// A job that read the booking before another attempt refunded it does not ask Stripe again.
func TestJobStripeRefund_refundedSinceItReadTheBooking(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	var calls atomic.Int32
	refundTestClient(t, p.h.workspaceForJob("acme"), func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"id":"re_1","status":"succeeded"}`))
	})
	tx := p.begin(t)
	txExec(t, tx, `UPDATE bookings SET payment_status = 'refunded' WHERE id = 'bk'`)
	var jobErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobErr = p.h.JobStripeRefund(context.Background(), "acme", `{"booking_id":"bk"}`)
	}()
	waitForLockWait(t, p.platform, done, "UPDATE bookings SET payment_status = 'refunding'")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if jobErr != nil || calls.Load() != 0 || p.paymentStatus(t, "bk") != "refunded" {
		t.Fatalf("err %v, %d Stripe calls, payment %q; want nil, 0, refunded", jobErr, calls.Load(), p.paymentStatus(t, "bk"))
	}
}

// A retry after Stripe forgot the idempotency key is a new request for a charge already
// refunded. Stripe refuses it, and the refund is done.
func TestJobStripeRefund_alreadyRefundedIsDone(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`); err != nil {
		t.Fatal(err)
	}
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"data":[{"id":"re_1","status":"succeeded"}]}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"charge_already_refunded","message":"Charge ch_1 has already been refunded."}}`))
	})
	if err := h.JobStripeRefund(context.Background(), "", `{"booking_id":"b-pay"}`); err != nil {
		t.Fatalf("JobStripeRefund: %v; want nil", err)
	}
	if got := paymentStatusOf(t, database); got != "refunded" {
		t.Fatalf("payment_status = %q; want refunded", got)
	}
}

// A refund that failed at Stripe is replaced after a retry, and Stripe's event for the new
// one finds the workspace by the refund's id.
func TestRetryRefund_replacesAFailedRefund(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	ws := p.h.workspaceForJob("acme")
	f := useFakeRefunds(t, ws, "failed")
	job := func() error { return p.h.JobStripeRefund(context.Background(), "acme", `{"booking_id":"bk"}`) }
	if err := job(); err == nil {
		t.Fatal("job: nil; want the failed refund")
	}
	p.job(t, "bk", "failed", 1, "stripe refund: re_1 ended at Stripe (declined)")
	rec := p.do(http.MethodDelete, "acme", "")
	if !strings.Contains(rec.Body.String(), `"last_error":"Stripe could not complete the refund (declined)"`) {
		t.Errorf("refusal = %s; want the reason", rec.Body.String())
	}
	if rec := p.do(http.MethodPost, "acme/refunds/bk/retry", refundWho); rec.Code != http.StatusOK {
		t.Fatalf("retry = %d — %s", rec.Code, rec.Body.String())
	}
	f.next = "succeeded"
	if err := job(); err != nil || p.paymentStatus(t, "bk") != "refunded" {
		t.Fatalf("job = %v, payment %q; want nil, refunded", err, p.paymentStatus(t, "bk"))
	}
	if code := sendRefundEvent(t, p.h, "refund.failed", "re_2", "failed"); code != http.StatusOK {
		t.Fatalf("event = %d; want 200", code)
	}
	if got := p.paymentStatus(t, "bk"); got != "refunding" {
		t.Errorf("payment_status after the event = %q; want refunding", got)
	}
}
