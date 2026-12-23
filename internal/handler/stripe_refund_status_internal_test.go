package handler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
		_, _ = w.Write([]byte(body(id, f.status[id])))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if f.byKey[key] == "" {
		f.created++
		id := fmt.Sprintf("re_%d", f.created)
		f.status[id] = f.next
		f.byKey[key] = body(id, f.next)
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
