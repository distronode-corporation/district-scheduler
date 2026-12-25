package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/stripe"
	"github.com/calnode/calnode/internal/webhook"
	"github.com/calnode/calnode/internal/worker"
)

// fakeRefunds is Stripe's refunds as these tests need them: a POST creates re_1, re_2, ...
// at status next, the same idempotency key returns the same refund with the status it was
// created with, and a GET returns the current one.
type fakeRefunds struct {
	mu      sync.Mutex
	next    string
	status  map[string]string
	byKey   map[string]string
	created int
	// afterCreate runs once a refund exists and before its answer is sent.
	afterCreate func(id string)
}

func (f *fakeRefunds) set(id, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[id] = status
}

func (f *fakeRefunds) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created
}

func (f *fakeRefunds) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body := func(id, status string) string {
		reason := "null"
		if status == "failed" {
			reason = `"expired_or_canceled_card"`
		}
		return fmt.Sprintf(`{"id":%q,"status":%q,"failure_reason":%s}`, id, status, reason)
	}
	if r.Method == http.MethodGet {
		id := strings.TrimPrefix(r.URL.Path, "/v1/refunds/")
		if f.status[id] == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(body(id, f.status[id])))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if f.byKey[key] == "" {
		f.created++
		id := fmt.Sprintf("re_%d", f.created)
		f.status[id] = f.next
		f.byKey[key] = body(id, f.next)
		if f.afterCreate != nil {
			f.afterCreate(id)
		}
	}
	_, _ = w.Write([]byte(f.byKey[key]))
}

const refundWhsec = "whsec_refunds"

func useFakeRefunds(t *testing.T, h *Handler, next string) *fakeRefunds {
	t.Helper()
	f := &fakeRefunds{next: next, status: map[string]string{}, byKey: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	sc, err := stripe.New("sk_test_x", "", refundWhsec)
	if err != nil {
		t.Fatal(err)
	}
	sc.SetAPIBase(srv.URL)
	h.SetStripe(sc)
	return f
}

// refundWorker is a worker that runs h's refund jobs. due makes them all runnable now.
func refundWorker(t *testing.T, h *Handler, database *db.DB) (poll func(), due func()) {
	t.Helper()
	svc, err := webhook.New(database, strings.Repeat("00", 32))
	if err != nil {
		t.Fatal(err)
	}
	w := worker.New(database, svc, h.logger)
	w.RegisterHandler(refundJobType, h.JobStripeRefund)
	return func() { w.Poll(context.Background()) },
		func() {
			mustExec(t, database, `UPDATE jobs SET run_at = '2020-01-01T00:00:00Z' WHERE status = 'pending'`)
		}
}

func refundJob(t *testing.T, database *db.DB) (status string, attempts int, lastError string, runAt time.Time) {
	t.Helper()
	var at string
	if err := database.QueryRow(`SELECT status, attempts, COALESCE(last_error, ''), run_at FROM jobs WHERE id = 'stripe.refund:b-pay'`).
		Scan(&status, &attempts, &lastError, &at); err != nil {
		t.Fatal(err)
	}
	runAt, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}
	return status, attempts, lastError, runAt
}

// sendRefundEvent posts a signed refund event and returns the answer.
func sendRefundEvent(t *testing.T, h *Handler, typ, id, status string) int {
	t.Helper()
	body := fmt.Sprintf(`{"type":%q,"data":{"object":{"id":%q,"status":%q}}}`, typ, id, status)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(refundWhsec))
	fmt.Fprintf(mac, "%s.%s", ts, body)
	req := httptest.NewRequest(http.MethodPost, "/v1/stripe/webhook", strings.NewReader(body))
	req.Header.Set("Stripe-Signature", "t="+ts+",v1="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	h.StripeWebhook(rec, req)
	return rec.Code
}

