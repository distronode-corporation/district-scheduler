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
