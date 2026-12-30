package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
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

// TestDispatchBookingConfirmation_linkOfAnotherEvent: while the event is made, another part of the
// server saves one for the same host. Ours is removed, and the emails and the webhook have the
// link of the one that stays.
func TestDispatchBookingConfirmation_linkOfAnotherEvent(t *testing.T) {
	f := newHostMailFixture(t)
	subscribe(t, f)
	mustExec(t, f.h.db, `INSERT INTO calendar_connections
		(id, user_id, provider, access_token_enc, calendar_id, check_conflicts, is_destination, created_at)
		VALUES ('cc-1', 'u-hana', 'google', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z')`)
	p := &lateMeetCalendar{}
	p.create = func() {
		if err := f.h.saveHostEvent(hostEvent{bookingID: "b-1", hostID: "u-hana", isPrimary: true, eventID: "other",
			provider: "google", link: "https://meet.example.com/other", start: f.b.StartAt, end: f.b.EndAt}); err != nil {
			t.Error(err)
		}
	}
	useCalendar(t, f, p)
	in := confirmationInput()
	in.LocationType = "google_meet"
	f.h.dispatchBookingConfirmation(f.b, in)
	if len(p.cancelled) != 1 || p.cancelled[0] != "ev-1" {
		t.Errorf("events removed = %v; want ev-1", p.cancelled)
	}
	for _, to := range []string{bookerEmail, bookingHostEmail} {
		if m := f.cap.find(to); m == nil || !strings.Contains(m.HTML, "https://meet.example.com/other") {
			t.Errorf("the email to %s has no meeting link", to)
		}
	}
	var payload string
	if err := f.h.db.QueryRow(`SELECT payload FROM webhook_deliveries WHERE event = 'booking.created'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "https://meet.example.com/other") {
		t.Errorf("booking.created has no meeting link: %s", payload)
	}
}

// placeCalendar records the location each host's event gets.
type placeCalendar struct {
	lateMeetCalendar
	places map[string]string
}

func (p *placeCalendar) ForDB(*db.DB) calendar.Provider { return p }
func (p *placeCalendar) CreateEvent(ctx context.Context, host string, e calendar.CreateEventParams) (string, string, string, error) {
	p.places[host] = e.Location
	return p.lateMeetCalendar.CreateEvent(ctx, host, e)
}

// TestDispatchBookingConfirmation_otherHostsGetTheLink: when another part of the server made the
// first host's event, before or while ours is made, the second host's event has its link too.
func TestDispatchBookingConfirmation_otherHostsGetTheLink(t *testing.T) {
	const link = "https://meet.example.com/other"
	for name, during := range map[string]bool{"made before": false, "made meanwhile": true} {
		t.Run(name, func(t *testing.T) {
			f := newHostMailFixture(t)
			mustExec(t, f.h.db, `INSERT INTO calendar_connections
				(id, user_id, provider, access_token_enc, calendar_id, check_conflicts, is_destination, created_at)
				VALUES ('cc-1', 'u-hana', 'google', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z'),
				       ('cc-2', 'u-nico', 'google', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z')`)
			mustExec(t, f.h.db, `INSERT INTO booking_hosts (id, booking_id, user_id, is_primary) VALUES ('bh-2', 'b-1', 'u-nico', 0)`)
			p := &placeCalendar{places: map[string]string{}}
			useCalendar(t, f, p)
			other := func() {
				p.create = nil
				if err := f.h.saveHostEvent(hostEvent{bookingID: "b-1", hostID: "u-hana", isPrimary: true, eventID: "other",
					provider: "google", link: link, start: f.b.StartAt, end: f.b.EndAt}); err != nil {
					t.Error(err)
				}
			}
			if during {
				p.create = other
			} else {
				other() // after f.b was read
			}
			in := confirmationInput()
			in.LocationType = "google_meet"
			f.h.dispatchBookingConfirmation(f.b, in)
			if got := p.places["u-nico"]; got != link {
				t.Errorf("the second host's event has location %q; want %q", got, link)
			}
		})
	}
}

// lateMeetCalendar is slowCalendar under the name of a provider that makes meeting links.
type lateMeetCalendar struct{ slowCalendar }

