package caldav

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/slots"
)

// eventServer is a CalDAV calendar holding one event, given as its DTSTART and later
// lines. Like a real server it only returns the event when it overlaps the REPORT's
// time-range, and it reads a DATE or floating value as UTC, which RFC 4791 section 9.9
// allows when the calendar states no timezone of its own.
func eventServer(t *testing.T, start, end time.Time, lines string) *httptest.Server {
	t.Helper()
	ranges := regexp.MustCompile(`<C:time-range start="(\w+)" end="(\w+)"/>`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m := ranges.FindStringSubmatch(string(body))
		if r.Method != "REPORT" || m == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		from, _ := time.Parse("20060102T150405Z", m[1])
		to, _ := time.Parse("20060102T150405Z", m[2])
		w.WriteHeader(http.StatusMultiStatus)
		inner := ""
		if start.Before(to) && end.After(from) {
			inner = okResponse("/cal/ev.ics", "<c:calendar-data>BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:e@x\n"+lines+"\nEND:VEVENT\nEND:VCALENDAR</c:calendar-data>")
		}
		io.WriteString(w, msOpen+inner+`</d:multistatus>`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// An all-day event is a day on the host's calendar, not a UTC day: read as UTC it blocked
// the afternoon before a day off in California and offered the last hour of the day off
// itself, and the mirror of that east of UTC (#133). A floating time is the host's wall
// clock for the same reason.
func TestFreeBusy_allDayAndFloatingEventsAreInTheHostsZone(t *testing.T) {
	utc := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		name, zone, lines string
		// The event as the server reads it, to decide whether the time-range matches.
		srvFrom, srvTo time.Time
		// The busy interval expected, in the host's zone.
		wantFrom, wantTo string
	}{
		{"west of UTC", "America/Los_Angeles", "DTSTART;VALUE=DATE:20260310\nDTEND;VALUE=DATE:20260311",
			utc(2026, 3, 10, 0), utc(2026, 3, 11, 0), "2026-03-10 00:00", "2026-03-11 00:00"},
		{"east of UTC", "Asia/Tokyo", "DTSTART;VALUE=DATE:20260310\nDTEND;VALUE=DATE:20260311",
			utc(2026, 3, 10, 0), utc(2026, 3, 11, 0), "2026-03-10 00:00", "2026-03-11 00:00"},
		{"furthest east", "Pacific/Kiritimati", "DTSTART;VALUE=DATE:20260310",
			utc(2026, 3, 10, 0), utc(2026, 3, 11, 0), "2026-03-10 00:00", "2026-03-11 00:00"},
		{"furthest west", "Pacific/Pago_Pago", "DTSTART;VALUE=DATE:20260310",
			utc(2026, 3, 10, 0), utc(2026, 3, 11, 0), "2026-03-10 00:00", "2026-03-11 00:00"},
		// 2026-03-08 has 23 hours in New York and 2026-11-01 has 25.
		{"short day, no end", "America/New_York", "DTSTART;VALUE=DATE:20260308",
			utc(2026, 3, 8, 0), utc(2026, 3, 9, 0), "2026-03-08 00:00", "2026-03-09 00:00"},
		{"long day, as a duration", "America/New_York", "DTSTART;VALUE=DATE:20261101\nDURATION:P2D",
			utc(2026, 11, 1, 0), utc(2026, 11, 3, 0), "2026-11-01 00:00", "2026-11-03 00:00"},
		{"floating time", "America/Los_Angeles", "DTSTART:20260310T160000\nDTEND:20260310T170000",
			utc(2026, 3, 10, 16), utc(2026, 3, 10, 17), "2026-03-10 16:00", "2026-03-10 17:00"},
		// The server may read the event in a zone 25 hours away from the host's.
		{"west host, server furthest east", "Pacific/Pago_Pago", "DTSTART;VALUE=DATE:20260310",
			utc(2026, 3, 9, 10), utc(2026, 3, 10, 10), "2026-03-10 00:00", "2026-03-11 00:00"},
		{"east host, server furthest west", "Pacific/Kiritimati", "DTSTART;VALUE=DATE:20260310",
			utc(2026, 3, 10, 11), utc(2026, 3, 11, 11), "2026-03-10 00:00", "2026-03-11 00:00"},
		// Midnight does not exist on 2027-09-05 in Santiago: the day starts at 01:00.
		{"day without a midnight", "America/Santiago", "DTSTART;VALUE=DATE:20270905",
			utc(2027, 9, 5, 0), utc(2027, 9, 6, 0), "2027-09-05 01:00", "2027-09-06 00:00"},
		{"day before one without a midnight", "America/Santiago", "DTSTART;VALUE=DATE:20270904",
			utc(2027, 9, 4, 0), utc(2027, 9, 5, 0), "2027-09-04 00:00", "2027-09-05 01:00"},
		{"unknown host zone falls back to UTC", "Mars/Olympus", "DTSTART;VALUE=DATE:20260310",
			utc(2026, 3, 10, 0), utc(2026, 3, 11, 0), "2026-03-10 00:00", "2026-03-11 00:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t)
			ctx := context.Background()
			seedUser(t, c.db, "u1")
			if _, err := c.db.Exec(`UPDATE users SET iana_timezone = ? WHERE id = 'u1'`, tc.zone); err != nil {
				t.Fatal(err)
			}
			srv := eventServer(t, tc.srvFrom, tc.srvTo, tc.lines)
			seedConnection(t, c, "u1", srv.URL+"/cal/")

			loc, err := time.LoadLocation(tc.zone)
			if err != nil {
				loc = time.UTC
			}
			at := func(s string) time.Time {
				v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			from, to := at(tc.wantFrom), at(tc.wantTo)

			// One hour at a time, the way a booking is re-checked: the hours just inside
			// each end of the event are busy, and the ones just outside are not.
			for _, probe := range []struct {
				name  string
				start time.Time
				busy  bool
			}{
				{"the hour before", from.Add(-time.Hour), false},
				{"the first hour", from, true},
				{"the last hour", to.Add(-time.Hour), true},
				{"the hour after", to, false},
			} {
				got, err := c.FreeBusy(ctx, "u1", probe.start, probe.start.Add(time.Hour))
				if err != nil {
					t.Fatalf("%s: FreeBusy: %v", probe.name, err)
				}
				if !probe.busy {
					if len(got) != 0 {
						t.Errorf("%s is busy: %v", probe.name, got)
					}
					continue
				}
				if want := (slots.Interval{Start: from.UTC(), End: to.UTC()}); len(got) != 1 || got[0] != want {
					t.Errorf("%s: busy %v; want [%v]", probe.name, got, want)
				}
			}
		})
	}
}

// seedConnection stores a CalDAV connection for userID bound to calURL.
func seedConnection(t *testing.T, c *Client, userID, calURL string) {
	t.Helper()
	enc, err := c.encrypt([]byte("app-pw"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.Exec(`
		INSERT INTO calendar_connections
		    (id, user_id, provider, account_email, access_token_enc, calendar_id,
		     check_conflicts, is_destination, created_at)
		VALUES (?, ?, 'caldav', 'u@x.test', ?, ?, 1, 1, '2026-01-01T00:00:00Z')`,
		"conn-"+userID, userID, enc, calURL); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
}

// In a DURATION, days and weeks are calendar time and keep the wall clock across a DST
// change; hours, minutes and seconds are exact (RFC 5545 section 3.3.6).
func TestParseVEvents_durationAcrossDST(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// 2026-03-08 has 23 hours in New York and 2026-11-01 has 25.
	for _, tc := range []struct{ start, duration, want string }{
		{"DTSTART:20260307T120000", "P1D", "2026-03-08T12:00:00-04:00"},
		{"DTSTART:20260307T120000", "PT24H", "2026-03-08T13:00:00-04:00"},
		{"DTSTART:20260307T120000", "P1W", "2026-03-14T12:00:00-04:00"},
		{"DTSTART:20260307T120000", "P1DT2H", "2026-03-08T14:00:00-04:00"},
		{"DTSTART:20261031T120000", "P1D", "2026-11-01T12:00:00-05:00"},
		{"DTSTART:20261031T120000", "PT24H", "2026-11-01T11:00:00-05:00"},
		{"DTSTART;TZID=America/Los_Angeles:20260307T120000", "P1D", "2026-03-08T12:00:00-07:00"},
		{"DTSTART;TZID=Asia/Tokyo:20260307T120000", "P1D", "2026-03-08T12:00:00+09:00"},
		{"DTSTART:20260307T170000Z", "P1D", "2026-03-08T17:00:00Z"},
		{"DTSTART;VALUE=DATE:20260308", "P1D", "2026-03-09T00:00:00-04:00"},
	} {
		want, err := time.Parse(time.RFC3339, tc.want)
		if err != nil {
			t.Fatal(err)
		}
		got := parseVEvents("BEGIN:VEVENT\n"+tc.start+"\nDURATION:"+tc.duration+"\nEND:VEVENT", newYork)
		if len(got) != 1 || !got[0].end.Equal(want) {
			t.Errorf("%s for %s ends %v; want %s", tc.start, tc.duration, got, tc.want)
		}
	}
}

// RFC 5545 fixes no order for an event's properties, so DURATION may come before the start
// it counts from. New York goes to summer time on March 8, 2026: that day has 23 hours.
func TestParseVEvents_durationBeforeTheStart(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, start, duration, from, to string }{
		{"timed", "DTSTART;TZID=America/New_York:20260308T013000", "PT1H", "2026-03-08T06:30:00Z", "2026-03-08T07:30:00Z"},
		{"timed, a day", "DTSTART;TZID=America/New_York:20260307T120000", "P1D", "2026-03-07T17:00:00Z", "2026-03-08T16:00:00Z"},
		{"timed, ending in the skipped hour", "DTSTART;TZID=America/New_York:20260307T023000", "P1D", "2026-03-07T07:30:00Z", "2026-03-08T07:30:00Z"},
		{"all day", "DTSTART;VALUE=DATE:20260307", "P2D", "2026-03-07T05:00:00Z", "2026-03-09T04:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for order, lines := range map[string]string{
				"duration first": "DURATION:" + tc.duration + "\n" + tc.start,
				"start first":    tc.start + "\nDURATION:" + tc.duration,
			} {
				got := parseVEvents("BEGIN:VEVENT\n"+lines+"\nEND:VEVENT", newYork)
				if len(got) != 1 {
					t.Fatalf("%s: got %d events; want 1", order, len(got))
				}
				from, to := got[0].start.UTC().Format(time.RFC3339), got[0].end.UTC().Format(time.RFC3339)
				if from != tc.from || to != tc.to {
					t.Errorf("%s: %s to %s; want %s to %s", order, from, to, tc.from, tc.to)
				}
			}
		})
	}
}

// A repeating alarm has a DURATION of its own: the pause between two alerts.
func TestParseVEvents_anAlarmsDurationIsNotTheEvents(t *testing.T) {
	alarm := "BEGIN:VALARM\nTRIGGER:-PT15M\nREPEAT:2\nDURATION:PT5M\nEND:VALARM\n"
	for name, body := range map[string]string{
		"after the end":    "DTSTART:20260601T090000Z\nDTEND:20260601T110000Z\n" + alarm,
		"before the start": alarm + "DTSTART:20260601T090000Z\nDURATION:PT2H\n",
	} {
		got := parseVEvents("BEGIN:VEVENT\n"+body+"END:VEVENT", time.UTC)
		if len(got) != 1 {
			t.Fatalf("%s: got %d events; want 1", name, len(got))
		}
		if length := got[0].end.Sub(got[0].start); length != 2*time.Hour {
			t.Errorf("%s: the event is %v long; want 2h", name, length)
		}
	}
}

// A clock time that the change to summer time skips is read with the UTC offset from before
// the change (RFC 5545 section 3.3.5), on either side of UTC.
func TestParseICSTime_skippedByTheClocks(t *testing.T) {
	for _, tc := range []struct{ zone, value, want string }{
		{"America/New_York", "20260308T013000", "2026-03-08T06:30:00Z"},
		{"America/New_York", "20260308T020000", "2026-03-08T07:00:00Z"},
		{"America/New_York", "20260308T023000", "2026-03-08T07:30:00Z"},
		{"America/New_York", "20260308T030000", "2026-03-08T07:00:00Z"},
		{"Europe/Berlin", "20260329T023000", "2026-03-29T01:30:00Z"},
		{"Australia/Lord_Howe", "20261004T021500", "2026-10-03T15:45:00Z"}, // half an hour
		{"America/Santiago", "20260906T003000", "2026-09-06T04:30:00Z"},    // at midnight
	} {
		got, isDate, ok := parseICSTime(map[string]string{"TZID": tc.zone}, tc.value, time.UTC)
		if !ok || isDate || got.UTC().Format(time.RFC3339) != tc.want {
			t.Errorf("%s %s = %s (date %v, ok %v); want %s", tc.zone, tc.value, got.UTC().Format(time.RFC3339), isDate, ok, tc.want)
		}
	}
}

// A clock time that occurs twice when summer time ends is the first of the two (RFC 5545
// section 3.3.5), on either side of UTC.
func TestParseICSTime_occursTwice(t *testing.T) {
	for _, tc := range []struct{ zone, value, want string }{
		{"Europe/Berlin", "20261025T013000", "2026-10-24T23:30:00Z"},
		{"Europe/Berlin", "20261025T020000", "2026-10-25T00:00:00Z"},
		{"Europe/Berlin", "20261025T023000", "2026-10-25T00:30:00Z"},
		{"Europe/Berlin", "20261025T030000", "2026-10-25T02:00:00Z"},
		{"America/New_York", "20261101T013000", "2026-11-01T05:30:00Z"},
		{"America/New_York", "20261101T020000", "2026-11-01T07:00:00Z"},
		{"Australia/Lord_Howe", "20260405T014500", "2026-04-04T14:45:00Z"}, // half an hour
		{"UTC", "20261025T023000", "2026-10-25T02:30:00Z"},
	} {
		got, _, ok := parseICSTime(map[string]string{"TZID": tc.zone}, tc.value, time.UTC)
		if !ok || got.UTC().Format(time.RFC3339) != tc.want {
			t.Errorf("%s %s = %s (ok %v); want %s", tc.zone, tc.value, got.UTC().Format(time.RFC3339), ok, tc.want)
		}
	}
}
