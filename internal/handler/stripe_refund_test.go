package handler

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
	"github.com/calnode/calnode/internal/stripe"
)

func newRefundTestSetup(t *testing.T) (*Handler, *db.DB, string) {
	t.Helper()
	database := dbtest.Open(t)
	h := New(database, slog.Default())
	setupRec := httptest.NewRecorder()
	h.Setup(setupRec, httptest.NewRequest(http.MethodPost, "/v1/setup",
		strings.NewReader(`{"name":"Test Host","email":"host@example.com","timezone":"UTC"}`)))
	if setupRec.Code != http.StatusCreated {
		t.Fatalf("setup: %d — %s", setupRec.Code, setupRec.Body.String())
	}
	var ownerID string
	if err := database.QueryRow(`SELECT id FROM users WHERE email='host@example.com'`).Scan(&ownerID); err != nil {
		t.Fatalf("owner lookup: %v", err)
	}
	if _, err := database.Exec(`INSERT INTO event_types (id,user_id,slug,name,duration_minutes) VALUES ('et-pay',?,'et-pay','E',30)`, ownerID); err != nil {
		t.Fatalf("event type: %v", err)
	}
	if _, err := database.Exec(`INSERT INTO bookings (id,event_type_id,host_id,start_at,end_at,status,payment_status,stripe_session_id,stripe_payment_intent_id)
		VALUES ('b-pay','et-pay',?,'2099-01-01T10:00:00Z','2099-01-01T10:30:00Z','confirmed','paid','cs_1','pi_test_123')`, ownerID); err != nil {
		t.Fatalf("booking: %v", err)
	}
	return h, database, ownerID
}

