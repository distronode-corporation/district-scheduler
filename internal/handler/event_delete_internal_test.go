package handler

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/calendar/microsoft"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/gcal"
	"github.com/calnode/calnode/internal/worker"
)

// flakyCalendar fails deletes with err while it is set, and records every delete.
type flakyCalendar struct {
	fakeCalendar
	err     error
	during  func()   // runs while a delete is under way, if set
	deletes []string // "user calendar event"
}

func (p *flakyCalendar) ForDB(*db.DB) calendar.Provider { return p }
func (p *flakyCalendar) CancelEvent(_ context.Context, user, cal, event string) error {
	p.deletes = append(p.deletes, user+" "+cal+" "+event)
	if p.during != nil {
		p.during()
	}
	return p.err
}

// newEventDeleteFixture is booking b-1 with event ev-0 on u-hana's calendar, a calendar for
// u-nico too, and a worker with the deletion job. poll makes every waiting job due and runs it.
func newEventDeleteFixture(t *testing.T) (f hostMailFixture, p *flakyCalendar, poll func()) {
	t.Helper()
	f = newHostMailFixture(t)
	connectFakeCalendar(t, f)
	mustExec(t, f.h.db, `INSERT INTO calendar_connections
		(id, user_id, provider, access_token_enc, calendar_id, check_conflicts, is_destination, created_at)
		VALUES ('cc-2', 'u-nico', 'caldav', 'e', 'primary', 1, 1, '2026-01-01T00:00:00Z')`)
	mustExec(t, f.h.db, `UPDATE bookings SET external_event_id = 'ev-0' WHERE id = 'b-1'`)
	mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = 'ev-0', external_calendar_id = 'cal-1', external_provider = 'caldav' WHERE id = 'bh-1'`)
	p = &flakyCalendar{}
	useCalendar(t, f, p)
	wrk := worker.New(f.h.db, nil, slog.New(slog.DiscardHandler))
	wrk.RegisterHandler("calendar.delete", f.h.JobDeleteCalendarEvent)
	return f, p, func() {
		t.Helper()
		mustExec(t, f.h.db, `UPDATE jobs SET run_at = '2020-01-01T00:00:00Z' WHERE status = 'pending' AND type = 'calendar.delete'`)
		wrk.Poll(context.Background())
	}
}

// reassignTo moves b-1 and, unless the process is to stop there, runs the side effects.
func reassignTo(t *testing.T, f hostMailFixture, host string, sideEffects bool) {
	t.Helper()
	b, old, err := f.h.bookingSvc.ReassignHost(context.Background(), "b-1", host)
	if err != nil {
		t.Fatal(err)
	}
	if sideEffects {
		f.h.reassignSideEffects(b, *old, "Team Intro", "Dana", bookerEmail, "")
	}
}

func deletionJob(t *testing.T, f hostMailFixture) (status, lastError string) {
	t.Helper()
	if err := f.h.db.QueryRow(`SELECT COALESCE(MAX(status), ''), COALESCE(MAX(last_error), '')
		FROM jobs WHERE type = 'calendar.delete'`).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	return status, lastError
}

const oldEvent = "u-hana cal-1 ev-0"

// The old host's calendar does not answer. The deletion is tried again and ends done.
func TestReassign_failedEventDeletionIsRetried(t *testing.T) {
	f, p, poll := newEventDeleteFixture(t)
	p.err = errors.New("calendar: timed out")
	reassignTo(t, f, "u-nico", true)
	poll()
	if job, _ := deletionJob(t, f); job != "pending" || len(p.deletes) != 2 {
		t.Fatalf("after a second failure: job %q, deletes %v; want pending, 2", job, p.deletes)
	}
	p.err = nil
	poll()
	poll()
	if job, _ := deletionJob(t, f); job != "done" || strings.Join(p.deletes, ",") != strings.Join([]string{oldEvent, oldEvent, oldEvent}, ",") {
		t.Errorf("after the calendar recovered: job %q, deletes %v; want done, 3 of %q", job, p.deletes, oldEvent)
	}
}

// The process stopped between the reassignment and its side effects.
func TestReassign_eventDeletionSurvivesAStop(t *testing.T) {
	f, p, poll := newEventDeleteFixture(t)
	reassignTo(t, f, "u-nico", false)
	poll()
	if job, _ := deletionJob(t, f); job != "done" || len(p.deletes) != 1 || p.deletes[0] != oldEvent {
		t.Errorf("job %q, deletes %v; want done, %q", job, p.deletes, oldEvent)
	}
}

// A deletion that works at once leaves no job, and neither does a booking without an event.
func TestReassign_noJobWithoutAnEventToDelete(t *testing.T) {
	t.Run("deleted at once", func(t *testing.T) {
		f, p, poll := newEventDeleteFixture(t)
		reassignTo(t, f, "u-nico", true)
		poll()
		if job, _ := deletionJob(t, f); job != "" || len(p.deletes) != 1 {
			t.Errorf("job %q, deletes %v; want none, 1", job, p.deletes)
		}
	})
	t.Run("no event", func(t *testing.T) {
		f, _, _ := newEventDeleteFixture(t)
		mustExec(t, f.h.db, `UPDATE bookings SET external_event_id = NULL`)
		mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = NULL`)
		reassignTo(t, f, "u-nico", false)
		if job, _ := deletionJob(t, f); job != "" {
			t.Errorf("job %q; want none", job)
		}
	})
}

