package handler

import (
	"testing"

	"github.com/calnode/calnode/internal/booking"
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