func refundTestClient(t *testing.T, h *Handler, handler func(w http.ResponseWriter, r *http.Request)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reading a refund that was made. handler gets the requests that make or list them.
		if id, ok := strings.CutPrefix(r.URL.Path, "/v1/refunds/"); ok && r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"id":"` + id + `","status":"succeeded"}`))
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	sc, err := stripe.New("sk_test_x", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sc.SetAPIBase(srv.URL)
	h.SetStripe(sc)
}

// TestRefundBookingPayment_claimsOnce proves two cancels for the same paid booking
// produce a single Stripe refund call: the conditional claim UPDATE lets exactly one
// claimant through, and the Stripe call carries an idempotency key.
func TestRefundBookingPayment_claimsOnce(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)

	var calls atomic.Int32
	var idemKey string
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		idemKey = r.Header.Get("Idempotency-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
	})

	ctx := context.Background()
	h.refundBookingPayment(ctx, "b-pay")
	h.refundBookingPayment(ctx, "b-pay") // second cancel: must not hit Stripe again

	if calls.Load() != 1 {
		t.Fatalf("Stripe refund called %d times; want 1", calls.Load())
	}
	if idemKey != "refund:b-pay" {
		t.Fatalf("Idempotency-Key = %q; want refund:b-pay", idemKey)
	}
	var status string
	database.QueryRow(`SELECT payment_status FROM bookings WHERE id='b-pay'`).Scan(&status)
	if status != "refunded" {
		t.Fatalf("payment_status = %q; want refunded", status)
	}
}

// TestRefundBookingPayment_failureRevertsClaim proves a Stripe error leaves the
// booking payable-again: the claim reverts to paid so a later cancel retries
// instead of silently keeping the money.
func TestRefundBookingPayment_failureRevertsClaim(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)

	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	})

	h.refundBookingPayment(context.Background(), "b-pay")
	var status string
	database.QueryRow(`SELECT payment_status FROM bookings WHERE id='b-pay'`).Scan(&status)
	if status != "paid" {
		t.Fatalf("payment_status = %q after Stripe failure; want paid (claim reverted)", status)
	}
}

// refundJobs counts the stripe.refund jobs queued for b-pay.
func refundJobs(t *testing.T, database *db.DB) int {
	t.Helper()
	var n int
	// The id is the one the worker's sweep uses, so the two never queue a booking twice.
	if err := database.QueryRow(`SELECT COUNT(*) FROM jobs WHERE id = 'stripe.refund:b-pay' AND type = 'stripe.refund' AND payload = '{"booking_id":"b-pay"}'`).Scan(&n); err != nil {
		t.Fatalf("count refund jobs: %v", err)
	}
	return n
}

func paymentStatusOf(t *testing.T, database *db.DB) string {
	t.Helper()
	var s string
	if err := database.QueryRow(`SELECT payment_status FROM bookings WHERE id='b-pay'`).Scan(&s); err != nil {
		t.Fatalf("payment_status: %v", err)
	}
	return s
}

// TestRefundBookingPayment_failureIsRetriedByTheJob proves a refund that Stripe
// refuses at cancel time is not lost: the booking is already cancelled, so no
// later cancel can retry it, and the queued stripe.refund job does.
func TestRefundBookingPayment_failureIsRetriedByTheJob(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	var fail atomic.Bool
	fail.Store(true)
	var calls atomic.Int32
	var keys []string
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"unavailable"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
	})
	ctx := context.Background()
	h.refundBookingPayment(ctx, "b-pay")
	if got := refundJobs(t, database); got != 1 {
		t.Fatalf("stripe.refund jobs = %d after a failed refund; want 1", got)
	}
	// Stripe still failing: the job reports an error so the worker retries it.
	if err := h.JobStripeRefund(ctx, "", `{"booking_id":"b-pay"}`); err == nil {
		t.Fatal("JobStripeRefund returned nil while Stripe fails; want an error so the worker retries")
	}
	if got := paymentStatusOf(t, database); got != "paid" {
		t.Fatalf("payment_status = %q after a failed retry; want paid", got)
	}
	fail.Store(false)
	if err := h.JobStripeRefund(ctx, "", `{"booking_id":"b-pay"}`); err != nil {
		t.Fatalf("JobStripeRefund: %v", err)
	}
	if got := paymentStatusOf(t, database); got != "refunded" {
		t.Fatalf("payment_status = %q; want refunded", got)
	}
	// A further run (a redelivered job) does not call Stripe again.
	if err := h.JobStripeRefund(ctx, "", `{"booking_id":"b-pay"}`); err != nil {
		t.Fatalf("JobStripeRefund after refund: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("Stripe refund called %d times; want 3 (cancel, failed retry, retry)", calls.Load())
	}
	for _, k := range keys {
		if k != "refund:b-pay" {
			t.Fatalf("Idempotency-Key = %q; want refund:b-pay on every attempt", k)
		}
	}
}

// TestRefundBookingPayment_queuesBeforeCallingStripe proves the retry is queued
// even when the inline refund succeeds, so a process that dies mid-call still
// leaves the refund to the worker; the job then finds the row refunded.
func TestRefundBookingPayment_queuesBeforeCallingStripe(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	var queuedAtCall atomic.Int32
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		var n int32
		_ = database.QueryRow(`SELECT COUNT(*) FROM jobs WHERE type = 'stripe.refund'`).Scan(&n)
		queuedAtCall.Store(n)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
	})
	h.refundBookingPayment(context.Background(), "b-pay")
	if queuedAtCall.Load() != 1 {
		t.Fatalf("refund jobs queued when Stripe was called = %d; want 1", queuedAtCall.Load())
	}
}

// TestJobStripeRefund_refusesWhatItMayNotRefund gives the job rows and payloads it
// must leave alone: it never calls Stripe for them and never asks for a retry.
func TestJobStripeRefund_refusesWhatItMayNotRefund(t *testing.T) {
	cases := []struct {
		name, status, paymentStatus, intent, payload string
	}{
		{"booking not cancelled", "confirmed", "paid", "pi_test_123", `{"booking_id":"b-pay"}`},
		{"already refunded", "cancelled", "refunded", "pi_test_123", `{"booking_id":"b-pay"}`},
		{"never paid", "cancelled", "pending", "pi_test_123", `{"booking_id":"b-pay"}`},
		{"free booking", "cancelled", "none", "pi_test_123", `{"booking_id":"b-pay"}`},
		{"no payment intent", "cancelled", "paid", "", `{"booking_id":"b-pay"}`},
		{"unknown booking", "cancelled", "paid", "pi_test_123", `{"booking_id":"b-nope"}`},
		{"empty booking id", "cancelled", "paid", "pi_test_123", `{"booking_id":""}`},
		{"not JSON", "cancelled", "paid", "pi_test_123", `refund b-pay`},
		{"wrong type", "cancelled", "paid", "pi_test_123", `{"booking_id":42}`},
		{"SQL in the id", "cancelled", "paid", "pi_test_123", `{"booking_id":"b-pay' OR '1'='1"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, database, _ := newRefundTestSetup(t)
			if _, err := database.Exec(`UPDATE bookings SET status=?, payment_status=?, stripe_payment_intent_id=? WHERE id='b-pay'`,
				tc.status, tc.paymentStatus, tc.intent); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
			})
			if err := h.JobStripeRefund(context.Background(), "", tc.payload); err != nil {
				t.Fatalf("JobStripeRefund: %v; want nil (nothing to retry)", err)
			}
			if calls.Load() != 0 {
				t.Fatalf("Stripe refund called %d times; want 0", calls.Load())
			}
			if got := paymentStatusOf(t, database); got != tc.paymentStatus {
				t.Fatalf("payment_status = %q; want it unchanged at %q", got, tc.paymentStatus)
			}
		})
	}
}

