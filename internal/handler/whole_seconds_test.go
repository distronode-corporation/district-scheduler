package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/handler"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestStart_isCheckedInTheSecondThatIsSaved: an appointment is saved in whole seconds, so each way
// to make or move one checks that second. Here only the fraction would keep the minimum notice.
func TestStart_isCheckedInTheSecondThatIsSaved(t *testing.T) {
	defer handler.SetBookingClock(time.Date(2030, 6, 17, 8, 0, 0, 500_000_000, time.UTC))()
	const (
		tooSoon = "2030-06-17T09:00:00.9Z" // 09:00:00.5 is the first moment an hour from now
		inTime  = "2030-06-17T09:00:01.9Z"
	)
	for _, way := range []string{"booking page", "create_booking", "manage link", "host", "reschedule_booking"} {
		t.Run(way, func(t *testing.T) {
			h, database, key, _ := setupWorkspaceWithDB(t)
			slug, etID := seedEventTypeHTTP(t, h, key)
			id := createBookingViaHTTP(t, h, slug, "2030-06-20T09:00:00Z")
			token := issueTestToken(t, database, id)
			calendarCheckExec(t, database, `UPDATE event_types SET min_notice_minutes = 60 WHERE id = ?`, etID)

			rest := func(call http.HandlerFunc, param, value string, body map[string]any) (bool, string) {
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				req := authReq(http.MethodPost, "/", string(raw), key)
				req.SetPathValue(param, value)
				rec := httptest.NewRecorder()
				call(rec, req)
				return rec.Code < 300, rec.Body.String()
			}
			tool := func(name string, args map[string]any) (bool, string) {
				res, err := connectMCP(t, h).CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(res.Content)
				if err != nil {
					t.Fatal(err)
				}
				return !res.IsError, string(raw)
			}
			ask := func(start string) (bool, string) {
				switch way {
				case "booking page":
					return rest(h.CreateBooking, "", "", map[string]any{"event_type_slug": slug, "start_at": start, "name": "Ada", "email": "ada@example.com"})
				case "create_booking":
					return tool(way, map[string]any{"event_type_id": slug, "slot_start": start, "attendee_name": "Ada", "attendee_email": "ada@example.com"})
				case "manage link":
					return rest(h.RescheduleByToken, "token", token, map[string]any{"start_at": start})
				case "host":
					return rest(h.RequireAuth(h.RescheduleBooking), "id", id, map[string]any{"start_at": start})
				default:
					return tool(way, map[string]any{"booking_id": id, "new_slot_start": start})
				}
			}

			if ok, answer := ask(tooSoon); ok || !strings.Contains(answer, "no longer available") {
				t.Errorf("%s was not refused as too soon: %s", tooSoon, answer)
			}
			if ok, answer := ask(inTime); !ok {
				t.Fatalf("%s was refused: %s", inTime, answer)
			}
			var n int
			if err := database.QueryRow(`SELECT COUNT(*) FROM bookings WHERE start_at = '2030-06-17T09:00:01Z'`).Scan(&n); err != nil || n != 1 {
				t.Errorf("%d bookings at 09:00:01, want 1 (%v)", n, err)
			}
		})
	}
}
