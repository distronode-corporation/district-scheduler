package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/calnode/calnode/internal/handler"
)

// TestJSONRoutes_refuseAMalformedBody sends a truncated JSON body to every route that
// decodes one. Each must answer 400 with a JSON error, before any write: a 500 here
// would page someone over a client's typo, and a route that wrote first and parsed
// second would leave half a change behind.
func TestJSONRoutes_refuseAMalformedBody(t *testing.T) {
	h, _, apiKey, ownerID := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, apiKey)

	type route struct {
		name   string
		fn     func(*handler.Handler) http.HandlerFunc
		auth   bool // behind RequireAuth, sent with the owner's key
		values map[string]string
	}
	et := map[string]string{"slug": slug}
	for _, rt := range []route{
		// Signed-in routes.
		{"CreateAPIKey", func(h *handler.Handler) http.HandlerFunc { return h.CreateAPIKey }, true, nil},
		{"CreateAvailabilityRule", func(h *handler.Handler) http.HandlerFunc { return h.CreateAvailabilityRule }, true, nil},
		{"UpdateAvailabilityRule", func(h *handler.Handler) http.HandlerFunc { return h.UpdateAvailabilityRule }, true, map[string]string{"id": "rule-1"}},
		{"PatchBranding", func(h *handler.Handler) http.HandlerFunc { return h.PatchBranding }, true, nil},
		{"AdminSetPassword", func(h *handler.Handler) http.HandlerFunc { return h.AdminSetPassword }, true, map[string]string{"id": ownerID}},
		{"ChangePassword", func(h *handler.Handler) http.HandlerFunc { return h.ChangePassword }, true, nil},
		{"PatchEmailSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchEmailSettings }, true, nil},
		{"SetEventTypeHosts", func(h *handler.Handler) http.HandlerFunc { return h.SetEventTypeHosts }, true, et},
		{"CreateInvite", func(h *handler.Handler) http.HandlerFunc { return h.CreateInvite }, true, nil},
		{"PatchLLMSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchLLMSettings }, true, nil},
		{"PatchNotetakerSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchNotetakerSettings }, true, nil},
		{"CreateQuestion", func(h *handler.Handler) http.HandlerFunc { return h.CreateQuestion }, true, et},
		{"UpdateQuestion", func(h *handler.Handler) http.HandlerFunc { return h.UpdateQuestion }, true, map[string]string{"slug": slug, "id": "q-1"}},
		{"SetUserRole", func(h *handler.Handler) http.HandlerFunc { return h.SetUserRole }, true, map[string]string{"id": ownerID}},
		{"RevokeAllSessions", func(h *handler.Handler) http.HandlerFunc { return h.RevokeAllSessions }, true, nil},
		{"PatchStorageSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchStorageSettings }, true, nil},
		{"CreateTeam", func(h *handler.Handler) http.HandlerFunc { return h.CreateTeam }, true, nil},
		{"PatchTeam", func(h *handler.Handler) http.HandlerFunc { return h.PatchTeam }, true, map[string]string{"id": "team-1"}},
		{"SendTestEmail", func(h *handler.Handler) http.HandlerFunc { return h.SendTestEmail }, true, nil},
		{"PatchTrackingSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchTrackingSettings }, true, nil},
		{"CreateWebhook", func(h *handler.Handler) http.HandlerFunc { return h.CreateWebhook }, true, nil},
		{"PatchWebhook", func(h *handler.Handler) http.HandlerFunc { return h.PatchWebhook }, true, map[string]string{"id": "wh-1"}},
		// Public routes: the booking page, sign-in and recovery, invitations, OAuth.
		{"CreateBooking", func(h *handler.Handler) http.HandlerFunc { return h.CreateBooking }, false, et},
		{"BookingAssistant", func(h *handler.Handler) http.HandlerFunc { return h.BookingAssistant }, false, et},
		{"LoginEmail", func(h *handler.Handler) http.HandlerFunc { return h.LoginEmail }, false, nil},
		{"RequestMagicLink", func(h *handler.Handler) http.HandlerFunc { return h.RequestMagicLink }, false, nil},
		{"RequestPasswordReset", func(h *handler.Handler) http.HandlerFunc { return h.RequestPasswordReset }, false, nil},
		{"ResetPassword", func(h *handler.Handler) http.HandlerFunc { return h.ResetPassword }, false, nil},
		{"Claim", func(h *handler.Handler) http.HandlerFunc { return h.Claim }, false, nil},
		{"ClaimInvite", func(h *handler.Handler) http.HandlerFunc { return h.ClaimInvite }, false, nil},
		{"RegisterOAuthClient", func(h *handler.Handler) http.HandlerFunc { return h.RegisterOAuthClient }, false, nil},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/json-route", strings.NewReader(`{"name": "trunc`))
		req.Header.Set("Content-Type", "application/json")
		if rt.auth {
			req.Header.Set("X-API-Key", apiKey)
		}
		for k, v := range rt.values {
			req.SetPathValue(k, v)
		}
		w := httptest.NewRecorder()
		fn := rt.fn(h)
		if rt.auth {
			fn = h.RequireAuth(fn)
		}
		fn(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 — %s", rt.name, w.Code, w.Body.String())
			continue
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["error"] == nil {
			t.Errorf("%s: the 400 is not a JSON error: %q", rt.name, w.Body.String())
		}
	}
}
