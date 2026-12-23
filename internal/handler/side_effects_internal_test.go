package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/webhook"
)

// hungMailer is a mail server that accepts the connection and never answers: every send
// takes all the time its context has. before runs at the start of each send.
type hungMailer struct{ before func() }

func (m *hungMailer) Send(ctx context.Context, _ mailer.Message) error {
	if m.before != nil {
		m.before()
	}
	<-ctx.Done()
	return ctx.Err()
}

// shortSideEffects shortens the provider limits for one test.
func shortSideEffects(t *testing.T) {
	t.Helper()
	call, delay := networkCallTimeout, confirmationRetryDelay
	networkCallTimeout, confirmationRetryDelay = 50*time.Millisecond, time.Millisecond
	t.Cleanup(func() { networkCallTimeout, confirmationRetryDelay = call, delay })
}

// subscribe gives host-mail fixture's host a webhook for every booking event.
func subscribe(t *testing.T, f hostMailFixture) {
	t.Helper()
	svc, err := webhook.New(f.h.db, strings.Repeat("00", 32))
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetWebhookSvc(svc)
	mustExec(t, f.h.db, `INSERT INTO webhooks (id, user_id, url, events, secret_enc)
		VALUES ('wh-1', 'u-hana', 'https://hooks.example.com', '["booking.created","booking.cancelled","booking.rescheduled"]', 'x')`)
}

