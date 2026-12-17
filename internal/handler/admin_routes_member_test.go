package handler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/calnode/calnode/internal/handler"
)

// TestAdminRoutes_refuseAMember sends a member's API key to every admin-only route.
// Each must answer 403 before reading the body or touching a row: a member who could
// read a stored credential, change the payment keys or archive a colleague would hold
// the admin role in all but name. The bodies are valid requests, so a missing check
// shows up as a 200 or 4xx other than 403, not as a parse error that hides it.
func TestAdminRoutes_refuseAMember(t *testing.T) {
	h, database, _, ownerID := setupWorkspaceWithDB(t)
	_, memberKey := addMember(t, database, "Member")

	type route struct {
		name   string
		fn     func(*handler.Handler) http.HandlerFunc
		method string
		body   string
		values map[string]string
	}
	user := map[string]string{"id": ownerID}
	team := map[string]string{"id": "team-1", "userID": ownerID}
	rec := map[string]string{"id": "rec-1"}
	for _, rt := range []route{
		{"ArchiveUser", func(h *handler.Handler) http.HandlerFunc { return h.ArchiveUser }, http.MethodPost, `{}`, user},
		{"RestoreUser", func(h *handler.Handler) http.HandlerFunc { return h.RestoreUser }, http.MethodPost, `{}`, user},
		{"GetBranding", func(h *handler.Handler) http.HandlerFunc { return h.GetBranding }, http.MethodGet, "", nil},
		{"PatchBranding", func(h *handler.Handler) http.HandlerFunc { return h.PatchBranding }, http.MethodPatch, `{}`, nil},
		{"UploadBrandingLogo", func(h *handler.Handler) http.HandlerFunc { return h.UploadBrandingLogo }, http.MethodPost, "", nil},
		{"DeleteBrandingLogo", func(h *handler.Handler) http.HandlerFunc { return h.DeleteBrandingLogo }, http.MethodDelete, "", nil},
		{"UploadBrandingBanner", func(h *handler.Handler) http.HandlerFunc { return h.UploadBrandingBanner }, http.MethodPost, "", nil},
		{"DeleteBrandingBanner", func(h *handler.Handler) http.HandlerFunc { return h.DeleteBrandingBanner }, http.MethodDelete, "", nil},
		{"AdminSetPassword", func(h *handler.Handler) http.HandlerFunc { return h.AdminSetPassword }, http.MethodPost, `{"password":"a-long-new-password"}`, user},
		{"ListInvites", func(h *handler.Handler) http.HandlerFunc { return h.ListInvites }, http.MethodGet, "", nil},
		{"ResendInvite", func(h *handler.Handler) http.HandlerFunc { return h.ResendInvite }, http.MethodPost, "", map[string]string{"id": "inv-1"}},
		{"RevokeInvite", func(h *handler.Handler) http.HandlerFunc { return h.RevokeInvite }, http.MethodDelete, "", map[string]string{"id": "inv-1"}},
		{"ListRecordings", func(h *handler.Handler) http.HandlerFunc { return h.ListRecordings }, http.MethodGet, "", nil},
		{"DownloadRecording", func(h *handler.Handler) http.HandlerFunc { return h.DownloadRecording }, http.MethodGet, "", rec},
		{"DeleteRecording", func(h *handler.Handler) http.HandlerFunc { return h.DeleteRecording }, http.MethodDelete, "", rec},
		{"DeleteAllRecordings", func(h *handler.Handler) http.HandlerFunc { return h.DeleteAllRecordings }, http.MethodDelete, "", nil},
		{"ListRecordingConsent", func(h *handler.Handler) http.HandlerFunc { return h.ListRecordingConsent }, http.MethodGet, "", rec},
		{"GetLiveKitSettings", func(h *handler.Handler) http.HandlerFunc { return h.GetLiveKitSettings }, http.MethodGet, "", nil},
		{"PatchLiveKitSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchLiveKitSettings }, http.MethodPatch, `{"url":""}`, nil},
		{"GetLLMSettings", func(h *handler.Handler) http.HandlerFunc { return h.GetLLMSettings }, http.MethodGet, "", nil},
		{"PatchLLMSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchLLMSettings }, http.MethodPatch, `{}`, nil},
		{"TestLLMSettings", func(h *handler.Handler) http.HandlerFunc { return h.TestLLMSettings }, http.MethodPost, `{}`, nil},
		{"GetNotetakerSettings", func(h *handler.Handler) http.HandlerFunc { return h.GetNotetakerSettings }, http.MethodGet, "", nil},
		{"PatchNotetakerSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchNotetakerSettings }, http.MethodPatch, `{}`, nil},
		{"ListUserUpcomingBookings", func(h *handler.Handler) http.HandlerFunc { return h.ListUserUpcomingBookings }, http.MethodGet, "", user},
		{"ReassignBooking", func(h *handler.Handler) http.HandlerFunc { return h.ReassignBooking }, http.MethodPost, `{"new_host_id":"x"}`, map[string]string{"id": "b-1"}},
		{"SetupRSVPWebhook", func(h *handler.Handler) http.HandlerFunc { return h.SetupRSVPWebhook }, http.MethodPost, `{}`, nil},
		{"GetStorageSettings", func(h *handler.Handler) http.HandlerFunc { return h.GetStorageSettings }, http.MethodGet, "", nil},
		{"PatchStorageSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchStorageSettings }, http.MethodPatch, `{}`, nil},
		{"GetStripeSettings", func(h *handler.Handler) http.HandlerFunc { return h.GetStripeSettings }, http.MethodGet, "", nil},
		{"PatchStripeSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchStripeSettings }, http.MethodPatch, `{"clear":true}`, nil},
		{"ListTeams", func(h *handler.Handler) http.HandlerFunc { return h.ListTeams }, http.MethodGet, "", nil},
		{"GetTeam", func(h *handler.Handler) http.HandlerFunc { return h.GetTeam }, http.MethodGet, "", team},
		{"PatchTeam", func(h *handler.Handler) http.HandlerFunc { return h.PatchTeam }, http.MethodPatch, `{"name":"X"}`, team},
		{"DeleteTeam", func(h *handler.Handler) http.HandlerFunc { return h.DeleteTeam }, http.MethodDelete, "", team},
		{"AddTeamMember", func(h *handler.Handler) http.HandlerFunc { return h.AddTeamMember }, http.MethodPost, `{"user_id":"x"}`, team},
		{"UpdateTeamMember", func(h *handler.Handler) http.HandlerFunc { return h.UpdateTeamMember }, http.MethodPatch, `{}`, team},
		{"RemoveTeamMember", func(h *handler.Handler) http.HandlerFunc { return h.RemoveTeamMember }, http.MethodDelete, "", team},
		{"GetTrackingSettings", func(h *handler.Handler) http.HandlerFunc { return h.GetTrackingSettings }, http.MethodGet, "", nil},
		{"PatchTrackingSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchTrackingSettings }, http.MethodPatch, `{}`, nil},
		{"GetZoomSettings", func(h *handler.Handler) http.HandlerFunc { return h.GetZoomSettings }, http.MethodGet, "", nil},
		{"PatchZoomSettings", func(h *handler.Handler) http.HandlerFunc { return h.PatchZoomSettings }, http.MethodPatch, `{"client_id":""}`, nil},
	} {
		req := authReq(rt.method, "/v1/admin-route", rt.body, memberKey)
		for k, v := range rt.values {
			req.SetPathValue(k, v)
		}
		w := httptest.NewRecorder()
		h.RequireAuth(rt.fn(h))(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s as a member: status %d, want 403 — %s", rt.name, w.Code, w.Body.String())
		}
	}
}
