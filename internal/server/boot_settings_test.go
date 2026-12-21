package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/calnode/calnode/internal/config"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
	"github.com/calnode/calnode/internal/handler"
)

// bootTestKey is a valid 32-byte hex key, so every integration initialises at boot rather
// than failing and being rebuilt lazily later. It is the counting pattern .gitleaks.toml
// already allows.
const bootTestKey = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

// call runs one handler as the API key's owner and returns the status and body.
func call(t *testing.T, h *handler.Handler, fn http.HandlerFunc, method, path, body, apiKey string) (int, map[string]any) {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Header.Set("X-API-Key", apiKey)
	rec := httptest.NewRecorder()
	h.RequireAuth(fn)(rec, r)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func bootHandler(t *testing.T, cfg *config.Config, database *db.DB) *handler.Handler {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h, drain := BuildHandler(ctx, cfg, database, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { cancel(); drain() })
	return h
}

// TestBuildHandler_bootsWithTheIntegrationsSavedInSettings: what an operator saved in
// Settings (Google sign-in, Zoom, Stripe, LiveKit, the LLM) is live again after a
// restart, before anyone opens a settings page, and the environment's Microsoft and
// metrics settings are applied alongside.
func TestBuildHandler_bootsWithTheIntegrationsSavedInSettings(t *testing.T) {
	var llmCalls atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"## Notes\nA pilot in March."}}]}`)
	}))
	defer llmSrv.Close()

	database := dbtest.Open(t)
	t.Cleanup(func() { database.Close() })
	cfg := &config.Config{BaseURL: "https://calnode.localhost", EncryptionKey: bootTestKey}

	// First boot: nothing configured. Save every integration through Settings.
	first := bootHandler(t, cfg, database)
	rec := httptest.NewRecorder()
	first.Setup(rec, httptest.NewRequest(http.MethodPost, "/v1/setup",
		strings.NewReader(`{"name":"Owner","email":"owner@example.com","timezone":"UTC"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body.String())
	}
	var setup struct {
		APIKey string `json:"api_key"`
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &setup); err != nil {
		t.Fatal(err)
	}
	key := setup.APIKey
	if code, out := call(t, first, first.ZoomStatus, http.MethodGet, "/v1/zoom/status", "", key); code != http.StatusOK || out["configured"] != false {
		t.Fatalf("zoom before configuring: %d %v", code, out)
	}
	for _, s := range []struct {
		fn   http.HandlerFunc
		path string
		body string
	}{
		{first.PatchGoogleSettings, "/v1/settings/google", `{"client_id":"google-client.apps.example","client_secret":"google-secret"}`},
		{first.PatchZoomSettings, "/v1/settings/zoom", `{"client_id":"zoom-client","client_secret":"zoom-secret"}`},
		{first.PatchStripeSettings, "/v1/settings/stripe", `{"secret_key":"sk_test_boot","publishable_key":"pk_test_boot","webhook_secret":"whsec_boot"}`},
		{first.PatchLiveKitSettings, "/v1/settings/livekit", `{"url":"wss://video.example.com","api_key":"lk-key","api_secret":"lk-secret-0123456789abcdef0123456789"}`},
		{first.PatchLLMSettings, "/v1/settings/llm", `{"enabled":true,"endpoint":"` + llmSrv.URL + `","model":"m","api_key":"llm-key"}`},
	} {
		if code, out := call(t, first, s.fn, http.MethodPatch, s.path, s.body, key); code != http.StatusOK {
			t.Fatalf("save %s: %d %v", s.path, code, out)
		}
	}

	// Restart, with Microsoft sign-in and anonymous metrics for one network set in the
	// environment (one entry unparseable, which is dropped, not fatal).
	cfg2 := *cfg
	cfg2.MicrosoftClientID = "ms-client"
	cfg2.MicrosoftClientSecret = "ms-secret"
	cfg2.MicrosoftTenant = "organizations"
	cfg2.MetricsAllowUnauthenticatedFrom = []string{"192.0.2.0/24", "not-a-network"}
	h := bootHandler(t, &cfg2, database)

	rec = httptest.NewRecorder()
	h.AuthStatus(rec, httptest.NewRequest(http.MethodGet, "/v1/auth/status", nil))
	var status struct {
		Providers []string `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(status.Providers, "google") || !slices.Contains(status.Providers, "microsoft") {
		t.Errorf("sign-in providers after restart = %v, want google and microsoft", status.Providers)
	}
	if code, out := call(t, h, h.ZoomStatus, http.MethodGet, "/v1/zoom/status", "", key); code != http.StatusOK || out["configured"] != true {
		t.Errorf("zoom after restart: %d %v", code, out)
	}

	// Stripe and LiveKit are what let an event type take a price and built-in video.
	if code, out := call(t, h, h.CreateEventType, http.MethodPost, "/v1/event-types",
		`{"slug":"boot-check","name":"Boot check","duration_minutes":30,"location_type":"livekit"}`, key); code != http.StatusCreated {
		t.Fatalf("built-in video after restart: %d %v", code, out)
	}
	patch := httptest.NewRequest(http.MethodPatch, "/v1/event-types/boot-check", strings.NewReader(`{"price_cents":1000,"currency":"usd"}`))
	patch.Header.Set("Content-Type", "application/json")
	patch.Header.Set("X-API-Key", key)
	patch.SetPathValue("slug", "boot-check")
	rec = httptest.NewRecorder()
	h.RequireAuth(h.PatchEventType)(rec, patch)
	if rec.Code != http.StatusOK {
		t.Errorf("a price after restart: %d %s", rec.Code, rec.Body.String())
	}

	// The LLM is live: regenerating a booking's notes reaches the saved model.
	var etID string
	if err := database.QueryRow(`SELECT id FROM event_types WHERE slug = 'boot-check'`).Scan(&etID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO bookings (id, event_type_id, host_id, start_at, end_at, status) VALUES ('bk-boot', '` + etID + `', '` + setup.UserID + `', '2026-12-01T15:00:00Z', '2026-12-01T15:30:00Z', 'confirmed')`,
		`INSERT INTO transcripts (id, booking_id, recording_id, room, text, status) VALUES ('tr-boot', 'bk-boot', 'rec-boot', 'booking-bk-boot', 'shall we pilot', 'complete')`,
	} {
		if _, err := database.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	notes := httptest.NewRequest(http.MethodPost, "/v1/bookings/bk-boot/notes/regenerate", nil)
	notes.Header.Set("X-API-Key", key)
	notes.SetPathValue("id", "bk-boot")
	rec = httptest.NewRecorder()
	h.RequireAuth(h.RegenerateBookingNotes)(rec, notes)
	if rec.Code != http.StatusOK || llmCalls.Load() != 1 {
		t.Errorf("notes after restart: %d %s, model calls %d", rec.Code, rec.Body.String(), llmCalls.Load())
	}

	// /metrics answers the allowed network without a token, and nobody else.
	for addr, want := range map[string]int{"192.0.2.10:4000": http.StatusOK, "198.51.100.7:4000": http.StatusNotFound} {
		r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		r.RemoteAddr = addr
		rec := httptest.NewRecorder()
		h.Metrics(rec, r)
		if rec.Code != want {
			t.Errorf("metrics from %s: %d, want %d", addr, rec.Code, want)
		}
	}
}
