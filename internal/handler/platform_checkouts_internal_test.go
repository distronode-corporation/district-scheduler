package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/stripe"
)

// heldBooking adds a booking waiting for a payment, made age ago.
func (p *refundPlatform) heldBooking(t *testing.T, id, status string, age time.Duration) time.Time {
	t.Helper()
	p.booking(t, id, status, "pending", "")
	created := time.Now().UTC().Add(-age)
	sessionID := "cs_" + id
	if id == "b-pay" {
		sessionID = "cs_1"
	}
	p.exec(t, `UPDATE bookings SET created_at = ?, stripe_session_id = ?,
		stripe_expected_amount_cents = 2500, stripe_expected_currency = 'cad' WHERE id = ?`,
		created.Format(time.RFC3339Nano), sessionID, id)
	return created
}

type checkoutRefusal struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	Count   int    `json:"count"`
	RetryAt string `json:"retry_at"`
}

// A delete while a booker can still pay is refused, the payment that then arrives is
// recorded, and the delete works once it is.
func TestDeleteWorkspace_refusedWhileACheckoutIsOpen(t *testing.T) {
	p := newRefundPlatform(t)
	p.heldBooking(t, "older", "confirmed", 20*time.Minute)
	newest := p.heldBooking(t, "b-pay", "confirmed", time.Minute)
	p.heldBooking(t, "too-old-to-pay", "confirmed", time.Hour)

	rec := p.do(http.MethodDelete, "acme", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete = %d %s; want 409", rec.Code, rec.Body.String())
	}
	var out checkoutRefusal
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Error != "open_checkouts" || out.Message == "" || out.Count != 2 {
		t.Errorf("refusal = %+v; want open_checkouts with a message and count 2", out)
	}
	retry, err := time.Parse(time.RFC3339, out.RetryAt)
	if err != nil || retry.Before(newest.Add(checkoutHoldWindow)) || retry.After(newest.Add(time.Hour)) {
		t.Errorf("retry_at = %q (%v); want it after the newest checkout has ended, within the hour", out.RetryAt, err)
	}

	if code := deliverPaid(t, p.h.workspaceForJob("acme")); code != http.StatusOK {
		t.Fatalf("payment webhook = %d; want 200", code)
	}
	if got := p.paymentStatus(t, "b-pay"); got != "paid" {
		t.Errorf("payment_status = %q; want paid", got)
	}
	p.exec(t, `UPDATE bookings SET created_at = '2020-01-01T00:00:00Z' WHERE id = 'older'`)
	if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusOK {
		t.Errorf("delete with every checkout over = %d %s; want 200", rec.Code, rec.Body.String())
	}
}

// A hold that was cancelled can still be paid until its checkout ends. Another workspace's
// checkout does not block.
func TestDeleteWorkspace_aCancelledHoldCanStillBePaid(t *testing.T) {
	p := newRefundPlatform(t)
	p.heldBooking(t, "bk", "cancelled", time.Minute)
	if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusConflict {
		t.Errorf("delete = %d %s; want 409", rec.Code, rec.Body.String())
	}
	if rec := p.do(http.MethodDelete, "other", ""); rec.Code != http.StatusOK {
		t.Errorf("delete the other workspace = %d %s; want 200", rec.Code, rec.Body.String())
	}
}

// A booking that is gone by the time Stripe has made its checkout page gives no link: nobody
// may pay for it.
func TestStartBookingCheckout_noLinkForABookingThatIsGone(t *testing.T) {
	h, _, _ := newRefundTestSetup(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte(`{"id":"cs_1","url":"https://checkout.example/cs_1"}`)); err != nil {
			t.Errorf("answer the checkout request: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	sc, err := stripe.New("sk_test_x", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sc.SetAPIBase(srv.URL)
	url, err := h.startBookingCheckout(context.Background(), sc, &booking.Booking{ID: "deleted"}, 2500, "cad", "Call", "et-pay", "a@example.com")
	if url != "" || err == nil || !strings.Contains(err.Error(), "booking was deleted") {
		t.Errorf("checkout = %q, %v; want no link and the missing booking", url, err)
	}
}

// created_at is compared as text, with or without a fraction of a second.
func TestCheckoutCutoff_sortsLikeTime(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 45, 0, 100_000_000, time.UTC)
	for created, open := range map[string]bool{
		"2026-12-23T12:00:00.9Z": true, "2026-12-23T12:00:00.100000001Z": true, "2026-12-23T12:00:01Z": true,
		"2026-12-23T11:59:59.999Z": false, "2026-12-23T11:59:59Z": false,
	} {
		if got := created > checkoutCutoff(now); got != open {
			t.Errorf("made %s, at %s: open %v; want %v", created, now.Format(time.RFC3339Nano), got, open)
		}
	}
}
