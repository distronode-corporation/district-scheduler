package handler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/db"
)

// TestKeepHostEvent_halfSavedEventIsRemoved (#161): the id of a new calendar event is saved on
// the booking and on the host's seat. When the second write fails, the first is undone and the
// event is removed, so the reconciler makes exactly one instead of a second.
func TestKeepHostEvent_halfSavedEventIsRemoved(t *testing.T) {
	for name, run := range map[string]func(f hostMailFixture){
		"new booking": func(f hostMailFixture) { f.h.dispatchBookingConfirmation(f.b, confirmationInput()) },
		"reassignment": func(f hostMailFixture) {
			f.h.reassignSideEffects(f.b, booking.EventRef{BookingID: "b-1", UserID: "u-nico"}, "Team Intro", "Dana", bookerEmail, "")
		},
		"reconciler": func(f hostMailFixture) { f.h.reconcileCalendarPass() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newHostMailFixture(t)
			connectFakeCalendar(t, f)
			mustExec(t, f.h.db, `UPDATE bookings SET created_at = '2026-01-01T00:00:00.000Z' WHERE id = 'b-1'`)
			broken := false
			p := &slowCalendar{}
			p.create = func() {
				if !broken {
					broken = true
					mustExec(t, f.h.db, `ALTER TABLE booking_hosts RENAME COLUMN external_provider TO unavailable`)
				}
			}
			p.during = func() {
				mustExec(t, f.h.db, `ALTER TABLE booking_hosts RENAME COLUMN unavailable TO external_provider`)
			}
			useCalendar(t, f, p)

			run(f)
			if len(p.cancelled) != 1 || p.cancelled[0] != "ev-1" {
				t.Fatalf("events removed = %v; want ev-1, which could not be saved", p.cancelled)
			}
			if n := queryInt(t, f, `SELECT COUNT(*) FROM bookings WHERE external_event_id = 'ev-1'`); n != 0 {
				t.Error("the booking points at the removed event")
			}

			p.during = nil
			f.h.reconcileCalendarPass()
			if n := queryInt(t, f, `SELECT COUNT(*) FROM bookings b JOIN booking_hosts bh ON bh.booking_id = b.id
				WHERE b.external_event_id = 'ev-2' AND bh.external_event_id = 'ev-2'`); n != 1 {
				t.Error("the reconciler did not make the missing event")
			}
			if len(p.times) != 2 || len(p.cancelled) != 1 {
				t.Errorf("events made = %d, removed = %d; want 2 and 1", len(p.times), len(p.cancelled))
			}
		})
	}
}