// TestRefund_onlySucceededIsDone (#154): each status Stripe can answer a new refund with, on
// cancellation and then in the worker's job.
func TestRefund_onlySucceededIsDone(t *testing.T) {
	cases := []struct {
		status, payment, job, summary string
	}{
		{"succeeded", "refunded", "done", ""},
		{"pending", "refunding", "pending", "Stripe has not finished the refund yet"},
		{"requires_action", "refunding", "pending", "Stripe has not finished the refund yet"},
		{"failed", "paid", "failed", "Stripe could not complete the refund (expired_or_canceled_card)"},
		{"canceled", "paid", "failed", "Stripe could not complete the refund (canceled)"},
	}
	for _, tc := range cases {
		t.Run(tc.status, func(t *testing.T) {
			h, database, _ := newRefundTestSetup(t)
			f := useFakeRefunds(t, h, tc.status)
			mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
			h.refundBookingPayment(context.Background(), "b-pay")
			if got := paymentStatusOf(t, database); got != tc.payment {
				t.Errorf("payment_status after the cancellation = %q; want %q", got, tc.payment)
			}
			poll, due := refundWorker(t, h, database)
			for range 12 { // more often than a job has attempts
				due()
				poll()
			}
			if got := paymentStatusOf(t, database); got != tc.payment {
				t.Errorf("payment_status after the job = %q; want %q", got, tc.payment)
			}
			job, attempts, lastError, runAt := refundJob(t, database)
			if job != tc.job || refundErrorSummary(lastError) != tc.summary {
				t.Errorf("job = %s, %q (%s); want %s, %q", job, lastError, refundErrorSummary(lastError), tc.job, tc.summary)
			}
			if job == "pending" && (attempts != 0 || time.Until(runAt) < 30*time.Minute) {
				t.Errorf("waiting job: %d attempts used, next look at %s; want 0, in about an hour", attempts, runAt)
			}
			if n := f.count(); n != 1 {
				t.Errorf("refunds created = %d; want 1", n)
			}
		})
	}
}

// TestRefund_waitingRefundEnds: a refund that waited is read again and recorded as it ended.
func TestRefund_waitingRefundEnds(t *testing.T) {
	for end, want := range map[string]string{"succeeded": "refunded", "failed": "paid"} {
		t.Run(end, func(t *testing.T) {
			h, database, _ := newRefundTestSetup(t)
			f := useFakeRefunds(t, h, "pending")
			mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
			h.refundBookingPayment(context.Background(), "b-pay")
			poll, _ := refundWorker(t, h, database)
			f.set("re_1", end)
			// The event only brings the read forward: the job is due at once.
			if code := sendRefundEvent(t, h, "refund.updated", "re_1", end); code != http.StatusOK {
				t.Fatalf("event = %d; want 200", code)
			}
			poll()
			if got := paymentStatusOf(t, database); got != want {
				t.Errorf("payment_status = %q; want %q", got, want)
			}
		})
	}
}

// TestRefundEvent_aRefundThatSucceededFailsLater: the booking owes the money again. An event
// that is late or comes twice changes nothing that Stripe does not confirm.
func TestRefundEvent_aRefundThatSucceededFailsLater(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	f := useFakeRefunds(t, h, "succeeded")
	mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
	h.refundBookingPayment(context.Background(), "b-pay")
	poll, _ := refundWorker(t, h, database)

	send := func(id, status string) {
		t.Helper()
		if code := sendRefundEvent(t, h, "refund.failed", id, status); code != http.StatusOK {
			t.Fatalf("event for %s = %d; want 200", id, code)
		}
		poll()
	}
	send("re_other", "failed") // not ours
	send("re_1", "pending")    // late: Stripe has it as succeeded by now
	if got := paymentStatusOf(t, database); got != "refunded" {
		t.Fatalf("payment_status = %q; want refunded", got)
	}
	f.set("re_1", "failed")
	for range 2 {
		send("re_1", "failed")
		if got := paymentStatusOf(t, database); got != "paid" {
			t.Fatalf("payment_status = %q; want paid, the money is owed again", got)
		}
		if job, _, _, _ := refundJob(t, database); job != "failed" {
			t.Fatalf("job = %q; want failed", job)
		}
	}
	if n := f.count(); n != 1 {
		t.Errorf("refunds created = %d; want 1: nothing may create another by itself", n)
	}

	// An attempt that is running may have read the refund before the change: ask again.
	mustExec(t, database, `UPDATE jobs SET status = 'running', locked_until = '2099-01-01T00:00:00Z'`)
	if code := sendRefundEvent(t, h, "refund.failed", "re_1", "failed"); code != http.StatusInternalServerError {
		t.Errorf("event while the job runs = %d; want 500 so that Stripe sends it again", code)
	}
}

