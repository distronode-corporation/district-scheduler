package zoom

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// zoomAPI is a fake Zoom REST API answering every request with status and body.
func zoomAPI(t *testing.T, status int, body string) (*Client, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization")+" "+string(b))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(t)
	c.apiBase = srv.URL
	seedUser(t, c.db, "host")
	connectZoom(t, c.db, "host", "tok")
	return c, &seen
}

func TestUpdateMeeting_movesTheMeeting(t *testing.T) {
	c, seen := zoomAPI(t, http.StatusNoContent, "")
	start := time.Date(2026, 12, 18, 15, 30, 0, 0, time.FixedZone("EST", -5*3600))
	if err := c.UpdateMeeting(context.Background(), "host", "8374", start, 45, "America/Toronto"); err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 1 {
		t.Fatalf("%d requests, want 1", len(*seen))
	}
	parts := strings.SplitN((*seen)[0], " ", 5)
	if parts[0] != http.MethodPatch || parts[1] != "/meetings/8374" || parts[3] != "tok" {
		t.Errorf("request = %q", (*seen)[0])
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(parts[4]), &body); err != nil {
		t.Fatal(err)
	}
	// Zoom is sent UTC, whatever zone the start arrived in.
	if body["start_time"] != "2026-12-18T20:30:00Z" || body["duration"] != 45.0 || body["timezone"] != "America/Toronto" {
		t.Errorf("body = %v", body)
	}
}

func TestUpdateAndDeleteMeeting_errors(t *testing.T) {
	ctx := context.Background()
	c, seen := zoomAPI(t, http.StatusBadRequest, `{"message":"invalid start_time"}`)

	// No meeting id means nothing was ever created: a no-op, and no call.
	if err := c.UpdateMeeting(ctx, "host", "", time.Now(), 30, "UTC"); err != nil {
		t.Errorf("UpdateMeeting(no id) = %v", err)
	}
	if err := c.DeleteMeeting(ctx, "host", ""); err != nil {
		t.Errorf("DeleteMeeting(no id) = %v", err)
	}
	if len(*seen) != 0 {
		t.Errorf("an empty meeting id still called Zoom: %v", *seen)
	}

	if err := c.UpdateMeeting(ctx, "host", "1", time.Now(), 30, "UTC"); err == nil ||
		!strings.Contains(err.Error(), "returned 400") || !strings.Contains(err.Error(), "invalid start_time") {
		t.Errorf("UpdateMeeting on a 400 = %v", err)
	}
	if err := c.DeleteMeeting(ctx, "host", "1"); err == nil || !strings.Contains(err.Error(), "returned 400") {
		t.Errorf("DeleteMeeting on a 400 = %v", err)
	}
	if _, _, err := c.CreateMeeting(ctx, "host", MeetingParams{Topic: "x", DurationMinutes: 30}); err == nil ||
		!strings.Contains(err.Error(), "returned 400") {
		t.Errorf("CreateMeeting on a 400 = %v", err)
	}

	seedUser(t, c.db, "stranger")
	if err := c.UpdateMeeting(ctx, "stranger", "1", time.Now(), 30, "UTC"); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("UpdateMeeting for an unconnected user = %v", err)
	}
	if err := c.DeleteMeeting(ctx, "stranger", "1"); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("DeleteMeeting for an unconnected user = %v", err)
	}

	// Zoom unreachable.
	c.apiBase = "http://127.0.0.1:1"
	if err := c.UpdateMeeting(ctx, "host", "1", time.Now(), 30, "UTC"); err == nil || !strings.Contains(err.Error(), "update meeting") {
		t.Errorf("UpdateMeeting unreachable = %v", err)
	}
	if err := c.DeleteMeeting(ctx, "host", "1"); err == nil || !strings.Contains(err.Error(), "delete meeting") {
		t.Errorf("DeleteMeeting unreachable = %v", err)
	}
	if _, _, err := c.CreateMeeting(ctx, "host", MeetingParams{Topic: "x"}); err == nil || !strings.Contains(err.Error(), "create meeting") {
		t.Errorf("CreateMeeting unreachable = %v", err)
	}
}

func TestCreateMeeting_undecodableReply(t *testing.T) {
	c, _ := zoomAPI(t, http.StatusCreated, "not json")
	if _, _, err := c.CreateMeeting(context.Background(), "host", MeetingParams{Topic: "x"}); err == nil ||
		!strings.Contains(err.Error(), "decode meeting") {
		t.Errorf("CreateMeeting with a non-JSON 201 = %v", err)
	}
}

func TestDeleteMeeting_success(t *testing.T) {
	c, seen := zoomAPI(t, http.StatusNoContent, "")
	if err := c.DeleteMeeting(context.Background(), "host", "77"); err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 1 || !strings.HasPrefix((*seen)[0], "DELETE /meetings/77 ") {
		t.Errorf("requests = %v", *seen)
	}
}
