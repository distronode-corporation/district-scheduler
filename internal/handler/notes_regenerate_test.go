package handler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/calnode/calnode/internal/handler"
)

func notesCall(t *testing.T, h *handler.Handler, fn http.HandlerFunc, method, bookingID, apiKey string) (int, map[string]any) {
	t.Helper()
	req := authReq(method, "/v1/bookings/"+bookingID+"/notes", "", apiKey)
	req.SetPathValue("id", bookingID)
	rec := httptest.NewRecorder()
	h.RequireAuth(fn)(rec, req)
	return rec.Code, mustJSON(t, rec, rec.Code, method+" notes")
}

// TestRegenerateNotes_writesThenRewritesOneNotesDoc: notes are one document per booking,
// so a second regenerate must overwrite the first (an upsert), and a reply that is all
// reasoning is recorded as empty rather than as blank notes.
func TestRegenerateNotes_writesThenRewritesOneNotesDoc(t *testing.T) {
	llm := scriptedLLM(t,
		`{"choices":[{"message":{"role":"assistant","content":"<think>outline first</think>## Summary\nAgreed on a pilot."}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"## Summary\nAgreed on a pilot in March."}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"<think>ran out of tokens"}}]}`,
	)
	defer llm.Close()
	h, database, apiKey, ownerID := setupWorkspaceWithDB(t)
	_, etID := seedEventTypeHTTP(t, h, apiKey)
	if _, err := database.Exec(`INSERT INTO bookings (id, event_type_id, host_id, start_at, end_at, status)
		VALUES ('bk-notes', ?, ?, '2026-12-01T15:00:00Z', '2026-12-01T15:30:00Z', 'confirmed')`, etID, ownerID); err != nil {
		t.Fatal(err)
	}

	// Nothing to summarise yet.
	if code, _ := notesCall(t, h, h.RegenerateBookingNotes, http.MethodPost, "bk-notes", apiKey); code != http.StatusConflict {
		t.Errorf("no transcript: %d, want 409", code)
	}
	if _, err := database.Exec(`INSERT INTO transcripts (id, booking_id, recording_id, room, text, status)
		VALUES ('tr-1', 'bk-notes', 'rec-1', 'booking-bk-notes', 'Host: shall we pilot? Guest: yes, in March.', 'complete')`); err != nil {
		t.Fatal(err)
	}
	// A transcript but no model.
	if code, _ := notesCall(t, h, h.RegenerateBookingNotes, http.MethodPost, "bk-notes", apiKey); code != http.StatusFailedDependency {
		t.Errorf("no LLM: %d, want 424", code)
	}
	if code, out := notesCall(t, h, h.GetBookingNotes, http.MethodGet, "bk-notes", apiKey); code != http.StatusOK || out["exists"] != false {
		t.Errorf("notes before any summary: %d %v", code, out)
	}

	rec := httptest.NewRecorder()
	h.RequireAuth(h.PatchLLMSettings)(rec, authReq(http.MethodPatch, "/v1/settings/llm",
		`{"enabled":true,"endpoint":"`+llm.URL+`","model":"m","api_key":"k"}`, apiKey))
	mustStatus(t, rec, http.StatusOK, "enable llm")

	code, out := notesCall(t, h, h.RegenerateBookingNotes, http.MethodPost, "bk-notes", apiKey)
	if code != http.StatusOK || out["status"] != "complete" || out["content"] != "## Summary\nAgreed on a pilot." {
		t.Fatalf("first summary: %d %v", code, out)
	}
	code, out = notesCall(t, h, h.RegenerateBookingNotes, http.MethodPost, "bk-notes", apiKey)
	if code != http.StatusOK || out["content"] != "## Summary\nAgreed on a pilot in March." {
		t.Fatalf("second summary: %d %v", code, out)
	}
	if code, out := notesCall(t, h, h.GetBookingNotes, http.MethodGet, "bk-notes", apiKey); code != http.StatusOK ||
		out["content"] != "## Summary\nAgreed on a pilot in March." || out["status"] != "complete" {
		t.Errorf("stored notes after the second summary: %d %v", code, out)
	}

	// All reasoning and no answer: the panel is told the notes came back empty.
	code, out = notesCall(t, h, h.RegenerateBookingNotes, http.MethodPost, "bk-notes", apiKey)
	if code != http.StatusOK || out["status"] != "empty" || out["exists"] != false {
		t.Errorf("all-reasoning summary: %d %v", code, out)
	}
	if _, out := notesCall(t, h, h.GetBookingNotes, http.MethodGet, "bk-notes", apiKey); out["status"] != "empty" {
		t.Errorf("stored notes after an empty summary: %v", out)
	}
	var docs int
	if err := database.QueryRow(`SELECT COUNT(*) FROM notes WHERE booking_id = 'bk-notes'`).Scan(&docs); err != nil || docs != 1 {
		t.Errorf("%d notes rows for the booking (%v), want 1", docs, err)
	}

	// The model unreachable: a retryable 502, and the stored notes are left alone.
	llm.Close()
	if code, _ := notesCall(t, h, h.RegenerateBookingNotes, http.MethodPost, "bk-notes", apiKey); code != http.StatusBadGateway {
		t.Errorf("model down: %d, want 502", code)
	}
}
