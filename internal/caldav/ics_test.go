package caldav

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestParseICSDuration(t *testing.T) {
	for _, tc := range []struct {
		in   string
		days int
		want time.Duration
		ok   bool
	}{
		{"PT1H30M", 0, 90 * time.Minute, true},
		{"P1D", 1, 0, true},
		{"P2W", 14, 0, true},
		{"P1DT2H3M4S", 1, 2*time.Hour + 3*time.Minute + 4*time.Second, true},
		{"PT24H", 0, 24 * time.Hour, true},
		{"-P1DT1H", -1, -time.Hour, true},
		{"-PT15M", 0, -15 * time.Minute, true},
		{"+PT45S", 0, 45 * time.Second, true},
		{"  PT5M  ", 0, 5 * time.Minute, true},
		// RFC 5545 durations have no months, so an M before T contributes nothing rather
		// than being read as minutes.
		{"P1M", 0, 0, true},
		{"", 0, 0, false},
		{"-", 0, 0, false},
		{"1H", 0, 0, false},
		{"PT1X", 0, 0, false},
	} {
		days, got, ok := parseICSDuration(tc.in)
		if ok != tc.ok || days != tc.days || got != tc.want {
			t.Errorf("parseICSDuration(%q) = %d, %v, %v; want %d, %v, %v", tc.in, days, got, ok, tc.days, tc.want, tc.ok)
		}
	}
}

func TestParseICSTime(t *testing.T) {
	toronto, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	for _, tc := range []struct {
		name         string
		params       map[string]string
		in           string
		want         time.Time
		isDate, okay bool
	}{
		{"utc", nil, "20261217T150000Z", time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC), false, true},
		{"date by VALUE", map[string]string{"VALUE": "DATE"}, "20261217", time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), true, true},
		{"date by shape", nil, "20261217", time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), true, true},
		{"tzid", map[string]string{"TZID": "America/Toronto"}, "20261217T100000",
			time.Date(2026, 12, 17, 10, 0, 0, 0, toronto).UTC(), false, true},
		// An unknown zone falls back to the calendar's own (UTC here) rather than dropping the event.
		{"unknown tzid", map[string]string{"TZID": "Mars/Olympus"}, "20261217T100000",
			time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC), false, true},
		{"floating", nil, " 20261217T100000 ", time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC), false, true},
		{"bad date", map[string]string{"VALUE": "DATE"}, "2026-12-17", time.Time{}, false, false},
		{"bad utc", nil, "2026121715Z", time.Time{}, false, false},
		{"bad local", nil, "tomorrow at ten", time.Time{}, false, false},
	} {
		got, isDate, ok := parseICSTime(tc.params, tc.in, time.UTC)
		if ok != tc.okay || isDate != tc.isDate || !got.Equal(tc.want) {
			t.Errorf("%s: parseICSTime(%q) = %v, %v, %v; want %v, %v, %v",
				tc.name, tc.in, got, isDate, ok, tc.want, tc.isDate, tc.okay)
		}
	}
}

