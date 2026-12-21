package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// signWebhookWith is signLiveKitWebhook with the secret as an argument: an HS256 token over the
// body's hash, signed with the API secret.
func signWebhookWith(t *testing.T, secret string, body []byte, iat time.Time) string {
	t.Helper()
	sum := sha256.Sum256(body)
	enc := base64.RawURLEncoding.EncodeToString
	header := enc([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"iss": "key", "sha256": base64.StdEncoding.EncodeToString(sum[:]),
		"iat": iat.Unix(), "exp": iat.Add(5 * time.Minute).Unix(),
	})
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(header + "." + enc(claims)))
	return header + "." + enc(claims) + "." + enc(mac.Sum(nil))
}

// TestLiveKitWebhook_drivesTheRecordingFromTheEgressLifecycle: only signed events are
// acted on; an egress starting turns the room's recording banner on, its end finalises
// the row (file, duration, complete or failed) and turns the banner off, and a room
// closing stops a recording that is still running.
func TestLiveKitWebhook_drivesTheRecordingFromTheEgressLifecycle(t *testing.T) {
	h, _, fake := newRoomFixture(t)
	for _, q := range []string{
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-1','b1','booking-b1','EG_A','active','recordings/booking-b1/planned.mp4','2026-12-17 15:00:00','2026-12-17T15:00:00Z')`,
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-2','b1','booking-b1','EG_B','active','','2026-12-17 15:10:00','2026-12-17T15:10:00Z')`,
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-3','b1','booking-b1','EG_C','active','','2026-12-17 15:20:00','2026-12-17T15:20:00Z')`,
	} {
		if _, err := h.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	send := func(body string, sign bool) int {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/v1/livekit/webhook", strings.NewReader(body))
		if sign {
			r.Header.Set("Authorization", signWebhookWith(t, "secret", []byte(body), time.Now()))
		}
		rec := httptest.NewRecorder()
		h.LiveKitWebhook(rec, r)
		return rec.Code
	}
	row := func(id string) (status, key string, dur int) {
		t.Helper()
		if err := h.db.QueryRow(`SELECT status, COALESCE(object_key,''), duration_s FROM recordings WHERE id = ?`, id).Scan(&status, &key, &dur); err != nil {
			t.Fatal(err)
		}
		return
	}

	started := `{"event":"egress_started","egressInfo":{"egressId":"EG_A","roomName":"booking-b1","status":"EGRESS_ACTIVE"}}`
	if code := send(started, false); code != http.StatusForbidden {
		t.Errorf("unsigned event: %d, want 403", code)
	}
	// A token signed with another secret, or for another body, is refused too.
	r := httptest.NewRequest(http.MethodPost, "/v1/livekit/webhook", strings.NewReader(started))
	r.Header.Set("Authorization", signWebhookWith(t, "not-the-secret", []byte(started), time.Now()))
	rec := httptest.NewRecorder()
	h.LiveKitWebhook(rec, r)
	if rec.Code != http.StatusForbidden || fake.roomMeta != "" {
		t.Errorf("event signed with another secret: %d, meta %q", rec.Code, fake.roomMeta)
	}

	if code := send(started, true); code != http.StatusOK || !strings.Contains(fake.roomMeta, `"recording":true`) {
		t.Errorf("egress started: %d, meta %q", code, fake.roomMeta)
	}
	ended := `{"event":"egress_ended","egressInfo":{"egressId":"EG_A","roomName":"booking-b1","status":"EGRESS_COMPLETE",` +
		`"fileResults":[{"filename":"recordings/booking-b1/final.mp4","duration":"95000000000"}]}}`
	if code := send(ended, true); code != http.StatusOK {
		t.Fatalf("egress ended: %d", code)
	}
	if s, k, d := row("rec-1"); s != "complete" || k != "recordings/booking-b1/final.mp4" || d != 95 {
		t.Errorf("finished recording = %s %s %ds", s, k, d)
	}
	if !strings.Contains(fake.roomMeta, `"recording":false`) {
		t.Errorf("banner still on after the egress ended: %q", fake.roomMeta)
	}

	// Failure, reported either way LiveKit reports it.
	_ = send(`{"event":"egress_failed","egressInfo":{"egressId":"EG_B","roomName":"booking-b1"}}`, true)
	_ = send(`{"event":"egress_ended","egressInfo":{"egressId":"EG_C","status":"EGRESS_FAILED"}}`, true)
	for _, id := range []string{"rec-2", "rec-3"} {
		if s, _, _ := row(id); s != "failed" {
			t.Errorf("%s = %s, want failed", id, s)
		}
	}

	// The room closes while a recording is still running: it is stopped and closed.
	if _, err := h.db.Exec(`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-4','b1','booking-b1','EG_D','active','','2026-12-17 16:00:00','2026-12-17T16:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if code := send(`{"event":"room_finished","room":{"name":"booking-b1"}}`, true); code != http.StatusOK {
		t.Errorf("room finished: %d", code)
	}
	if s, _, _ := row("rec-4"); s != "complete" || fake.count("StopEgress") != 1 {
		t.Errorf("after the room closed: %s, StopEgress calls %d", s, fake.count("StopEgress"))
	}
	// Events this sink does not act on are acknowledged so LiveKit does not retry them,
	// including an egress event with no id.
	for _, ev := range []string{`{"event":"participant_joined","room":{"name":"booking-b1"}}`, `{"event":"egress_updated","egressInfo":{}}`} {
		if code := send(ev, true); code != http.StatusOK {
			t.Errorf("%s: %d", ev, code)
		}
	}

	// With LiveKit no longer configured there is nothing to verify against or act on.
	h.SetLiveKit(nil)
	if code := send(started, false); code != http.StatusOK {
		t.Errorf("no LiveKit: %d, want 200", code)
	}
}
