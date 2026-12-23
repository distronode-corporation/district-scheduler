package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/stripe"
)

// heldBooking adds a booking waiting for a payment, made age ago.
func (p *refundPlatform) heldBooking(t *testing.T, id, status string, age time.Duration) time.Time {
	t.Helper()
	p.booking(t, id, status, "pending", "")
	created := time.Now().UTC().Add(-age)
	p.exec(t, `UPDATE bookings SET created_at = ?, stripe_session_id = ? WHERE id = ?`,
		created.Format(time.RFC3339Nano), "cs_"+id, id)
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
		_, _ = w.Write([]byte(`{"id":"cs_1","url":"https://checkout.example/cs_1"}`))
	}))
	t.Cleanup(srv.Close)
	sc, err := stripe.New("sk_test_x", "", "")
	if err != nil {
		t.Fatal(err)
	}
	sc.SetAPIBase(srv.URL)
	url, err := h.startBookingCheckout(context.Background(), sc, "deleted", 2500, "cad", "Call", "et-pay", "a@example.com")
	if err == nil || url != "" {
		t.Errorf("checkout = %q, %v; want no link and an error", url, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v; want the missing booking", err)
	}
}