// The booking comes back to the first host, who gets a new event. The deletion of the first
// one still runs, more than once after a crash, and never touches the new one.
func TestReassign_lateDeletionLeavesTheNewEvent(t *testing.T) {
	f, p, poll := newEventDeleteFixture(t)
	p.err = errors.New("calendar: timed out")
	reassignTo(t, f, "u-nico", true)
	reassignTo(t, f, "u-hana", true)
	var current string
	if err := f.h.db.QueryRow(`SELECT external_event_id FROM booking_hosts WHERE booking_id = 'b-1' AND user_id = 'u-hana'`).Scan(&current); err != nil {
		t.Fatal(err)
	}
	p.err, p.deletes = nil, nil
	poll()
	mustExec(t, f.h.db, `UPDATE jobs SET status = 'running', attempts = 1, locked_until = '2020-01-01T00:00:00Z' WHERE type = 'calendar.delete'`)
	poll() // the reaper hands both jobs out again
	poll()
	seen := map[string]int{}
	for _, d := range p.deletes {
		seen[d]++
	}
	if seen[oldEvent] != 2 || seen["u-nico cal-1 ev-1"] != 2 || len(seen) != 2 {
		t.Errorf("deletes = %v; want the two former events, twice each", seen)
	}
	if n := queryInt(t, f, `SELECT COUNT(*) FROM booking_hosts WHERE external_event_id = ?`, current); n != 1 || current != "ev-2" {
		t.Errorf("the current event is %q, on %d seats; want ev-2 on one", current, n)
	}
	// Even a job that names the current event leaves it alone.
	p.deletes = nil
	if err := booking.QueueEventDeletion(context.Background(), f.h.db, booking.EventRef{BookingID: "b-1", UserID: "u-hana", EventID: current}); err != nil {
		t.Fatal(err)
	}
	poll()
	if len(p.deletes) != 0 {
		t.Errorf("deleted %v, which the booking uses", p.deletes)
	}
}

// destinationMoved puts the old host's event on a calendar that is still connected, while new
// events go to another provider. Both are the real clients.
func destinationMoved(from, to string) func(*testing.T, hostMailFixture, *flakyCalendar) {
	return func(t *testing.T, f hostMailFixture, _ *flakyCalendar) {
		t.Helper()
		mustExec(t, f.h.db, `DELETE FROM calendar_connections WHERE user_id = 'u-hana'`)
		for provider, destination := range map[string]int{from: 0, to: 1} {
			mustExec(t, f.h.db, `INSERT INTO calendar_connections
				(id, user_id, provider, account_email, access_token_enc, calendar_id, check_conflicts, is_destination, created_at)
				VALUES (?, 'u-hana', ?, 'hana@example.com', 'e', 'primary', 1, ?, '2026-01-01T00:00:00Z')`, "cc-"+provider, provider, destination)
		}
		mustExec(t, f.h.db, `UPDATE booking_hosts SET external_provider = ? WHERE id = 'bh-1'`, from)
		key := strings.Repeat("ab", 32)
		g, err := gcal.New(f.h.db, "id", "secret", "http://localhost", key)
		if err != nil {
			t.Fatal(err)
		}
		m, err := microsoft.New(f.h.db, "id", "secret", "", "http://localhost", key)
		if err != nil {
			t.Fatal(err)
		}
		svc := calendar.NewService(f.h.db)
		svc.Register(g)
		svc.Register(m)
		f.h.SetCalendar(svc)
	}
}

// A CalDAV event is deleted through the account that holds it, whatever the destination is.
func TestReassign_caldavEventIsDeletedWithoutTheDestination(t *testing.T) {
	f, p, poll := newEventDeleteFixture(t)
	mustExec(t, f.h.db, `UPDATE calendar_connections SET is_destination = 0 WHERE user_id = 'u-hana'`)
	reassignTo(t, f, "u-nico", false)
	poll()
	if job, reason := deletionJob(t, f); job != "done" || len(p.deletes) != 1 {
		t.Errorf("job %q (%s), deletes %v; want done, 1", job, reason, p.deletes)
	}
}

