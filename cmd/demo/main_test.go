package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

// runDemo runs the demo and returns what it printed, split by scenario.
func runDemo(t *testing.T) []string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	done := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	main()
	os.Stdout = stdout
	w.Close()
	out := string(<-done)
	return strings.Split(out, "Scenario ")[1:]
}

// slotLines are the printed slots of one scenario, each "[hosts]  Day hh:mm".
func slotLines(scenario string) []string {
	var out []string
	for _, l := range strings.Split(scenario, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			out = append(out, l)
		}
	}
	return out
}

func has(lines []string, parts ...string) bool {
	for _, l := range lines {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(l, p)
		}
		if ok {
			return true
		}
	}
	return false
}

// TestDemo_eachScenarioShowsWhatItsHeadingClaims: the demo is documentation that runs.
// Each scenario's heading states what the slot engine does; the printed slots must bear
// it out.
func TestDemo_eachScenarioShowsWhatItsHeadingClaims(t *testing.T) {
	sc := runDemo(t)
	if len(sc) != 4 {
		t.Fatalf("scenarios printed = %d, want 4", len(sc))
	}

	// 1. Auckland 09:00 to 17:00 is the New York evening before; the 10:00 Auckland
	// meeting (22:00 UTC) leaves a one-hour gap.
	s1 := slotLines(sc[0])
	if len(s1) != 14 || !strings.Contains(sc[0], "14 slots (New York time)") {
		t.Errorf("scenario 1: %d slots", len(s1))
	}
	if !has(s1, "Sun 17:00", "UTC: 21:00") || !has(s1, "Mon 00:30", "UTC: 04:30 → 05:00") {
		t.Errorf("scenario 1 does not span the Auckland working day in New York time:\n%s", sc[0])
	}
	if has(s1, "UTC: 22:00") || has(s1, "UTC: 22:30") {
		t.Errorf("scenario 1 offers the hour of the existing meeting")
	}

	// 2. Round-robin surfaces both hosts' hours.
	s2 := slotLines(sc[1])
	if len(s2) != 12 || !has(s2, "[alice", "Mon 09:00") || !has(s2, "[bob", "Mon 15:30") {
		t.Errorf("scenario 2 = %v", s2)
	}

	// 3. Collective offers only the overlap, with both hosts on each slot.
	s3 := slotLines(sc[2])
	if len(s3) != 4 || !has(s3, "alice", "bob", "Mon 11:00") || !has(s3, "alice", "bob", "Mon 12:30") || has(s3, "Mon 10:30") {
		t.Errorf("scenario 3 = %v", s3)
	}

	// 4. Buffers widen the 10:00 booking to 09:45 to 10:45.
	s4 := slotLines(sc[3])
	if len(s4) != 3 || !has(s4, "Mon 09:00") || has(s4, "Mon 09:30") || has(s4, "Mon 10:30") || !has(s4, "Mon 11:00") {
		t.Errorf("scenario 4 = %v", s4)
	}
}
