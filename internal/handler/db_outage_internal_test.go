package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/calnode/calnode/internal/dbtest"
)

// TestDatabaseOutage_answersAGenericErrorAndLeaksNothing: when the database goes away,
// the admin routes (as a signed-in owner) and the public routes that must read before
// they answer give a 5xx JSON error: never a 2xx built from nothing and never the
// driver's own message, which can name tables, columns and query text.
//
// Not listed: the tracking and branding settings fall back to their defaults when they
// cannot be read (the public pages use the same loaders), the storage settings are
// mostly the environment's, the calendar status has no calendar service to ask here,
// and webhook deliveries report an unreadable webhook as not found. Public routes that
// answer an unreadable row as "not found" or "invalid email or password" (the booking
// form, an invite, the password sign-in) are left out for the same reason.
func TestDatabaseOutage_answersAGenericErrorAndLeaksNothing(t *testing.T) {
	database := dbtest.Open(t)
	h := New(database, slog.New(slog.DiscardHandler))
	h.SetEncKey("database-outage-test-encryption-key-0123")
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	owner := AuthUser{ID: "u-owner", IsAdmin: true, IsOwner: true}

	type route struct {
		name   string
		fn     http.HandlerFunc
		method string
		vals   map[string]string
		body   string
	}
	tok := map[string]string{"token": "an-invite-token"}
	id := map[string]string{"id": "x1"}
	slug := map[string]string{"slug": "intro"}
	signedIn := []route{
		{"ListUsers", h.ListUsers, "GET", nil, ""},
		{"ListInvites", h.ListInvites, "GET", nil, ""},
		{"RevokeInvite", h.RevokeInvite, "DELETE", id, ""},
		{"DeleteUser", h.DeleteUser, "DELETE", id, ""},
		{"SetUserRole", h.SetUserRole, "PATCH", id, `{"role":"admin"}`},
		{"TransferOwnership", h.TransferOwnership, "POST", id, ""},
		{"ArchiveUser", h.ArchiveUser, "POST", id, ""},
		{"RestoreUser", h.RestoreUser, "POST", id, ""},
		{"ListUserUpcomingBookings", h.ListUserUpcomingBookings, "GET", id, ""},
		{"CreateTeam", h.CreateTeam, "POST", nil, `{"name":"Sales","slug":"sales"}`},
		{"ListTeams", h.ListTeams, "GET", nil, ""},
		{"GetTeam", h.GetTeam, "GET", id, ""},
		{"PatchTeam", h.PatchTeam, "PATCH", id, `{"name":"Renamed"}`},
		{"DeleteTeam", h.DeleteTeam, "DELETE", id, ""},
		{"AddTeamMember", h.AddTeamMember, "POST", id, `{"user_id":"u2"}`},
		{"GetMe", h.GetMe, "GET", nil, ""},
		{"PatchMe", h.PatchMe, "PATCH", nil, `{"name":"New Name"}`},
		{"GetNotetakerSettings", h.GetNotetakerSettings, "GET", nil, ""},
		{"GetBookingNotes", h.GetBookingNotes, "GET", id, ""},
		{"GetBookingTranscript", h.GetBookingTranscript, "GET", id, ""},
		{"GetLLMSettings", h.GetLLMSettings, "GET", nil, ""},
		{"CreateEventType", h.CreateEventType, "POST", nil, `{"slug":"intro","name":"Intro","duration_minutes":30}`},
		{"ListEventTypes", h.ListEventTypes, "GET", nil, ""},
		{"GetEventType", h.GetEventType, "GET", slug, ""},
		{"PatchEventType", h.PatchEventType, "PATCH", slug, `{"name":"Renamed"}`},
		{"DeleteEventType", h.DeleteEventType, "DELETE", slug, ""},
		{"DuplicateEventType", h.DuplicateEventType, "POST", slug, ""},
		{"ListEventTypeHosts", h.ListEventTypeHosts, "GET", slug, ""},
		{"SetEventTypeHosts", h.SetEventTypeHosts, "PUT", slug, `{"hosts":[{"user_id":"u-owner"}]}`},
		{"CreateAvailabilityRule", h.CreateAvailabilityRule, "POST", nil, `{"day_of_week":1,"start_time":"09:00","end_time":"17:00"}`},
		{"ListAvailabilityRules", h.ListAvailabilityRules, "GET", nil, ""},
		{"UpdateAvailabilityRule", h.UpdateAvailabilityRule, "PATCH", id, `{"start_time":"10:00"}`},
		{"DeleteAvailabilityRule", h.DeleteAvailabilityRule, "DELETE", id, ""},
		{"CreateAvailabilityOverride", h.CreateAvailabilityOverride, "POST", nil, `{"date":"2027-01-04","is_available":false}`},
		{"ListAvailabilityOverrides", h.ListAvailabilityOverrides, "GET", nil, ""},
		{"DeleteAvailabilityOverride", h.DeleteAvailabilityOverride, "DELETE", id, ""},
		{"ListQuestionsAdmin", h.ListQuestionsAdmin, "GET", slug, ""},
		{"CreateQuestion", h.CreateQuestion, "POST", slug, `{"label":"Company","type":"text"}`},
		{"UpdateQuestion", h.UpdateQuestion, "PATCH", map[string]string{"slug": "intro", "id": "q1"}, `{"label":"Team"}`},
		{"DeleteQuestion", h.DeleteQuestion, "DELETE", map[string]string{"slug": "intro", "id": "q1"}, ""},
		{"GetBooking", h.GetBooking, "GET", id, ""},
		{"ListBookings", h.ListBookings, "GET", nil, ""},
		{"CancelBooking", h.CancelBooking, "POST", id, `{"reason":"x"}`},
		{"RescheduleBooking", h.RescheduleBooking, "PATCH", id, `{"start_at":"2027-01-04T10:00:00Z"}`},
		{"ReassignBooking", h.ReassignBooking, "POST", id, `{"host_id":"u2"}`},
		{"GetBookingAnswers", h.GetBookingAnswers, "GET", id, ""},
		{"ListRecordings", h.ListRecordings, "GET", nil, ""},
		{"DeleteAllRecordings", h.DeleteAllRecordings, "DELETE", nil, ""},
		{"ListRecordingConsent", h.ListRecordingConsent, "GET", id, ""},
		{"DeleteRecording", h.DeleteRecording, "DELETE", id, ""},
		{"CreateWebhook", h.CreateWebhook, "POST", nil, `{"url":"https://hooks.example.com/in","events":["booking.created"]}`},
		{"ListWebhooks", h.ListWebhooks, "GET", nil, ""},
		{"PatchWebhook", h.PatchWebhook, "PATCH", id, `{"active":false}`},
		{"DeleteWebhook", h.DeleteWebhook, "DELETE", id, ""},
		{"ListAPIKeys", h.ListAPIKeys, "GET", nil, ""},
		{"CreateAPIKey", h.CreateAPIKey, "POST", nil, `{"name":"ci"}`},
		{"DeleteAPIKey", h.DeleteAPIKey, "DELETE", id, ""},
		{"ListOAuthConnections", h.ListOAuthConnections, "GET", nil, ""},
		{"RevokeOAuthConnection", h.RevokeOAuthConnection, "DELETE", id, ""},
		{"RevokeAllSessions", h.RevokeAllSessions, "POST", nil, ""},
		{"GetEmailSettings", h.GetEmailSettings, "GET", nil, ""},
		{"PatchEmailSettings", h.PatchEmailSettings, "PATCH", nil, `{"email_from":"bookings@example.com"}`},
		{"GetGoogleSettings", h.GetGoogleSettings, "GET", nil, ""},
		{"PatchGoogleSettings", h.PatchGoogleSettings, "PATCH", nil, `{"client_id":"id","client_secret":"secret"}`},
		{"GetZoomSettings", h.GetZoomSettings, "GET", nil, ""},
		{"PatchZoomSettings", h.PatchZoomSettings, "PATCH", nil, `{"client_id":"id","client_secret":"secret"}`},
		{"GetStripeSettings", h.GetStripeSettings, "GET", nil, ""},
		{"PatchStripeSettings", h.PatchStripeSettings, "PATCH", nil, `{"secret_key":"sk_test_x"}`},
		{"GetLiveKitSettings", h.GetLiveKitSettings, "GET", nil, ""},
		{"PatchLiveKitSettings", h.PatchLiveKitSettings, "PATCH", nil, `{"url":"wss://v.example.com","api_key":"k","api_secret":"s"}`},
		{"PatchLLMSettings", h.PatchLLMSettings, "PATCH", nil, `{"enabled":true,"endpoint":"https://llm.example.com","model":"m"}`},
		{"PatchNotetakerSettings", h.PatchNotetakerSettings, "PATCH", nil, `{"enabled":true}`},
		{"PatchTrackingSettings", h.PatchTrackingSettings, "PATCH", nil, `{"datalayer_enabled":true}`},
		{"PatchBranding", h.PatchBranding, "PATCH", nil, `{"business_name":"Acme"}`},
		{"DeleteBrandingLogo", h.DeleteBrandingLogo, "DELETE", nil, ""},
		{"SetCalendarDestination", h.SetCalendarDestination, "POST", id, ""},
		{"GetConnectionCalendars", h.GetConnectionCalendars, "GET", id, ""},
		{"DisconnectCalendarConnection", h.DisconnectCalendarConnection, "DELETE", id, ""},
		{"CreateInvite", h.CreateInvite, "POST", nil, `{"email":"new@example.com","role":"member"}`},
		{"ChangePassword", h.ChangePassword, "POST", nil, `{"current_password":"old horse battery","new_password":"correct horse battery staple"}`},
		{"AdminSetPassword", h.AdminSetPassword, "POST", id, `{"password":"correct horse battery staple"}`},
	}
	// Public routes: the booking page, sign-in and invites.
	public := []route{
		{"AuthStatus", h.AuthStatus, "GET", nil, ""},
		{"PublicEventType", h.PublicEventType, "GET", slug, ""},
		{"ListQuestions", h.ListQuestions, "GET", slug, ""},
		{"ClaimInvite", h.ClaimInvite, "POST", tok, `{"name":"Ada","password":"correct horse battery staple"}`},
		{"ResetPassword", h.ResetPassword, "POST", nil, `{"token":"abc","new_password":"correct horse battery staple"}`},
		{"Claim", h.Claim, "POST", nil, `{"name":"First","email":"first@example.com","password":"correct horse battery staple"}`},
		{"Setup", h.Setup, "POST", nil, `{"name":"First","email":"first@example.com","timezone":"UTC"}`},
	}
	for i, rt := range append(signedIn, public...) {
		isPublic := i >= len(signedIn)
		t.Run(rt.name, func(t *testing.T) {
			var r *http.Request
			if rt.body != "" {
				r = httptest.NewRequest(rt.method, "/v1/x", strings.NewReader(rt.body))
				r.Header.Set("Content-Type", "application/json")
			} else {
				r = httptest.NewRequest(rt.method, "/v1/x", nil)
			}
			for k, v := range rt.vals {
				r.SetPathValue(k, v)
			}
			if !isPublic {
				r = r.WithContext(context.WithValue(r.Context(), ctxKeyUser, owner))
			}
			rec := httptest.NewRecorder()
			rt.fn(rec, r)

			if rec.Code < 500 {
				t.Errorf("status %d with the database down: %s", rec.Code, rec.Body.String())
			}
			var out struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == "" {
				t.Errorf("not a JSON error: %q", rec.Body.String())
			}
			low := strings.ToLower(rec.Body.String())
			for _, leak := range []string{"sql", "database is closed", "select ", "insert ", "update ", "delete from"} {
				if strings.Contains(low, leak) {
					t.Errorf("the response leaks %q: %s", leak, rec.Body.String())
				}
			}
		})
	}
}
