package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/livekit"
)

// fakeLiveKitServer keeps the little room state the handlers read back: who is in the
// room with what metadata, the room's own metadata, and the egresses started. It records
// every Twirp method called.
type fakeLiveKitServer struct {
	mu       sync.Mutex
	parts    []map[string]string // identity, metadata
	roomMeta string
	calls    []string
	bodies   []map[string]any
	egressN  int
	fail     map[string]bool // method -> answer 500
}

func (f *fakeLiveKitServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	method := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.calls = append(f.calls, method)
	f.bodies = append(f.bodies, body)
	if f.fail[method] {
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	switch method {
	case "ListParticipants":
		out, _ := json.Marshal(map[string]any{"participants": f.parts})
		_, _ = w.Write(out)
	case "UpdateParticipant":
		id, _ := body["identity"].(string)
		if md, ok := body["metadata"].(string); ok {
			for _, p := range f.parts {
				if p["identity"] == id {
					p["metadata"] = md
				}
			}
		}
		_, _ = io.WriteString(w, "{}")
	case "ListRooms":
		out, _ := json.Marshal(map[string]any{"rooms": []map[string]string{{"metadata": f.roomMeta}}})
		_, _ = w.Write(out)
	case "UpdateRoomMetadata":
		f.roomMeta, _ = body["metadata"].(string)
		_, _ = io.WriteString(w, "{}")
	case "StartRoomCompositeEgress":
		f.egressN++
		_, _ = io.WriteString(w, `{"egress_id":"EG_`+string(rune('0'+f.egressN))+`"}`)
	default:
		_, _ = io.WriteString(w, "{}")
	}
}

func (f *fakeLiveKitServer) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

// newRoomFixture is a handler with LiveKit pointed at a fake server and one booking whose
// room is booking-b1, ending an hour from now.
func newRoomFixture(t *testing.T) (*Handler, *livekit.Client, *fakeLiveKitServer) {
	t.Helper()
	h := newLiveKitTestHandler(t, false)
	fake := &fakeLiveKitServer{fail: map[string]bool{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	lk := livekit.New(srv.URL, "key", "secret", [32]byte{9}, h.Workspace().ID)
	h.SetLiveKit(lk)
	seedLiveKitBooking(t, h, time.Now().Add(time.Hour), "booking-b1", "")
	return h, lk, fake
}

func roomPost(t *testing.T, fn http.HandlerFunc, body any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	fn(rec, httptest.NewRequest(http.MethodPost, "/v1/livekit/x", strings.NewReader(string(raw))))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestLiveKitToken_rolesNamesAndSingleHost(t *testing.T) {
	h, lk, fake := newRoomFixture(t)
	exp := time.Now().Add(time.Hour)
	guest := lk.SignRoomToken("booking-b1", "attendee", exp)
	host := lk.SignRoomToken("booking-b1", "host", exp)

	// A guest with no name is "Guest", may not share by default, and cannot record
	// because recording is not set up.
	code, out := roomPost(t, h.LiveKitToken, map[string]string{"t": guest})
	if code != http.StatusOK || out["role"] != "attendee" || out["can_screenshare"] != false || out["recording_available"] != false {
		t.Fatalf("guest token: %d %v", code, out)
	}
	if out["room"] != "booking-b1" || out["token"] == "" || !strings.HasPrefix(out["url"].(string), "ws://") {
		t.Errorf("guest token fields: %v", out)
	}
	_, gid, err := lk.VerifyAccessToken(out["token"].(string))
	if err != nil || gid != out["identity"] {
		t.Errorf("the access token does not verify as the returned identity: %v", err)
	}

	// A long name is cut to 60 characters rather than refused.
	_, out = roomPost(t, h.LiveKitToken, map[string]string{"t": guest, "name": strings.Repeat("N", 80)})
	if out["role"] != "attendee" {
		t.Errorf("long-name token: %v", out)
	}

	// A host joining demotes whoever held the host role before, so there is one host.
	fake.parts = []map[string]string{{"identity": "old-host", "metadata": "host"}, {"identity": "guest-1", "metadata": ""}}
	code, out = roomPost(t, h.LiveKitToken, map[string]string{"t": host, "name": "Host"})
	if code != http.StatusOK || out["role"] != "host" || out["can_screenshare"] != true {
		t.Fatalf("host token: %d %v", code, out)
	}
	if fake.parts[0]["metadata"] != "attendee" {
		t.Errorf("the previous host kept the role: %v", fake.parts)
	}

	// Once the host allows attendee sharing (room metadata), guests may share.
	fake.roomMeta = `{"allowShare":true}`
	if _, out = roomPost(t, h.LiveKitToken, map[string]string{"t": guest}); out["can_screenshare"] != true || out["allow_share"] != true {
		t.Errorf("guest token with sharing allowed: %v", out)
	}

	// A tampered token is refused, and with LiveKit off the route does not exist.
	if code, _ := roomPost(t, h.LiveKitToken, map[string]string{"t": guest + "x"}); code != http.StatusForbidden {
		t.Errorf("tampered token: %d, want 403", code)
	}
	h.SetLiveKit(nil)
	if code, _ := roomPost(t, h.LiveKitToken, map[string]string{"t": guest}); code != http.StatusNotFound {
		t.Errorf("LiveKit off: %d, want 404", code)
	}
}

// A room capability belongs to both its issuing workspace and a scoped booking. Even when two
// workspaces share provider credentials and the room name collides, replay must stop before the
// destination workspace spends provider authority or records meeting state.
func TestLiveKitCapabilities_areWorkspaceAndBookingBound(t *testing.T) {
	h, lk, fake := newRoomFixture(t)
	exp := time.Now().Add(time.Hour)
	foreign := livekit.New(lk.ClientURL(), "key", "secret", [32]byte{9}, "workspace-a")
	foreignGuest := foreign.SignRoomToken("booking-b1", "attendee", exp)
	foreignHost := foreign.SignRoomToken("booking-b1", "host", exp)
	foreignAccess, _, err := foreign.AccessToken("booking-b1", "Foreign", "attendee", false, exp)
	if err != nil {
		t.Fatalf("mint foreign access token: %v", err)
	}

	if code, _ := roomPost(t, h.LiveKitToken, map[string]string{"t": foreignGuest}); code != http.StatusForbidden {
		t.Errorf("foreign attendee exchange: %d, want 403", code)
	}
	if code, _ := roomPost(t, h.RecordStart, map[string]string{"t": foreignHost}); code != http.StatusForbidden {
		t.Errorf("foreign host recording: %d, want 403", code)
	}
	if code, _ := roomPost(t, h.RecordConsent, map[string]string{"t": foreignGuest, "at": foreignAccess}); code != http.StatusForbidden {
		t.Errorf("foreign recording consent: %d, want 403", code)
	}

	unknown := lk.SignRoomToken("booking-missing", "attendee", exp)
	if code, _ := roomPost(t, h.LiveKitToken, map[string]string{"t": unknown}); code != http.StatusForbidden {
		t.Errorf("unscoped room exchange: %d, want 403", code)
	}
	if len(fake.calls) != 0 {
		t.Errorf("rejected capabilities reached LiveKit: %v", fake.calls)
	}
	var consents int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM meeting_consents`).Scan(&consents); err != nil || consents != 0 {
		t.Errorf("rejected consent changed state: count=%d err=%v", consents, err)
	}

	local := lk.SignRoomToken("booking-b1", "attendee", exp)
	if code, _ := roomPost(t, h.LiveKitToken, map[string]string{"t": local}); code != http.StatusOK {
		t.Errorf("same-workspace attendee exchange: %d, want 200", code)
	}
}

// TestRecording_startIsIdempotentAndStopFinalizes walks a recording through the host's
// controls: refused while recording is off or has nowhere to go, started once however
// often it is asked, and closed by stop without waiting for LiveKit's webhook.
func TestRecording_startIsIdempotentAndStopFinalizes(t *testing.T) {
	h, lk, fake := newRoomFixture(t)
	host := lk.SignRoomToken("booking-b1", "host", time.Now().Add(time.Hour))
	guest := lk.SignRoomToken("booking-b1", "attendee", time.Now().Add(time.Hour))
	start := map[string]string{"t": host}

	if code, _ := roomPost(t, h.RecordStart, map[string]string{"t": guest}); code != http.StatusForbidden {
		t.Errorf("a guest started a recording: %d", code)
	}
	if code, out := roomPost(t, h.RecordStart, start); code != http.StatusForbidden || !strings.Contains(out["error"].(string), "turned off") {
		t.Errorf("recording off: %d %v", code, out)
	}
	if _, err := h.db.Exec(`UPDATE server_settings SET recordings_enabled = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if code, _ := roomPost(t, h.RecordStart, start); code != http.StatusFailedDependency {
		t.Errorf("no storage: %d, want 424", code)
	}

	t.Setenv("LITESTREAM_REPLICA_URL", "s3://recordings-bucket/db")
	t.Setenv("LITESTREAM_ACCESS_KEY_ID", "ak")
	t.Setenv("LITESTREAM_SECRET_ACCESS_KEY", "sk")
	t.Setenv("LITESTREAM_ENDPOINT", "https://s3.example.com")

	fake.fail["StartRoomCompositeEgress"] = true
	if code, _ := roomPost(t, h.RecordStart, start); code != http.StatusBadGateway {
		t.Errorf("egress refused by LiveKit: %d, want 502", code)
	}
	delete(fake.fail, "StartRoomCompositeEgress")

	for i := 0; i < 2; i++ {
		if code, out := roomPost(t, h.RecordStart, start); code != http.StatusOK || out["recording"] != true {
			t.Fatalf("start #%d: %d %v", i+1, code, out)
		}
	}
	if n := fake.count("StartRoomCompositeEgress"); n != 2 { // one refused above, one real
		t.Errorf("%d egress starts, want 2 (a repeated start must not record twice)", n)
	}
	var status, key string
	if err := h.db.QueryRow(`SELECT status, object_key FROM recordings WHERE room = 'booking-b1'`).Scan(&status, &key); err != nil {
		t.Fatal(err)
	}
	if status != "active" || !strings.HasPrefix(key, "recordings/booking-b1/") || !strings.HasSuffix(key, ".mp4") {
		t.Errorf("recording row: %s %s", status, key)
	}
	if !strings.Contains(fake.roomMeta, `"recording":true`) {
		t.Errorf("the room's recording banner is not on: %s", fake.roomMeta)
	}

	if code, out := roomPost(t, h.RecordStop, start); code != http.StatusOK || out["recording"] != false {
		t.Fatalf("stop: %d %v", code, out)
	}
	if err := h.db.QueryRow(`SELECT status FROM recordings WHERE room = 'booking-b1'`).Scan(&status); err != nil || status != "complete" {
		t.Errorf("after stop the row is %q (%v), want complete", status, err)
	}
	if fake.count("StopEgress") != 1 || !strings.Contains(fake.roomMeta, `"recording":false`) {
		t.Errorf("stop: StopEgress calls %d, meta %s", fake.count("StopEgress"), fake.roomMeta)
	}
}

// TestHostAuthority_aReassignedHostCanActAndEndTheRoom: a participant made host during
// the meeting holds only an attendee link, so their authority comes from their access
// token plus LiveKit saying they are host right now.
func TestHostAuthority_aReassignedHostCanActAndEndTheRoom(t *testing.T) {
	h, lk, fake := newRoomFixture(t)
	guest := lk.SignRoomToken("booking-b1", "attendee", time.Now().Add(time.Hour))
	_, out := roomPost(t, h.LiveKitToken, map[string]string{"t": guest, "name": "Temp"})
	at, _ := out["token"].(string)
	identity, _ := out["identity"].(string)

	fake.parts = []map[string]string{{"identity": identity, "metadata": ""}}
	if code, _ := roomPost(t, h.ScreenShareToggle, map[string]any{"t": guest, "at": at, "allow": true}); code != http.StatusForbidden {
		t.Errorf("an attendee toggled sharing: %d", code)
	}

	fake.parts[0]["metadata"] = "host"
	if code, out := roomPost(t, h.ScreenShareToggle, map[string]any{"t": guest, "at": at, "allow": true}); code != http.StatusNoContent {
		t.Errorf("the reassigned host could not toggle sharing: %d %v", code, out)
	}
	if !strings.Contains(fake.roomMeta, `"allowShare":true`) {
		t.Errorf("sharing toggle did not reach the room metadata: %s", fake.roomMeta)
	}
	if code, _ := roomPost(t, h.EndRoom, map[string]string{"t": guest, "at": at}); code != http.StatusOK && code != http.StatusNoContent {
		t.Errorf("the reassigned host could not end the room: %d", code)
	}
	if fake.count("DeleteRoom") != 1 {
		t.Errorf("DeleteRoom calls = %d, want 1", fake.count("DeleteRoom"))
	}

	// An access token for another room does not carry authority here.
	other, _, _ := lk.AccessToken("booking-other", "X", "host", true, time.Now().Add(time.Hour))
	fake.parts = []map[string]string{{"identity": identity, "metadata": "host"}}
	if code, _ := roomPost(t, h.EndRoom, map[string]string{"t": "", "at": other}); code != http.StatusForbidden {
		t.Errorf("a token for another room ended this one: %d", code)
	}
}

// asAdmin is a request carrying a signed-in workspace admin, as RequireAuth would set it.
func asAdmin(method, path string, values map[string]string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	for k, v := range values {
		r.SetPathValue(k, v)
	}
	return r.WithContext(context.WithValue(r.Context(), ctxKeyUser, AuthUser{ID: "u1", IsAdmin: true}))
}

// TestRecordingConsent_isLoggedAndListedPerRecording: each participant's answer to the
// recording notice is kept (last answer wins), and an admin sees the answers that belong
// to one recording's time window.
func TestRecordingConsent_isLoggedAndListedPerRecording(t *testing.T) {
	h, lk, _ := newRoomFixture(t)
	guest := lk.SignRoomToken("booking-b1", "attendee", time.Now().Add(time.Hour))
	at := func(name string) string {
		_, out := roomPost(t, h.LiveKitToken, map[string]string{"t": guest, "name": name})
		return out["token"].(string)
	}
	ada, bo := at("Ada"), at("Bo")

	// A recording that started a moment ago and is still running.
	if _, err := h.db.Exec(`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at)
		VALUES ('rec-1','b1','booking-b1','EG_9','active','recordings/booking-b1/x.mp4', ?, ?)`,
		time.Now().UTC().Add(-time.Second).Format("2006-01-02 15:04:05"), time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	for _, c := range []map[string]string{
		{"t": guest, "at": ada, "decision": "continue", "name": " Ada "},
		{"t": guest, "at": bo, "decision": "continue", "name": strings.Repeat("B", 130)},
		{"t": guest, "at": bo, "decision": "leave", "name": "Bo"}, // changed their mind
		{"t": guest, "at": ada, "decision": "maybe", "name": "Ada"},
	} {
		if code, out := roomPost(t, h.RecordConsent, c); code != http.StatusNoContent {
			t.Fatalf("consent %v: %d %v", c, code, out)
		}
	}
	if code, _ := roomPost(t, h.RecordConsent, map[string]string{"t": guest, "at": "forged.token.value"}); code != http.StatusForbidden {
		t.Errorf("a forged access token logged consent: %d", code)
	}

	rec := httptest.NewRecorder()
	h.ListRecordingConsent(rec, asAdmin(http.MethodGet, "/v1/recordings/rec-1/consent", map[string]string{"id": "rec-1"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("list consents: %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Consents []struct{ Name, Decision string } `json:"consents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	byName := map[string]string{}
	for _, c := range got.Consents {
		byName[c.Name] = c.Decision
	}
	// An unknown decision counts as continuing; the last answer is the one kept.
	if len(got.Consents) != 2 || byName["Ada"] != "continue" || byName["Bo"] != "leave" {
		t.Errorf("consents = %+v", got.Consents)
	}

	rec = httptest.NewRecorder()
	h.ListRecordingConsent(rec, asAdmin(http.MethodGet, "/x", map[string]string{"id": "no-such-recording"}))
	if rec.Code != http.StatusNotFound {
		t.Errorf("consents for an unknown recording: %d", rec.Code)
	}
}

// TestDownloadRecording_redirectsToASignedLinkNamedForTheBooker: the download is a
// short-lived presigned link with a friendly file name; a row with no object yet, or an
// instance with no storage, says so instead.
func TestDownloadRecording_redirectsToASignedLinkNamedForTheBooker(t *testing.T) {
	h, _, _ := newRoomFixture(t)
	if _, err := h.db.Exec(`INSERT INTO booking_attendees (id, booking_id, name, email, is_organizer) VALUES ('a1','b1','Zoë Booker','z@example.com',1)`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-1','b1','booking-b1','EG_1','complete','recordings/booking-b1/a.mp4','2026-12-17 15:04:05','2026-12-17T15:30:00Z')`,
		`INSERT INTO recordings (id, booking_id, room, egress_id, status, object_key, created_at, updated_at) VALUES ('rec-2','b1','booking-b1','EG_2','active','','2026-12-17 16:00:00','2026-12-17T16:00:00Z')`,
	} {
		if _, err := h.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	download := func(id string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.DownloadRecording(rec, asAdmin(http.MethodGet, "/v1/recordings/"+id+"/download", map[string]string{"id": id}))
		return rec
	}

	if rec := download("rec-1"); rec.Code != http.StatusFailedDependency {
		t.Errorf("no storage: %d, want 424", rec.Code)
	}
	t.Setenv("LITESTREAM_REPLICA_URL", "s3://recordings-bucket/db")
	t.Setenv("LITESTREAM_ACCESS_KEY_ID", "ak")
	t.Setenv("LITESTREAM_SECRET_ACCESS_KEY", "sk")

	rec := download("rec-1")
	if rec.Code != http.StatusFound {
		t.Fatalf("download: %d %s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	for _, want := range []string{"recordings-bucket", "recordings/booking-b1/a.mp4", "X-Amz-Signature=", "response-content-disposition="} {
		if !strings.Contains(loc, want) {
			t.Errorf("download link lacks %q: %s", want, loc)
		}
	}
	if rec := download("rec-2"); rec.Code != http.StatusConflict {
		t.Errorf("a recording with no object yet: %d, want 409", rec.Code)
	}
	if rec := download("no-such-recording"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown recording: %d, want 404", rec.Code)
	}
}
