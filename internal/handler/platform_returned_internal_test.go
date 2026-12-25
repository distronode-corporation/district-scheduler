package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
)

const returnedWho = `{"actor":"finance","reason":"bank_transfer"}`

// returnedAsync calls the route for booking bk in the background.
func (p *refundPlatform) returnedAsync() (*httptest.ResponseRecorder, <-chan struct{}) {
	rec, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/v1/platform/workspaces/acme/refunds/bk/returned", strings.NewReader(returnedWho))
		req.Header.Set("Authorization", "Bearer "+refundPlatformToken)
		p.mux.ServeHTTP(rec, req)
	}()
	return rec, done
}

func (p *refundPlatform) records(t *testing.T) int {
	t.Helper()
	return p.count(t, `SELECT COUNT(*) FROM refunds_returned_outside`)
}

// noStripe fails the test if anything reaches Stripe.
func (p *refundPlatform) noStripe(t *testing.T) {
	t.Helper()
	var calls atomic.Int32
	refundTestClient(t, p.h.workspaceForJob("acme"), func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"id":"re_1","status":"succeeded"}`))
	})
	t.Cleanup(func() {
		if n := calls.Load(); n != 0 {
			t.Errorf("Stripe was called %d times; want 0", n)
		}
	})
}

func TestReturnRefund_whatEachStateAllows(t *testing.T) {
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
		{"already refunded", "cancelled", "refunded", "pi", "failed", "no_unfinished_refund"},
		{"already recorded", "cancelled", paymentReturnedOutside, "pi", "failed", "no_unfinished_refund"},
		{"not cancelled", "confirmed", "paid", "pi", "", "no_unfinished_refund"},
		{"no payment intent", "cancelled", "paid", "", "", "no_unfinished_refund"},
		{"never paid", "cancelled", "pending", "", "", "no_unfinished_refund"},
	}
	p := newRefundPlatform(t)
	p.noStripe(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p.clear(t)
			p.exec(t, `DELETE FROM refunds_returned_outside`)
			p.booking(t, "bk", tc.status, tc.paymentStatus, tc.intent)
			if tc.job != "" {
				p.job(t, "bk", tc.job, 10, "stripe: request: EOF")
			}
			rec := p.do(http.MethodPost, "acme/refunds/bk/returned", returnedWho)
			if tc.want != "" {
				if rec.Code != http.StatusConflict || decodeRefusal(t, rec).Error != tc.want {
					t.Errorf("returned = %d %s; want 409 %s", rec.Code, rec.Body.String(), tc.want)
				}
				if got := p.paymentStatus(t, "bk"); got != tc.paymentStatus || p.records(t) != 0 {
					t.Errorf("a refused request left payment_status %q and %d records", got, p.records(t))
				}
				return
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("returned = %d %s; want 200", rec.Code, rec.Body.String())
			}
			if got := p.paymentStatus(t, "bk"); got != paymentReturnedOutside || p.records(t) != 1 {
				t.Errorf("payment_status %q and %d records; want %q and 1", got, p.records(t), paymentReturnedOutside)
			}
		})
	}
}

// The way out for a refund Stripe can never complete, end to end. The record is there when
// the workspace is not, and nothing refunds the booking in between.
func TestReturnRefund_unblocksTheDeleteAndTheRecordStays(t *testing.T) {
	p := newRefundPlatform(t)
	p.noStripe(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	p.job(t, "bk", "failed", 10, "stripe refund: re_1 ended at Stripe (declined)")
	if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "or record that the money went back another way") {
		t.Fatalf("delete before = %d %s; want 409 that names this way out", rec.Code, rec.Body)
	}

	rec := p.do(http.MethodPost, "acme/refunds/bk/returned", returnedWho)
	if rec.Code != http.StatusOK {
		t.Fatalf("returned = %d %s; want 200", rec.Code, rec.Body.String())
	}
	var id, ws, bk, intent, currency, actor, reason, at string
	var cents int64
	read := func() {
		t.Helper()
		if err := p.platform.QueryRow(`SELECT id, workspace_id, booking_id, stripe_payment_intent_id, amount_cents,
			currency, actor, reason, created_at FROM refunds_returned_outside`).
			Scan(&id, &ws, &bk, &intent, &cents, &currency, &actor, &reason, &at); err != nil {
			t.Fatalf("read the record: %v", err)
		}
	}
	read()
	if ws != "acme" || bk != "bk" || intent != "pi_1" || cents != 5000 || currency != "usd" ||
		actor != "finance" || reason != "bank_transfer" {
		t.Errorf("record = %s %s %s %d %s %q %q", ws, bk, intent, cents, currency, actor, reason)
	}
	if when, err := time.Parse(time.RFC3339, at); err != nil || time.Since(when).Abs() > time.Minute {
		t.Errorf("created_at = %q", at)
	}
	want := `{"amount_paid_cents":5000,"amount_paid_currency":"usd","booking_id":"bk","existing_record":false,"payment_status":"returned_outside_stripe","record_id":"` +
		id + `","recorded_at":"` + at + `"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("answer = %s\nwant %s", got, want)
	}

	if !strings.Contains(p.log.String(), `"record_id":"`+id+`"`) {
		t.Errorf("no log line names the record: %s", p.log.String())
	}

	// Its failed job is settled too, or it would count as failed for good.
	if n := p.count(t, `SELECT COUNT(*) FROM jobs WHERE id = 'stripe.refund:bk' AND status = 'done' AND finished_at = '`+at+`'`); n != 1 {
		t.Error("the refund job is not done")
	}

	// A job the worker's sweep queued before, and a retry: neither refunds it again.
	if err := p.h.JobStripeRefund(context.Background(), "acme", `{"booking_id":"bk"}`); err != nil {
		t.Errorf("job: %v", err)
	}
	if again := p.do(http.MethodPost, "acme/refunds/bk/retry", refundWho); again.Code != http.StatusConflict ||
		!strings.Contains(again.Body.String(), "returned outside Stripe") {
		t.Errorf("retry = %d %s; want 409 that says why", again.Code, again.Body.String())
	}
	if got := p.paymentStatus(t, "bk"); got != paymentReturnedOutside {
		t.Errorf("payment_status = %q", got)
	}

	if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete after = %d %s; want 200", rec.Code, rec.Body.String())
	}
	before := id
	read()
	if id != before || p.records(t) != 1 || p.count(t, `SELECT COUNT(*) FROM bookings`) != 0 {
		t.Errorf("after the delete: record %s (was %s), %d records", id, before, p.records(t))
	}
}

// recordedBefore writes the record a restored workspace finds: made for booking bk before the
// workspace was deleted.
func (p *refundPlatform) recordedBefore(t *testing.T, bookingID string, cents int, currency string) {
	t.Helper()
	p.exec(t, `INSERT INTO refunds_returned_outside (id, workspace_id, booking_id, stripe_payment_intent_id,
		amount_cents, currency, actor, reason, created_at)
		VALUES ('first', 'acme', ?, 'pi_1', ?, ?, 'support', 'cash', '2026-01-02T03:04:05Z')`, bookingID, cents, currency)
}

// A workspace restored from an export made before the record owes the refund again. The whole
// way: export, record, delete, create, import, record again, delete.
func TestReturnRefund_afterARestoreTheFirstRecordIsUsed(t *testing.T) {
	p := newRefundPlatform(t)
	p.noStripe(t)
	p.mux.HandleFunc("POST /v1/platform/workspaces/{id}/export", p.h.Platform((*Handler).ExportWorkspace))
	p.mux.HandleFunc("POST /v1/platform/workspaces/{id}/import", p.h.Platform((*Handler).ImportWorkspace))
	must := func(method, path, body string) string {
		t.Helper()
		rec := p.do(method, path, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %s; want 200", method, path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	record := func() (row string) {
		t.Helper()
		if err := p.platform.QueryRow(`SELECT id || ' ' || workspace_id || ' ' || booking_id || ' ' || actor || ' ' || reason || ' ' || created_at
			FROM refunds_returned_outside`).Scan(&row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	p.job(t, "bk", "failed", 10, "stripe refund: re_1 ended at Stripe (declined)")

	document := must(http.MethodPost, "acme/export", "")
	must(http.MethodPost, "acme/refunds/bk/returned", returnedWho)
	first := record()
	must(http.MethodDelete, "acme", "")
	p.exec(t, `INSERT INTO workspaces (id, slug, public_host) VALUES ('acme', 'acme', 'acme.example')`)
	must(http.MethodPost, "acme/import", document)
	if got := p.paymentStatus(t, "bk"); got != "paid" {
		t.Fatalf("restored payment_status = %q; want paid", got)
	}
	if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusConflict {
		t.Fatalf("delete of the restored workspace = %d; want 409", rec.Code)
	}

	rec := p.do(http.MethodPost, "acme/refunds/bk/retry", refundWho)
	if rec.Code != http.StatusConflict || decodeRefusal(t, rec).Error != "recorded_as_returned" {
		t.Errorf("retry = %d %s; want 409 recorded_as_returned", rec.Code, rec.Body)
	}
	if n := p.count(t, `SELECT COUNT(*) FROM jobs WHERE id = 'stripe.refund:bk' AND status = 'failed'`); n != 1 {
		t.Error("the refused retry changed the job")
	}

	p.log.Reset()
	id, at := strings.Fields(first)[0], strings.Fields(first)[5]
	answer := must(http.MethodPost, "acme/refunds/bk/returned", `{"actor":"other","reason":"cash"}`)
	if !strings.Contains(answer, `"existing_record":true`) || !strings.Contains(answer, `"record_id":"`+id+`"`) ||
		!strings.Contains(answer, `"recorded_at":"`+at+`"`) {
		t.Errorf("answer = %s; want the first record, %s", answer, first)
	}
	if got := record(); p.records(t) != 1 || got != first {
		t.Errorf("record = %s; want the first one unchanged, %s", got, first)
	}
	if log := p.log.String(); !strings.Contains(log, `"level":"WARN"`) || !strings.Contains(log, `"record_id":"`+id+`"`) || strings.Contains(log, "5000") {
		t.Errorf("log = %s; want a warning with the ids only", log)
	}
	if n := p.count(t, `SELECT COUNT(*) FROM jobs WHERE id = 'stripe.refund:bk' AND status = 'done'`); n != 1 {
		t.Error("the restored job is not settled")
	}
	must(http.MethodDelete, "acme", "")
	if got := record(); got != first {
		t.Errorf("record after the last delete = %s; want %s", got, first)
	}
}

// The record there is about something else than the booking: nothing is changed.
func TestReturnRefund_refusesABookingTheRecordDoesNotMatch(t *testing.T) {
	p := newRefundPlatform(t)
	p.noStripe(t)
	for _, tc := range []struct {
		name, bookingID string
		cents           int
		currency        string
	}{
		{"amount", "bk", 4999, "usd"},
		{"currency", "bk", 5000, "cad"},
		{"booking", "bk-other", 5000, "usd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.clear(t)
			p.exec(t, `DELETE FROM refunds_returned_outside`)
			p.booking(t, "bk", "cancelled", "paid", "pi_1")
			p.job(t, "bk", "failed", 10, "x")
			p.recordedBefore(t, tc.bookingID, tc.cents, tc.currency)
			rec := p.do(http.MethodPost, "acme/refunds/bk/returned", returnedWho)
			if rec.Code != http.StatusConflict || decodeRefusal(t, rec).Error != "record_differs" {
				t.Errorf("returned = %d %s; want 409 record_differs", rec.Code, rec.Body)
			}
			if got := p.paymentStatus(t, "bk"); got != "paid" || p.records(t) != 1 ||
				p.count(t, `SELECT COUNT(*) FROM jobs WHERE status = 'failed'`) != 1 {
				t.Errorf("payment_status %q, %d records; want nothing changed", got, p.records(t))
			}
		})
	}
}

// Two calls at once for a restored booking: one marks it, and no record is added.
func TestReturnRefund_twoCallsAtOnceAfterARestore(t *testing.T) {
	p := newRefundPlatform(t)
	p.noStripe(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	p.recordedBefore(t, "bk", 5000, "usd")
	p.twoReturnedAtOnce(t)
	if n := p.count(t, `SELECT COUNT(*) FROM refunds_returned_outside WHERE id = 'first' AND actor = 'support' AND reason = 'cash'`); n != 1 {
		t.Error("the first record changed")
	}
}

// Two calls at the same time make one record. Both are held at the booking first.
func TestReturnRefund_twoCallsAtOnceMakeOneRecord(t *testing.T) {
	p := newRefundPlatform(t)
	p.noStripe(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	p.twoReturnedAtOnce(t)
}

func (p *refundPlatform) twoReturnedAtOnce(t *testing.T) {
	t.Helper()
	hold := p.begin(t)
	txExec(t, hold, `SELECT 1 FROM bookings WHERE id = 'bk' FOR UPDATE`)
	one, oneDone := p.returnedAsync()
	two, twoDone := p.returnedAsync()
	for waiting := 0; waiting < 2; time.Sleep(10 * time.Millisecond) {
		select {
		case <-oneDone:
			t.Fatal("a call did not wait for the booking")
		case <-twoDone:
			t.Fatal("a call did not wait for the booking")
		case <-t.Context().Done():
			t.Fatal("the calls never waited")
		default:
			waiting = p.count(t, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database()
				AND pid <> pg_backend_pid() AND wait_event_type = 'Lock' AND query LIKE '%FROM bookings b WHERE b.workspace_id%'`)
		}
	}
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	<-oneDone
	<-twoDone
	if one.Code+two.Code != http.StatusOK+http.StatusConflict {
		t.Errorf("answers = %d %s and %d %s; want one 200 and one 409", one.Code, one.Body, two.Code, two.Body)
	}
	if n := p.records(t); n != 1 || p.paymentStatus(t, "bk") != paymentReturnedOutside {
		t.Errorf("%d records, payment_status %q; want 1 and recorded", n, p.paymentStatus(t, "bk"))
	}
}

