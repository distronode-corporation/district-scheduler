package handler_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/stripe"
	"github.com/calnode/calnode/internal/uid"
)

const testWebhookSecret = "whsec_paid_booking_test"

// fakeCheckout answers Stripe's Checkout session create with a numbered session, or
// with a Stripe error when told to, and keeps the forms it was sent.
type fakeCheckout struct {
	mu    sync.Mutex
	forms []map[string]string
	fail  bool
	asked func() // runs while Stripe is being asked for a session
}

func (f *fakeCheckout) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if f.asked != nil {
		f.asked()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	form := map[string]string{}
	for k := range r.PostForm {
		form[k] = r.PostForm.Get(k)
	}
	f.forms = append(f.forms, form)
	if f.fail || r.URL.Path != "/v1/checkout/sessions" {
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = fmt.Fprint(w, `{"error":{"message":"Your card was declined."}}`)
		return
	}
	n := len(f.forms)
	_, _ = fmt.Fprintf(w, `{"id":"cs_test_%d","url":"https://checkout.example/pay/cs_test_%d"}`, n, n)
}

// signedStripeEvent posts a Stripe event signed with the workspace's webhook secret, or
// with a forged signature.
func signedStripeEvent(t *testing.T, h *handler.Handler, body string, forged bool) int {
	t.Helper()
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(testWebhookSecret))
	mac.Write([]byte(ts + "." + body))
	sig := hex.EncodeToString(mac.Sum(nil))
	if forged {
		sig = strings.Repeat("0", len(sig))
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/stripe/webhook", strings.NewReader(body))
	req.Header.Set("Stripe-Signature", "t="+ts+",v1="+sig)
	rec := httptest.NewRecorder()
	h.StripeWebhook(rec, req)
	return rec.Code
}

func checkoutEvent(typ, session, bookingID, paid string) string {
	return fmt.Sprintf(`{"id":"evt_%s","type":%q,"data":{"object":{"id":%q,"payment_status":%q,`+
		`"payment_intent":"pi_%s","amount_total":2500,"currency":"cad","metadata":{"booking_id":%q}}}}`,
		session, typ, session, paid, session, bookingID)
}

func postPaidBooking(t *testing.T, h *handler.Handler, slug, startAt, email, idemKey string) (int, map[string]any) {
	t.Helper()
	body := fmt.Sprintf(`{"event_type_slug":%q,"start_at":%q,"name":"Payer","email":%q,"timezone":"UTC"}`, slug, startAt, email)
	req := httptest.NewRequest(http.MethodPost, "/v1/bookings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	rec := httptest.NewRecorder()
	h.CreateBooking(rec, req)
	out := map[string]any{}
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		out = mustJSON(t, rec, rec.Code, "book")
	}
	return rec.Code, out
}