// TestJobStripeRefund_finishesAStuckClaim covers a row left at 'refunding' (the
// process died during the Stripe call, or the revert failed): the job retries it
// under the same idempotency key.
func TestJobStripeRefund_finishesAStuckClaim(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled', payment_status='refunding' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	var key string
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		key = r.Header.Get("Idempotency-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
	})
	if err := h.JobStripeRefund(context.Background(), "", `{"booking_id":"b-pay"}`); err != nil {
		t.Fatalf("JobStripeRefund: %v", err)
	}
	if key != "refund:b-pay" {
		t.Fatalf("Idempotency-Key = %q; want refund:b-pay", key)
	}
	if got := paymentStatusOf(t, database); got != "refunded" {
		t.Fatalf("payment_status = %q; want refunded", got)
	}
}

// TestRefundBookingPayment_noStripeQueuesTheRefund: payments switched off after a
// booking was paid. The refund is queued, and the job keeps failing visibly
// instead of the refund being dropped.
func TestRefundBookingPayment_noStripeQueuesTheRefund(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	h.refundBookingPayment(context.Background(), "b-pay")
	if got := refundJobs(t, database); got != 1 {
		t.Fatalf("stripe.refund jobs = %d with payments unconfigured; want 1", got)
	}
	if err := h.JobStripeRefund(context.Background(), "", `{"booking_id":"b-pay"}`); err == nil {
		t.Fatal("JobStripeRefund returned nil with payments unconfigured; want an error")
	}
	if got := paymentStatusOf(t, database); got != "paid" {
		t.Fatalf("payment_status = %q; want paid", got)
	}
}

// TestRefundBookingPayment_outOfTimeStillQueuesTheRefund: the caller's time ran out before
// or while the settings were read. The refund is queued all the same.
func TestRefundBookingPayment_outOfTimeStillQueuesTheRefund(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.refundBookingPayment(ctx, "b-pay")
	if got := refundJobs(t, database); got != 1 {
		t.Fatalf("stripe.refund jobs = %d after the caller's time ran out; want 1", got)
	}
	if got := paymentStatusOf(t, database); got != "paid" {
		t.Fatalf("payment_status = %q; want paid", got)
	}
}

// TestRefundBookingPayment_outOfTimeDuringTheCallGivesTheClaimBack: the time runs out while
// Stripe is answering. The claim is given back and the queued job finishes the refund.
func TestRefundBookingPayment_outOfTimeDuringTheCallGivesTheClaimBack(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		// The server only notices a caller that hangs up once the body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		cancel()
		<-r.Context().Done()
	})
	h.refundBookingPayment(ctx, "b-pay")
	if got := paymentStatusOf(t, database); got != "paid" {
		t.Fatalf("payment_status = %q; want paid (claim given back)", got)
	}
	if got := refundJobs(t, database); got != 1 {
		t.Fatalf("stripe.refund jobs = %d; want 1", got)
	}
}

