package livekit

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// twirpCall is one request the fake LiveKit server received.
type twirpCall struct {
	path   string
	claims accessClaims
	body   map[string]any
}

// fakeTwirp serves LiveKit's Twirp endpoints: it checks the admin bearer token against
// the client's secret, records each call, and answers with replies[path] (or 200 {}).
func fakeTwirp(t *testing.T, replies map[string]string, status map[string]int) (*Client, func() []twirpCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []twirpCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, err := adminClaims(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "topsecret")
		if err != nil || r.Header.Get("Content-Type") != "application/json" || r.Method != http.MethodPost {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		calls = append(calls, twirpCall{path: r.URL.Path, claims: *claims, body: body})
		mu.Unlock()
		if s, ok := status[r.URL.Path]; ok {
			w.WriteHeader(s)
		}
		if rep, ok := replies[r.URL.Path]; ok {
			_, _ = io.WriteString(w, rep)
			return
		}
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(srv.Close)
	var key [32]byte
	// An http:// server URL normalises to ws:// and back to http:// for the API.
	c := New(srv.URL, "APIabc", "topsecret", key, "workspace-a")
	return c, func() []twirpCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]twirpCall(nil), calls...)
	}
}

// adminClaims checks an admin JWT's HS256 signature against secret, as LiveKit does,
// and returns its claims.
func adminClaims(tok, secret string) (*accessClaims, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal([]byte(parts[2]), []byte(base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))) {
		return nil, errors.New("bad signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var c accessClaims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if c.Iss != "APIabc" || time.Now().Unix() > c.Exp {
		return nil, errors.New("wrong issuer or expired")
	}
	return &c, nil
}

func TestAdminCalls_sendTheRightGrantAndBody(t *testing.T) {
	const (
		room   = "/twirp/livekit.RoomService/"
		egress = "/twirp/livekit.Egress/"
	)
	c, calls := fakeTwirp(t, map[string]string{
		room + "ListParticipants":           `{"participants":[{"identity":"host-1","metadata":"host"},{"identity":"guest-2"}]}`,
		room + "ListRooms":                  `{"rooms":[{"metadata":"{\"recording\":true}"}]}`,
		egress + "StartRoomCompositeEgress": `{"egress_id":"EG_123"}`,
	}, nil)
	ctx := context.Background()

	ps, err := c.ListParticipants(ctx, "r1")
	if err != nil || len(ps) != 2 || ps[0] != (Participant{"host-1", "host"}) || ps[1].Identity != "guest-2" {
		t.Errorf("ListParticipants = %+v, %v", ps, err)
	}
	if md, err := c.RoomMetadata(ctx, "r1"); err != nil || md != `{"recording":true}` {
		t.Errorf("RoomMetadata = %q, %v", md, err)
	}
	if err := c.DeleteRoom(ctx, "r1"); err != nil {
		t.Errorf("DeleteRoom: %v", err)
	}
	if err := c.SetParticipantRole(ctx, "r1", "guest-2", "host"); err != nil {
		t.Errorf("SetParticipantRole: %v", err)
	}
	if err := c.UpdateRoomMetadata(ctx, "r1", "{}"); err != nil {
		t.Errorf("UpdateRoomMetadata: %v", err)
	}
	if err := c.SetParticipantSources(ctx, "r1", "guest-2", []string{"camera"}); err != nil {
		t.Errorf("SetParticipantSources: %v", err)
	}
	if err := c.SetParticipantSources(ctx, "r1", "guest-2", nil); err != nil {
		t.Errorf("SetParticipantSources(nil): %v", err)
	}
	id, err := c.StartRoomCompositeEgress(ctx, "r1", "recordings/r1.mp4",
		S3Config{AccessKey: "ak", Secret: "sk", Region: "auto", Endpoint: "https://s3.example.com", Bucket: "b"})
	if err != nil || id != "EG_123" {
		t.Errorf("StartRoomCompositeEgress = %q, %v", id, err)
	}
	if _, err := c.StartRoomCompositeEgress(ctx, "r1", "recordings/r2.mp4", S3Config{Bucket: "b"}); err != nil {
		t.Errorf("StartRoomCompositeEgress (AWS): %v", err)
	}
	if err := c.StopEgress(ctx, "EG_123"); err != nil {
		t.Errorf("StopEgress: %v", err)
	}

	got := calls()
	if len(got) != 10 {
		t.Fatalf("%d calls reached the server, want 10", len(got))
	}
	// Room-scoped calls carry roomAdmin for that room only; deleting needs roomCreate
	// and recording needs roomRecord. A wider grant than the call needs is a token that
	// can do more than it should if it leaks.
	for _, c := range got {
		v := c.claims.Video
		switch c.path {
		case room + "ListParticipants", room + "UpdateParticipant", room + "UpdateRoomMetadata":
			if !v.RoomAdmin || v.Room != "r1" || v.RoomCreate || v.RoomRecord {
				t.Errorf("%s grant = %+v", c.path, v)
			}
		case room + "DeleteRoom":
			if !v.RoomCreate || v.RoomAdmin {
				t.Errorf("%s grant = %+v", c.path, v)
			}
		case room + "ListRooms":
			if !v.RoomList || v.RoomAdmin {
				t.Errorf("%s grant = %+v", c.path, v)
			}
		case egress + "StartRoomCompositeEgress", egress + "StopEgress":
			if !v.RoomRecord || v.RoomAdmin || v.RoomCreate {
				t.Errorf("%s grant = %+v", c.path, v)
			}
		default:
			t.Errorf("unexpected call %s", c.path)
		}
	}
	// A non-AWS bucket needs its endpoint and path-style addressing; AWS needs neither.
	s3 := func(i int) map[string]any {
		fo := got[i].body["file_outputs"].([]any)[0].(map[string]any)
		return fo["s3"].(map[string]any)
	}
	if s := s3(7); s["endpoint"] != "https://s3.example.com" || s["force_path_style"] != true || s["region"] != "auto" {
		t.Errorf("custom endpoint egress s3 = %v", s)
	}
	if s := s3(8); s["endpoint"] != nil || s["force_path_style"] != nil || s["region"] != nil {
		t.Errorf("AWS egress s3 = %v", s)
	}
	// nil sources restores everything, so the restriction key must be absent.
	if perm := got[6].body["permission"].(map[string]any); perm["canPublishSources"] != nil {
		t.Errorf("restoring sources still restricts them: %v", perm)
	}
	if perm := got[5].body["permission"].(map[string]any); perm["canPublishSources"] == nil {
		t.Errorf("restricting sources sent no restriction: %v", perm)
	}
}

