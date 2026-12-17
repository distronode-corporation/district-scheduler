package handler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/calnode/calnode/internal/handler"
)

// TestRoutes_unknownIDIs404 addresses each route at a row that does not exist, with an
// otherwise valid request. The answer must be 404: a 500 reads as an outage, and a 200
// or 204 would mean the route acted on something other than what it was asked about.
func TestRoutes_unknownIDIs404(t *testing.T) {
	h, _, apiKey, ownerID := setupWorkspaceWithDB(t)
	slug, _ := seedEventTypeHTTP(t, h, apiKey)

	type route struct {
		name   string
		fn     func(*handler.Handler) http.HandlerFunc
		auth   bool
		method string
		body   string
		values map[string]string
	}
	const future = "2099-03-02T15:00:00Z"
	for _, rt := range []route{
		{"DeleteAPIKey", func(h *handler.Handler) http.HandlerFunc { return h.DeleteAPIKey }, true, http.MethodDelete, "", map[string]string{"id": "no-such-key"}},
		{"DeleteEventType", func(h *handler.Handler) http.HandlerFunc { return h.DeleteEventType }, true, http.MethodDelete, "", map[string]string{"slug": "no-such-type"}},
		{"AdminSetPassword", func(h *handler.Handler) http.HandlerFunc { return h.AdminSetPassword }, true, http.MethodPost, `{"password":"a-long-new-password"}`, map[string]string{"id": "no-such-user"}},
		{"SetUserRole", func(h *handler.Handler) http.HandlerFunc { return h.SetUserRole }, true, http.MethodPost, `{"role":"admin"}`, map[string]string{"id": "no-such-user"}},
		{"ListQuestionsAdmin", func(h *handler.Handler) http.HandlerFunc { return h.ListQuestionsAdmin }, true, http.MethodGet, "", map[string]string{"slug": "no-such-type"}},
		{"GetBookingAnswers", func(h *handler.Handler) http.HandlerFunc { return h.GetBookingAnswers }, true, http.MethodGet, "", map[string]string{"id": "no-such-booking"}},
		{"ReassignBooking", func(h *handler.Handler) http.HandlerFunc { return h.ReassignBooking }, true, http.MethodPost, `{"host_id":"` + ownerID + `"}`, map[string]string{"id": "no-such-booking"}},
		{"RescheduleBooking", func(h *handler.Handler) http.HandlerFunc { return h.RescheduleBooking }, true, http.MethodPost, `{"start_at":"` + future + `"}`, map[string]string{"id": "no-such-booking"}},
		{"CancelBooking", func(h *handler.Handler) http.HandlerFunc { return h.CancelBooking }, true, http.MethodPost, `{}`, map[string]string{"id": "no-such-booking"}},
		{"PatchTeam", func(h *handler.Handler) http.HandlerFunc { return h.PatchTeam }, true, http.MethodPatch, `{"name":"Renamed"}`, map[string]string{"id": "no-such-team"}},
		{"AddTeamMember", func(h *handler.Handler) http.HandlerFunc { return h.AddTeamMember }, true, http.MethodPost, `{"user_id":"x"}`, map[string]string{"id": "no-such-team"}},
		{"UpdateTeamMember", func(h *handler.Handler) http.HandlerFunc { return h.UpdateTeamMember }, true, http.MethodPatch, `{"routing_priority":1}`, map[string]string{"id": "no-such-team", "userID": "no-such-user"}},
		{"CreateBooking", func(h *handler.Handler) http.HandlerFunc { return h.CreateBooking }, false, http.MethodPost,
			`{"event_type_slug":"no-such-type","start_at":"` + future + `","name":"Booker","email":"booker@example.com"}`, map[string]string{"slug": "no-such-type"}},
	} {
		req := authReq(rt.method, "/v1/unknown", rt.body, apiKey)
		if !rt.auth {
			req.Header.Del("X-API-Key")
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
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404 — %s", rt.name, w.Code, w.Body.String())
		}
	}

	// The event type that does exist is still there: none of the above touched it.
	getET(t, h, apiKey, slug)
}