// TestKeepHostEvent_seatTaken: an event for a seat that has one by now is removed, and what the
// seat has stays.
func TestKeepHostEvent_seatTaken(t *testing.T) {
	f := newHostMailFixture(t)
	connectFakeCalendar(t, f)
	p := &slowCalendar{}
	p.create = func() {
		mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'other' WHERE id = 'bh-1'`)
		mustExec(t, f.h.db, `UPDATE bookings SET external_event_id = 'other' WHERE id = 'b-1'`)
	}
	useCalendar(t, f, p)
	f.h.dispatchBookingConfirmation(f.b, confirmationInput())
	if len(p.cancelled) != 1 || p.cancelled[0] != "ev-1" {
		t.Errorf("events removed = %v; want the ev-1 nobody needs", p.cancelled)
	}
	if n := queryInt(t, f, `SELECT (SELECT COUNT(*) FROM bookings WHERE external_event_id = 'other')
		+ (SELECT COUNT(*) FROM booking_hosts WHERE external_event_id = 'other')`); n != 2 {
		t.Error("the event the seat had is gone")
	}
}

// TestKeepHostEvent_noSeat: an event without a seat is removed, and saved nowhere.
func TestKeepHostEvent_noSeat(t *testing.T) {
	for _, primary := range []bool{true, false} {
		f := newHostMailFixture(t)
		p := &slowCalendar{}
		useCalendar(t, f, p)
		if f.h.keepHostEvent(f.h.getCal(), hostEvent{bookingID: "b-1", hostID: "u-nico", isPrimary: primary, eventID: "ev-1", provider: "caldav"}) {
			t.Errorf("primary %v: reported as saved", primary)
		}
		if len(p.cancelled) != 1 {
			t.Errorf("primary %v: events removed = %v; want ev-1", primary, p.cancelled)
		}
		if n := queryInt(t, f, `SELECT (SELECT COUNT(*) FROM bookings WHERE external_event_id = 'ev-1')
			+ (SELECT COUNT(*) FROM booking_hosts WHERE external_event_id = 'ev-1')`); n != 0 {
			t.Errorf("primary %v: the removed event was saved", primary)
		}
	}
}

// TestReconcileCreations_onlyWhatCanBeSaved: no event is made that the booking would not take,
// instead of one that is removed again with every sweep.
func TestReconcileCreations_onlyWhatCanBeSaved(t *testing.T) {
	f := newHostMailFixture(t)
	connectFakeCalendar(t, f)
	mustExec(t, f.h.db, `UPDATE bookings SET created_at = '2026-01-01T00:00:00.000Z', host_id = 'u-nico' WHERE id = 'b-1'`)
	p := &slowCalendar{}
	useCalendar(t, f, p)
	for range 3 {
		f.h.reconcileCalendarPass()
	}
	if len(p.times) != 0 || len(p.cancelled) != 0 {
		t.Errorf("events made = %d, removed = %v; want none", len(p.times), p.cancelled)
	}
}

// TestKeepHostEvent_alreadySaved: when the answer to the commit is lost, the save reports an
// error although the event is on the booking and the seat. An event a host attends by is never
// deleted, so it stays.
func TestKeepHostEvent_alreadySaved(t *testing.T) {
	for name, seats := range map[string]bool{"seat": true, "booking without seats": false} {
		t.Run(name, func(t *testing.T) {
			f := newHostMailFixture(t)
			if !seats {
				mustExec(t, f.h.db, `DELETE FROM booking_hosts`)
			}
			p := &slowCalendar{}
			useCalendar(t, f, p)
			e := hostEvent{bookingID: "b-1", hostID: "u-hana", isPrimary: true, eventID: "ev-1", provider: "caldav"}
			if err := f.h.saveHostEvent(e); err != nil {
				t.Fatal(err)
			}
			mustExec(t, f.h.db, `ALTER TABLE booking_hosts RENAME COLUMN external_provider TO unavailable`)
			if !f.h.keepHostEvent(f.h.getCal(), e) || len(p.cancelled) != 0 {
				t.Errorf("events removed = %v; want none, the booking has ev-1", p.cancelled)
			}
		})
	}
}

// TestSaveHostEvent_bookingWithoutSeats: a booking from before seats existed keeps its event on
// the booking alone.
func TestSaveHostEvent_bookingWithoutSeats(t *testing.T) {
	f := newHostMailFixture(t)
	connectFakeCalendar(t, f)
	mustExec(t, f.h.db, `DELETE FROM booking_hosts`)
	p := &slowCalendar{}
	useCalendar(t, f, p)
	f.h.dispatchBookingConfirmation(f.b, confirmationInput())
	if n := queryInt(t, f, `SELECT COUNT(*) FROM bookings WHERE external_event_id = 'ev-1'`); n != 1 || len(p.cancelled) != 0 {
		t.Errorf("saved on the booking = %d, removed = %v; want 1 and none", n, p.cancelled)
	}
}

// groupCalendar records the start each event is made for or moved to, by host, and runs hook
// inside the first call.
type groupCalendar struct {
	slowCalendar
	hook   func()
	starts map[string]time.Time
}

func (p *groupCalendar) ForDB(*db.DB) calendar.Provider { return p }
func (p *groupCalendar) record(host string, start time.Time) {
	hook := p.hook
	p.hook = nil
	if hook != nil {
		hook()
	}
	p.starts[host] = start // last, as a slow call arrives after what happened during it
}
func (p *groupCalendar) CreateEvent(ctx context.Context, host string, e calendar.CreateEventParams) (string, string, string, error) {
	p.record(host, e.Start)
	return p.fakeCalendar.CreateEvent(ctx, host, e)
}
func (p *groupCalendar) UpdateEvent(_ context.Context, host, _, _ string, start, _ time.Time) error {
	p.record(host, start)
	return nil
}

// newGroupFixture is the host mail fixture with a second host, both with a calendar.
func newGroupFixture(t *testing.T) (hostMailFixture, *groupCalendar) {
	t.Helper()
	f := newHostMailFixture(t)
	connectFakeCalendar(t, f)
	mustExec(t, f.h.db, `INSERT INTO calendar_connections
		(id, user_id, provider, access_token_enc, calendar_id, check_conflicts, is_destination, created_at)
		VALUES ('cc-2', 'u-nico', 'caldav', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z')`)
	mustExec(t, f.h.db, `INSERT INTO booking_hosts (id, booking_id, user_id, is_primary) VALUES ('bh-2', 'b-1', 'u-nico', 0)`)
	p := &groupCalendar{starts: map[string]time.Time{}}
	useCalendar(t, f, p)
	return f, p
}

// TestCalendarEvents_followABookingThatMovesMeanwhile (#160): the booking is rescheduled while
// the calendar call for its first host is under way. That host's event is corrected by the
// reconciler, and the second host's is made or moved for the new time at once.
func TestCalendarEvents_followABookingThatMovesMeanwhile(t *testing.T) {
	withEvents := func(t *testing.T, f hostMailFixture) {
		mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-' || user_id, external_provider = 'caldav'`)
	}
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, f hostMailFixture)
		run     func(f hostMailFixture)
		// The reconciler reads all its bookings first, so it corrects both events later.
		bothLater bool
	}{
		{"new booking", func(*testing.T, hostMailFixture) {},
			func(f hostMailFixture) { f.h.dispatchBookingConfirmation(f.b, confirmationInput()) }, false},
		{"reschedule", withEvents, func(f hostMailFixture) { f.h.moveCalendarEvents("b-1") }, false},
		{"reconciler, missing events", func(t *testing.T, f hostMailFixture) {
			mustExec(t, f.h.db, `UPDATE bookings SET created_at = '2026-01-01T00:00:00.000Z' WHERE id = 'b-1'`)
		}, func(f hostMailFixture) { f.h.reconcileCreations(context.Background(), f.h.getCal()) }, true},
		{"reconciler, late events", func(t *testing.T, f hostMailFixture) {
			withEvents(t, f)
			mustExec(t, f.h.db, `UPDATE booking_hosts SET needs_sync = 1`)
		}, func(f hostMailFixture) { f.h.reconcileReschedules(context.Background(), f.h.getCal()) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p := newGroupFixture(t)
			tc.prepare(t, f)
			moved := f.b.StartAt.Add(2 * time.Hour)
			p.hook = func() {
				if _, err := f.h.bookingSvc.Reschedule(context.Background(), "b-1", moved, f.b.EndAt.Add(2*time.Hour)); err != nil {
					t.Error(err)
				}
				f.h.moveCalendarEvents("b-1") // the newer reschedule's own side effects
			}
			tc.run(f)

			if n := queryInt(t, f, `SELECT needs_sync FROM booking_hosts WHERE user_id = 'u-hana'`); n != 1 {
				t.Errorf("first host: needs_sync = %d; want 1, the event has the old time", n)
			}
			if !tc.bothLater && !p.starts["u-nico"].Equal(moved) {
				t.Errorf("second host's event is at %v; want %v", p.starts["u-nico"], moved)
			}
			f.h.reconcileCalendarPass()
			for _, host := range []string{"u-hana", "u-nico"} {
				if !p.starts[host].Equal(moved) {
					t.Errorf("after the reconciler, %s's event is at %v; want %v", host, p.starts[host], moved)
				}
			}
			if n := queryInt(t, f, `SELECT COUNT(*) FROM booking_hosts WHERE needs_sync = 1`); n != 0 {
				t.Errorf("%d events are still marked late", n)
			}
		})
	}
}

