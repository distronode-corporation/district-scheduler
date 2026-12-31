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

// heldBooking adds a booking waiting for a payment, made age ago for an appointment still ahead.
func (p *refundPlatform) heldBooking(t *testing.T, id, status string, age time.Duration) time.Time {
	t.Helper()
	p.booking(t, id, status, "pending", "")
	created := time.Now().UTC().Add(-age)
	sessionID := "cs_" + id
	if id == "b-pay" {
		sessionID = "cs_1"
	}
	p.exec(t, `UPDATE bookings SET created_at = ?, stripe_session_id = ?, end_at = '2099-01-01T00:00:00Z' WHERE id = ?`,
		created.Format(time.RFC3339Nano), sessionID, id)
	return created
}

type checkoutRefusal struct {
	Error    string `json:"error"`
	Message  string `json:"message"`
	Count    int    `json:"count"`
	UnderWay int    `json:"payments_under_way"`
	RetryAt  string `json:"retry_at"`
}

// refusedForCheckouts deletes the workspace, which has to be refused for open checkouts.
func (p *refundPlatform) refusedForCheckouts(t *testing.T) checkoutRefusal {
	t.Helper()
	rec := p.do(http.MethodDelete, "acme", "")
	var out checkoutRefusal
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("delete = %d %s: %v", rec.Code, rec.Body.String(), err)
	}
	if rec.Code != http.StatusConflict || out.Error != "open_checkouts" || out.Message == "" {
		t.Fatalf("delete = %d %+v; want 409 open_checkouts with a message", rec.Code, out)
	}
	return out
}

// A delete while a booker can still pay is refused, the payment that then arrives is
// recorded, and the delete works once every checkout has ended. An old one counts until Stripe
// has said so; a booking without a checkout counts for its settle window only.
func TestDeleteWorkspace_refusedWhileACheckoutIsOpen(t *testing.T) {
	p := newRefundPlatform(t)
	p.heldBooking(t, "older", "confirmed", 20*time.Minute)
	newest := p.heldBooking(t, "b-pay", "confirmed", time.Minute)
	p.heldBooking(t, "never-heard-of", "cancelled", time.Hour)
	p.heldBooking(t, "no-checkout", "confirmed", time.Hour)
	p.exec(t, `UPDATE bookings SET stripe_session_id = '' WHERE id = 'no-checkout'`)

	out := p.refusedForCheckouts(t)
	if out.Count != 3 || out.UnderWay != 0 {
		t.Errorf("refusal = %+v; want 3 checkouts and no payment under way", out)
	}
	retry, err := time.Parse(time.RFC3339, out.RetryAt)
	if last := newest.Add(slowPaymentWindow); err != nil || retry.Before(last) || retry.After(last.Add(time.Minute)) {
		t.Errorf("retry_at = %q (%v); want 21 days after the newest booking", out.RetryAt, err)
	}

	if code := deliverPaid(t, p.h.workspaceForJob("acme")); code != http.StatusOK {
		t.Fatalf("payment webhook = %d; want 200", code)
	}
	if got := p.paymentStatus(t, "b-pay"); got != "paid" {
		t.Errorf("payment_status = %q; want paid", got)
	}
	for left, id := range []string{"never-heard-of", "older"} {
		if out := p.refusedForCheckouts(t); out.Count != 2-left {
			t.Errorf("refusal before %s expired = %+v; want %d checkouts", id, out, 2-left)
		}
		if err := p.h.workspaceForJob("acme").closeCheckout(context.Background(), id, "cs_"+id); err != nil {
			t.Fatal(err)
		}
	}
	if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusOK {
		t.Errorf("delete with every checkout over = %d %s; want 200", rec.Code, rec.Body.String())
	}
}

// A booking just made has no checkout yet. It holds the delete for as long as one could be made
// and paid, and no longer.
func TestDeleteWorkspace_aBookingWithoutACheckoutCountsForItsSettleWindow(t *testing.T) {
	p := newRefundPlatform(t)
	created := p.heldBooking(t, "b-pay", "confirmed", time.Minute)
	p.exec(t, `UPDATE bookings SET stripe_session_id = '' WHERE id = 'b-pay'`)
	out := p.refusedForCheckouts(t)
	retry, err := time.Parse(time.RFC3339, out.RetryAt)
	if last := created.Add(checkoutSettleWindow); err != nil || out.Count != 1 || retry.Before(last) || retry.After(last.Add(time.Minute)) {
		t.Errorf("refusal = %+v (%v); want one booking, over in %s", out, err, checkoutSettleWindow)
	}
}

