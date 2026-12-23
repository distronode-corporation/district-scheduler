package handler_test

import (
	"testing"
	"time"

	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/slots"
)

// setHostZone moves the workspace's host to zone.
func setHostZone(t *testing.T, database *db.DB, userID, zone string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatalf("load %s: %v", zone, err)
	}
	calendarCheckExec(t, database, `UPDATE users SET iana_timezone = ? WHERE id = ?`, zone, userID)
	return loc
}

// offeredAt reports whether the response offers a slot starting at the instant at.
func offeredAt(t *testing.T, body slotsBody, at time.Time) bool {
	t.Helper()
	for _, s := range body.Slots {
		start, err := time.Parse(time.RFC3339, s.Start)
		if err != nil {
			t.Fatalf("slot start %q: %v", s.Start, err)
		}
		if start.Equal(at) {
			return true
		}
	}
	return false
}

// A host's local day can start or end up to 14 hours away from the UTC day of the same
// date. External free/busy has to be read for the host's day, or the slots page offers a
// time the host's calendar blocks and the booking is then refused (#122).
func TestGetSlots_externalBusyOnTheHostsEdgeHours(t *testing.T) {
	for _, tc := range []struct {
		name, zone    string
		hour          int // the event is at hour:00-hour:30, host time, on the requested day
		before, after int
		probe         time.Duration // start probed, relative to the event's start
	}{
		{"morning, far east", "Pacific/Auckland", 9, 0, 0, 0},
		{"first hour, furthest east", "Pacific/Kiritimati", 0, 0, 0, 0},
		{"late afternoon, far west", "America/Los_Angeles", 16, 0, 0, 0},
		{"last hour, furthest west", "Pacific/Pago_Pago", 23, 0, 0, 0},
		// The event is on the day before the one asked for, and its after buffer reaches
		// into it; and the same at the other end with the before buffer.
		{"after buffer from the previous day", "Pacific/Auckland", -1, 0, 60, time.Hour},
		{"before buffer from the next day", "America/Los_Angeles", 24, 60, 0, -time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, database, key, owner := setupWorkspaceWithDB(t)
			slug, etID := seedEventTypeHTTP(t, h, key)
			loc := setHostZone(t, database, owner, tc.zone)
			calendarCheckExec(t, database, `UPDATE event_types SET buffer_before_minutes = ?, buffer_after_minutes = ? WHERE id = ?`, tc.before, tc.after, etID)

			day := time.Now().In(loc).AddDate(0, 0, 10)
			event := time.Date(day.Year(), day.Month(), day.Day(), tc.hour, 0, 0, 0, loc)
			provider := &conflictCalendar{name: "google", busy: map[string][]slots.Interval{}}
			svc := calendar.NewService(database)
			svc.Register(provider)
			h.SetCalendar(svc)

			ds := day.Format("2006-01-02")
			query := "?from=" + ds + "&to=" + ds + "&tz=" + tc.zone
			probe := event.Add(tc.probe)
			if !offeredAt(t, getSlots(t, h, slug, query), probe) {
				t.Fatalf("%s is not offered with an empty calendar, so this proves nothing", probe)
			}
			provider.busy[owner] = []slots.Interval{{Start: event, End: event.Add(30 * time.Minute)}}
			if offeredAt(t, getSlots(t, h, slug, query), probe) {
				t.Errorf("%s is offered although the calendar event at %s blocks it", probe, event)
			}
		})
	}
}

// nextMissingMidnight returns the next date, at least two days ahead, on which loc's clocks
// skip midnight, or skips the test when none is near enough to be offered.
func nextMissingMidnight(t *testing.T, loc *time.Location) time.Time {
	t.Helper()
	now := time.Now()
	for i := 2; i < 364; i++ {
		noon := time.Date(now.Year(), now.Month(), now.Day()+i, 12, 0, 0, 0, loc)
		if noon.Add(-12*time.Hour).In(loc).Day() != noon.Day() {
			return time.Date(noon.Year(), noon.Month(), noon.Day(), 0, 0, 0, 0, time.UTC)
		}
	}
	t.Skipf("no missing midnight in %s in the next year", loc)
	return time.Time{}
}

// In Santiago the clocks go forward at midnight, so one day a year starts at 01:00. The
// last hour before it belongs to the day before: a request for that day has to return it,
// and a booking or calendar event in it has to block it.
func TestGetSlots_dayWithoutAMidnight(t *testing.T) {
	const zone = "America/Santiago"
	h, database, key, owner := setupWorkspaceWithDB(t)
	slug, etID := seedEventTypeHTTP(t, h, key)
	loc := setHostZone(t, database, owner, zone)
	calendarCheckExec(t, database, `UPDATE event_types SET max_future_days = 0 WHERE id = ?`, etID)
	day := nextMissingMidnight(t, loc)
	before := day.AddDate(0, 0, -1)
	last := time.Date(before.Year(), before.Month(), before.Day(), 23, 0, 0, 0, loc)
	first := last.Add(time.Hour)
	if first.In(loc).Hour() != 1 {
		t.Fatalf("the hour after %s is %s, so this proves nothing", last, first.In(loc))
	}
	on := func(d time.Time, tz string) slotsBody {
		ds := d.Format("2006-01-02")
		return getSlots(t, h, slug, "?from="+ds+"&to="+ds+tz)
	}
	for _, tz := range []string{"", "&tz=" + zone} {
		for _, tc := range []struct {
			day  time.Time
			at   time.Time
			want bool
		}{
			{before, last, true}, {before, first, false}, {day, last, false}, {day, first, true},
		} {
			if got := offeredAt(t, on(tc.day, tz), tc.at); got != tc.want {
				t.Errorf("%s%s offers %s = %v; want %v", tc.day.Format("2006-01-02"), tz, tc.at, got, tc.want)
			}
		}
	}

	provider := &conflictCalendar{name: "google", busy: map[string][]slots.Interval{
		owner: {{Start: last, End: first}},
	}}
	svc := calendar.NewService(database)
	svc.Register(provider)
	h.SetCalendar(svc)
	if offeredAt(t, on(before, ""), last) {
		t.Errorf("%s is offered although a calendar event blocks it", last)
	}
	provider.busy = nil
	calendarCheckExec(t, database, `
		INSERT INTO bookings (id, event_type_id, host_id, start_at, end_at, status) VALUES ('b-midnight', ?, ?, ?, ?, 'confirmed')`,
		etID, owner, last.UTC().Format(time.RFC3339Nano), first.UTC().Format(time.RFC3339Nano))
	calendarCheckExec(t, database, `INSERT INTO booking_hosts (id, booking_id, user_id, is_primary) VALUES ('bh-midnight', 'b-midnight', ?, 1)`, owner)
	if offeredAt(t, on(before, ""), last) {
		t.Errorf("%s is offered although a booking holds it", last)
	}
}