// TestCalendarEvents_onlyForAConfirmedBooking: a booking that is not confirmed gets no events, and
// those it has are not moved.
func TestCalendarEvents_onlyForAConfirmedBooking(t *testing.T) {
	setup := func(t *testing.T) (hostMailFixture, *groupCalendar) {
		f, p := newGroupFixture(t)
		if err := f.h.bookingSvc.CancelByID(context.Background(), "b-1", "conflict"); err != nil {
			t.Fatal(err)
		}
		return f, p
	}
	t.Run("made", func(t *testing.T) {
		f, p := setup(t)
		f.h.dispatchBookingConfirmation(f.b, confirmationInput())
		if _, made := p.starts["u-hana"]; made {
			t.Error("the first host got an event")
		}
		if _, made := p.starts["u-nico"]; made {
			t.Error("the second host got an event")
		}
	})
	t.Run("moved", func(t *testing.T) {
		f, p := setup(t)
		mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-' || user_id, external_provider = 'caldav'`)
		f.h.moveCalendarEvents("b-1")
		if _, moved := p.starts["u-hana"]; moved {
			t.Error("the first host's event was moved")
		}
		if _, moved := p.starts["u-nico"]; moved {
			t.Error("the second host's event was moved")
		}
	})
}

// TestMoveCalendarEvents_flaggedDuringTheCall: when the process stops while the calendar is
// being asked, the event is still known to be at the old time.
func TestMoveCalendarEvents_flaggedDuringTheCall(t *testing.T) {
	f := newHostMailFixture(t)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE id = 'bh-1'`)
	flag := func() int { return queryInt(t, f, `SELECT needs_sync FROM booking_hosts WHERE id = 'bh-1'`) }
	during := -1
	useCalendar(t, f, &fakeCalendar{update: func(context.Context) error { during = flag(); return nil }})
	f.h.moveCalendarEvents("b-1")
	if after := flag(); during == 0 || after != 0 {
		t.Errorf("needs_sync during the call = %d, after it = %d; want it set, then 0", during, after)
	}
}

// TestMoveCalendarEvents_unreadableBooking: the events are left for the reconciler.
func TestMoveCalendarEvents_unreadableBooking(t *testing.T) {
	f, p := newGroupFixture(t)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-' || user_id, external_provider = 'caldav'`)
	mustExec(t, f.h.db, `ALTER TABLE bookings RENAME COLUMN cancellation_reason TO unavailable`)
	f.h.moveCalendarEvents("b-1")
	if n := queryInt(t, f, `SELECT COUNT(*) FROM booking_hosts WHERE needs_sync = 1`); n != 2 || len(p.starts) != 0 {
		t.Errorf("marked late = %d, moved = %v; want 2 and none", n, p.starts)
	}
}

