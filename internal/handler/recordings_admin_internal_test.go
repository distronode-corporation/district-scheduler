package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeBucket answers presigned S3 DELETEs: it records each object path deleted and
// refuses the keys it is told to.
type fakeBucket struct {
	mu      sync.Mutex
	deleted []string
	refuse  map[string]bool
}

func (b *fakeBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete || r.URL.Query().Get("X-Amz-Signature") == "" {
		http.Error(w, "unsigned or not a delete", http.StatusForbidden)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refuse[r.URL.Path] {
		http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
		return
	}
	b.deleted = append(b.deleted, r.URL.Path)
	w.WriteHeader(http.StatusNoContent)
}

func countRows(t *testing.T, h *Handler, q string, args ...any) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestRecordings_listAndDeleteKeepRowsWhenTheFileCannotGo: the Recordings page lists
// every recording with its booker; deleting one removes its file, transcript and the
// booking's notes, refuses one still in progress, and keeps the rows of any recording
// whose file the bucket would not delete, so nothing is orphaned silently.
func TestRecordings_listAndDeleteKeepRowsWhenTheFileCannotGo(t *testing.T) {
	noRecordingStorage(t)
	h, _, _ := newRoomFixture(t)
	bucket := &fakeBucket{refuse: map[string]bool{"/recordings-bucket/recordings/booking-b1/stuck.mp4": true}}
	srv := httptest.NewServer(bucket)
	t.Cleanup(srv.Close)

	for _, q := range []string{
		`INSERT INTO booking_attendees (id, booking_id, name, email, is_organizer) VALUES ('a1','b1','Zoë Booker','z@example.com',1)`,
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, duration_s, object_key, created_at, updated_at) VALUES ('rec-1','b1','booking-b1','EG_1','complete',95,'recordings/booking-b1/a.mp4','2026-12-17 15:04:05','2026-12-17T15:30:00Z')`,
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-2','b1','booking-b1','EG_2','active','','2026-12-17 16:00:00','2026-12-17T16:00:00Z')`,
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-3','b1','booking-b1','EG_3','complete','recordings/booking-b1/stuck.mp4','2026-12-17 14:00:00','2026-12-17T14:30:00Z')`,
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-4',NULL,'booking-b1','EG_4','failed','','2026-12-17 13:00:00','2026-12-17T13:00:00Z')`,
		`INSERT INTO transcripts (id, booking_id, recording_id, room, text, status) VALUES ('tr-1','b1','rec-1','booking-b1','hello','complete')`,
		`INSERT INTO notes (id, booking_id, content, status) VALUES ('n-1','b1','a summary','complete')`,
	} {
		if _, err := h.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	rec := httptest.NewRecorder()
	h.ListRecordings(rec, asAdmin(http.MethodGet, "/v1/recordings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var listed struct {
		Recordings []struct {
			ID         string `json:"id"`
			HasFile    bool   `json:"has_file"`
			DurationS  int    `json:"duration_s"`
			BookerName string `json:"booker_name"`
		} `json:"recordings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, r := range listed.Recordings {
		order = append(order, r.ID)
	}
	if strings.Join(order, ",") != "rec-2,rec-1,rec-3,rec-4" {
		t.Errorf("list order = %v, want newest first", order)
	}
	if r := listed.Recordings[1]; !r.HasFile || r.DurationS != 95 || r.BookerName != "Zoë Booker" {
		t.Errorf("rec-1 listed as %+v", r)
	}
	if listed.Recordings[0].HasFile || listed.Recordings[3].BookerName != "" {
		t.Errorf("rows without a file or booking listed as %+v", listed.Recordings)
	}

	del := func(id string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.DeleteRecording(rec, asAdmin(http.MethodDelete, "/v1/recordings/"+id, map[string]string{"id": id}))
		return rec
	}
	// With no storage configured, a recording with a file cannot be deleted.
	if rec := del("rec-1"); rec.Code != http.StatusBadGateway {
		t.Errorf("delete with no storage: %d, want 502", rec.Code)
	}
	t.Setenv("LITESTREAM_REPLICA_URL", "s3://recordings-bucket/db")
	t.Setenv("LITESTREAM_ACCESS_KEY_ID", "ak")
	t.Setenv("LITESTREAM_SECRET_ACCESS_KEY", "sk")
	t.Setenv("LITESTREAM_ENDPOINT", srv.URL)

	if rec := del("rec-2"); rec.Code != http.StatusConflict {
		t.Errorf("delete an active recording: %d, want 409", rec.Code)
	}
	if rec := del("nope"); rec.Code != http.StatusNotFound {
		t.Errorf("delete an unknown recording: %d, want 404", rec.Code)
	}
	if rec := del("rec-3"); rec.Code != http.StatusBadGateway {
		t.Errorf("delete a file the bucket refuses: %d, want 502", rec.Code)
	}
	if n := countRows(t, h, `SELECT COUNT(*) FROM recordings WHERE id = 'rec-3'`); n != 1 {
		t.Errorf("the refused recording's row was dropped")
	}
	if rec := del("rec-1"); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if got := bucket.deleted; len(got) != 1 || got[0] != "/recordings-bucket/recordings/booking-b1/a.mp4" {
		t.Errorf("bucket deletes = %v", got)
	}
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM recordings WHERE id = 'rec-1'`:            0,
		`SELECT COUNT(*) FROM transcripts WHERE recording_id = 'rec-1'`: 0,
		`SELECT COUNT(*) FROM notes WHERE booking_id = 'b1'`:            0,
	} {
		if n := countRows(t, h, q); n != want {
			t.Errorf("%s = %d, want %d", q, n, want)
		}
	}

	// Delete all: the active one stays, the refused one is counted as failed and kept,
	// the one with no file goes without a bucket call.
	rec = httptest.NewRecorder()
	h.DeleteAllRecordings(rec, asAdmin(http.MethodDelete, "/v1/recordings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete all: %d %s", rec.Code, rec.Body.String())
	}
	var res struct{ Deleted, Failed int }
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 || res.Failed != 1 {
		t.Errorf("delete all = %+v, want 1 deleted, 1 failed", res)
	}
	var left []string
	rows, err := h.db.Query(`SELECT id FROM recordings ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	rows.Close()
	if strings.Join(left, ",") != "rec-2,rec-3" {
		t.Errorf("left after delete all = %v, want the active and the refused one", left)
	}
	if len(bucket.deleted) != 1 {
		t.Errorf("delete all called the bucket for a row with no file: %v", bucket.deleted)
	}

	// A member who is not an admin sees and deletes nothing.
	member := func(r *http.Request) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), ctxKeyUser, AuthUser{ID: "u2"}))
	}
	for name, fn := range map[string]http.HandlerFunc{"list": h.ListRecordings, "delete": h.DeleteRecording, "delete all": h.DeleteAllRecordings} {
		rec := httptest.NewRecorder()
		fn(rec, member(httptest.NewRequest(http.MethodGet, "/v1/recordings", nil)))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s as a member: %d, want 403", name, rec.Code)
		}
	}
}