// TestCancelSideEffects_aSlowRefundLeavesTimeForTheRest: Stripe does not answer in time. The
// host and the attendee are told about the cancellation all the same.
func TestCancelSideEffects_aSlowRefundLeavesTimeForTheRest(t *testing.T) {
	was := cancelRefundTimeout
	cancelRefundTimeout = 300 * time.Millisecond
	t.Cleanup(func() { cancelRefundTimeout = was })
	f := newHostMailFixture(t)
	if _, err := f.h.db.Exec(`UPDATE bookings SET payment_status='paid', stripe_payment_intent_id='pi_slow' WHERE id = ?`, f.b.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.h.bookingSvc.CancelByID(context.Background(), f.b.ID, "conflict"); err != nil {
		t.Fatal(err)
	}
	b, err := f.h.bookingSvc.Get(context.Background(), f.b.ID)
	if err != nil {
		t.Fatal(err)
	}
	arrived := make(chan struct{}, 1)
	refundTestClient(t, f.h, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})
	start := time.Now()
	f.h.cancelSideEffects(*b)
	// Far above the 300ms set here, below the refund's normal 30 seconds.
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("cancelSideEffects took %s; the refund's own limit did not end it", took)
	}
	select {
	case <-arrived:
	default:
		t.Error("the refund never reached Stripe")
	}
	for _, to := range []string{bookingHostEmail, bookerEmail} {
		if f.cap.find(to) == nil {
			t.Errorf("no cancellation email to %s; sent to: %v", to, f.cap.recipients())
		}
	}
}

// TestCancelSideEffects_refundsWhenTheMailDataCannotBeLoaded: the host is unknown, so no
// cancellation mail can be built. The payment is refunded all the same.
func TestCancelSideEffects_refundsWhenTheMailDataCannotBeLoaded(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
	})
	h.cancelSideEffects(booking.Booking{ID: "b-pay", EventTypeID: "et-pay", HostID: "no-such-user"})
	if got := paymentStatusOf(t, database); got != "refunded" {
		t.Fatalf("payment_status = %q; want refunded", got)
	}
}

// TestConfirmPaidBooking_releasedHoldIsRefundedNotConfirmed: the payment webhook
// arrives after the hold was released (status cancelled, payment still pending).
// The booking must stay cancelled, send no confirmation, and be refunded; a
// redelivery of the same webhook changes nothing.
func TestConfirmPaidBooking_releasedHoldIsRefundedNotConfirmed(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	cap := &captureMailer{}
	h.SetMailer(cap, "https://calnode.example.com")
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled', payment_status='pending', stripe_payment_intent_id='' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var intent string
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseForm()
		intent = r.PostForm.Get("payment_intent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
	})
	ctx := context.Background()
	h.confirmPaidBooking(ctx, "b-pay", "cs_1", "pi_late", 5000, "usd")
	h.confirmPaidBooking(ctx, "b-pay", "cs_1", "pi_late", 5000, "usd") // Stripe redelivers

	var status string
	var amount int
	if err := database.QueryRow(`SELECT status, amount_paid_cents FROM bookings WHERE id='b-pay'`).Scan(&status, &amount); err != nil {
		t.Fatal(err)
	}
	if status != "cancelled" {
		t.Fatalf("status = %q; want cancelled (the hold was released)", status)
	}
	if got := paymentStatusOf(t, database); got != "refunded" {
		t.Fatalf("payment_status = %q; want refunded", got)
	}
	if amount != 5000 {
		t.Fatalf("amount_paid_cents = %d; want 5000 recorded", amount)
	}
	if calls.Load() != 1 || intent != "pi_late" {
		t.Fatalf("Stripe refund calls = %d for %q; want 1 for pi_late", calls.Load(), intent)
	}
	// confirmPaidBooking returns before it would start the confirmation goroutine,
	// so this only gives a wrongly started one time to show up.
	time.Sleep(200 * time.Millisecond)
	if got := cap.recipients(); len(got) != 0 {
		t.Fatalf("confirmation mail sent to %v for a released hold; want none", got)
	}
}

// TestRefundBookingPayment_noRetryQueuedNoStripeCall: if the retry cannot be
// queued, the claim is rolled back and Stripe is not called, so the booking is
// never left mid-refund without a job to finish it.
func TestRefundBookingPayment_noRetryQueuedNoStripeCall(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
	})
	// The queue is unwritable: every INSERT INTO jobs fails.
	if _, err := database.Exec(`ALTER TABLE jobs RENAME TO jobs_unavailable`); err != nil {
		t.Fatal(err)
	}
	h.refundBookingPayment(context.Background(), "b-pay")
	if calls.Load() != 0 {
		t.Fatalf("Stripe refund called %d times with no retry queued; want 0", calls.Load())
	}
	if got := paymentStatusOf(t, database); got != "paid" {
		t.Fatalf("payment_status = %q; want paid (claim rolled back)", got)
	}
}

