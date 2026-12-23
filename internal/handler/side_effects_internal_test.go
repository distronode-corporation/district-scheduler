package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