// TestRefund_retryReplacesOnlyTheRefundItWasAllowedFor: after an operator's retry a failed
// refund is replaced once. If the new one fails too, the job stops again.
func TestRefund_retryReplacesOnlyTheRefundItWasAllowedFor(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	f := useFakeRefunds(t, h, "failed")
	mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
	job := func() error { return h.JobStripeRefund(context.Background(), "", `{"booking_id":"b-pay"}`) }
	for range 2 {
		if err := job(); !errors.As(err, new(refundEnded)) {
			t.Fatalf("job = %v; want refundEnded", err)
		}
	}
	// What RetryRefund writes.
	mustExec(t, database, `UPDATE bookings SET stripe_refund_retry_of = stripe_refund_id WHERE id = 'b-pay'`)
	for range 2 {
		if err := job(); !errors.As(err, new(refundEnded)) {
			t.Fatalf("job = %v; want refundEnded", err)
		}
		if n := f.count(); n != 2 {
			t.Fatalf("refunds created = %d; want 2", n)
		}
	}
	f.next = "succeeded"
	mustExec(t, database, `UPDATE bookings SET stripe_refund_retry_of = stripe_refund_id WHERE id = 'b-pay'`)
	if err := job(); err != nil || paymentStatusOf(t, database) != "refunded" {
		t.Fatalf("job = %v, payment_status = %q; want nil, refunded", err, paymentStatusOf(t, database))
	}
}