func TestAdminCalls_errors(t *testing.T) {
	c, _ := fakeTwirp(t,
		map[string]string{"/twirp/livekit.RoomService/ListRooms": `{"rooms":[]}`,
			"/twirp/livekit.RoomService/DeleteRoom": "room not found\n"},
		map[string]int{"/twirp/livekit.RoomService/DeleteRoom": http.StatusNotFound})
	ctx := context.Background()

	// The server's message is carried in the error.
	if err := c.DeleteRoom(ctx, "gone"); err == nil || !strings.Contains(err.Error(), "status 404: room not found") {
		t.Errorf("DeleteRoom on a 404 = %v", err)
	}
	// No room yet is an empty answer, not an error.
	if md, err := c.RoomMetadata(ctx, "new"); err != nil || md != "" {
		t.Errorf("RoomMetadata(no room) = %q, %v", md, err)
	}

	unconfigured := New("wss://lk.example.com", "", "", [32]byte{}, "workspace-a")
	if _, err := unconfigured.ListParticipants(ctx, "r"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("an unconfigured client called out: %v", err)
	}
	if _, err := unconfigured.RoomMetadata(ctx, "r"); err == nil {
		t.Error("RoomMetadata on an unconfigured client returned no error")
	}
	if _, err := unconfigured.StartRoomCompositeEgress(ctx, "r", "f", S3Config{}); err == nil {
		t.Error("StartRoomCompositeEgress on an unconfigured client returned no error")
	}

	// A server that is not there is an error, not a hang.
	down := New("http://127.0.0.1:1", "APIabc", "topsecret", [32]byte{}, "workspace-a")
	if err := down.StopEgress(ctx, "EG_1"); err == nil {
		t.Error("StopEgress against a closed port returned no error")
	}
	// A URL that cannot form a request is reported.
	bad := New("http://bad host", "APIabc", "topsecret", [32]byte{}, "workspace-a")
	if err := bad.StopEgress(ctx, "EG_1"); err == nil {
		t.Error("StopEgress with an unparseable URL returned no error")
	}
}