// needsSync is the state of booking b-1's first seat: 0 when its event is at the right time.
func needsSync(t *testing.T, f hostMailFixture) int {
	t.Helper()
	return queryInt(t, f, `SELECT needs_sync FROM booking_hosts WHERE id = 'bh-1'`)
}

// heldCalendar hands every move to the test, which decides when it is answered.
type heldCalendar struct {
	fakeCalendar
	calls chan heldMove
}

type heldMove struct {
	start  time.Time
	answer chan error
}

func (p *heldCalendar) ForDB(*db.DB) calendar.Provider { return p }
func (p *heldCalendar) UpdateEvent(_ context.Context, _, _, _ string, start, _ time.Time) error {
	m := heldMove{start, make(chan error)}
	p.calls <- m
	return <-m.answer
}

// TestMoveCalendarEvents_twoAtOnce (#160): two moves of one event are under way together, and the
// calendar may apply the older one last. In whatever order they end, and also when one fails,
// the event stays marked, and the reconciler applies the booking's time.
func TestMoveCalendarEvents_twoAtOnce(t *testing.T) {
	timeout := errors.New("calendar: timed out")
	for _, tc := range []struct {
		name       string
		newerFirst bool
		older      error
	}{{"older ends first", false, nil}, {"newer ends first", true, nil}, {"newer ends first, older fails", true, timeout}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHostMailFixture(t)
			mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE id = 'bh-1'`)
			p := &heldCalendar{calls: make(chan heldMove)}
			useCalendar(t, f, p)
			move := func() (heldMove, chan struct{}) {
				done := make(chan struct{})
				go func() { defer close(done); f.h.moveCalendarEvents("b-1") }()
				return <-p.calls, done
			}
			older, olderDone := move()
			moved := f.b.StartAt.Add(2 * time.Hour)
			if _, err := f.h.bookingSvc.Reschedule(context.Background(), "b-1", moved, moved.Add(30*time.Minute)); err != nil {
				t.Fatal(err)
			}
			newer, newerDone := move()
			endOlder := func() { older.answer <- tc.older; <-olderDone }
			endNewer := func() { newer.answer <- nil; <-newerDone }
			if tc.newerFirst {
				endNewer()
				endOlder()
			} else {
				endOlder()
				endNewer()
			}
			if needsSync(t, f) == 0 {
				t.Fatal("the event is not marked, and may be at the old time")
			}
			done := make(chan struct{})
			go func() { defer close(done); f.h.reconcileCalendarPass() }()
			last := <-p.calls
			last.answer <- nil
			<-done
			if !last.start.Equal(moved) || needsSync(t, f) != 0 {
				t.Errorf("reconciled to %v, needs_sync = %d; want %v, 0", last.start, needsSync(t, f), moved)
			}
		})
	}
}

// TestReconcileReschedules_twoInstancesComeToRest (#160): two instances share a database, and two
// overlapping moves end while each other's reconciler is at work. The reconcilers then find
// their marks replaced too. That must not make them wake themselves again and again: each asks
// the calendar once more, and the next regular sweep settles the event.
func TestReconcileReschedules_twoInstancesComeToRest(t *testing.T) {
	const maxCalls = 12 // so that a regression ends
	// Every look at the clock is a second later, so that no two moves share a mark.
	began, looks := time.Now(), atomic.Int64{}
	moveNow = func() time.Time { return began.Add(time.Duration(looks.Add(1)) * time.Second) }
	t.Cleanup(func() { moveNow = time.Now })
	f := newHostMailFixture(t)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE id = 'bh-1'`)
	p := &heldCalendar{calls: make(chan heldMove)}
	useCalendar(t, f, p)
	second := f
	second.h = New(f.h.db, slog.New(slog.DiscardHandler))
	useCalendar(t, second, p)

	type running struct {
		h    *Handler
		move heldMove
		done chan struct{}
	}
	var calls []running // waiting for the calendar, the oldest first
	total := 0
	// start runs work until it waits for the calendar, or is over without having asked it.
	start := func(h *Handler, work func()) {
		done := make(chan struct{})
		go func() { defer close(done); work() }()
		select {
		case m := <-p.calls:
			total++
			calls = append(calls, running{h, m, done})
		case <-done:
		}
	}

	start(f.h, func() { f.h.moveCalendarEvents("b-1") })
	moved := f.b.StartAt.Add(2 * time.Hour)
	if _, err := f.h.bookingSvc.Reschedule(context.Background(), "b-1", moved, moved.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	start(second.h, func() { second.h.moveCalendarEvents("b-1") })
	for len(calls) > 0 && total < maxCalls {
		c := calls[0]
		calls = calls[1:]
		c.move.answer <- nil
		<-c.done
		select {
		case <-c.h.calNudge: // as StartCalendarReconciler does
			start(c.h, c.h.reconcileCalendarPass)
		default:
		}
	}
	for _, c := range calls {
		c.move.answer <- nil
		<-c.done
	}
	if total != 4 {
		t.Errorf("the calendar was asked %d times; want 4: two moves, and one sweep of each instance", total)
	}
	if n := needsSync(t, f); n != 1 {
		t.Errorf("needs_sync = %d; want 1, for the next regular sweep", n)
	}

	// Both timers fire together: one instance claims the event, the other leaves it alone.
	calls = nil
	start(f.h, f.h.reconcileCalendarPass)
	start(second.h, second.h.reconcileCalendarPass)
	if len(calls) != 1 || !calls[0].move.start.Equal(moved) {
		t.Fatalf("the next sweeps made %d moves; want one, to %v", len(calls), moved)
	}
	calls[0].move.answer <- nil
	<-calls[0].done
	if n := needsSync(t, f); n != 0 {
		t.Errorf("needs_sync = %d after the next sweep; want 0", n)
	}
}

// TestReconcileReschedules_leavesAMoveUnderWay: a move that is under way is not made a second time,
// also when it began by a clock that is a little ahead of this one. A move that never ended,
// because the process stopped, is, and a mark that is far ahead does not keep the event waiting.
func TestReconcileReschedules_leavesAMoveUnderWay(t *testing.T) {
	f, p := newGroupFixture(t)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE id = 'bh-1'`)
	now := time.Now()
	t.Cleanup(func() { moveNow = time.Now })
	for _, tc := range []struct {
		began time.Duration // against this clock
		after time.Duration // the sweep runs this much later
		moved bool
	}{
		{0, 0, false},
		{-moveAbandoned, 0, false},
		{-moveAbandoned - time.Second, 0, true},
		{-6 * time.Hour, 0, true},
		{3 * time.Second, 0, false},
		{moveAbandoned, 0, false},
		{moveAbandoned, 2*moveAbandoned + time.Second, true}, // it waits, but not for ever
		{moveAbandoned + time.Second, 0, true},
		{time.Hour, 0, true},
	} {
		clear(p.starts)
		mustExec(t, f.h.db, `UPDATE booking_hosts SET needs_sync = ? WHERE id = 'bh-1'`, moveMark(now.Add(tc.began)))
		moveNow = func() time.Time { return now.Add(tc.after) }
		f.h.reconcileReschedules(context.Background(), f.h.getCal())
		if _, moved := p.starts["u-hana"]; moved != tc.moved || (needsSync(t, f) == 0) != tc.moved {
			t.Errorf("begun at %v, seen at %v: moved %v, needs_sync = %d; want moved %v", tc.began, tc.after, moved, needsSync(t, f), tc.moved)
		}
	}
}

// TestReconcileReschedules_stopsWhenThePassEnds: the time of the pass runs out during the first
// move. The others are not begun, and wait for the next sweep as they were.
func TestReconcileReschedules_stopsWhenThePassEnds(t *testing.T) {
	f, p := newGroupFixture(t)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav', needs_sync = 1`)
	var logs bytes.Buffer
	f.h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(context.Background())
	p.hook = cancel
	f.h.reconcileReschedules(ctx, f.h.getCal())
	if len(p.starts) != 1 || logs.Len() != 0 {
		t.Errorf("events moved = %d; want 1 and nothing logged:\n%s", len(p.starts), logs.String())
	}
	if n := queryInt(t, f, `SELECT COUNT(*) FROM booking_hosts WHERE needs_sync = 1`); n != 1 {
		t.Errorf("events left for the next sweep = %d; want 1", n)
	}
	f.h.reconcileReschedules(context.Background(), f.h.getCal())
	if n := queryInt(t, f, `SELECT COUNT(*) FROM booking_hosts WHERE needs_sync != 0`); n != 0 || len(p.starts) != 2 {
		t.Errorf("after the next sweep: %d events marked, %d moved; want 0 and 2", n, len(p.starts))
	}
}