// onRefundID makes the database run body whenever a booking's refund id is saved. body is
// the same on both engines.
func onRefundID(t *testing.T, database *db.DB, sqliteBody, postgresBody string) {
	t.Helper()
	if database.Dialect() == db.DialectPostgres {
		mustExec(t, database, `CREATE FUNCTION on_refund_id() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+postgresBody+`; RETURN NEW; END $$`)
		mustExec(t, database, `CREATE TRIGGER on_refund_id BEFORE UPDATE OF stripe_refund_id ON bookings FOR EACH ROW EXECUTE FUNCTION on_refund_id()`)
		return
	}
	mustExec(t, database, `CREATE TRIGGER on_refund_id BEFORE UPDATE OF stripe_refund_id ON bookings BEGIN `+sqliteBody+`; END`)
}

// TestRefund_idThatCannotBeSavedIsNotDone: without its id a later refund.failed could not find
// the booking, so the refund stays owed until the id is saved, and no second one is made.
func TestRefund_idThatCannotBeSavedIsNotDone(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	f := useFakeRefunds(t, h, "succeeded")
	mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
	onRefundID(t, database, `SELECT RAISE(ABORT, 'disk full')`, `RAISE EXCEPTION 'disk full'`)

	h.refundBookingPayment(context.Background(), "b-pay")
	if got := paymentStatusOf(t, database); got != "refunding" {
		t.Errorf("payment_status after the cancellation = %q; want refunding", got)
	}
	poll, due := refundWorker(t, h, database)
	due()
	poll()
	if got := paymentStatusOf(t, database); got != "refunding" {
		t.Errorf("payment_status after a job that could not save the id = %q; want refunding", got)
	}
	if job, _, _, _ := refundJob(t, database); job != "pending" {
		t.Errorf("job = %q; want pending", job)
	}

	mustExec(t, database, database.Dialect().SQL(`DROP TRIGGER on_refund_id`, `DROP TRIGGER on_refund_id ON bookings`))
	due()
	poll()
	var id string
	if err := database.QueryRow(`SELECT stripe_refund_id FROM bookings WHERE id = 'b-pay'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if got := paymentStatusOf(t, database); got != "refunded" || id != "re_1" || f.count() != 1 {
		t.Errorf("payment_status = %q, refund id %q, refunds created %d; want refunded, re_1, 1", got, id, f.count())
	}
}

// TestRefund_unreadableRefundStaysBeingChecked: Stripe has the refund, but it cannot be read.
func TestRefund_unreadableRefundStaysBeingChecked(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	f := useFakeRefunds(t, h, "pending")
	mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
	h.refundBookingPayment(context.Background(), "b-pay")
	f.set("re_1", "") // no answer for it
	poll, due := refundWorker(t, h, database)
	for range refundJobMaxAttempts + 2 { // an outage longer than the attempts of a job
		due()
		poll()
	}
	job, _, lastError, runAt := refundJob(t, database)
	if job != "pending" || time.Until(runAt) < 30*time.Minute || refundErrorSummary(lastError) != "Stripe returned HTTP 500" {
		t.Errorf("job = %s, next look at %s, %q; want pending, in about an hour, with Stripe's answer", job, runAt, lastError)
	}
	if got := paymentStatusOf(t, database); got != "refunding" {
		t.Errorf("payment_status = %q; want refunding", got)
	}
	if f.count() != 1 {
		t.Errorf("refunds created = %d; want 1", f.count())
	}
}

// TestRefund_eventDuringTheCancellationWins: Stripe answers "succeeded" and the refund fails
// before that answer is recorded. The event finds the job and makes it due (refundChanged),
// so the older answer must not close the refund.
func TestRefund_eventDuringTheCancellationWins(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	f := useFakeRefunds(t, h, "succeeded")
	mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
	// What the event writes for a booking at 'refunding'.
	const event = `UPDATE jobs SET run_at = '2020-01-01T00:00:00Z' WHERE id = 'stripe.refund:b-pay'`
	onRefundID(t, database, event, event)

	h.refundBookingPayment(context.Background(), "b-pay")
	if got := paymentStatusOf(t, database); got != "refunding" {
		t.Errorf("payment_status = %q; want refunding until the job has read the refund", got)
	}
	f.set("re_1", "failed")
	poll, _ := refundWorker(t, h, database)
	poll()
	if got := paymentStatusOf(t, database); got != "paid" {
		t.Errorf("payment_status = %q; want paid, the money is owed", got)
	}
	if job, _, _, _ := refundJob(t, database); job != "failed" || f.count() != 1 {
		t.Errorf("job = %q, refunds created %d; want failed, 1", job, f.count())
	}
}

// TestRefund_failedBeforeItsIDWasSaved: Stripe answers "succeeded", and the refund fails before
// its id is saved. That event found no booking, so nothing else would say that it failed.
func TestRefund_failedBeforeItsIDWasSaved(t *testing.T) {
	for _, by := range []string{"cancellation", "job"} {
		t.Run(by, func(t *testing.T) {
			h, database, _ := newRefundTestSetup(t)
			f := useFakeRefunds(t, h, "succeeded")
			f.afterCreate = func(id string) { f.status[id] = "failed" }
			mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
			if by == "cancellation" {
				h.refundBookingPayment(context.Background(), "b-pay")
			} else if err := h.JobStripeRefund(context.Background(), "", `{"booking_id":"b-pay"}`); err == nil {
				t.Error("job = nil; want the refund's failure")
			}
			if got := paymentStatusOf(t, database); got != "paid" || f.count() != 1 {
				t.Errorf("payment_status = %q, refunds created %d; want paid (the money is owed), 1", got, f.count())
			}
		})
	}
}

// TestRefundEvent_busyJobNamesTheBooking: the operator can tell which refund an event that
// could not be handled belongs to.
func TestRefundEvent_busyJobNamesTheBooking(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	useFakeRefunds(t, h, "pending")
	mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
	h.refundBookingPayment(context.Background(), "b-pay")
	mustExec(t, database, `UPDATE jobs SET status = 'running' WHERE id = 'stripe.refund:b-pay'`)
	err := h.refundChanged(context.Background(), &stripe.Refund{ID: "re_1", Status: "failed"})
	if !errors.Is(err, errRefundBusy) || !strings.Contains(err.Error(), "b-pay") {
		t.Errorf("err = %v; want errRefundBusy with the booking's id", err)
	}
}

// TestRefundEvent_succeededAfterThePaymentWasReturnedOutside: the booker may have the money
// twice, so a person has to know. The booking and its job stay as they are.
func TestRefundEvent_succeededAfterThePaymentWasReturnedOutside(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	var log bytes.Buffer
	h.logger = slog.New(slog.NewJSONHandler(&log, nil))
	mustExec(t, database, `UPDATE bookings SET status = 'cancelled', payment_status = ?, stripe_refund_id = 're_1',
		amount_paid_cents = 5000 WHERE id = 'b-pay'`, paymentReturnedOutside)
	for _, r := range []stripe.Refund{{ID: "re_1", Status: "failed"}, {ID: "re_other", Status: "succeeded"}} {
		if err := h.refundChanged(context.Background(), &r); err != nil || log.Len() != 0 {
			t.Errorf("%s %s: err %v, log %s; want neither", r.ID, r.Status, err, log.String())
		}
	}
	if err := h.refundChanged(context.Background(), &stripe.Refund{ID: "re_1", Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	if got := log.String(); !strings.Contains(got, `"level":"WARN"`) || !strings.Contains(got, `"booking_id":"b-pay","refund_id":"re_1"`) || strings.Contains(got, "5000") {
		t.Errorf("log = %s; want a warning with the two ids only", got)
	}
	var jobs int
	if err := database.QueryRow(`SELECT COUNT(*) FROM jobs WHERE type = 'stripe.refund'`).Scan(&jobs); err != nil || jobs != 0 || paymentStatusOf(t, database) != paymentReturnedOutside {
		t.Errorf("%d jobs (%v), payment_status %q; want nothing changed", jobs, err, paymentStatusOf(t, database))
	}
}

// deploySQL returns the n-th SQL block after a text in DEPLOY.md, so that what an operator is
// told to run is what the test runs.
func deploySQL(t *testing.T, after string, n int) string {
	t.Helper()
	doc, err := os.ReadFile("../../DEPLOY.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(doc), after)
	blocks := strings.Split(rest, "```sql\n")
	if !ok || len(blocks) <= n {
		t.Fatalf("DEPLOY.md has no SQL block %d after %q", n, after)
	}
	sql, _, _ := strings.Cut(blocks[n], "```")
	return sql
}

// TestRollback_refundsTheOlderVersionMade: a version from before migration 00080 records a
// refund as refunded at once and without its id. After the statements in DEPLOY.md this
// version reads that refund, records how it ended or waits for it, and makes no second one.
func TestRollback_refundsTheOlderVersionMade(t *testing.T) {
	const section = "**Refunds the older version made.**"
	for status, want := range map[string]string{"succeeded": "refunded", "pending": "refunding", "failed": "paid"} {
		for _, job := range []string{"", "done"} { // a version without refund jobs, and one with
			t.Run(status+"/job "+job, func(t *testing.T) {
				h, database, _ := newRefundTestSetup(t)
				f := useFakeRefunds(t, h, "pending")
				f.set("re_old", status)
				listed := func() (n int) {
					t.Helper()
					if err := database.QueryRow(`SELECT COUNT(*) FROM (` + strings.TrimSuffix(strings.TrimSpace(deploySQL(t, section, 1)), ";") + `) AS found`).Scan(&n); err != nil {
						t.Fatal(err)
					}
					return n
				}
				mustExec(t, database, `INSERT INTO bookings (id, event_type_id, host_id, start_at, end_at, status, payment_status, stripe_payment_intent_id)
					SELECT 'b-before', event_type_id, host_id, '2099-01-02T10:00:00Z', '2099-01-02T10:30:00Z', 'cancelled', 'refunded', 'pi_before' FROM bookings`)
				mustExec(t, database, deploySQL(t, "**Also save which refunds are done already**", 1))
				// What the older version writes: nothing but the status is certain to change.
				mustExec(t, database, `UPDATE bookings SET status = 'cancelled', payment_status = 'refunded' WHERE id = 'b-pay'`)
				if job != "" {
					mustExec(t, database, `INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts, finished_at)
						VALUES ('stripe.refund:b-pay', 'stripe.refund', '{"booking_id":"b-pay"}', '2026-02-01T09:00:00Z', 'done', 1, 10, '2026-02-01T09:00:00Z')`)
				}
				if n := listed(); n != 1 {
					t.Fatalf("listed = %d; want only the refund made during the rollback", n)
				}
				fix := strings.NewReplacer("BOOKING_ID", "b-pay", "REFUND_ID", "re_old").Replace(deploySQL(t, section, 2))
				for _, stmt := range strings.Split(fix, ";\n") {
					if s := strings.TrimSpace(stmt); s != "" && s != "BEGIN" && s != "COMMIT" {
						mustExec(t, database, s)
					}
				}
				poll, _ := refundWorker(t, h, database)
				poll()
				if got := paymentStatusOf(t, database); got != want {
					t.Errorf("payment_status = %q; want %q", got, want)
				}
				if n := f.count(); n != 0 {
					t.Errorf("refunds created = %d; want 0", n)
				}
			})
		}
	}
}
