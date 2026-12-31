package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/calnode/calnode/internal/i18n"
	"github.com/calnode/calnode/internal/mailer"
)

func TestHostCancelReason(t *testing.T) {
	miri := AuthUser{Name: "Miri", Email: "miri@example.com"}
	for _, c := range []struct {
		name  string
		user  AuthUser
		typed string
		want  string
	}{
		{"no reason", miri, " \n ", "Cancelled by Miri"},
		{"a reason", miri, "  I am ill ", "Cancelled by Miri: I am ill"},
		{"the text older clients sent", miri, "Cancelled by admin", "Cancelled by Miri"},
		{"no name", AuthUser{Name: " ", Email: "miri@example.com"}, "ill", "Cancelled by miri@example.com: ill"},
		{"nobody known", AuthUser{}, "ill", "Cancelled by host: ill"},
		{"lines cannot be added to the email", miri, "ill\r\nEnd:\ttomorrow\u2028now", "Cancelled by Miri: ill End: tomorrow now"},
		{"control characters and direction marks", miri, "a\x00b\x1b[1m\u202ecod.exe\u2066", "Cancelled by Miri: ab[1mcod.exe"},
		{"markup is kept as text", miri, "<b>x</b>", "Cancelled by Miri: <b>x</b>"},
	} {
		if got := hostCancelReason(c.user, c.typed); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}

	full := strings.Repeat("é", maxCancelReasonLen)
	if got := cleanCancelReason(full); got != full {
		t.Errorf("a reason of the longest length was changed to %d characters", utf8.RuneCountInString(got))
	}
	if got := cleanCancelReason(full + "é"); utf8.RuneCountInString(got) != maxCancelReasonLen || !strings.HasSuffix(got, "é…") {
		t.Errorf("a longer reason became %d characters ending in %q", utf8.RuneCountInString(got), got[len(got)-5:])
	}
}