// A worker claims the refund job while the call waits for it: the attempt may refund the
// booking, so nothing is recorded.
func TestReturnRefund_refusedWhenAWorkerClaimsTheJobMeanwhile(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	p.job(t, "bk", "failed", 10, "x")
	tx := p.begin(t)
	txExec(t, tx, `UPDATE jobs SET status = 'running' WHERE id = 'stripe.refund:bk'`)
	rec, done := p.returnedAsync()
	waitForLockWait(t, p.platform, done, "FROM jobs WHERE workspace_id")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "refund_in_progress") ||
		p.records(t) != 0 || p.paymentStatus(t, "bk") != "paid" {
		t.Fatalf("returned = %d %s, %d records, payment_status %q; want 409 and nothing changed",
			rec.Code, rec.Body, p.records(t), p.paymentStatus(t, "bk"))
	}
}

// The attempt has read the booking as owed when the call records it as returned: the
// attempt asks Stripe for nothing.
func TestReturnRefund_anAttemptThatStartsMeanwhileSendsNothing(t *testing.T) {
	p := newRefundPlatform(t)
	p.noStripe(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	// The call waits to write its record, and holds the booking.
	hold := p.begin(t)
	txExec(t, hold, `LOCK TABLE refunds_returned_outside IN ACCESS EXCLUSIVE MODE`)
	rec, returned := p.returnedAsync()
	waitForLockWait(t, p.platform, returned, "INSERT INTO refunds_returned_outside")

	var jobErr error
	attempted := make(chan struct{})
	go func() {
		defer close(attempted)
		jobErr = p.h.JobStripeRefund(context.Background(), "acme", `{"booking_id":"bk"}`)
	}()
	waitForLockWait(t, p.platform, attempted, "UPDATE bookings SET payment_status = 'refunding'")
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	<-returned
	<-attempted
	if rec.Code != http.StatusOK || jobErr != nil || p.paymentStatus(t, "bk") != paymentReturnedOutside {
		t.Fatalf("returned = %d %s, job %v, payment_status %q", rec.Code, rec.Body, jobErr, p.paymentStatus(t, "bk"))
	}
}

// A delete right behind the record: it waits for it, then goes ahead, and the record stays.
func TestReturnRefund_aDeleteThatWaitsForItGoesAhead(t *testing.T) {
	p := newRefundPlatform(t)
	p.noStripe(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	hold := p.begin(t)
	txExec(t, hold, `LOCK TABLE refunds_returned_outside IN ACCESS EXCLUSIVE MODE`)
	rec, returned := p.returnedAsync()
	waitForLockWait(t, p.platform, returned, "INSERT INTO refunds_returned_outside")
	del, deleted := p.deleteAsync()
	waitForLockWait(t, p.platform, deleted, "FROM bookings WHERE workspace_id")
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	<-returned
	<-deleted
	if rec.Code != http.StatusOK || del.Code != http.StatusOK || p.records(t) != 1 {
		t.Fatalf("returned = %d %s, delete = %d %s, %d records; want 200, 200, 1", rec.Code, rec.Body, del.Code, del.Body, p.records(t))
	}
}

// The whole action with the roles production has: the platform role writes the record and
// the booking, and the admin app reads the booking as the application role, under the
// workspace's policy. That role sees the new payment_status and nothing of the record.
func TestReturnRefund_theAdminAppSeesItAsTheApplicationRole(t *testing.T) {
	p := newRefundPlatform(t)
	p.noStripe(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	p.exec(t, `UPDATE bookings SET start_at = '2020-02-01T10:00:00Z' WHERE id = 'bk'`)
	ws := p.h.workspaceForJob("acme")

	role := func(h *Handler) (name string, bypasses bool) {
		t.Helper()
		if err := h.db.QueryRowContext(t.Context(), `SELECT rolname, rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user`).
			Scan(&name, &bypasses); err != nil {
			t.Fatal(err)
		}
		return name, bypasses
	}
	var asPlatform string
	p.h.Platform(func(h *Handler, _ http.ResponseWriter, _ *http.Request) { asPlatform, _ = role(h) })(nil, httptest.NewRequest(http.MethodPost, "/", nil))
	app, bypasses := role(ws)
	if app == asPlatform || bypasses {
		t.Fatalf("application role %q (bypasses policies: %v), platform role %q; want two roles and a confined one", app, bypasses, asPlatform)
	}

	admin := func(path string, fn http.HandlerFunc) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.SetPathValue("id", "bk")
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyUser, AuthUser{ID: "host", IsAdmin: true}))
		rec := httptest.NewRecorder()
		fn(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	if got := admin("/v1/bookings/bk", ws.GetBooking); !strings.Contains(got, `"payment_status":"paid"`) {
		t.Fatalf("before: %s", got)
	}
	if rec := p.do(http.MethodPost, "acme/refunds/bk/returned", returnedWho); rec.Code != http.StatusOK {
		t.Fatalf("returned = %d %s", rec.Code, rec.Body)
	}
	for path, fn := range map[string]http.HandlerFunc{
		"/v1/bookings/bk": ws.GetBooking, "/v1/bookings?scope=all&status=cancelled": ws.ListBookings,
	} {
		got := admin(path, fn)
		if !strings.Contains(got, `"payment_status":"returned_outside_stripe"`) || !strings.Contains(got, `"amount_paid_cents":5000`) {
			t.Errorf("GET %s = %s; want the new payment_status and the amount", path, got)
		}
		if strings.Contains(got, "finance") || strings.Contains(got, "bank_transfer") {
			t.Errorf("GET %s shows the record: %s", path, got)
		}
	}
	var n int
	if err := ws.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM refunds_returned_outside`).Scan(&n); err != nil || n != 0 || p.records(t) != 1 {
		t.Errorf("the application role reads %d records (%v), the platform role %d; want 0 and 1", n, err, p.records(t))
	}
}

// Only the listed values: a name or a sentence reaches neither the record, the answer nor
// the log.
func TestReturnRefund_refusesFreeText(t *testing.T) {
	p := newRefundPlatform(t)
	p.booking(t, "bk", "cancelled", "paid", "pi_1")
	for _, body := range []string{
		`{"actor":"Jane Doe","reason":"cash"}`,
		`{"actor":"jane.doe@example.com","reason":"cash"}`,
		`{"actor":"finance","reason":"Jane Doe asked for it by phone"}`,
		`{"actor":"finance (Jane Doe)","reason":"cash"}`,
		`{"actor":"finance\nJane Doe","reason":"cash"}`,
		`{"actor":"FINANCE","reason":"cash"}`,
		`{"actor":" finance","reason":"cash"}`,
		`{"actor":"finance","reason":"cash\u0000"}`,
		`{"actor":"finance","reason":""}`,
		`{"actor":"finance"}`,
		`{"actor":["finance"],"reason":"cash"}`,
	} {
		rec := p.do(http.MethodPost, "acme/refunds/bk/returned", body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s; want 400", body, rec.Code, rec.Body)
		}
		if strings.Contains(strings.ToLower(rec.Body.String()+p.log.String()), "jane") {
			t.Errorf("%s: echoed in %s or the log %s", body, rec.Body, p.log)
		}
	}
	if rec := p.do(http.MethodPost, "acme/refunds/bk/returned", `{"actor":"Jane","reason":"cash"}`); !strings.Contains(rec.Body.String(), "finance, support, other") {
		t.Errorf("refusal = %s; want the values it takes", rec.Body)
	}
	if n := p.records(t); n != 0 || p.paymentStatus(t, "bk") != "paid" {
		t.Errorf("%d records, payment_status %q; want nothing changed", n, p.paymentStatus(t, "bk"))
	}
}

// The database refuses the same values by itself, and takes every value the route takes.
func TestReturnedRecord_databaseTakesOnlyTheListedValues(t *testing.T) {
	check := func(t *testing.T, database *db.DB) {
		insert := func(id, actor, reason string) error {
			_, err := database.Exec(`INSERT INTO refunds_returned_outside
				(id, workspace_id, booking_id, stripe_payment_intent_id, amount_cents, currency, actor, reason, created_at)
				VALUES (?, 'gone', 'bk', ?, 5000, 'usd', ?, ?, '2026-06-01T00:00:00Z')`, id, "pi "+id, actor, reason)
			return err
		}
		for _, actor := range returnedActors {
			for _, reason := range returnedReasons {
				if err := insert(actor+"/"+reason, actor, reason); err != nil {
					t.Errorf("%s, %s: %v", actor, reason, err)
				}
			}
		}
		for _, bad := range [][2]string{{"Jane Doe", "cash"}, {"finance", "Jane Doe asked for it by phone"}, {"", "cash"}, {"finance", ""}, {"Finance", "cash"}} {
			if err := insert("bad", bad[0], bad[1]); !db.IsCheckViolation(err) {
				t.Errorf("%q: %v; want a refused CHECK", bad, err)
			}
		}
		if _, err := database.Exec(`INSERT INTO refunds_returned_outside
			SELECT 'second', workspace_id, booking_id, stripe_payment_intent_id, amount_cents, currency, actor, reason, created_at
			FROM refunds_returned_outside WHERE id = 'finance/cash'`); !db.IsUniqueViolation(err) {
			t.Errorf("a second record of one payment: %v; want it refused", err)
		}
	}
	t.Run("sqlite", func(t *testing.T) {
		t.Setenv(dbtest.DSNEnv, "")
		check(t, dbtest.Open(t))
	})
	t.Run("postgres", func(t *testing.T) { check(t, dbtest.RequirePostgres(t)) })
}
