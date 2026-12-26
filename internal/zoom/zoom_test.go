package zoom

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
	"github.com/calnode/calnode/internal/secret"
)

const testKeyHex = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"

func newTestDB(t *testing.T) *db.DB {
	t.Helper()
	database := dbtest.Open(t)
	t.Cleanup(func() { database.Close() })
	return database
}

func newTestClient(t *testing.T) *Client {
	t.Helper()
	c, err := New(newTestDB(t), "client-id", "client-secret", "http://localhost/callback", testKeyHex)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func seedUser(t *testing.T, database *db.DB, userID string) {
	t.Helper()
	_, err := database.ExecContext(context.Background(), `
		INSERT INTO users (id, email, name, iana_timezone, is_admin, created_at)
		VALUES (?, ?, 'Test Host', 'UTC', 0, '2026-01-01T00:00:00Z')`,
		userID, userID+"@test.example")
	if err != nil {
		t.Fatalf("seedUser(%q): %v", userID, err)
	}
}

// connectZoom inserts a non-expired Zoom token row for userID.
func connectZoom(t *testing.T, database *db.DB, userID, accessToken string) {
	t.Helper()
	key, _ := secret.ParseKey(testKeyHex)
	enc, err := secret.Encrypt(key, accessToken)
	if err != nil {
		t.Fatalf("encrypt token: %v", err)
	}
	_, err = database.ExecContext(context.Background(), `
		INSERT INTO zoom_connections (user_id, access_token_enc, refresh_token_enc, expiry_at, created_at)
		VALUES (?, ?, '', ?, ?)`,
		userID, enc,
		time.Now().Add(time.Hour).Format(time.RFC3339),
		time.Now().Format(time.RFC3339))
	if err != nil {
		t.Fatalf("connectZoom: %v", err)
	}
}

func TestCreateMeeting(t *testing.T) {
	var gotMethod, gotPath, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":83746522,"join_url":"https://zoom.us/j/83746522"}`)
	}))
	defer srv.Close()

	c := newTestClient(t)
	c.apiBase = srv.URL
	seedUser(t, c.db, "host-1")
	connectZoom(t, c.db, "host-1", "access-tok")

	join, mid, err := c.CreateMeeting(context.Background(), "host-1", MeetingParams{
		Topic:           "Intro with Alex",
		Start:           time.Date(2026, 6, 25, 21, 0, 0, 0, time.UTC),
		DurationMinutes: 30,
		Timezone:        "Pacific/Auckland",
	})
	if err != nil {
		t.Fatalf("CreateMeeting: %v", err)
	}
	if join != "https://zoom.us/j/83746522" {
		t.Errorf("join_url = %q", join)
	}
	if mid != "83746522" { // numeric id stringified
		t.Errorf("meeting id = %q; want 83746522", mid)
	}
	if gotMethod != http.MethodPost || gotPath != "/users/me/meetings" {
		t.Errorf("request = %s %s; want POST /users/me/meetings", gotMethod, gotPath)
	}
	if gotAuth != "Bearer access-tok" {
		t.Errorf("auth = %q; want Bearer access-tok", gotAuth)
	}
	if gotBody["start_time"] != "2026-06-25T21:00:00Z" {
		t.Errorf("start_time = %v; want 2026-06-25T21:00:00Z", gotBody["start_time"])
	}
	if d, _ := gotBody["duration"].(float64); d != 30 {
		t.Errorf("duration = %v; want 30", gotBody["duration"])
	}
}

func TestCreateMeeting_notConnected(t *testing.T) {
	c := newTestClient(t)
	seedUser(t, c.db, "host-2")
	if _, _, err := c.CreateMeeting(context.Background(), "host-2", MeetingParams{Topic: "x", DurationMinutes: 30}); err == nil {
		t.Error("expected an error when the host has no Zoom connection")
	}
}

func TestMeetingNotFound_isNotTakenForDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound) // already gone
	}))
	defer srv.Close()
	c := newTestClient(t)
	c.apiBase = srv.URL
	seedUser(t, c.db, "host-3")
	connectZoom(t, c.db, "host-3", "tok")
	if err := c.DeleteMeeting(context.Background(), "host-3", "999"); !errors.Is(err, ErrMeetingNotFound) {
		t.Errorf("DeleteMeeting: %v; want ErrMeetingNotFound", err)
	}
	if err := c.UpdateMeeting(context.Background(), "host-3", "999", time.Now(), 30, ""); !errors.Is(err, ErrMeetingNotFound) {
		t.Errorf("UpdateMeeting: %v; want ErrMeetingNotFound", err)
	}
}

// Connecting is a new connection each time, because it can be another Zoom account. Renewing a
// token is not.
func TestConnection_isNewOnlyWhenTheUserConnects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"a","refresh_token":"r","token_type":"bearer","expires_in":3600}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	ctx := context.Background()
	c := newTestClient(t)
	c.apiBase = srv.URL
	c.config.Endpoint.TokenURL = srv.URL + "/token"
	seedUser(t, c.db, "host")
	since := func() string {
		t.Helper()
		at, connected, err := c.Connection(ctx, "host")
		if err != nil || !connected {
			t.Fatalf("Connection = %q, %v, %v", at, connected, err)
		}
		return at
	}
	if at, connected, err := c.Connection(ctx, "host"); at != "" || connected || err != nil {
		t.Errorf("before connecting: %q, %v, %v; want none", at, connected, err)
	}
	if err := c.Exchange(ctx, "host", "code"); err != nil {
		t.Fatal(err)
	}
	first := since()

	if _, err := c.db.Exec(`UPDATE zoom_connections SET expiry_at = '2020-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteMeeting(ctx, "host", "1"); err != nil {
		t.Fatal(err)
	}
	var expiry string
	if err := c.db.QueryRow(`SELECT expiry_at FROM zoom_connections`).Scan(&expiry); err != nil || expiry < "2021" {
		t.Fatalf("the token was not renewed: %q, %v", expiry, err)
	}
	if at := since(); at != first {
		t.Errorf("after a renewal: %q; want %q", at, first)
	}
	if err := c.Exchange(ctx, "host", "code"); err != nil {
		t.Fatal(err)
	}
	if at := since(); at == first {
		t.Error("connecting again kept the time of the first connection")
	}
}