// TestCancelBooking_reasonIsEscapedInTheEmail: the typed reason reaches the booker as text.
func TestCancelBooking_reasonIsEscapedInTheEmail(t *testing.T) {
	f := newHostMailFixture(t)
	if err := f.h.bookingSvc.CancelByID(t.Context(), f.b.ID, hostCancelReason(AuthUser{Name: "Miri"}, `ill <img src=x>`)); err != nil {
		t.Fatal(err)
	}
	b, err := f.h.bookingSvc.Get(t.Context(), f.b.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.h.cancelSideEffects(*b)
	msg := f.cap.find(bookerEmail)
	if msg == nil {
		t.Fatal("no cancellation email to the booker")
	}
	if !strings.Contains(msg.Text, "Cancelled by Miri: ill <img src=x>") {
		t.Errorf("text part lacks the reason:\n%s", msg.Text)
	}
	if strings.Contains(msg.HTML, "<img src=x") || !strings.Contains(msg.HTML, "Cancelled by Miri: ill &lt;img src=x&gt;") {
		t.Errorf("html part does not carry the reason as text:\n%s", msg.HTML)
	}
}

// TestCancelByLink_saysWhichEmailsFollow: for each setting, what the manage page asks and what
// the answer to the cancellation says, against the emails that go out. The question promises one
// to the booker and to the host; the page shows "sent to you" after an answer that says yes.
func TestCancelByLink_saysWhichEmailsFollow(t *testing.T) {
	const toBoth, sentToYou = "cancel_booking_notice", "confirmation_email_sent"
	for _, c := range []struct {
		name         string
		booker, host int
		noMailServer bool
	}{
		{name: "both emails", booker: 1, host: 1},
		{name: "only the booker's", booker: 1},
		{name: "only the host's", host: 1},
		{name: "none"},
		{name: "no mail server", booker: 1, host: 1, noMailServer: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHostMailFixture(t)
			mustExec(t, f.h.db, `UPDATE users SET notify_cancellation = ?, notify_host_cancel = ?`, c.booker, c.host)
			if c.noMailServer {
				f.h.SetMailer(&mailer.Noop{}, "https://calnode.example.com")
			}
			tok, err := f.h.bookingSvc.IssueManageToken(t.Context(), f.b.ID)
			if err != nil {
				t.Fatal(err)
			}
			get := httptest.NewRequest(http.MethodGet, "/manage/"+tok, nil)
			get.SetPathValue("token", tok)
			page := httptest.NewRecorder()
			f.h.ManagePage(page, get)

			// The emails, of the work that the cancellation starts. Run here, so that it is over.
			if err := f.h.bookingSvc.CancelByID(t.Context(), f.b.ID, "ill"); err != nil {
				t.Fatal(err)
			}
			b, err := f.h.bookingSvc.Get(t.Context(), f.b.ID)
			if err != nil {
				t.Fatal(err)
			}
			f.h.cancelSideEffects(*b)
			booker, host := f.cap.find(bookerEmail) != nil, f.cap.find(bookingHostEmail) != nil
			if wantBooker, wantHost := c.booker == 1 && !c.noMailServer, c.host == 1 && !c.noMailServer; booker != wantBooker || host != wantHost {
				t.Fatalf("emails (booker, host) = %v, %v, want %v, %v", booker, host, wantBooker, wantHost)
			}

			drawn := html.UnescapeString(page.Body.String())
			if got := strings.Contains(drawn, ">"+i18n.Get("en").T(toBoth)+"<"); got != (booker && host) {
				t.Errorf("the page asks with a promise to both: %v, but emails (booker, host) = %v, %v", got, booker, host)
			}
			if !strings.Contains(drawn, `<span class="email-sent">`+i18n.Get("en").T(sentToYou)+`</span>`) {
				t.Error("the page has no sentence for the booker's email after the cancellation")
			}

			// The answer the page reads, from the same booking before it was cancelled.
			mustExec(t, f.h.db, `UPDATE bookings SET status = 'confirmed' WHERE id = ?`, f.b.ID)
			post := httptest.NewRequest(http.MethodPost, "/manage/"+tok+"/cancel", strings.NewReader(`{}`))
			post.SetPathValue("token", tok)
			rec := httptest.NewRecorder()
			f.h.CancelByToken(rec, post)
			var answer struct {
				WillEmailAttendee *bool `json:"will_email_attendee"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &answer); rec.Code != http.StatusOK || err != nil || answer.WillEmailAttendee == nil {
				t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
			}
			if *answer.WillEmailAttendee != booker {
				t.Errorf("will_email_attendee = %v, but the booker's email was sent: %v", *answer.WillEmailAttendee, booker)
			}
		})
	}
}

// TestAssistantBooking_knowsWhetherAnEmailFollows: the chat assistant writes its own
// confirmation. It is told whether the booker gets an email, and its rules say what to do with it.
func TestAssistantBooking_knowsWhetherAnEmailFollows(t *testing.T) {
	for _, c := range []struct {
		name         string
		confirmation int
		noMailServer bool
		want         bool
	}{
		{"sent", 1, false, true},
		{"turned off by the host", 0, false, false},
		{"no mail server", 1, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newHostMailFixture(t)
			mustExec(t, f.h.db, `UPDATE users SET notify_confirmation = ?`, c.confirmation)
			mustExec(t, f.h.db, `INSERT INTO event_types (id, user_id, slug, name, duration_minutes, max_future_days)
				VALUES ('et-chat', 'u-hana', 'chat', 'Chat', 30, 0)`)
			mustExec(t, f.h.db, `INSERT INTO event_type_hosts (id, event_type_id, user_id, role) VALUES ('eh-1', 'et-chat', 'u-hana', 'required')`)
			for day := range 7 {
				mustExec(t, f.h.db, `INSERT INTO availability_rules (id, user_id, day_of_week, start_time, end_time)
					VALUES (?, 'u-hana', ?, '00:00', '23:59')`, fmt.Sprintf("ar-%d", day), day)
			}
			if c.noMailServer {
				f.h.SetMailer(&mailer.Noop{}, "https://calnode.example.com")
			}
			result, booked := f.h.runAssistantTool(t.Context(), "chat", "UTC", "en", "book", fmt.Sprintf(
				`{"slot_start":%q,"name":"Guest","email":"guest@example.com"}`, f.b.StartAt.Add(4*time.Hour).Format(time.RFC3339)))
			if booked == nil {
				t.Fatalf("book: %s", result)
			}
			if want := fmt.Sprintf("will_email_attendee=%t", c.want); !strings.Contains(result, want) {
				t.Errorf("the assistant is told %q; want %s in it", result, want)
			}
			if prompt, ok := f.h.assistantSystemPrompt(t.Context(), "chat", "UTC", "en"); !ok || !strings.Contains(prompt, "will_email_attendee=true") {
				t.Error("the assistant's rules do not say when it may announce an email")
			}
		})
	}
}

// TestReschedule_unpaidHoldPromisesNoEmail: moving a checkout nobody has paid for yet sends no
// email (#163), so no answer may announce one. Once it is paid, it does.
func TestReschedule_unpaidHoldPromisesNoEmail(t *testing.T) {
	for payment, want := range map[string]bool{"pending": false, "paid": true} {
		f := newHostMailFixture(t)
		token, err := f.h.bookingSvc.IssueManageToken(t.Context(), f.b.ID)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, f.h.db, `UPDATE bookings SET payment_status = '`+payment+`' WHERE id = 'b-1'`)
		mustExec(t, f.h.db, `UPDATE event_types SET max_future_days = 0`)
		for day := range 7 {
			if _, err := f.h.db.Exec(`INSERT INTO availability_rules (id, user_id, day_of_week, start_time, end_time)
				VALUES (?, 'u-hana', ?, '00:00', '23:59')`, fmt.Sprintf("ar-%d", day), day); err != nil {
				t.Fatal(err)
			}
		}
		check := func(what string, got *bool) {
			t.Helper()
			if got == nil || *got != want {
				t.Errorf("%s, %s: will_email_attendee is not %v", payment, what, want)
			}
		}
		move := func(what string, hours int, call func(w http.ResponseWriter, r *http.Request), key, value string) {
			t.Helper()
			start := f.b.StartAt.Add(time.Duration(hours) * time.Hour).UTC().Format(time.RFC3339)
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"start_at":"`+start+`"}`))
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyUser, AuthUser{ID: "u-hana"}))
			req.SetPathValue(key, value)
			rec := httptest.NewRecorder()
			call(rec, req)
			var out bookingJSON
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", what, rec.Code, rec.Body)
			}
			check(what, out.WillEmailAttendee)
		}
		move("move by link", 1, f.h.RescheduleByToken, "token", token)
		move("move", 2, f.h.RescheduleBooking, "id", f.b.ID)
		_, out, err := f.h.mcpRescheduleBooking(t.Context(), nil, rescheduleBookingIn{BookingID: f.b.ID,
			NewSlotStart: f.b.StartAt.Add(3 * time.Hour).UTC().Format(time.RFC3339)})
		if err != nil {
			t.Fatal(err)
		}
		check("move by assistant", out.WillEmailAttendee)
	}
}
