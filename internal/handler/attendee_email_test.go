package handler_test

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/i18n"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/stripe"
	"github.com/calnode/calnode/internal/uid"
)

type discardMailer struct{}

func (discardMailer) Send(context.Context, mailer.Message) error { return nil }

// waitForNewLink waits until the move is finished; tok is a link from before it.
func waitForNewLink(t *testing.T, database *db.DB, tok string) {
	t.Helper()
	svc := booking.New(database)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		_, err := svc.ValidateManageToken(t.Context(), tok)
		if errors.Is(err, booking.ErrTokenNotFound) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the move has not replaced the link after 30 s (last answer: %v)", err)
		}
	}
}

// TestWillEmailAttendee: the answers to booking, moving and cancelling say whether the
// booker gets an email, which the pages read before they say that one was sent.
func TestWillEmailAttendee(t *testing.T) {
	h, database, apiKey, _ := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, apiKey)

	call := func(fn http.HandlerFunc, method, path, key, value, body string, code int) map[string]any {
		t.Helper()
		req := authReq(method, path, body, apiKey)
		req.SetPathValue(key, value)
		rec := httptest.NewRecorder()
		fn(rec, req)
		return mustJSON(t, rec, code, path)
	}
	// Each round books, moves (by link and by API) and cancels (by link and by API).
	round := func(day string, want bool) {
		t.Helper()
		check := func(what string, got map[string]any) {
			t.Helper()
			if got["will_email_attendee"] != want {
				t.Errorf("%s, %s: will_email_attendee = %v, want %v", day, what, got["will_email_attendee"], want)
			}
		}
		for i, hour := range []string{"09", "13"} {
			start := func(minute string) string { return fmt.Sprintf(`{"start_at":"%sT%s:%s:00Z"}`, day, hour, minute) }
			made := call(h.CreateBooking, http.MethodPost, "/v1/bookings", "", "",
				fmt.Sprintf(`{"event_type_slug":%q,"start_at":"%sT%s:00:00Z","name":"Carol","email":"carol%d@example.com"}`, slug, day, hour, i), http.StatusCreated)
			check("book", made)
			id := mustString(t, made, "id", "book")
			if i == 0 {
				tok := issueTestToken(t, database, id)
				check("move by link", call(h.RescheduleByToken, http.MethodPost, "/manage/x/reschedule", "token", tok, start("30"), http.StatusOK))
				waitForNewLink(t, database, tok)
				tok = issueTestToken(t, database, id)
				check("cancel by link", call(h.CancelByToken, http.MethodPost, "/manage/x/cancel", "token", tok, `{}`, http.StatusOK))
				continue
			}
			check("move", call(h.RequireAuth(h.RescheduleBooking), http.MethodPatch, "/v1/bookings/x/reschedule", "id", id, start("30"), http.StatusOK))
			check("cancel", call(h.RequireAuth(h.CancelBooking), http.MethodPost, "/v1/bookings/x/cancel", "id", id, `{}`, http.StatusOK))
		}
	}

	round("2026-06-15", false)                // no mail server
	h = handler.New(database, slog.Default()) // the first one may still be at work
	h.SetMailer(discardMailer{}, "https://calnode.example.com")
	round("2026-06-16", true)
	if _, err := database.Exec(`UPDATE users SET notify_confirmation = 0, notify_cancellation = 0, notify_reschedule = 0`); err != nil {
		t.Fatal(err)
	}
	round("2026-06-17", false) // the host turned these emails off

	// An answer that announces no change says nothing about an email.
	made := call(h.CreateBooking, http.MethodPost, "/v1/bookings", "", "",
		fmt.Sprintf(`{"event_type_slug":%q,"start_at":"2026-06-18T09:00:00Z","name":"Carol","email":"carol@example.com"}`, slug), http.StatusCreated)
	id := mustString(t, made, "id", "book")
	if got := call(h.RequireAuth(h.GetBooking), http.MethodGet, "/v1/bookings/x", "id", id, "", http.StatusOK); got["will_email_attendee"] != nil {
		t.Errorf("get: will_email_attendee = %v, want none", got["will_email_attendee"])
	}
}