func queryInt(t *testing.T, f hostMailFixture, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.h.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func confirmationInput() bookingConfirmationInput {
	return bookingConfirmationInput{EventTypeName: "Team Intro", EventTypeSlug: "team-intro",
		OrganizerName: "Dana", OrganizerEmail: bookerEmail, OrganizerTimezone: "UTC"}
}

// TestDispatchBookingConfirmation_aHungMailServerLosesNothing (#130): no email can be sent,
// and the reminder, the webhook and the operator's flag are there all the same.
func TestDispatchBookingConfirmation_aHungMailServerLosesNothing(t *testing.T) {
	shortSideEffects(t)
	f := newHostMailFixture(t)
	subscribe(t, f)
	const reminders = `SELECT COUNT(*) FROM jobs WHERE type = 'reminder.send'`
	const deliveries = `SELECT COUNT(*) FROM webhook_deliveries WHERE event = 'booking.created'`
	first := true
	f.h.SetMailer(&hungMailer{before: func() {
		if first {
			first = false
			// Queued before the first send, so a process that stops during it loses neither.
			if n := queryInt(t, f, reminders); n != 1 {
				t.Errorf("reminder jobs when the first email starts = %d; want 1", n)
			}
			if n := queryInt(t, f, deliveries); n != 1 {
				t.Errorf("booking.created deliveries when the first email starts = %d; want 1", n)
			}
		}
	}}, "https://calnode.example.com")

	f.h.dispatchBookingConfirmation(f.b, confirmationInput())

	if n := queryInt(t, f, reminders); n != 1 {
		t.Errorf("reminder jobs = %d; want 1", n)
	}
	if n := queryInt(t, f, deliveries); n != 1 {
		t.Errorf("booking.created deliveries = %d; want 1", n)
	}
	if n := queryInt(t, f, `SELECT confirm_failed FROM bookings WHERE id = 'b-1'`); n != 1 {
		t.Errorf("confirm_failed = %d; want 1", n)
	}
}

// oneBadMailer hangs on mail to one address and delivers the rest.
type oneBadMailer struct {
	captureMailer
	bad string
}

func (m *oneBadMailer) Send(ctx context.Context, msg mailer.Message) error {
	if msg.To[0] == m.bad {
		<-ctx.Done()
		return ctx.Err()
	}
	return m.captureMailer.Send(ctx, msg)
}

// TestDispatchBookingConfirmation_oneSlowRecipientLeavesTheNextItsTime: the host's address
// takes all its time, and the attendee's confirmation is sent.
func TestDispatchBookingConfirmation_oneSlowRecipientLeavesTheNextItsTime(t *testing.T) {
	shortSideEffects(t)
	f := newHostMailFixture(t)
	m := &oneBadMailer{bad: bookingHostEmail}
	f.h.SetMailer(m, "https://calnode.example.com")
	f.h.dispatchBookingConfirmation(f.b, confirmationInput())
	if m.find(bookerEmail) == nil {
		t.Errorf("no confirmation to the attendee; sent to %v", m.recipients())
	}
	if n := queryInt(t, f, `SELECT confirm_failed FROM bookings WHERE id = 'b-1'`); n != 1 {
		t.Errorf("confirm_failed = %d; want 1", n)
	}
}

// TestDispatchBookingConfirmation_cancelledWhileAnEmailWaits: once the booking is cancelled,
// nobody is sent a confirmation for it.
func TestDispatchBookingConfirmation_cancelledWhileAnEmailWaits(t *testing.T) {
	shortSideEffects(t)
	f := newHostMailFixture(t)
	sends := 0
	f.h.SetMailer(&hungMailer{before: func() {
		sends++
		if err := f.h.bookingSvc.CancelByID(context.Background(), f.b.ID, "conflict"); err != nil {
			t.Error(err)
		}
	}}, "https://calnode.example.com")
	f.h.dispatchBookingConfirmation(f.b, confirmationInput())
	if sends != 1 {
		t.Errorf("sends = %d; want 1, the one that was already under way", sends)
	}
}

func TestCancelSideEffects_aHungMailServerKeepsTheWebhook(t *testing.T) {
	shortSideEffects(t)
	f := newHostMailFixture(t)
	subscribe(t, f)
	f.h.SetMailer(&hungMailer{}, "https://calnode.example.com")
	f.h.cancelSideEffects(*f.b)
	if n := queryInt(t, f, `SELECT COUNT(*) FROM webhook_deliveries WHERE event = 'booking.cancelled'`); n != 1 {
		t.Errorf("booking.cancelled deliveries = %d; want 1", n)
	}
}

// fakeCalendar is a connected provider whose CreateEvent and UpdateEvent are the test's.
type fakeCalendar struct {
	stuckProvider
	creates atomic.Int32
	update  func(context.Context) error
}

func (p *fakeCalendar) ForDB(*db.DB) calendar.Provider                       { return p }
func (p *fakeCalendar) HasDestination(context.Context, string) (bool, error) { return true, nil }
func (p *fakeCalendar) CreateEvent(context.Context, string, calendar.CreateEventParams) (string, string, string, error) {
	return fmt.Sprintf("ev-%d", p.creates.Add(1)), "", "cal-1", nil
}
func (p *fakeCalendar) UpdateEvent(ctx context.Context, _, _, _ string, _, _ time.Time) error {
	return p.update(ctx)
}

func useCalendar(t *testing.T, f hostMailFixture, p calendar.Provider) {
	t.Helper()
	svc := calendar.NewService(f.h.db)
	svc.Register(p)
	f.h.SetCalendar(svc)
}

// TestRescheduleSideEffects_hungProvidersKeepRemindersWebhookAndNeedsSync: the calendar and
// the mail server take all their time. The reminder moves, the webhook is queued, and the
// calendar event that was not moved is flagged for the reconciler.
func TestRescheduleSideEffects_hungProvidersKeepRemindersWebhookAndNeedsSync(t *testing.T) {
	shortSideEffects(t)
	f := newHostMailFixture(t)
	subscribe(t, f)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE id = 'bh-1'`)
	useCalendar(t, f, &fakeCalendar{update: func(ctx context.Context) error {
		<-ctx.Done()
		return errors.New("calendar: timed out")
	}})
	f.h.SetMailer(&hungMailer{}, "https://calnode.example.com")

	f.h.rescheduleSideEffects(*f.b, f.b.EventTypeID, f.b.StartAt.Add(-time.Hour), f.b.EndAt.Add(-time.Hour))

	for what, query := range map[string]string{
		"reminder jobs":                  `SELECT COUNT(*) FROM jobs WHERE type = 'reminder.send'`,
		"booking.rescheduled deliveries": `SELECT COUNT(*) FROM webhook_deliveries WHERE event = 'booking.rescheduled'`,
		"needs_sync":                     `SELECT needs_sync FROM booking_hosts WHERE id = 'bh-1'`,
	} {
		if n := queryInt(t, f, query); n != 1 {
			t.Errorf("%s = %d; want 1", what, n)
		}
	}
}

// blockDatabase keeps the reminder jobs from being written for longer than one group of
// statements may take, and lets go soon after.
func blockDatabase(t *testing.T, f hostMailFixture) {
	t.Helper()
	old := localWriteTimeout
	localWriteTimeout = 600 * time.Millisecond
	t.Cleanup(func() { localWriteTimeout = old })
	tx, err := f.h.db.BeginTx(context.Background(), nil) // SQLite's only connection
	if err != nil {
		t.Fatal(err)
	}
	if f.h.db.Dialect() == db.DialectPostgres {
		if _, err := tx.Exec(`LOCK TABLE jobs IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
	}
	time.AfterFunc(700*time.Millisecond, func() { _ = tx.Rollback() })
}