// A bank debit is decided days after its hold was released. Until then a delete is refused, and
// the outcome Stripe reports ends that: money that comes goes back first, and a debit that failed
// or a checkout nobody finished leaves nothing to wait for. One that is never decided does not
// block for ever.
func TestDeleteWorkspace_refusedWhileABankDebitIsOpen(t *testing.T) {
	p := newRefundPlatform(t)
	h := p.h.workspaceForJob("acme")
	event := func(name, paid string) {
		t.Helper()
		if code := deliverCheckout(t, h, "checkout.session."+name, "b-pay", paid); code != http.StatusOK {
			t.Fatalf("%s: %d", name, code)
		}
	}
	deleted := func(when string) {
		t.Helper()
		if rec := p.do(http.MethodDelete, "acme", ""); rec.Code != http.StatusOK {
			t.Errorf("%s: delete = %d %s; want 200", when, rec.Code, rec.Body.String())
		}
		p.exec(t, `INSERT INTO workspaces (id, slug, public_host) VALUES ('acme', 'acme', 'acme.example') ON CONFLICT DO NOTHING`)
		p.exec(t, `INSERT INTO users (id, workspace_id, email, name, iana_timezone) VALUES ('host', 'acme', 'h@acme.example', 'H', 'UTC') ON CONFLICT DO NOTHING`)
		p.exec(t, `INSERT INTO event_types (id, workspace_id, user_id, slug, name, duration_minutes) VALUES ('et', 'acme', 'host', 'et', 'E', 30) ON CONFLICT DO NOTHING`)
		p.clear(t)
	}
	debit := func(status string, age time.Duration) time.Time {
		t.Helper()
		created := p.heldBooking(t, "b-pay", status, age)
		event("completed", "unpaid")
		return created
	}

	// Two days on, long after the hold was released.
	created := debit("cancelled", 48*time.Hour)
	out := p.refusedForCheckouts(t)
	if out.Count != 1 || out.UnderWay != 1 {
		t.Errorf("refusal = %+v; want one booking, its payment under way", out)
	}
	if retry, err := time.Parse(time.RFC3339, out.RetryAt); err != nil || retry.Before(created.Add(14*24*time.Hour)) || retry.After(created.Add(30*24*time.Hour)) {
		t.Errorf("retry_at = %q (%v); want it two to four weeks after the booking", out.RetryAt, err)
	}
	event("async_payment_succeeded", "paid")
	if got := p.paymentStatus(t, "b-pay"); got != "refunded" {
		t.Errorf("payment_status = %q after the money came; want refunded", got)
	}
	deleted("after the refund")

	debit("cancelled", 48*time.Hour)
	event("async_payment_failed", "unpaid")
	deleted("after the debit failed")

	// The event that says a debit is under way was lost. The delete waits all the same, does not
	// call it a payment, and goes through once Stripe has said how the checkout ended.
	for _, ending := range []string{"expired", "async_payment_failed"} {
		p.heldBooking(t, "b-pay", "cancelled", 48*time.Hour)
		if out := p.refusedForCheckouts(t); out.Count != 1 || out.UnderWay != 0 || strings.Contains(out.Message, "under way") {
			t.Errorf("refusal = %+v; want one checkout, and no payment we know of", out)
		}
		event(ending, "unpaid")
		deleted("after a checkout nobody heard of: " + ending)
	}

	// Stripe does not promise an order. Money that comes after all still goes back.
	debit("cancelled", 48*time.Hour)
	event("async_payment_failed", "unpaid")
	event("async_payment_succeeded", "paid")
	if got := p.paymentStatus(t, "b-pay"); got != "refunded" {
		t.Errorf("payment_status = %q for money after a failure; want refunded", got)
	}
	deleted("after that refund")

	for _, status := range []string{"confirmed", "cancelled"} { // cancelled by the booker, say
		p.heldBooking(t, "b-pay", status, 35*time.Minute)
		event("expired", "unpaid")
		deleted("after the checkout expired, " + status)
	}

	debit("cancelled", 22*24*time.Hour)
	deleted("with an outcome that never came")
	p.heldBooking(t, "b-pay", "cancelled", 22*24*time.Hour)
	deleted("with a checkout nobody heard of for 22 days")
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
func TestCreatedAfter_sortsLikeTime(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 45, 0, 100_000_000, time.UTC)
	for created, open := range map[string]bool{
		"2026-12-23T12:00:00.9Z": true, "2026-12-23T12:00:00.100000001Z": true, "2026-12-23T12:00:01Z": true,
		"2026-12-23T11:59:59.999Z": false, "2026-12-23T11:59:59Z": false,
	} {
		if got := created > createdAfter(now, checkoutSettleWindow); got != open {
			t.Errorf("made %s, at %s: open %v; want %v", created, now.Format(time.RFC3339Nano), got, open)
		}
	}
}