func (p *lateMeetCalendar) ForDB(*db.DB) calendar.Provider { return p }
func (p *lateMeetCalendar) Name() string                   { return "google" }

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
		b, _, err := f.h.bookingSvc.ReassignHost(context.Background(), "b-1", "u-nico")
		if err != nil {
			t.Fatal(err)
		}
		old := booking.EventRef{UserID: "u-hana", EventID: "ev-0", CalendarID: "cal-1", Provider: "caldav"}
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
			if _, _, err := f.h.bookingSvc.ReassignHost(context.Background(), b.ID, "u-hana"); err != nil {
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
			b, _, err := f.h.bookingSvc.ReassignHost(context.Background(), "b-1", "u-nico")
			if err != nil {
				t.Fatal(err)
			}
			// Not the state b was read with: what counts is whether it is paid by now.
			mustExec(t, f.h.db, `UPDATE bookings SET payment_status = '`+tc.payment+`' WHERE id = 'b-1'`)
			f.h.reassignSideEffects(b, booking.EventRef{UserID: "u-hana", EventID: "ev-0", CalendarID: "cal-1", Provider: "caldav"}, "Team Intro", "Dana", bookerEmail, "")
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

// TestRescheduleSideEffects_unpaidHold (#163): a checkout nobody has paid for is moved without a
// word to the booker or a subscriber, and without a reminder. Once paid, a reschedule does all
// that. Either way an event an older version made for it moves along.
func TestRescheduleSideEffects_unpaidHold(t *testing.T) {
	for _, tc := range []struct {
		payment string
		want    int
	}{{"pending", 0}, {"paid", 1}} {
		t.Run(tc.payment, func(t *testing.T) {
			f := newHostMailFixture(t)
			subscribe(t, f)
			mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE id = 'bh-1'`)
			moved := 0
			useCalendar(t, f, &fakeCalendar{update: func(context.Context) error { moved++; return nil }})
			token, err := f.h.bookingSvc.IssueManageToken(context.Background(), "b-1")
			if err != nil {
				t.Fatal(err)
			}
			// What counts is what the move found, not a payment that comes later: that one
			// confirms the new time by itself.
			f.b.PaymentStatus = tc.payment
			mustExec(t, f.h.db, `UPDATE bookings SET payment_status = 'paid' WHERE id = 'b-1'`)

			f.h.rescheduleSideEffects(*f.b, f.b.EventTypeID, f.b.StartAt.Add(-time.Hour), f.b.EndAt.Add(-time.Hour))

			hooks := queryInt(t, f, `SELECT COUNT(*) FROM webhook_deliveries WHERE event = 'booking.rescheduled'`)
			reminders := queryInt(t, f, `SELECT COUNT(*) FROM jobs WHERE type = 'reminder.send'`)
			if hooks != tc.want || reminders != tc.want || (len(f.cap.recipients()) > 0) != (tc.want > 0) {
				t.Errorf("webhooks = %d, reminders = %d, emails to %v; want %d of each", hooks, reminders, f.cap.recipients(), tc.want)
			}
			if moved != 1 {
				t.Errorf("calendar events moved = %d; want 1", moved)
			}
			// No email carries a new manage link, so the old one has to keep working.
			if _, err := f.h.bookingSvc.ValidateManageToken(context.Background(), token); (err == nil) != (tc.want == 0) {
				t.Errorf("the earlier manage link: %v", err)
			}
		})
	}
}

// TestStripeWebhook_paidAfterAMove (#163): a checkout is moved before it is paid, which tells
// nobody, and then paid. The confirmation has the new time, and the reminder is queued for it.
func TestStripeWebhook_paidAfterAMove(t *testing.T) {
	f := newHostMailFixture(t)
	subscribe(t, f)
	mustExec(t, f.h.db, `UPDATE bookings SET payment_status = 'pending', stripe_session_id = 'cs_1',
		stripe_expected_amount_cents = 2500, stripe_expected_currency = 'cad' WHERE id = 'b-1'`)
	moved := f.b.StartAt.Add(2 * time.Hour)
	b, err := f.h.bookingSvc.Reschedule(context.Background(), "b-1", moved, moved.Add(30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	f.h.rescheduleSideEffects(*b, b.EventTypeID, f.b.StartAt, f.b.EndAt)
	if n := queryInt(t, f, `SELECT (SELECT COUNT(*) FROM jobs) + (SELECT COUNT(*) FROM webhook_deliveries)`); n != 0 || len(f.cap.recipients()) != 0 {
		t.Fatalf("before the payment: %d jobs and webhooks, emails to %v; want none", n, f.cap.recipients())
	}

	if code := deliverPaidFor(t, f.h, "b-1"); code != http.StatusOK {
		t.Fatalf("payment answered %d; want 200", code)
	}
	for end := time.Now().Add(20 * time.Second); f.cap.find(bookerEmail) == nil && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond) // it is sent last, in the background
	}
	if f.cap.find(bookerEmail) == nil {
		t.Fatalf("no confirmation; emails to %v", f.cap.recipients())
	}
	const layout = "20060102T150405Z"
	if m := f.cap.find(bookerEmail); !strings.Contains(m.HTML, moved.Format(layout)) || strings.Contains(m.HTML, f.b.StartAt.Format(layout)) {
		t.Errorf("the confirmation is not for %v:\n%s", moved, m.HTML)
	}
	var runAt string
	if err := f.h.db.QueryRow(`SELECT run_at FROM jobs WHERE type = 'reminder.send'`).Scan(&runAt); err != nil {
		t.Fatal(err)
	}
	if want := moved.Add(-24 * time.Hour).Format(time.RFC3339); runAt != want {
		t.Errorf("reminder at %s; want %s", runAt, want)
	}
	for event, want := range map[string]int{"booking.created": 1, "booking.rescheduled": 0} {
		if n := queryInt(t, f, `SELECT COUNT(*) FROM webhook_deliveries WHERE event = ?`, event); n != want {
			t.Errorf("%s deliveries = %d; want %d", event, n, want)
		}
	}
}

// reassignFixture is a paid booking of u-hana, with an event on her calendar, that u-nico could
// take too. reassign sends the admin's request and returns its answer once it is there.
func reassignFixture(t *testing.T) (f hostMailFixture, p *slowCalendar, reassign func(hostID string) (*httptest.ResponseRecorder, <-chan struct{})) {
	if dbtest.PostgresDSN() == "" {
		t.Skipf("%s is not set; this interleaving needs PostgreSQL", dbtest.DSNEnv)
	}
	f = newHostMailFixture(t)
	mustExec(t, f.h.db, `INSERT INTO calendar_connections
		(id, user_id, provider, access_token_enc, calendar_id, check_conflicts, is_destination, created_at)
		VALUES ('cc-1', 'u-hana', 'caldav', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z'),
		       ('cc-2', 'u-nico', 'caldav', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z')`)
	mustExec(t, f.h.db, `UPDATE bookings SET payment_status = 'paid', external_event_id = 'ev-hana' WHERE id = 'b-1'`)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-hana', external_provider = 'caldav' WHERE booking_id = 'b-1'`)
	p = &slowCalendar{}
	useCalendar(t, f, p)
	return f, p, func(hostID string) (*httptest.ResponseRecorder, <-chan struct{}) {
		rec, done := httptest.NewRecorder(), make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest(http.MethodPost, "/v1/bookings/b-1/reassign", strings.NewReader(`{"host_id":"`+hostID+`"}`))
			req.Header.Set("X-API-Key", f.apiKey)
			req.SetPathValue("id", "b-1")
			f.h.RequireAuth(f.h.ReassignBooking)(rec, req)
		}()
		return rec, done
	}
}

// TestReassignBooking_backToAHostItLeftMeanwhile (#134): the booking leaves u-hana after the
// request to give it to her was read, and before that is done. She was its host all along by
// what the handler had read, but it did move: the host in between loses the event and she gets
// a new one.
func TestReassignBooking_backToAHostItLeftMeanwhile(t *testing.T) {
	f, p, reassign := reassignFixture(t)
	made := make(chan struct{}, 1)
	p.create = func() { made <- struct{}{} }

	// The service gets one connection of its own, which is taken: the request waits there, with
	// everything read that the handler reads itself.
	var schema string
	if err := f.h.db.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(dbtest.PostgresDSN())
	if err != nil {
		t.Fatal(err)
	}
	q := dsn.Query()
	q.Set("search_path", schema)
	dsn.RawQuery = q.Encode()
	own, err := db.OpenDB(dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	own.SetMaxOpenConns(1)
	taken, err := own.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	before := f.h.bookingSvc
	f.h.bookingSvc = booking.New(own)
	rec, done := reassign("u-hana")
	for deadline := time.Now().Add(10 * time.Second); own.Stats().WaitCount == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the request never came to the booking service")
		}
	}

	if _, _, err := before.ReassignHost(context.Background(), "b-1", "u-nico"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.h.db, `UPDATE bookings SET external_event_id = 'ev-nico' WHERE id = 'b-1'`)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-nico', external_provider = 'caldav' WHERE booking_id = 'b-1'`)
	if err := taken.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
	if rec.Code != http.StatusOK {
		t.Fatalf("reassign: %d: %s", rec.Code, rec.Body.String())
	}
	select {
	case <-made:
	case <-time.After(10 * time.Second):
		t.Fatal("no event was made for the host the booking came back to")
	}
	if len(p.cancelled) != 1 || p.cancelled[0] != "ev-nico" {
		t.Errorf("events cancelled = %v; want that of the host in between", p.cancelled)
	}
}

// waitForBlockedBy returns the backend that waits for a lock of the backend holder, once there is
// one, and fails if done closes first. It names the holder because other packages' tests use the
// same server at the same time.
func waitForBlockedBy(t *testing.T, database *db.DB, done <-chan struct{}, holder int) int {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		select {
		case <-done:
			t.Fatal("finished without waiting for the lock")
		default:
		}
		var pid int
		err := database.QueryRow(`SELECT COALESCE(MIN(pid), 0) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND ? = ANY(pg_blocking_pids(pid))`, holder).Scan(&pid)
		if err != nil {
			t.Fatalf("pg_stat_activity: %v", err)
		}
		if pid != 0 {
			return pid
		}
	}
	t.Fatal("nothing waited for the lock within 30s")
	return 0
}

// TestReassignBooking_anotherReassignmentCameFirst (#134): two requests give the booking to two
// hosts at once. The one that waited is refused: what it was asked to change is not so any more,
// and the event it would delete is the first one's.
func TestReassignBooking_anotherReassignmentCameFirst(t *testing.T) {
	for _, tc := range []struct {
		name, second string
		want         int
	}{{"for a third host", "u-olga", http.StatusConflict}, {"for the same host", "u-nico", http.StatusOK}} {
		t.Run(tc.name, func(t *testing.T) {
			f, p, reassign := reassignFixture(t)
			mustExec(t, f.h.db, `INSERT INTO users (id, email, name, iana_timezone, is_admin) VALUES ('u-olga', 'olga@example.com', 'Olga', 'UTC', 0)`)
			made := make(chan struct{}, 2)
			p.create = func() { made <- struct{}{} }

			// The first holds the locks of both its hosts, and waits for the booking's row.
			tx, err := f.h.db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback() //nolint:errcheck
			var holder int
			if err := tx.QueryRow(`SELECT pg_backend_pid() FROM bookings WHERE id = 'b-1' FOR UPDATE`).Scan(&holder); err != nil {
				t.Fatal(err)
			}
			first, firstDone := reassign("u-nico")
			waiting := waitForBlockedBy(t, f.h.db, firstDone, holder)
			second, secondDone := reassign(tc.second)
			waitForBlockedBy(t, f.h.db, secondDone, waiting)
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			<-firstDone
			<-secondDone
			if first.Code != http.StatusOK || second.Code != tc.want {
				t.Fatalf("answers %d and %d; want 200 and %d: %s", first.Code, second.Code, tc.want, second.Body.String())
			}
			select {
			case <-made:
			case <-time.After(10 * time.Second):
				t.Fatal("no event was made for the new host")
			}
			// The second would have its own go after the answer, so give it a moment to be wrong.
			select {
			case <-made:
				t.Error("the second request made an event too")
			case <-time.After(300 * time.Millisecond):
			}
			if len(p.cancelled) != 1 || p.cancelled[0] != "ev-hana" {
				t.Errorf("events cancelled = %v; want only that of the first host", p.cancelled)
			}
			if n := queryInt(t, f, `SELECT COUNT(*) FROM bookings WHERE id = 'b-1' AND host_id = 'u-nico'`); n != 1 {
				t.Error("the booking did not stay with the host of the first request")
			}
		})
	}
}
