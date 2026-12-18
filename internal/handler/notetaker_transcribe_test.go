package handler_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeDeepgram answers a pre-recorded transcription request with a fixed transcript, or
// with an error status when told to, and keeps the audio URLs it was handed.
type fakeDeepgram struct {
	mu     sync.Mutex
	urls   []string
	status int
}

func (d *fakeDeepgram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL string `json:"url"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	d.mu.Lock()
	d.urls = append(d.urls, body.URL)
	status := d.status
	d.mu.Unlock()
	if status != 0 {
		http.Error(w, "overloaded", status)
		return
	}
	_, _ = io.WriteString(w, `{"results":{"channels":[{"alternatives":[{"transcript":"we agreed on a pilot"}]}],
		"utterances":[{"start":0,"end":2,"transcript":"we agreed on a pilot","speaker":0}]}}`)
}

// TestJobNotetakerTranscribe_storesTheTranscriptAndQueuesTheSummary: the worker job sends
// the recording's signed link to the speech-to-text service, keeps the transcript and
// queues the booking's summary. It finishes quietly when there is nothing it can do (no
// file, no key, no storage) and returns an error to be retried when the service fails.
func TestJobNotetakerTranscribe_storesTheTranscriptAndQueuesTheSummary(t *testing.T) {
	// No recording storage until the test configures it, whatever the environment holds.
	for _, k := range []string{"LITESTREAM_REPLICA_URL", "LITESTREAM_ACCESS_KEY_ID", "LITESTREAM_SECRET_ACCESS_KEY", "LITESTREAM_REGION", "LITESTREAM_ENDPOINT"} {
		t.Setenv(k, "")
	}
	dg := &fakeDeepgram{}
	srv := httptest.NewServer(dg)
	defer srv.Close()
	h, database, apiKey, ownerID := setupWorkspaceWithDB(t)
	h.SetSTTBaseURL(srv.URL)
	_, etID := seedEventTypeHTTP(t, h, apiKey)
	for _, q := range []string{
		`INSERT INTO bookings (id, event_type_id, host_id, start_at, end_at, status) VALUES ('bk-tr', '` + etID + `', '` + ownerID + `', '2026-12-01T15:00:00Z', '2026-12-01T15:30:00Z', 'confirmed')`,
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-ok','bk-tr','booking-bk-tr','EG_1','complete','recordings/booking-bk-tr/a.mp4','2026-12-01 15:00:00','2026-12-01T15:31:00Z')`,
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-nofile','bk-tr','booking-bk-tr','EG_2','failed','','2026-12-01 15:10:00','2026-12-01T15:10:00Z')`,
	} {
		if _, err := database.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	ctx := context.Background()
	job := func(id string) error {
		return h.JobNotetakerTranscribe(ctx, "default", `{"recording_id":"`+id+`"}`)
	}
	transcripts := func() int {
		var n int
		if err := database.QueryRow(`SELECT COUNT(*) FROM transcripts WHERE booking_id = 'bk-tr'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Nothing to do: an unknown recording, one with no file, no key, no storage.
	for _, id := range []string{"no-such-recording", "rec-nofile", "rec-ok"} {
		if err := job(id); err != nil {
			t.Errorf("%s with nothing to do: %v", id, err)
		}
	}
	rec := httptest.NewRecorder()
	h.RequireAuth(h.PatchNotetakerSettings)(rec, authReq(http.MethodPatch, "/v1/settings/notetaker",
		`{"enabled":true,"stt_api_key":"dg-key"}`, apiKey))
	mustStatus(t, rec, http.StatusOK, "set stt key")
	if err := job("rec-ok"); err != nil {
		t.Errorf("a key but no storage: %v", err)
	}
	if len(dg.urls) != 0 || transcripts() != 0 {
		t.Fatalf("transcribed without everything it needs: urls %v", dg.urls)
	}

	t.Setenv("LITESTREAM_REPLICA_URL", "s3://recordings-bucket/db")
	t.Setenv("LITESTREAM_ACCESS_KEY_ID", "ak")
	t.Setenv("LITESTREAM_SECRET_ACCESS_KEY", "sk")

	dg.status = http.StatusServiceUnavailable
	if err := job("rec-ok"); err == nil {
		t.Error("a failing speech-to-text service was not retried")
	}
	if transcripts() != 0 {
		t.Error("a failed transcription stored a transcript")
	}

	dg.status = 0
	if err := job("rec-ok"); err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if last := dg.urls[len(dg.urls)-1]; !strings.Contains(last, "recordings-bucket/recordings/booking-bk-tr/a.mp4") || !strings.Contains(last, "X-Amz-Signature=") {
		t.Errorf("audio link sent = %s, want a signed link to the recording", last)
	}
	var text, segments string
	if err := database.QueryRow(`SELECT text, segments FROM transcripts WHERE recording_id = 'rec-ok'`).Scan(&text, &segments); err != nil {
		t.Fatal(err)
	}
	if text != "we agreed on a pilot" || !strings.Contains(segments, `"speaker":0`) {
		t.Errorf("transcript = %q, segments %s", text, segments)
	}
	var jobs int
	if err := database.QueryRow(`SELECT COUNT(*) FROM jobs WHERE type = 'notetaker.summarize' AND payload LIKE '%bk-tr%'`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 1 {
		t.Errorf("summary jobs queued = %d, want 1", jobs)
	}
}