// TestMoveUnderWay_marksStartAgain: the marks start again from the lowest after moveMarkPeriod
// seconds, and are compared across that.
func TestMoveUnderWay_marksStartAgain(t *testing.T) {
	first := time.Unix(100*moveMarkPeriod, 0) // has the lowest mark
	for _, at := range []time.Duration{-time.Second, 0, time.Second} {
		for ahead, want := range map[time.Duration]bool{
			-moveAbandoned - time.Second: false, -moveAbandoned: true, -2 * time.Second: true,
			2 * time.Second: true, moveAbandoned: true, moveAbandoned + time.Second: false,
		} {
			now := first.Add(at)
			if got := moveUnderWay(moveMark(now.Add(ahead)), now); got != want {
				t.Errorf("at %v, begun %v from then: under way %v; want %v", at, ahead, got, want)
			}
		}
	}
}

// TestReconcileReschedules_clocksApart: two instances sweep at the same time, tick after tick, and
// one clock is a few seconds ahead. The event is moved once, and then left alone.
func TestReconcileReschedules_clocksApart(t *testing.T) {
	f := newHostMailFixture(t)
	p := &heldCalendar{calls: make(chan heldMove)}
	useCalendar(t, f, p)
	second := f
	second.h = New(f.h.db, slog.New(slog.DiscardHandler))
	useCalendar(t, second, p)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav', needs_sync = 1 WHERE id = 'bh-1'`)
	began := time.Now()
	t.Cleanup(func() { moveNow = time.Now })
	for tick := range 3 {
		at := began.Add(time.Duration(tick) * 2 * time.Minute)
		var answers []chan error
		var ended []chan struct{}
		// The second sweep starts while the first one waits for the calendar.
		for _, sweep := range []struct {
			h     *Handler
			clock time.Time
		}{{f.h, at.Add(3 * time.Second)}, {second.h, at}} {
			moveNow = func() time.Time { return sweep.clock }
			done := make(chan struct{})
			go func() { defer close(done); sweep.h.reconcileCalendarPass() }()
			select {
			case m := <-p.calls:
				answers = append(answers, m.answer)
			case <-done:
			}
			ended = append(ended, done)
		}
		for _, answer := range answers {
			answer <- nil
		}
		for _, done := range ended {
			<-done
		}
		want := 0
		if tick == 0 {
			want = 1
		}
		if len(answers) != want || needsSync(t, f) != 0 {
			t.Errorf("tick %d: %d calls, needs_sync = %d; want %d, 0", tick, len(answers), needsSync(t, f), want)
		}
	}
}