// TestSideEffects_slowReminderWriteLeavesTheRestItsTime: reminders are first, and one that
// takes all its time must not take the others'.
func TestSideEffects_slowReminderWriteLeavesTheRestItsTime(t *testing.T) {
	t.Run("new booking", func(t *testing.T) {
		f := newHostMailFixture(t)
		blockDatabase(t, f)
		f.h.dispatchBookingConfirmation(f.b, confirmationInput())
		m := f.cap.find(bookerEmail)
		if m == nil {
			t.Fatalf("no confirmation; sent to %v", f.cap.recipients())
		}
		if !strings.Contains(m.HTML, "/manage/") {
			t.Error("the confirmation has no manage link")
		}
	})
	t.Run("reschedule", func(t *testing.T) {
		f := newHostMailFixture(t)
		subscribe(t, f)
		mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE id = 'bh-1'`)
		moved := false
		useCalendar(t, f, &fakeCalendar{update: func(context.Context) error { moved = true; return nil }})
		blockDatabase(t, f)
		f.h.rescheduleSideEffects(*f.b, f.b.EventTypeID, f.b.StartAt.Add(-time.Hour), f.b.EndAt.Add(-time.Hour))
		if n := queryInt(t, f, `SELECT COUNT(*) FROM webhook_deliveries WHERE event = 'booking.rescheduled'`); n != 1 || !moved {
			t.Errorf("booking.rescheduled deliveries = %d, calendar event moved = %v; want 1, true", n, moved)
		}
	})
}

// changingMailer changes the booking while the first email waits.
type changingMailer struct {
	captureMailer
	change func()
}

func (m *changingMailer) Send(ctx context.Context, msg mailer.Message) error {
	if m.change != nil {
		change := m.change
		m.change = nil
		change()
	}
	return m.captureMailer.Send(ctx, msg)
}

// TestRescheduleSideEffects_cancelledWhileAnEmailWaits: the host is not told about a new time
// that no longer holds.
func TestRescheduleSideEffects_cancelledWhileAnEmailWaits(t *testing.T) {
	f := newHostMailFixture(t)
	m := &changingMailer{change: func() {
		if err := f.h.bookingSvc.CancelByID(context.Background(), f.b.ID, "conflict"); err != nil {
			t.Error(err)
		}
	}}
	f.h.SetMailer(m, "https://calnode.example.com")
	f.h.rescheduleSideEffects(*f.b, f.b.EventTypeID, f.b.StartAt.Add(-time.Hour), f.b.EndAt.Add(-time.Hour))
	if got := m.recipients(); len(got) != 1 {
		t.Errorf("emails sent to %v; want only the one that was under way", got)
	}
}

// TestSendConfirmation_unreadableBookingIsNotConfirmed: when it cannot be known whether the
// booking still stands, no email says that it does, and the operator sees that it is missing.
func TestSendConfirmation_unreadableBookingIsNotConfirmed(t *testing.T) {
	shortSideEffects(t)
	f := newHostMailFixture(t)
	mustExec(t, f.h.db, `ALTER TABLE bookings RENAME COLUMN cancellation_reason TO cancellation_reason_unavailable`)
	f.h.sendConfirmation(f.b, "attendee", mailer.SendConfirmationToAttendee, mailer.BookingData{BookingID: f.b.ID, OrganizerEmail: bookerEmail})
	if got := f.cap.recipients(); len(got) != 0 {
		t.Errorf("sent to %v; want nobody", got)
	}
	if n := queryInt(t, f, `SELECT confirm_failed FROM bookings WHERE id = 'b-1'`); n != 1 {
		t.Errorf("confirm_failed = %d; want 1", n)
	}
}

// meetCalendar makes a meeting link with each event, as Google does.
type meetCalendar struct{ fakeCalendar }

func (p *meetCalendar) ForDB(*db.DB) calendar.Provider { return p }
func (p *meetCalendar) Name() string                   { return "google" }
func (p *meetCalendar) CreateEvent(context.Context, string, calendar.CreateEventParams) (string, string, string, error) {
	return "ev-1", "https://meet.example.com/abc", "cal-1", nil
}

// TestDispatchBookingConfirmation_webhookHasTheGeneratedLink: the link the calendar made is in
// booking.created, not only in the emails.
func TestDispatchBookingConfirmation_webhookHasTheGeneratedLink(t *testing.T) {
	f := newHostMailFixture(t)
	subscribe(t, f)
	mustExec(t, f.h.db, `INSERT INTO calendar_connections
		(id, user_id, provider, access_token_enc, calendar_id, check_conflicts, is_destination, created_at)
		VALUES ('cc-1', 'u-hana', 'google', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z')`)
	useCalendar(t, f, &meetCalendar{})
	in := confirmationInput()
	in.LocationType = "google_meet"
	f.h.dispatchBookingConfirmation(f.b, in)
	var payload string
	if err := f.h.db.QueryRow(`SELECT payload FROM webhook_deliveries WHERE event = 'booking.created'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "https://meet.example.com/abc") {
		t.Errorf("booking.created has no meeting link: %s", payload)
	}
}

// TestEnqueueReminder_dueNowWaitsForTheMeetingLink: a booking inside its reminder window gets
// the reminder once the meeting link can be there, and before it starts.
func TestEnqueueReminder_dueNowWaitsForTheMeetingLink(t *testing.T) {
	f := newHostMailFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		starts   time.Duration
		min, max time.Duration
	}{
		{2 * time.Hour, hostEventsTimeout, 5 * time.Minute},
		{time.Minute, 20 * time.Second, 40 * time.Second}, // late for a link, never after the start
		{48 * time.Hour, 24 * time.Hour, 24 * time.Hour},
	} {
		mustExec(t, f.h.db, `DELETE FROM jobs`)
		if err := f.h.enqueueReminder(context.Background(), "b-1", now.Add(tc.starts), 24); err != nil {
			t.Fatal(err)
		}
		var at string
		if err := f.h.db.QueryRow(`SELECT run_at FROM jobs`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		runAt, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		if in := runAt.Sub(now); in < tc.min || in > tc.max {
			t.Errorf("starts in %v: reminder in %v; want %v to %v", tc.starts, in, tc.min, tc.max)
		}
	}
}

// slowCalendar runs during inside CancelEvent and create inside CreateEvent.
type slowCalendar struct {
	fakeCalendar
	during, create func()
	times          []time.Time
	cancelled      []string
}

func (p *slowCalendar) ForDB(*db.DB) calendar.Provider { return p }
func (p *slowCalendar) CancelEvent(_ context.Context, _, _, id string) error {
	p.cancelled = append(p.cancelled, id)
	if p.during != nil {
		p.during()
	}
	return nil
}
func (p *slowCalendar) CreateEvent(ctx context.Context, u string, e calendar.CreateEventParams) (string, string, string, error) {
	p.times = append(p.times, e.Start)
	if p.create != nil {
		p.create()
	}
	return p.fakeCalendar.CreateEvent(ctx, u, e)
}

// TestReassign_bookingChangesWhileTheCalendarIsSlow: the new host's event is made for the
// booking as it is by then, and one made for an older state is corrected or removed.
func TestReassign_bookingChangesWhileTheCalendarIsSlow(t *testing.T) {
	setup := func(t *testing.T) (hostMailFixture, *slowCalendar, *booking.Booking, func()) {
		f := newHostMailFixture(t)
		mustExec(t, f.h.db, `INSERT INTO calendar_connections
			(id, user_id, provider, access_token_enc, calendar_id, check_conflicts, is_destination, created_at)
			VALUES ('cc-1', 'u-hana', 'caldav', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z'),
			       ('cc-2', 'u-nico', 'caldav', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z')`)
		p := &slowCalendar{}
		useCalendar(t, f, p)
		b, err := f.h.bookingSvc.ReassignHost(context.Background(), "b-1", "u-nico")
		if err != nil {
			t.Fatal(err)
		}
		old := assignedHost{UserID: "u-hana", ExternalEventID: "ev-0", ExternalCalendarID: "cal-1", ExternalProvider: "caldav"}
		return f, p, b, func() { f.h.reassignSideEffects(b, old, "Team Intro", "Dana", bookerEmail, "") }
	}
	reschedule := func(t *testing.T, f hostMailFixture, b *booking.Booking) func() {
		return func() {
			if _, err := f.h.bookingSvc.Reschedule(context.Background(), b.ID, b.StartAt.Add(2*time.Hour), b.EndAt.Add(2*time.Hour)); err != nil {
				t.Error(err)
			}
		}
	}

	t.Run("moved before the event is made", func(t *testing.T) {
		f, p, b, run := setup(t)
		p.during = reschedule(t, f, b)
		run()
		if len(p.times) != 1 || !p.times[0].Equal(b.StartAt.Add(2*time.Hour)) {
			t.Errorf("events made for %v; want one for %v", p.times, b.StartAt.Add(2*time.Hour))
		}
	})
	t.Run("moved while the event is made", func(t *testing.T) {
		f, p, b, run := setup(t)
		p.create = reschedule(t, f, b)
		run()
		if n := queryInt(t, f, `SELECT needs_sync FROM booking_hosts WHERE booking_id = 'b-1' AND external_event_id = 'ev-1'`); n != 1 {
			t.Errorf("needs_sync = %d; want 1, the event has the old time", n)
		}
	})
	t.Run("cancelled before the event is made", func(t *testing.T) {
		f, p, b, run := setup(t)
		p.during = func() { _ = f.h.bookingSvc.CancelByID(context.Background(), b.ID, "conflict") }
		run()
		if len(p.times) != 0 {
			t.Errorf("events made for a cancelled booking = %d; want 0", len(p.times))
		}
	})
	t.Run("reassigned again while the event is made", func(t *testing.T) {
		f, p, b, run := setup(t)
		p.create = func() {
			if _, err := f.h.bookingSvc.ReassignHost(context.Background(), b.ID, "u-hana"); err != nil {
				t.Error(err)
			}
		}
		run()
		if len(p.cancelled) != 2 || p.cancelled[1] != "ev-1" {
			t.Errorf("events cancelled = %v; want ev-0 and the obsolete ev-1", p.cancelled)
		}
		if n := queryInt(t, f, `SELECT COUNT(*) FROM booking_hosts WHERE external_event_id = 'ev-1'`); n != 0 {
			t.Error("the obsolete event was saved for the next host")
		}
	})
}

// TestRescheduleSideEffects_overtakenKeepsTheNewestManageLink: a reschedule that was overtaken
// while the calendar was slow sends no email, so it must not invalidate the link in the email
// the newer one sent.
func TestRescheduleSideEffects_overtakenKeepsTheNewestManageLink(t *testing.T) {
	f := newHostMailFixture(t)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE id = 'bh-1'`)
	ctx := context.Background()
	var newest string
	useCalendar(t, f, &fakeCalendar{update: func(context.Context) error {
		b, err := f.h.bookingSvc.Reschedule(ctx, f.b.ID, f.b.StartAt.Add(2*time.Hour), f.b.EndAt.Add(2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		newest, err = f.h.bookingSvc.RotateManageToken(ctx, b)
		return err
	}})
	f.h.rescheduleSideEffects(*f.b, f.b.EventTypeID, f.b.StartAt.Add(-time.Hour), f.b.EndAt.Add(-time.Hour))
	if _, err := f.h.bookingSvc.ValidateManageToken(ctx, newest); err != nil {
		t.Errorf("the newest manage link: %v; want it to work", err)
	}
	if got := f.cap.recipients(); len(got) != 0 {
		t.Errorf("the overtaken reschedule emailed %v; want nobody", got)
	}
}

// TestReassignSideEffects_unpaidHold (#134): a checkout nobody has paid for gets no event, no
// invite and no confirmation because its host changed. Once paid, a reassignment does all that.
// Either way the old host loses the event, which an older version also made for unpaid ones.
func TestReassignSideEffects_unpaidHold(t *testing.T) {
	for _, tc := range []struct {
		payment string
		want    int
	}{{"pending", 0}, {"paid", 1}} {
		t.Run(tc.payment, func(t *testing.T) {
			f := newHostMailFixture(t)
			subscribe(t, f)
			mustExec(t, f.h.db, `UPDATE webhooks SET user_id = 'u-nico'`)
			mustExec(t, f.h.db, `INSERT INTO calendar_connections
				(id, user_id, provider, access_token_enc, calendar_id, check_conflicts, is_destination, created_at)
				VALUES ('cc-1', 'u-hana', 'caldav', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z'),
				       ('cc-2', 'u-nico', 'caldav', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z')`)
			mustExec(t, f.h.db, `UPDATE bookings SET external_event_id = 'ev-0' WHERE id = 'b-1'`)
			p := &slowCalendar{}
			useCalendar(t, f, p)
			b, err := f.h.bookingSvc.ReassignHost(context.Background(), "b-1", "u-nico")
			if err != nil {
				t.Fatal(err)
			}
			// Not the state b was read with: what counts is whether it is paid by now.
			mustExec(t, f.h.db, `UPDATE bookings SET payment_status = '`+tc.payment+`' WHERE id = 'b-1'`)
			f.h.reassignSideEffects(b, assignedHost{UserID: "u-hana", ExternalEventID: "ev-0", ExternalCalendarID: "cal-1", ExternalProvider: "caldav"}, "Team Intro", "Dana", bookerEmail, "")
			hooks := queryInt(t, f, `SELECT COUNT(*) FROM webhook_deliveries WHERE event = 'booking.rescheduled'`)
			if len(p.times) != tc.want || hooks != tc.want || (len(f.cap.recipients()) > 0) != (tc.want > 0) {
				t.Errorf("events = %d, webhooks = %d, emails to %v; want %d of each", len(p.times), hooks, f.cap.recipients(), tc.want)
			}
			if len(p.cancelled) != 1 || p.cancelled[0] != "ev-0" {
				t.Errorf("events cancelled = %v; want the old host's ev-0", p.cancelled)
			}
			if n := queryInt(t, f, `SELECT COUNT(*) FROM bookings WHERE external_event_id = 'ev-0'`); n != 0 {
				t.Error("the booking still points at the deleted event")
			}
		})
	}
}

// TestReassignBooking_sameHostKeepsTheEvent (#134): a request that names the host the booking
// already has leaves the calendar event alone. Deleting it left its id on the host's seat, and
// a booking paid after that never got an event.
func TestReassignBooking_sameHostKeepsTheEvent(t *testing.T) {
	for _, payment := range []string{"pending", "paid"} {
		t.Run(payment, func(t *testing.T) {
			f := newHostMailFixture(t)
			mustExec(t, f.h.db, `UPDATE bookings SET payment_status = '`+payment+`', external_event_id = 'ev-0' WHERE id = 'b-1'`)
			mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE booking_id = 'b-1' AND is_primary = 1`)
			cancelled := make(chan struct{}, 1)
			useCalendar(t, f, &slowCalendar{during: func() { cancelled <- struct{}{} }})

			req := httptest.NewRequest(http.MethodPost, "/v1/bookings/b-1/reassign", strings.NewReader(`{"host_id":"`+f.b.HostID+`"}`))
			req.Header.Set("X-API-Key", f.apiKey)
			req.SetPathValue("id", "b-1")
			rec := httptest.NewRecorder()
			f.h.RequireAuth(f.h.ReassignBooking)(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("reassign: %d: %s", rec.Code, rec.Body.String())
			}

			// The side effects would run after the answer, so give them a moment to be wrong.
			select {
			case <-cancelled:
				t.Error("the host's calendar event was deleted")
			case <-time.After(300 * time.Millisecond):
			}
			if n := queryInt(t, f, `SELECT COUNT(*) FROM bookings WHERE id = 'b-1' AND external_event_id = 'ev-0'`); n != 1 {
				t.Error("the booking lost its event id")
			}
			if n := queryInt(t, f, `SELECT COUNT(*) FROM booking_hosts WHERE booking_id = 'b-1' AND external_event_id = 'ev-0'`); n != 1 {
				t.Error("the host's seat lost its event id")
			}
			if to := f.cap.recipients(); len(to) > 0 {
				t.Errorf("emails to %v; want none", to)
			}
		})
	}
}