// What cannot be deleted ends as a failed job with the reason, after ten attempts or, when no
// account can reach the event, after one.
func TestReassign_eventDeletionEndsVisiblyFailed(t *testing.T) {
	for _, tc := range []struct {
		name          string
		prepare       func(t *testing.T, f hostMailFixture, p *flakyCalendar)
		reason        string
		deletes, runs int
	}{
		{"calendar never answers", func(_ *testing.T, _ hostMailFixture, p *flakyCalendar) {
			p.err = errors.New("calendar: timed out")
		}, "timed out", 11, 10},
		{"no account reaches it", func(_ *testing.T, _ hostMailFixture, p *flakyCalendar) { p.err = unreachable{} },
			"more than one account", 2, 1},
		{"calendar disconnected", func(t *testing.T, f hostMailFixture, _ *flakyCalendar) {
			mustExec(t, f.h.db, `DELETE FROM calendar_connections WHERE user_id = 'u-hana'`)
		}, "caldav calendar is not connected", 1, 10},
		{"google is no longer the destination", destinationMoved("google", "microsoft"), "google calendar is not connected", 0, 10},
		{"microsoft is no longer the destination", destinationMoved("microsoft", "google"), "microsoft calendar is not connected", 0, 10},
		{"calendars switched off", func(_ *testing.T, f hostMailFixture, _ *flakyCalendar) { f.h.SetCalendar(nil) },
			"no calendar provider", 0, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p, poll := newEventDeleteFixture(t)
			tc.prepare(t, f, p)
			reassignTo(t, f, "u-nico", true)
			if job, _ := deletionJob(t, f); job != "pending" {
				t.Fatalf("after the deletion made at once: job %q; want pending", job)
			}
			for range 12 {
				poll()
			}
			job, reason := deletionJob(t, f)
			attempts := queryInt(t, f, `SELECT attempts FROM jobs WHERE type = 'calendar.delete'`)
			if job != "failed" || !strings.Contains(reason, tc.reason) || attempts != tc.runs || len(p.deletes) != tc.deletes {
				t.Errorf("job %q (%q), %d attempts, %d deletes; want failed (%s), %d, %d",
					job, reason, attempts, len(p.deletes), tc.reason, tc.runs, tc.deletes)
			}
		})
	}
}

// Without a connection a provider reports success and deletes nothing. A calendar that is
// disconnected just before the call therefore leaves the job waiting, and connecting it again
// lets the job finish.
func TestJobDeleteCalendarEvent_disconnectedDuringTheCall(t *testing.T) {
	f, p, poll := newEventDeleteFixture(t)
	reassignTo(t, f, "u-nico", false)
	p.during = func() { mustExec(t, f.h.db, `DELETE FROM calendar_connections WHERE user_id = 'u-hana'`) }
	poll()
	if job, reason := deletionJob(t, f); job != "pending" || !strings.Contains(reason, "not connected") {
		t.Errorf("job %q (%q); want pending, not connected", job, reason)
	}
	p.during = nil
	connectFakeCalendar(t, f)
	poll()
	if job, _ := deletionJob(t, f); job != "done" || len(p.deletes) != 2 {
		t.Errorf("connected again: job %q, deletes %v; want done, 2", job, p.deletes)
	}
}

// A payload no retry can fix ends the job, and a database that cannot be read does not.
func TestJobDeleteCalendarEvent_edges(t *testing.T) {
	f, p, _ := newEventDeleteFixture(t)
	run := func(payload string) error { return f.h.JobDeleteCalendarEvent(context.Background(), "", payload) }
	for _, payload := range []string{`{`, `{}`, `{"user_id":"u-hana"}`} {
		if err := run(payload); err != nil {
			t.Errorf("%s: %v; want nil", payload, err)
		}
	}
	const valid = `{"booking_id":"b-1","user_id":"u-hana","event_id":"ev-9"}`
	for _, table := range []string{"calendar_connections", "booking_hosts"} {
		mustExec(t, f.h.db, `ALTER TABLE `+table+` RENAME TO unavailable`)
		if err := run(valid); err == nil {
			t.Errorf("%s unreadable: nil; want an error", table)
		}
		mustExec(t, f.h.db, `ALTER TABLE unavailable RENAME TO `+table)
	}
	if len(p.deletes) != 0 {
		t.Errorf("deletes = %v; want none", p.deletes)
	}
}

// A reassignment whose deletion cannot be queued is not saved, so it can be repeated.
func TestReassignHost_isNotSavedWithoutItsEventDeletion(t *testing.T) {
	f, _, _ := newEventDeleteFixture(t)
	mustExec(t, f.h.db, `ALTER TABLE jobs RENAME TO jobs_unavailable`)
	if _, _, err := f.h.bookingSvc.ReassignHost(context.Background(), "b-1", "u-nico"); err == nil {
		t.Error("reassigned with no job queued")
	}
	mustExec(t, f.h.db, `ALTER TABLE jobs_unavailable RENAME TO jobs`)
	if n := queryInt(t, f, `SELECT COUNT(*) FROM bookings WHERE host_id = 'u-hana' AND external_event_id = 'ev-0'`); n != 1 {
		t.Error("the failed reassignment changed the booking")
	}
}

