package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/handler"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// toolText calls one MCP tool and returns whether it reported an error and its text.
func toolText(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (bool, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return res.IsError, b.String()
}

// TestMCP_bookingToolsRefuseWhatTheHTTPRoutesRefuse: an agent gets a readable reason,
// not a crash or a half-made booking, for each kind of bad request to the booking tools.
func TestMCP_bookingToolsRefuseWhatTheHTTPRoutesRefuse(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	rec := httptest.NewRecorder()
	h.RequireAuth(h.CreateEventType)(rec, authReq(http.MethodPost, "/v1/event-types",
		`{"slug":"mcp-refuse","name":"Refusals","duration_minutes":30,"location_type":"phone","location_value":"+1 555 000 1111","max_active_bookings":1,"max_future_days":0}`, apiKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create event type: %d %s", rec.Code, rec.Body.String())
	}
	seedFullAvailability(t, h, apiKey)
	cs := connectMCP(t, h)

	// The booking service's active-booking cap counts bookings that have not ended by the
	// wall clock, so the slots are a month from now and validation reads the same clock.
	t.Cleanup(handler.UseRealBookingClock())
	day := time.Now().UTC().AddDate(0, 0, 30).Truncate(24 * time.Hour)
	at := func(d, hour int) string {
		return day.AddDate(0, 0, d).Add(time.Duration(hour) * time.Hour).Format(time.RFC3339)
	}
	book := func(start, email string) map[string]any {
		return map[string]any{"event_type_id": "mcp-refuse", "slot_start": start, "attendee_name": "Pat", "attendee_email": email}
	}
	isErr, out := toolText(t, cs, "create_booking", book(at(0, 10), "pat@example.com"))
	if isErr {
		t.Fatalf("first booking: %s", out)
	}
	var first struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(out), &first); err != nil || first.ID == "" {
		t.Fatalf("first booking result %q: %v", out, err)
	}

	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		// Present but empty: the schema requires the fields, the tool requires values.
		{"create_booking", book("", ""), "are required"},
		{"create_booking", book("next tuesday", "pat@example.com"), "must be RFC3339"},
		{"create_booking", map[string]any{"event_type_id": "no-such-type", "slot_start": at(0, 11), "attendee_name": "Pat", "attendee_email": "pat@example.com"}, "event type not found"},
		{"create_booking", book(at(0, 10), "other@example.com"), "no longer available"},
		{"create_booking", book(at(0, 12), "pat@example.com"), "maximum number of upcoming bookings"},
		{"reschedule_booking", map[string]any{"booking_id": first.ID, "new_slot_start": ""}, "are required"},
		{"reschedule_booking", map[string]any{"booking_id": first.ID, "new_slot_start": "soon"}, "must be RFC3339"},
		{"reschedule_booking", map[string]any{"booking_id": "no-such-booking", "new_slot_start": at(1, 10)}, "booking not found"},
		{"cancel_booking", map[string]any{"booking_id": ""}, "booking_id is required"},
		{"cancel_booking", map[string]any{"booking_id": "no-such-booking"}, "booking not found"},
	} {
		isErr, out := toolText(t, cs, c.tool, c.args)
		if !isErr || !strings.Contains(out, c.want) {
			t.Errorf("%s %v: error=%v %q, want %q", c.tool, c.args, isErr, out, c.want)
		}
	}

	// Cancelled once, a booking cannot be cancelled or moved again.
	if isErr, out := toolText(t, cs, "cancel_booking", map[string]any{"booking_id": first.ID}); isErr {
		t.Fatalf("cancel: %s", out)
	}
	if isErr, out := toolText(t, cs, "cancel_booking", map[string]any{"booking_id": first.ID}); !isErr || !strings.Contains(out, "already cancelled") {
		t.Errorf("second cancel: %v %q", isErr, out)
	}
	if isErr, out := toolText(t, cs, "reschedule_booking", map[string]any{"booking_id": first.ID, "new_slot_start": at(1, 10)}); !isErr || !strings.Contains(out, "cancelled") {
		t.Errorf("reschedule a cancelled booking: %v %q", isErr, out)
	}
}

// TestMCP_meetingNotesAndTranscript: the notes and transcript tools report whether there
// is anything yet, and join a meeting's transcripts in order.
func TestMCP_meetingNotesAndTranscript(t *testing.T) {
	h, database, apiKey, ownerID := setupWorkspaceWithDB(t)
	_, etID := seedEventTypeHTTP(t, h, apiKey)
	if _, err := database.Exec(`INSERT INTO bookings (id, event_type_id, host_id, start_at, end_at, status)
		VALUES ('bk-mcp', ?, ?, '2026-12-01T15:00:00Z', '2026-12-01T15:30:00Z', 'confirmed')`, etID, ownerID); err != nil {
		t.Fatal(err)
	}
	cs := connectMCP(t, h)
	get := func(tool string) map[string]any {
		t.Helper()
		isErr, out := toolText(t, cs, tool, map[string]any{"booking_id": "bk-mcp"})
		if isErr {
			t.Fatalf("%s: %s", tool, out)
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatalf("%s result %q: %v", tool, out, err)
		}
		return m
	}
	if n := get("get_meeting_notes"); n["exists"] != false {
		t.Errorf("notes before any: %v", n)
	}
	if tr := get("get_transcript"); tr["exists"] != false {
		t.Errorf("transcript before any: %v", tr)
	}
	for _, q := range []string{
		`INSERT INTO transcripts (id, booking_id, recording_id, room, text, status, created_at) VALUES ('tr-2','bk-mcp','rec-2','booking-bk-mcp','Second part.','complete','2026-12-01T15:20:00Z')`,
		`INSERT INTO transcripts (id, booking_id, recording_id, room, text, status, created_at) VALUES ('tr-1','bk-mcp','rec-1','booking-bk-mcp','First part.','complete','2026-12-01T15:05:00Z')`,
		`INSERT INTO transcripts (id, booking_id, recording_id, room, text, status, created_at) VALUES ('tr-3','bk-mcp','rec-3','booking-bk-mcp','Still running.','pending','2026-12-01T15:25:00Z')`,
		`INSERT INTO notes (id, booking_id, content, status) VALUES ('n-mcp','bk-mcp','## Summary: a pilot.','complete')`,
	} {
		if _, err := database.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if n := get("get_meeting_notes"); n["exists"] != true || n["content"] != "## Summary: a pilot." || n["status"] != "complete" {
		t.Errorf("notes: %v", n)
	}
	if tr := get("get_transcript"); tr["exists"] != true || tr["text"] != "First part.\n\nSecond part." {
		t.Errorf("transcript: %v", tr)
	}
}
