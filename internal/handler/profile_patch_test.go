package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/calnode/calnode/internal/handler"
)

func patchProfile(t *testing.T, h *handler.Handler, apiKey, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.RequireAuth(h.PatchMe)(rec, authReq(http.MethodPatch, "/v1/me", body, apiKey))
	return rec.Code, mustJSON(t, rec, rec.Code, "PATCH /v1/me "+body)
}

func getProfile(t *testing.T, h *handler.Handler, apiKey string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.RequireAuth(h.GetMe)(rec, authReq(http.MethodGet, "/v1/me", "", apiKey))
	return mustJSON(t, rec, http.StatusOK, "GET /v1/me")
}

// TestPatchMe_writesEveryPreference sets every profile field and notification switch,
// then reads them back through GET /v1/me, which is what the next page load sees.
func TestPatchMe_writesEveryPreference(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	code, out := patchProfile(t, h, apiKey, `{
		"name": "  Ada Host  ", "handle": "  Ada Host ", "booking_accent": "#AABBCC",
		"timezone": "America/Toronto", "time_format": "24h", "week_start": 1, "date_format": "ymd",
		"notify_confirmation": false, "notify_cancellation": false, "notify_reschedule": false,
		"notify_reminder": false, "notify_host_booking": false, "notify_host_cancel": false,
		"notify_host_reschedule": false
	}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH: %d %v", code, out)
	}
	got := getProfile(t, h, apiKey)
	for k, v := range map[string]any{
		"name": "Ada Host", "handle": "ada-host", "booking_accent": "#aabbcc",
		"timezone": "America/Toronto", "time_format": "24h", "week_start": 1.0, "date_format": "ymd",
		"notify_confirmation": false, "notify_cancellation": false, "notify_reschedule": false,
		"notify_reminder": false, "notify_host_booking": false, "notify_host_cancel": false,
		"notify_host_reschedule": false,
	} {
		if got[k] != v {
			t.Errorf("%s = %#v, want %#v", k, got[k], v)
		}
	}

	// Turning a switch back on touches only that switch; an empty handle removes the page.
	if code, out := patchProfile(t, h, apiKey, `{"notify_reminder": true, "handle": "  "}`); code != http.StatusOK {
		t.Fatalf("second PATCH: %d %v", code, out)
	}
	got = getProfile(t, h, apiKey)
	if got["notify_reminder"] != true || got["notify_confirmation"] != false || got["name"] != "Ada Host" {
		t.Errorf("after the second PATCH: %v", got)
	}
	if hd, ok := got["handle"]; ok && hd != nil && hd != "" {
		t.Errorf("an empty handle did not clear it: %v", hd)
	}
}

func TestPatchMe_refusals(t *testing.T) {
	h, database, apiKey, _ := setupWorkspaceWithDB(t)
	if _, err := database.Exec(`INSERT INTO users (id,email,name,iana_timezone,is_admin,handle) VALUES ('u-other','o@example.com','Other','UTC',0,'taken-handle')`); err != nil {
		t.Fatal(err)
	}
	before := getProfile(t, h, apiKey)

	for _, tc := range []struct {
		body, want string
		status     int
	}{
		{`{"name":`, "invalid JSON", 400},
		{`{"booking_accent":"red"}`, "six-digit hex", 400},
		{`{"name":"   "}`, "name cannot be empty", 400},
		{`{"name":"` + strings.Repeat("n", 201) + `"}`, "name is too long", 400},
		{`{"handle":"!!!"}`, "letters or numbers", 400},
		{`{"handle":"` + strings.Repeat("h", 51) + `"}`, "handle is too long", 400},
		{`{"handle":"Taken Handle"}`, "already in use", 409},
		{`{"timezone":"Atlantis/Capital"}`, "invalid timezone", 400},
		{`{"time_format":"hex"}`, "time_format must be", 400},
		{`{"week_start":7}`, "week_start must be", 400},
		{`{"week_start":-1}`, "week_start must be", 400},
		{`{"date_format":"julian"}`, "date_format must be", 400},
	} {
		code, out := patchProfile(t, h, apiKey, tc.body)
		if code != tc.status {
			t.Errorf("%.50s: status %d, want %d (%v)", tc.body, code, tc.status, out)
			continue
		}
		if msg, _ := out["error"].(string); !strings.Contains(msg, tc.want) {
			t.Errorf("%.50s: error %q does not mention %q", tc.body, msg, tc.want)
		}
	}
	after := getProfile(t, h, apiKey)
	for _, k := range []string{"name", "handle", "booking_accent", "timezone", "time_format", "week_start", "date_format"} {
		if before[k] != after[k] {
			t.Errorf("%s changed from %v to %v although every patch was refused", k, before[k], after[k])
		}
	}
}

func TestSetup_refusals(t *testing.T) {
	h := newTestHandler(t)
	for _, tc := range []struct{ body, want string }{
		{`{"name":`, "invalid JSON"},
		{`{"name":"A"}`, "name and email are required"},
		{`{"name":"A","email":"a@example.com","timezone":"Nowhere/Special"}`, "invalid timezone"},
	} {
		rec := httptest.NewRecorder()
		h.Setup(rec, httptest.NewRequest(http.MethodPost, "/v1/setup", strings.NewReader(tc.body)))
		body := mustJSON(t, rec, http.StatusBadRequest, "setup "+tc.body)
		if msg, _ := body["error"].(string); !strings.Contains(msg, tc.want) {
			t.Errorf("setup %s: error %q does not mention %q", tc.body, msg, tc.want)
		}
	}
	// None of those created the first user, so a valid setup still succeeds.
	rec := httptest.NewRecorder()
	h.Setup(rec, httptest.NewRequest(http.MethodPost, "/v1/setup",
		strings.NewReader(`{"name":"A","email":"a@example.com"}`)))
	mustStatus(t, rec, http.StatusCreated, "setup after refusals")
}