// An event that could not be saved, nor deleted at once, is deleted by the worker (#161).
func TestKeepHostEvent_failedRemovalIsRetried(t *testing.T) {
	f, p, poll := newEventDeleteFixture(t)
	p.err = errors.New("calendar: timed out")
	if f.h.keepHostEvent(f.h.getCal(), hostEvent{bookingID: "b-1", hostID: "u-hana", isPrimary: true, eventID: "ev-9", calendarID: "cal-1", provider: "caldav"}) {
		t.Fatal("a second event was saved on the seat")
	}
	p.err = nil
	poll()
	if job, _ := deletionJob(t, f); job != "done" || len(p.deletes) != 2 || p.deletes[1] != "u-hana cal-1 ev-9" {
		t.Errorf("job %q, deletes %v; want done and ev-9 twice", job, p.deletes)
	}
}

// When it is not known whether the event was saved, it is not deleted at once: the booking may
// have it, or have it a moment later. The worker looks again after a minute (#161).
func TestKeepHostEvent_unknownOutcome(t *testing.T) {
	e := hostEvent{bookingID: "b-1", hostID: "u-hana", isPrimary: true, eventID: "ev-9", calendarID: "cal-1", provider: "caldav"}
	setup := func(t *testing.T) (f hostMailFixture, p *flakyCalendar, poll func()) {
		f, p, poll = newEventDeleteFixture(t)
		mustExec(t, f.h.db, `UPDATE bookings SET external_event_id = NULL`)
		mustExec(t, f.h.db, `UPDATE booking_hosts SET external_event_id = NULL`)
		return f, p, poll
	}
	loseCommit := func(t *testing.T) (restore func()) {
		old := commitHostEvent
		commitHostEvent = func(tx *db.Tx) error {
			_ = tx.Rollback()
			return errors.New("commit: timed out")
		}
		restore = func() { commitHostEvent = old }
		t.Cleanup(restore)
		return restore
	}
	keep := func(t *testing.T, f hostMailFixture, p *flakyCalendar) {
		t.Helper()
		if f.h.keepHostEvent(f.h.getCal(), e) {
			t.Error("reported as saved")
		}
		if job, _ := deletionJob(t, f); job != "pending" || len(p.deletes) != 0 {
			t.Fatalf("job %q, deletes %v; want pending and none yet", job, p.deletes)
		}
	}

	t.Run("saved just afterwards", func(t *testing.T) {
		f, p, poll := setup(t)
		restore := loseCommit(t)
		keep(t, f, p)
		restore()
		if err := f.h.saveHostEvent(e); err != nil { // as the late commit does
			t.Fatal(err)
		}
		poll()
		if job, _ := deletionJob(t, f); job != "done" || len(p.deletes) != 0 {
			t.Errorf("job %q, deletes %v; want done and none, the booking has the event", job, p.deletes)
		}
	})
	t.Run("never saved", func(t *testing.T) {
		f, p, poll := setup(t)
		loseCommit(t)
		keep(t, f, p)
		poll()
		if job, _ := deletionJob(t, f); job != "done" || len(p.deletes) != 1 {
			t.Errorf("job %q, deletes %v; want done, 1", job, p.deletes)
		}
	})
	t.Run("database not readable", func(t *testing.T) {
		f, p, poll := setup(t)
		mustExec(t, f.h.db, `ALTER TABLE booking_hosts RENAME TO unavailable`)
		keep(t, f, p)
		poll()
		if job, _ := deletionJob(t, f); job != "pending" || len(p.deletes) != 0 {
			t.Errorf("still not readable: job %q, deletes %v; want pending, none", job, p.deletes)
		}
		mustExec(t, f.h.db, `ALTER TABLE unavailable RENAME TO booking_hosts`)
		poll()
		if job, _ := deletionJob(t, f); job != "done" || len(p.deletes) != 1 {
			t.Errorf("job %q, deletes %v; want done, 1", job, p.deletes)
		}
	})
	t.Run("not queued either", func(t *testing.T) {
		f, p, _ := setup(t)
		loseCommit(t)
		mustExec(t, f.h.db, `ALTER TABLE jobs RENAME TO unavailable`)
		if f.h.keepHostEvent(f.h.getCal(), e) || len(p.deletes) != 0 {
			t.Errorf("deletes %v; want none, the booking may have the event", p.deletes)
		}
	})
}