// revertClaim puts b-pay's refund claim back to paid, as an attempt Stripe refused
// does, and reports whether it did. It runs on the test server's goroutine.
func revertClaim(t *testing.T, database *db.DB) bool {
	t.Helper()
	res, err := database.Exec(`UPDATE bookings SET payment_status='paid' WHERE id='b-pay' AND payment_status='refunding'`)
	if err != nil {
		t.Errorf("revert the claim: %v", err)
		return false
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Errorf("revert the claim: %d rows, err %v; want 1", n, err)
		return false
	}
	return true
}

// TestRefundBookingPayment_refundedEvenIfTheJobRevertedTheClaim is the same overlap
// the other way round: the job is refused and reverts the row while the inline
// attempt's own call succeeds.
func TestRefundBookingPayment_refundedEvenIfTheJobRevertedTheClaim(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		if !revertClaim(t, database) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
	})
	h.refundBookingPayment(context.Background(), "b-pay")
	if got := paymentStatusOf(t, database); got != "refunded" {
		t.Fatalf("payment_status = %q after Stripe refunded; want refunded", got)
	}
}

// TestRefundReleasedHold_movesTheChangeTime: a payment for a hold released long ago
// is recorded with a new change time, so the worker's backstop, which looks at the
// last 7 days, covers the booking too.
func TestRefundReleasedHold_movesTheChangeTime(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	old := time.Now().UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339Nano)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled', payment_status='pending',
		stripe_payment_intent_id='', created_at=?, updated_at=? WHERE id='b-pay'`, old, old); err != nil {
		t.Fatal(err)
	}
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	// Stripe refuses for now, so the payment stays recorded as paid with its refund queued.
	if err := h.confirmPaidBooking(context.Background(), "b-pay", "cs_1", "pi_late", 4200, "cad"); err != nil {
		t.Fatal(err)
	}
	if got := paymentStatusOf(t, database); got != "paid" {
		t.Fatalf("payment_status = %q; want paid", got)
	}
	var changed string
	if err := database.QueryRow(`SELECT updated_at FROM bookings WHERE id='b-pay'`).Scan(&changed); err != nil {
		t.Fatal(err)
	}
	if since := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339); changed <= since {
		t.Fatalf("updated_at = %q; want it moved to now, inside the backstop's window", changed)
	}
}

// TestJobStripeRefund_refundedEvenIfAnInlineAttemptRevertedTheClaim: an inline
// refund overlapping the job gets Stripe's refusal for the concurrent same-key
// request and reverts the row to paid while the job's own call succeeds. The row
// must still end refunded, not paid with the job done.
func TestJobStripeRefund_refundedEvenIfAnInlineAttemptRevertedTheClaim(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	if _, err := database.Exec(`UPDATE bookings SET status='cancelled' WHERE id='b-pay'`); err != nil {
		t.Fatal(err)
	}
	refundTestClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		// The overlapping inline attempt reverts its claim during the job's call.
		if !revertClaim(t, database) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
	})
	if err := h.JobStripeRefund(context.Background(), "", `{"booking_id":"b-pay"}`); err != nil {
		t.Fatalf("JobStripeRefund: %v", err)
	}
	if got := paymentStatusOf(t, database); got != "refunded" {
		t.Fatalf("payment_status = %q after Stripe refunded; want refunded", got)
	}
}

// TestPaidBooking_paidInAnotherCurrency: Stripe can let the booker pay in their own
// currency, and with older API versions the event then carries that amount. The checkout is
// the booking's own, so the payment counts.
func TestPaidBooking_paidInAnotherCurrency(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	h.SetMailer(&captureMailer{}, "https://calnode.example.com")
	mustExec(t, database, `UPDATE event_types SET price_cents = 2500, currency = 'cad' WHERE id = 'et-pay'`)
	mustExec(t, database, `UPDATE bookings SET payment_status = 'pending', stripe_payment_intent_id = '' WHERE id = 'b-pay'`)
	if err := h.confirmPaidBooking(context.Background(), "b-pay", "cs_1", "pi_1", 1840, "usd"); err != nil {
		t.Fatal(err)
	}
	var amount int
	var currency string
	if err := database.QueryRow(`SELECT amount_paid_cents, amount_paid_currency FROM bookings WHERE id = 'b-pay'`).Scan(&amount, &currency); err != nil {
		t.Fatal(err)
	}
	if got := paymentStatusOf(t, database); got != "paid" || amount != 1840 || currency != "usd" {
		t.Errorf("payment = %s, %d %s; want paid, 1840 usd as Stripe says", got, amount, currency)
	}
}