// TestPaidBooking_holdsTheSlotUntilStripeSaysPaid follows a priced event type through
// Stripe Checkout: the booking is a pending hold with a checkout link, a signed
// "completed" event marks it paid exactly once, an "expired" event frees the slot, a
// forged event changes nothing, and a Checkout failure or a missing Stripe client never
// leaves a hold behind.
func TestPaidBooking_holdsTheSlotUntilStripeSaysPaid(t *testing.T) {
	h, database, apiKey, _ := setupWorkspaceWithDB(t)
	seedFullAvailability(t, h, apiKey)
	fake := &fakeCheckout{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	sc, err := stripe.New("sk_test_paid", "pk_test_paid", testWebhookSecret)
	if err != nil {
		t.Fatal(err)
	}
	sc.SetAPIBase(srv.URL)
	h.SetStripe(sc)

	slug := "paid-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug+`","name":"Strategy call","duration_minutes":30}`)
	if code, out := patchET(t, h, apiKey, slug, `{"price_cents":2500,"currency":"cad"}`); code != http.StatusOK {
		t.Fatalf("set price: %d %v", code, out)
	}
	day := "2026-06-15" // the test clock is 2026-06-01
	at := func(hhmm string) string { return day + "T" + hhmm + ":00Z" }
	state := func(id string) (status, payment string) {
		t.Helper()
		if err := database.QueryRow(`SELECT status, COALESCE(payment_status,'') FROM bookings WHERE id = ?`, id).Scan(&status, &payment); err != nil {
			t.Fatal(err)
		}
		return
	}

	// The hold waits for its payment from the start: the calendar reconciler invites the
	// booker of any other confirmed booking, however far the checkout got.
	fake.asked = func() {
		var payment string
		if err := database.QueryRow(`SELECT payment_status FROM bookings`).Scan(&payment); err != nil || payment != "pending" {
			t.Errorf("payment_status while Stripe is asked for a session = %q (%v); want pending", payment, err)
		}
	}

	// A paid booking answers with the checkout link, not a confirmation, and replays it.
	code, out := postPaidBooking(t, h, slug, at("10:00"), "payer@example.com", "idem-paid-1")
	if code != http.StatusOK || out["payment_required"] != true || out["checkout_url"] != "https://checkout.example/pay/cs_test_1" {
		t.Fatalf("paid booking: %d %v", code, out)
	}
	fake.asked = nil
	paidID := out["booking_id"].(string)
	form := fake.forms[0]
	if form["line_items[0][price_data][unit_amount]"] != "2500" || form["line_items[0][price_data][currency]"] != "cad" ||
		form["metadata[booking_id]"] != paidID || form["customer_email"] != "payer@example.com" ||
		!strings.Contains(form["success_url"], "/book/"+slug+"?paid=1") {
		t.Errorf("checkout form = %v", form)
	}
	if s, p := state(paidID); s != "confirmed" || p != "pending" {
		t.Errorf("held booking = %s/%s, want confirmed/pending", s, p)
	}
	var expectedAmount int
	var expectedCurrency string
	if err := database.QueryRow(`SELECT stripe_expected_amount_cents, stripe_expected_currency FROM bookings WHERE id = ?`, paidID).
		Scan(&expectedAmount, &expectedCurrency); err != nil {
		t.Fatal(err)
	}
	if expectedAmount != 2500 || expectedCurrency != "cad" {
		t.Errorf("stored checkout price = %d %q, want 2500 cad", expectedAmount, expectedCurrency)
	}
	code2, again := postPaidBooking(t, h, slug, at("10:00"), "payer@example.com", "idem-paid-1")
	if code2 != http.StatusOK || again["booking_id"] != paidID || len(fake.forms) != 1 {
		t.Errorf("idempotent replay: %d %v, checkout calls %d", code2, again, len(fake.forms))
	}
	if code, _ := postPaidBooking(t, h, slug, at("10:30"), "payer@example.com", "idem-paid-1"); code != http.StatusUnprocessableEntity {
		t.Errorf("same key, different body: %d, want 422", code)
	}
	if code, _ := postPaidBooking(t, h, slug, at("10:30"), "payer@example.com", strings.Repeat("k", 256)); code != http.StatusBadRequest {
		t.Errorf("an over-long Idempotency-Key: %d, want 400", code)
	}

	// A separately created but validly signed session cannot select this booking through
	// attacker-controlled metadata, and the authoritative session cannot alter its price.
	if code := signedStripeEvent(t, h, checkoutEvent("checkout.session.completed", "cs_attacker", paidID, "paid"), false); code != http.StatusOK {
		t.Errorf("unowned completed session: %d, want 200 and ignore", code)
	}
	wrongAmount := strings.Replace(checkoutEvent("checkout.session.completed", "cs_test_1", paidID, "paid"),
		`"amount_total":2500`, `"amount_total":1`, 1)
	if code := signedStripeEvent(t, h, wrongAmount, false); code != http.StatusOK {
		t.Errorf("wrong checkout amount: %d, want 200 and ignore", code)
	}
	wrongCurrency := strings.Replace(checkoutEvent("checkout.session.completed", "cs_test_1", paidID, "paid"),
		`"currency":"cad"`, `"currency":"usd"`, 1)
	if code := signedStripeEvent(t, h, wrongCurrency, false); code != http.StatusOK {
		t.Errorf("wrong checkout currency: %d, want 200 and ignore", code)
	}
	if _, p := state(paidID); p != "pending" {
		t.Errorf("an unbound or repriced session changed the payment to %s", p)
	}

	// A forged event is refused and writes nothing; the exact signed session marks it paid once.
	if code := signedStripeEvent(t, h, checkoutEvent("checkout.session.completed", "cs_test_1", paidID, "paid"), true); code != http.StatusBadRequest {
		t.Errorf("forged event: %d, want 400", code)
	}
	if _, p := state(paidID); p != "pending" {
		t.Errorf("a forged event changed the payment to %s", p)
	}
	for range 2 { // Stripe retries deliveries
		if code := signedStripeEvent(t, h, checkoutEvent("checkout.session.completed", "cs_test_1", paidID, "paid"), false); code != http.StatusOK {
			t.Fatalf("completed event: %d", code)
		}
	}
	var intent string
	var amount int
	if err := database.QueryRow(`SELECT stripe_payment_intent_id, amount_paid_cents FROM bookings WHERE id = ?`, paidID).Scan(&intent, &amount); err != nil {
		t.Fatal(err)
	}
	if s, p := state(paidID); s != "confirmed" || p != "paid" || intent != "pi_cs_test_1" || amount != 2500 {
		t.Errorf("after payment: %s/%s intent %q amount %d", s, p, intent, amount)
	}
	// Expiry after payment does not cancel a paid booking.
	if code := signedStripeEvent(t, h, checkoutEvent("checkout.session.expired", "cs_test_1", paidID, "paid"), false); code != http.StatusOK {
		t.Errorf("late expiry: %d", code)
	}
	if s, _ := state(paidID); s != "confirmed" {
		t.Errorf("an expiry cancelled a paid booking: %s", s)
	}

	// An abandoned checkout: unpaid completion does nothing, expiry frees the slot.
	code, out = postPaidBooking(t, h, slug, at("11:00"), "walker@example.com", "")
	if code != http.StatusOK {
		t.Fatalf("second paid booking: %d %v", code, out)
	}
	heldID := out["booking_id"].(string)
	_ = signedStripeEvent(t, h, checkoutEvent("checkout.session.completed", "cs_test_2", heldID, "unpaid"), false)
	if _, p := state(heldID); p != "pending" {
		t.Errorf("an unpaid completion changed the payment to %s", p)
	}
	_ = signedStripeEvent(t, h, `{"type":"invoice.paid","data":{"object":{}}}`, false)
	if code := signedStripeEvent(t, h, checkoutEvent("checkout.session.expired", "cs_attacker", heldID, "unpaid"), false); code != http.StatusOK {
		t.Errorf("unowned expiry: %d, want 200 and ignore", code)
	}
	if s, _ := state(heldID); s != "confirmed" {
		t.Errorf("an unbound expiry released the hold: %s", s)
	}
	if code := signedStripeEvent(t, h, checkoutEvent("checkout.session.expired", "cs_test_2", heldID, "unpaid"), false); code != http.StatusOK {
		t.Errorf("expiry: %d", code)
	}
	if s, _ := state(heldID); s != "cancelled" {
		t.Errorf("an expired checkout kept the hold: %s", s)
	}

	// Stripe refuses the session: the hold is released and the booker told.
	fake.fail = true
	code, out = postPaidBooking(t, h, slug, at("12:00"), "declined@example.com", "")
	if code != http.StatusBadGateway {
		t.Errorf("checkout refused: %d %v, want 502", code, out)
	}
	var live int
	if err := database.QueryRow(`SELECT COUNT(*) FROM bookings WHERE status = 'confirmed' AND start_at LIKE ?`, day+"%12:00%").Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Errorf("a failed checkout left %d live holds", live)
	}

	// Stripe removed after the price was set: no charge can start, no hold is kept, and
	// the webhook says payments are not configured.
	h.SetStripe(nil)
	if code, _ := postPaidBooking(t, h, slug, at("13:00"), "late@example.com", ""); code != http.StatusServiceUnavailable {
		t.Errorf("no Stripe: %d, want 503", code)
	}
	if code := signedStripeEvent(t, h, checkoutEvent("checkout.session.completed", "cs_test_9", heldID, "paid"), false); code != http.StatusServiceUnavailable {
		t.Errorf("webhook with no Stripe: %d, want 503", code)
	}
}
