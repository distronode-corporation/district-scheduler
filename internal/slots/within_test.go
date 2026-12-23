package slots

import (
	"testing"
	"time"
)

// Within cuts every output of a pass to the same span: the free starts, the taken ones and
// those the minimum notice removed. Its end is exclusive.
func TestGenerateDetailed_within(t *testing.T) {
	day := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC) // a Monday
	at := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	req := Request{
		Event: EventConfig{DurationMinutes: 60, SlotIntervalMinutes: 60, MinNoticeMinutes: 12 * 60},
		Hosts: []HostAvailability{{
			HostID: "h", Location: time.UTC,
			Rules: []AvailabilityRule{{DayOfWeek: time.Monday, StartTime: "09:00", EndTime: "17:00"}},
			Busy:  []Interval{{Start: at(13), End: at(14)}, {Start: at(15), End: at(16)}},
		}},
		DateFrom: day, DateTo: day, BookerTZ: time.UTC, Now: day, // notice until 12:00
		Within: Interval{Start: at(10), End: at(15)},
	}
	res, err := GenerateDetailed(req, Extras{Taken: true, NoticeGap: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		got  []Slot
		want []int
	}{
		{"free", res.Free, []int{12, 14}},
		{"taken", res.Taken, []int{13}},
		{"below notice", res.NoticeGap, []int{10, 11}},
	} {
		var hours []int
		for _, s := range tc.got {
			hours = append(hours, s.Start.Hour())
		}
		if len(hours) != len(tc.want) {
			t.Errorf("%s = %v; want %v", tc.name, hours, tc.want)
			continue
		}
		for i := range hours {
			if hours[i] != tc.want[i] {
				t.Errorf("%s = %v; want %v", tc.name, hours, tc.want)
				break
			}
		}
	}
}

func TestStartOfDay(t *testing.T) {
	for _, tc := range []struct {
		zone string
		y    int
		m    time.Month
		d    int
		want string
	}{
		{"America/Santiago", 2027, 9, 4, "2027-09-04T00:00:00-04:00"},
		{"America/Santiago", 2027, 9, 5, "2027-09-05T01:00:00-03:00"}, // no midnight
		{"America/Santiago", 2027, 9, 6, "2027-09-06T00:00:00-03:00"},
		{"America/Santiago", 2027, 8, 36, "2027-09-05T01:00:00-03:00"}, // an overflowing day
		{"Africa/Cairo", 2026, 4, 24, "2026-04-24T01:00:00+03:00"},     // the same, east of UTC
		{"America/Havana", 2025, 11, 2, "2025-11-02T00:00:00-04:00"},   // midnight twice: the first
		{"America/New_York", 2026, 3, 8, "2026-03-08T00:00:00-05:00"},
		{"Pacific/Kiritimati", 2026, 3, 10, "2026-03-10T00:00:00+14:00"},
		{"Etc/GMT+12", 2026, 3, 10, "2026-03-10T00:00:00-12:00"},
		{"UTC", 2026, 3, 10, "2026-03-10T00:00:00Z"},
	} {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := StartOfDay(tc.y, tc.m, tc.d, loc).Format(time.RFC3339); got != tc.want {
			t.Errorf("StartOfDay(%d-%d-%d, %s) = %s; want %s", tc.y, tc.m, tc.d, tc.zone, got, tc.want)
		}
	}
}

// Buffers stored as negative numbers count as none; they used to shrink the busy time.
func TestGenerate_negativeBufferCountsAsNone(t *testing.T) {
	day := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC) // a Monday
	res, err := GenerateDetailed(Request{
		Event: EventConfig{DurationMinutes: 30, SlotIntervalMinutes: 15, BufferBeforeMinutes: -15, BufferAfterMinutes: -15},
		Hosts: []HostAvailability{{
			HostID: "h", Location: time.UTC,
			Rules: []AvailabilityRule{{DayOfWeek: time.Monday, StartTime: "09:00", EndTime: "11:00"}},
			Busy:  []Interval{{Start: day.Add(9*time.Hour + 30*time.Minute), End: day.Add(10*time.Hour + 30*time.Minute)}},
		}},
		DateFrom: day, DateTo: day, BookerTZ: time.UTC, Now: day,
	}, Extras{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range res.Free {
		got = append(got, s.Start.Format("15:04"))
	}
	if len(got) != 2 || got[0] != "09:00" || got[1] != "10:30" {
		t.Errorf("offered %v; want 09:00 and 10:30 only", got)
	}
}
