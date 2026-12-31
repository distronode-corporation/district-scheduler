package handler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
	"github.com/calnode/calnode/internal/secret"
	"github.com/calnode/calnode/internal/stripe"
)

// deliverPaid posts a signed checkout.session.completed for b-pay and returns the answer
// Stripe would see.
func deliverPaid(t *testing.T, h *Handler) int {
	t.Helper()
	return deliverPaidFor(t, h, "b-pay")
}

func deliverPaidFor(t *testing.T, h *Handler, bookingID string) int {
	t.Helper()
	return deliverCheckout(t, h, "checkout.session.completed", bookingID, "paid")
}

// deliverCheckout posts a signed event about the checkout cs_1 of a booking.
func deliverCheckout(t *testing.T, h *Handler, eventType, bookingID, paymentStatus string) int {
	t.Helper()
	const whsec = "whsec_durability"
	if h.getStripe() == nil || !h.getStripe().WebhookConfigured() {
		sc, err := stripe.New("sk_test_x", "", whsec)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"id":"re_test","status":"succeeded"}`))
		}))
		t.Cleanup(srv.Close)
		sc.SetAPIBase(srv.URL)
		h.SetStripe(sc)
	}
	body := `{"type":"` + eventType + `","data":{"object":{"id":"cs_1","payment_status":"` + paymentStatus + `",` +
		`"payment_intent":"pi_paid","amount_total":2500,"currency":"cad","metadata":{"booking_id":"` + bookingID + `"}}}}`
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(whsec))
	fmt.Fprintf(mac, "%s.%s", ts, body)
	req := httptest.NewRequest(http.MethodPost, "/v1/stripe/webhook", strings.NewReader(body))
	req.Header.Set("Stripe-Signature", "t="+ts+",v1="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	h.StripeWebhook(rec, req)
	return rec.Code
}

func mustExec(t *testing.T, database *db.DB, query string, args ...any) {
	t.Helper()
	if _, err := database.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// A payment that could not be recorded is not acknowledged, for a held booking and for one
// whose hold was released, and the redelivery then records it. Another delivery after that
// is a 200 that changes nothing.
func TestStripeWebhook_unrecordedPaymentIsRedelivered(t *testing.T) {
	cases := []struct{ name, status, breakIt, repair, want string }{
		{"held booking", "confirmed",
			`ALTER TABLE bookings RENAME TO bookings_unavailable`,
			`ALTER TABLE bookings_unavailable RENAME TO bookings`, "paid"},
		{"released hold", "cancelled",
			`ALTER TABLE bookings RENAME COLUMN updated_at TO updated_at_unavailable`,
			`ALTER TABLE bookings RENAME COLUMN updated_at_unavailable TO updated_at`, "refunded"},
		{"released hold, refund job not queued", "cancelled",
			`ALTER TABLE jobs RENAME TO jobs_unavailable`,
			`ALTER TABLE jobs_unavailable RENAME TO jobs`, "refunded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, database, _ := newRefundTestSetup(t)
			mustExec(t, database, `UPDATE bookings SET status = ?, payment_status = 'pending', stripe_payment_intent_id = '' WHERE id = 'b-pay'`, tc.status)
			mustExec(t, database, tc.breakIt)
			if code := deliverPaid(t, h); code < 500 {
				t.Errorf("unrecorded payment answered %d; want a 5xx, or Stripe never sends it again", code)
			}
			mustExec(t, database, tc.repair)
			if got := paymentStatusOf(t, database); got != "pending" {
				t.Fatalf("payment_status = %q after the failed delivery; want pending", got)
			}
			for i := range 2 {
				if code := deliverPaid(t, h); code != http.StatusOK {
					t.Fatalf("delivery %d after the repair = %d; want 200", i+1, code)
				}
				if got := paymentStatusOf(t, database); got != tc.want {
					t.Fatalf("payment_status = %q after delivery %d; want %q", got, i+1, tc.want)
				}
			}
		})
	}
}

// Once the payment is recorded, a failure to load what the confirmation needs is still a
// 200: a redelivery finds the booking paid and does nothing.
func TestStripeWebhook_recordedPaymentIsAcknowledged(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	mustExec(t, database, `UPDATE bookings SET payment_status = 'pending' WHERE id = 'b-pay'`)
	mustExec(t, database, `ALTER TABLE booking_attendees RENAME TO booking_attendees_unavailable`)
	if code := deliverPaid(t, h); code != http.StatusOK {
		t.Errorf("recorded payment answered %d; want 200", code)
	}
	if got := paymentStatusOf(t, database); got != "paid" {
		t.Errorf("payment_status = %q; want paid", got)
	}
}

// Multi-tenant, a database error while finding the booking's workspace is not "no such
// booking": the event has to come again.
func TestStripeWebhook_unresolvedWorkspaceOnADatabaseErrorIsRedelivered(t *testing.T) {
	h := newCacheHandler(t, true)
	mustExec(t, h.db, `ALTER TABLE bookings RENAME TO bookings_unavailable`)
	if code := deliverPaid(t, h); code < 500 {
		t.Errorf("answered %d; want a 5xx", code)
	}
}

// A failed read of the settings is not remembered; "not configured" is.
func TestGetStripe_doesNotCacheAFailedLoad(t *testing.T) {
	h, database, _ := newRefundTestSetup(t)
	enc, err := secret.Encrypt(h.encKey, "sk_test_x")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, database, `INSERT INTO server_settings (id) VALUES (1) ON CONFLICT DO NOTHING`)
	mustExec(t, database, `UPDATE server_settings SET stripe_secret_key_enc = ? WHERE id = 1`, enc)
	mustExec(t, database, `ALTER TABLE server_settings RENAME TO server_settings_unavailable`)
	if h.getStripe() != nil {
		t.Fatal("a client was built with no settings to read")
	}
	mustExec(t, database, `ALTER TABLE server_settings_unavailable RENAME TO server_settings`)
	if h.getStripe() == nil {
		t.Fatal("one failed read left payments unconfigured")
	}

	unset := newCacheHandler(t, false)
	if unset.getStripe() != nil || unset.stripeCache.size() != 1 {
		t.Errorf("unconfigured payments: cache size %d; want the nil cached", unset.stripeCache.size())
	}
}

// Stripe never answers. The attempt ends by itself, although the worker's context has no
// deadline, and gives its claim back although its own context has expired by then.
func TestJobStripeRefund_timesOutAndGivesTheClaimBack(t *testing.T) {
	old := refundJobTimeout
	refundJobTimeout = 500 * time.Millisecond
	t.Cleanup(func() { refundJobTimeout = old })

	h, database, _ := newRefundTestSetup(t)
	mustExec(t, database, `UPDATE bookings SET status = 'cancelled' WHERE id = 'b-pay'`)
	refundTestClient(t, h, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // lets the server see the client go away
		<-r.Context().Done()
	})
	start := time.Now()
	if err := h.JobStripeRefund(context.Background(), "", `{"booking_id":"b-pay"}`); err == nil {
		t.Error("JobStripeRefund = nil; want an error, so the worker retries")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the attempt took %s; want it bounded by refundJobTimeout", took)
	}
	if got := paymentStatusOf(t, database); got != "paid" {
		t.Errorf("payment_status = %q; want the claim given back", got)
	}
}

// The one SQLite connection is busy for longer than a refund attempt may take. The refund
// gives up and says why, and is retried. Any other caller waits for the settings: told that
// payments are off, a booking would give up its hold.
func TestGetStripe_waitsForABusyDatabase(t *testing.T) {
	if dbtest.PostgresDSN() != "" {
		t.Skip("holds SQLite's single connection")
	}
	h, database, _ := newRefundTestSetup(t)
	enc, err := secret.Encrypt(h.encKey, "sk_test_x")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, database, `INSERT INTO server_settings (id) VALUES (1) ON CONFLICT DO NOTHING`)
	mustExec(t, database, `UPDATE server_settings SET stripe_secret_key_enc = ? WHERE id = 1`, enc)
	tx, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck

	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if sc, err := h.loadStripe(short); sc != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("loadStripe past its deadline = %v, %v; want the deadline as the error", sc, err)
	}
	got := make(chan bool, 1)
	go func() { got <- h.getStripe() != nil }()
	select {
	case <-got:
		t.Fatal("getStripe did not wait for the database")
	case <-time.After(5500 * time.Millisecond):
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if !<-got {
		t.Error("getStripe answered nil once the database was free; want the client")
	}
}

// The attempt and the write of its outcome must fit in the worker's
// 30-second job lock, or the job is taken for crashed while it still runs.
func TestJobStripeRefund_fitsInTheJobLock(t *testing.T) {
	const jobLock = 30 * time.Second
	if total := refundJobTimeout + refundJobRecordTimeout; total >= jobLock {
		t.Errorf("one attempt can take %s; want under %s", total, jobLock)
	}
}