// TestKeepHostEvent_bookingMovedMeanwhile: that an event was made for an older time is saved with
// the event itself, so a stop right after it, or a booking that cannot be read then, loses
// nothing (#160).
func TestKeepHostEvent_bookingMovedMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name, host string
		primary    bool
	}{{"primary host", "u-hana", true}, {"second host", "u-nico", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newGroupFixture(t)
			flag := func() int {
				return queryInt(t, f, `SELECT needs_sync FROM booking_hosts WHERE user_id = '`+tc.host+`'`)
			}
			save := func(start, end time.Time) {
				mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = NULL, needs_sync = 0`)
				if err := f.h.saveHostEvent(hostEvent{bookingID: "b-1", hostID: tc.host, isPrimary: tc.primary,
					eventID: "ev-1", provider: "caldav", start: start, end: end}); err != nil {
					t.Fatal(err)
				}
			}
			save(f.b.StartAt, f.b.EndAt)
			if flag() != 0 {
				t.Error("an event at the booking's time is marked late")
			}
			save(f.b.StartAt.Add(-time.Hour), f.b.EndAt.Add(-time.Hour))
			if flag() != 1 {
				t.Error("an event made for an older time is not marked late")
			}
		})
	}
}

// TestMoveCalendarEvents_unreadableAfterTheMove: when it cannot be read whether the booking moved
// during the call, the event stays marked.
func TestMoveCalendarEvents_unreadableAfterTheMove(t *testing.T) {
	f := newHostMailFixture(t)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_provider = 'caldav' WHERE id = 'bh-1'`)
	useCalendar(t, f, &fakeCalendar{update: func(context.Context) error {
		mustExec(t, f.h.db, `ALTER TABLE bookings RENAME COLUMN cancellation_reason TO unavailable`)
		return nil
	}})
	f.h.moveCalendarEvents("b-1")
	if n := needsSync(t, f); n != 1 {
		t.Errorf("needs_sync = %d; want 1", n)
	}
	// Asked for at once, the next sweep could fail the same way, and so without end.
	if len(f.h.calNudge) != 0 {
		t.Error("a sweep was asked for at once")
	}
}