// TestCancelBooking_bodyThatDoesNotDecode: such a body is a cancel without a reason, also when
// a reason was read before the error.
func TestCancelBooking_bodyThatDoesNotDecode(t *testing.T) {
	h, _, apiKey, _ := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, apiKey)
	id := createBookingViaHTTP(t, h, slug, "2026-06-15T09:00:00Z")
	req := authReq(http.MethodPost, "/v1/bookings/x/cancel", `{"reason":"The room is closed","reason":false}`, apiKey)
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	h.RequireAuth(h.CancelBooking)(rec, req)
	if got := mustJSON(t, rec, http.StatusOK, "cancel"); got["cancellation_reason"] != "Cancelled by Test Host" {
		t.Errorf("cancellation_reason = %v; want the name alone", got["cancellation_reason"])
	}
}

// TestManagePage_cancelQuestionInEveryLanguage: the notice promises an email to the
// booker and to the host. With either one off, the page asks with the notice's own first
// sentence, unchanged, and promises no email.
func TestManagePage_cancelQuestionInEveryLanguage(t *testing.T) {
	h, database, apiKey, _ := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, apiKey)
	h.SetMailer(discardMailer{}, "https://calnode.example.com")
	rec := httptest.NewRecorder()
	h.CreateBooking(rec, authReq(http.MethodPost, "/v1/bookings",
		fmt.Sprintf(`{"event_type_slug":%q,"start_at":"2026-06-15T09:00:00Z","name":"Carol","email":"carol@example.com"}`, slug), apiKey))
	id := mustString(t, mustJSON(t, rec, http.StatusCreated, "book"), "id", "book")
	tok := issueTestToken(t, database, id)

	for _, l := range i18n.SupportedLocales() {
		loc := i18n.Get(l.Code)
		full, first := loc.T("cancel_booking_notice"), loc.T("cancel_booking_notice_no_email")
		about, ok := strings.CutPrefix(full, first+" ")
		if !ok || strings.Count(first, ".") != 1 || about == "" {
			t.Errorf("%s: %q is not the first sentence of %q", l.Code, first, full)
		}
		for _, emails := range [][2]int{{1, 1}, {0, 1}, {1, 0}, {0, 0}} {
			if _, err := database.Exec(`UPDATE users SET notify_cancellation = ?, notify_host_cancel = ?`, emails[0], emails[1]); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/manage/"+tok, nil)
			req.SetPathValue("token", tok)
			req.Header.Set("Accept-Language", l.Code)
			rec := httptest.NewRecorder()
			h.ManagePage(rec, req)
			page := html.UnescapeString(rec.Body.String())
			// As drawn: the page also carries the whole catalog for its script.
			want, other := ">"+full+"<", ">"+first+"<"
			if emails != [2]int{1, 1} {
				want, other = other, want
			}
			if !strings.Contains(page, want) || strings.Contains(page, other) {
				t.Errorf("%s, emails (booker, host) %v: the page does not ask with %q alone", l.Code, emails, want)
			}
		}
	}
	if n := len(i18n.SupportedLocales()); n != 9 {
		t.Errorf("%d languages, want 9", n)
	}
}

// TestPaidBooking_returnAddressSaysWhetherAnEmailFollows: the booker comes back from the
// payment to a page that has no booking answer to read.
func TestPaidBooking_returnAddressSaysWhetherAnEmailFollows(t *testing.T) {
	h, database, apiKey, _ := setupWorkspaceWithDB(t)
	seedFullAvailability(t, h, apiKey)
	h.SetMailer(discardMailer{}, "https://calnode.example.com")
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

	pay := func(i int, want string) {
		t.Helper()
		if code, out := postPaidBooking(t, h, slug, fmt.Sprintf("2026-06-15T1%d:00:00Z", i), "payer@example.com", ""); code != http.StatusOK {
			t.Fatalf("paid booking: %d %v", code, out)
		}
		if got := fake.forms[i]["success_url"]; !strings.HasSuffix(got, want) {
			t.Errorf("success_url = %q, want it to end in %q", got, want)
		}
	}
	pay(0, "/book/"+slug+"?paid=1&session_id={CHECKOUT_SESSION_ID}")
	if _, err := database.Exec(`UPDATE users SET notify_confirmation = 0`); err != nil {
		t.Fatal(err)
	}
	pay(1, "/book/"+slug+"?paid=1&email=0&session_id={CHECKOUT_SESSION_ID}")
}