// TestParseVEvents covers what conflict checking reads from a calendar body: folded
// lines, quoted parameters, DURATION instead of DTEND, the defaults for a missing end,
// and the transparency and cancellation flags.
func TestParseVEvents(t *testing.T) {
	body := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"BEGIN:VTIMEZONE", // components other than VEVENT are skipped
		"DTSTART:19700101T000000",
		"END:VTIMEZONE",
		"BEGIN:VEVENT",
		"DTSTART;TZID=\"UTC\":20261217T",
		" 090000", // folded continuation
		"DTEND:20261217T100000Z",
		"TRANSP:TRANSPARENT",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"DTSTART:20261218T090000Z",
		"DURATION:PT45M",
		"STATUS:CANCELLED",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"DTSTART;VALUE=DATE:20261219",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"DTSTART:20261220T090000Z",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"DURATION:PT1H", // no start: the duration has nothing to apply to
		"NOCOLONLINE",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")

	got := parseVEvents(body, time.UTC)
	if len(got) != 5 {
		t.Fatalf("parsed %d events, want 5: %+v", len(got), got)
	}
	d := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, time.UTC) }
	want := []icsEvent{
		{start: d(17, 9, 0), end: d(17, 10, 0), transparent: true},
		{start: d(18, 9, 0), end: d(18, 9, 45), cancelled: true},
		{start: d(19, 0, 0), end: d(20, 0, 0)}, // all-day defaults to one day
		{start: d(20, 9, 0), end: d(20, 9, 0)}, // timed defaults to zero length
		{},
	}
	for i := range want {
		if !got[i].start.Equal(want[i].start) || !got[i].end.Equal(want[i].end) ||
			got[i].transparent != want[i].transparent || got[i].cancelled != want[i].cancelled {
			t.Errorf("event %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestFoldLine(t *testing.T) {
	if got := foldLine("SUMMARY:short"); got != "SUMMARY:short" {
		t.Errorf("a short line was folded: %q", got)
	}
	long := "DESCRIPTION:" + strings.Repeat("abcdefghij", 20)
	folded := foldLine(long)
	parts := strings.Split(folded, "\r\n")
	if len(parts) < 3 {
		t.Fatalf("a %d-octet line folded into %d parts", len(long), len(parts))
	}
	for i, p := range parts {
		if len(p) > 75 {
			t.Errorf("part %d is %d octets, over the RFC 5545 limit of 75", i, len(p))
		}
		if i > 0 && !strings.HasPrefix(p, " ") {
			t.Errorf("continuation %d does not start with a space: %q", i, p)
		}
	}
	// Unfolding gives the original back.
	if un := unfold(folded); len(un) != 1 || un[0] != long {
		t.Errorf("unfold(foldLine(x)) != x: %q", un)
	}
}

// Text that is not valid UTF-8 can hold a run of continuation bytes with no start byte across
// a fold point, or begin with one. Folding still makes progress, keeps every piece within 75
// octets and unfolds to the same bytes.
func TestFoldLine_invalidUTF8StillFolds(t *testing.T) {
	cases := map[string]string{
		"run across a fold":  "DESCRIPTION:" + strings.Repeat("\x80", 200),
		"run at the start":   strings.Repeat("\x80", 200),
		"run after a letter": "SUMMARY:" + strings.Repeat("a", 60) + strings.Repeat("\x80", 80) + "tail",
	}
	for name, line := range cases {
		t.Run(name, func(t *testing.T) {
			folded := foldLine(line)
			for i, p := range strings.Split(folded, "\r\n") {
				if len(p) > 75 {
					t.Errorf("part %d is %d octets, over the RFC 5545 limit of 75", i, len(p))
				}
			}
			if un := unfold(folded); len(un) != 1 || un[0] != line {
				t.Errorf("unfold(foldLine(x)) != x: %q", un)
			}
		})
	}
}

// A fold point that falls inside a multi-octet character moves back to the character's start, so
// every piece is valid UTF-8 and unfolding gives the line back (#118).
func TestFoldLine_neverSplitsAUTF8Character(t *testing.T) {
	cases := map[string]string{
		// "é" is 2 octets: octets 73 and 74 of the line, astride the first fold.
		"two-octet at the first fold": "SUMMARY:" + strings.Repeat("a", 64) + "é" + strings.Repeat("b", 40),
		// A 4-octet emoji astride the first fold, then one astride a continuation fold.
		"four-octet at two folds": "DESCRIPTION:" + strings.Repeat("a", 59) + "🎉" + strings.Repeat("c", 67) + "🎉" + "tail",
		"all multi-octet":         "SUMMARY:" + strings.Repeat("Réunion à Montréal, ", 12),
	}
	for name, line := range cases {
		t.Run(name, func(t *testing.T) {
			folded := foldLine(line)
			parts := strings.Split(folded, "\r\n")
			if len(parts) < 2 {
				t.Fatalf("a %d-octet line was not folded", len(line))
			}
			for i, p := range parts {
				if len(p) > 75 {
					t.Errorf("part %d is %d octets, over the RFC 5545 limit of 75", i, len(p))
				}
				if !utf8.ValidString(p) {
					t.Errorf("part %d splits a UTF-8 character: %q", i, p)
				}
			}
			if un := unfold(folded); len(un) != 1 || un[0] != line {
				t.Errorf("unfold(foldLine(x)) != x: %q", un)
			}
		})
	}
}
