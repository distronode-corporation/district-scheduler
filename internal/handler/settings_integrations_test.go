package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/uid"
)

// settingsCall sends one request to a settings handler as the workspace owner and
// returns the decoded body after checking the status.
func settingsCall(t *testing.T, h *handler.Handler, fn http.HandlerFunc, method, path, body, apiKey string, want int) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.RequireAuth(fn)(rec, authReq(method, path, body, apiKey))
	return mustJSON(t, rec, want, method+" "+path+" "+body)
}

// noSecretIn fails when the plaintext of a stored secret comes back in a response: the
// settings pages only ever learn whether one is set.
func noSecretIn(t *testing.T, body map[string]any, secrets ...string) {
	t.Helper()
	for k, v := range body {
		s, _ := v.(string)
		for _, sec := range secrets {
			if s != "" && strings.Contains(s, sec) {
				t.Errorf("response field %q echoes a stored secret", k)
			}
		}
	}
}

// TestStripeSettings_configureEnablesPricesAndClearDisablesThem follows the payment
// settings through their whole life, checking the effect on what an event type may be
// set to, which is what the hot-reloaded client is for.
func TestStripeSettings_configureEnablesPricesAndClearDisablesThem(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	slug := "paid-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug+`","name":"Paid","duration_minutes":30}`)
	const path = "/v1/settings/stripe"

	settingsCall(t, h, h.PatchStripeSettings, http.MethodPatch, path, `{"secret_key":`, apiKey, http.StatusBadRequest)

	// The publishable key alone is not a configuration: no client, so no prices.
	got := settingsCall(t, h, h.PatchStripeSettings, http.MethodPatch, path, `{"publishable_key":"pk_test_abc"}`, apiKey, http.StatusOK)
	if got["publishable_key"] != "pk_test_abc" || got["configured"] != false || got["secret_key_set"] != false {
		t.Errorf("publishable key only: %v", got)
	}
	if code, _ := patchET(t, h, apiKey, slug, `{"price_cents":1500}`); code != http.StatusBadRequest {
		t.Errorf("a price was accepted with no Stripe secret key: %d", code)
	}

	got = settingsCall(t, h, h.PatchStripeSettings, http.MethodPatch, path,
		`{"secret_key":"sk_test_secretvalue","webhook_secret":"whsec_secretvalue"}`, apiKey, http.StatusOK)
	if got["configured"] != true || got["secret_key_set"] != true || got["webhook_secret_set"] != true {
		t.Errorf("after saving both secrets: %v", got)
	}
	noSecretIn(t, got, "sk_test_secretvalue", "whsec_secretvalue")
	if code, out := patchET(t, h, apiKey, slug, `{"price_cents":1500,"currency":"cad"}`); code != http.StatusOK {
		t.Errorf("a price was refused with Stripe configured: %d: %v", code, out)
	}

	// Blank secrets keep the stored ones: the form never re-sends them.
	got = settingsCall(t, h, h.PatchStripeSettings, http.MethodPatch, path, `{"publishable_key":"pk_test_def"}`, apiKey, http.StatusOK)
	if got["configured"] != true || got["publishable_key"] != "pk_test_def" {
		t.Errorf("re-saving without secrets dropped them: %v", got)
	}

	got = settingsCall(t, h, h.PatchStripeSettings, http.MethodPatch, path, `{"clear":true}`, apiKey, http.StatusOK)
	if got["configured"] != false || got["secret_key_set"] != false || got["publishable_key"] != "" {
		t.Errorf("after clear: %v", got)
	}
	if code, _ := patchET(t, h, apiKey, slug, `{"price_cents":2000}`); code != http.StatusBadRequest {
		t.Errorf("a new price was accepted after Stripe was cleared: %d", code)
	}
	got = settingsCall(t, h, h.GetStripeSettings, http.MethodGet, path, "", apiKey, http.StatusOK)
	if got["configured"] != false {
		t.Errorf("GET after clear: %v", got)
	}
}

// The credentials are stored, but reading them back fails. The save answers 500, and what
// was in use before it must not stay in use: the next request loads the stored ones.
func TestStripeSettings_failedReloadDropsTheOldClient(t *testing.T) {
	h, database, apiKey, _ := setupWorkspaceWithDB(t)
	slug := "paid-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug+`","name":"Paid","duration_minutes":30}`)
	const path = "/v1/settings/stripe"
	settingsCall(t, h, h.PatchStripeSettings, http.MethodPatch, path, `{"secret_key":"sk_test_old"}`, apiKey, http.StatusOK)
	if !handler.StripeClientCachedForTest(h) {
		t.Fatal("no client in use after the first save")
	}

	// Only the read needs this column when no webhook secret is sent.
	if _, err := database.Exec(`ALTER TABLE server_settings RENAME COLUMN stripe_webhook_secret_enc TO unavailable`); err != nil {
		t.Fatal(err)
	}
	settingsCall(t, h, h.PatchStripeSettings, http.MethodPatch, path, `{"secret_key":"sk_test_new"}`, apiKey, http.StatusInternalServerError)
	if handler.StripeClientCachedForTest(h) {
		t.Error("the client from before the save is still in use")
	}
	if _, err := database.Exec(`ALTER TABLE server_settings RENAME COLUMN unavailable TO stripe_webhook_secret_enc`); err != nil {
		t.Fatal(err)
	}
	if code, out := patchET(t, h, apiKey, slug, `{"price_cents":1500,"currency":"cad"}`); code != http.StatusOK {
		t.Errorf("the stored key is not in use after the failed reload: %d: %v", code, out)
	}
}

func TestZoomSettings_saveKeepAndClear(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	const path = "/v1/settings/zoom"

	settingsCall(t, h, h.PatchZoomSettings, http.MethodPatch, path, `{`, apiKey, http.StatusBadRequest)

	// A client id with no secret ever stored: saved, but no client to mint with.
	got := settingsCall(t, h, h.PatchZoomSettings, http.MethodPatch, path, `{"client_id":"zoom-id-1"}`, apiKey, http.StatusOK)
	if got["client_id"] != "zoom-id-1" || got["client_secret_set"] != false {
		t.Errorf("id only: %v", got)
	}

	got = settingsCall(t, h, h.PatchZoomSettings, http.MethodPatch, path,
		`{"client_id":"zoom-id-2","client_secret":"zoom-secret-value"}`, apiKey, http.StatusOK)
	if got["client_id"] != "zoom-id-2" || got["client_secret_set"] != true || got["configured"] != true {
		t.Errorf("id and secret: %v", got)
	}
	noSecretIn(t, got, "zoom-secret-value")
	if uri, _ := got["redirect_uri"].(string); uri == "" {
		t.Errorf("no redirect_uri to register with Zoom: %v", got)
	}

	// Changing the id without re-sending the secret keeps the stored secret (decrypted
	// to rebuild the client).
	got = settingsCall(t, h, h.PatchZoomSettings, http.MethodPatch, path, `{"client_id":"zoom-id-3"}`, apiKey, http.StatusOK)
	if got["client_id"] != "zoom-id-3" || got["client_secret_set"] != true {
		t.Errorf("id change kept no secret: %v", got)
	}

	got = settingsCall(t, h, h.PatchZoomSettings, http.MethodPatch, path, `{"client_id":""}`, apiKey, http.StatusOK)
	if got["client_id"] != "" || got["client_secret_set"] != false || got["configured"] != false {
		t.Errorf("after clear: %v", got)
	}
}

// TestLiveKitSettings_configureEnablesBuiltInVideo: the "livekit" location is only
// accepted while a LiveKit server is configured, so the settings round trip is visible
// in the event type editor.
func TestLiveKitSettings_configureEnablesBuiltInVideo(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	slug := "video-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug+`","name":"Video","duration_minutes":30}`)
	const path = "/v1/settings/livekit"

	if code, _ := patchET(t, h, apiKey, slug, `{"location_type":"livekit"}`); code != http.StatusBadRequest {
		t.Fatalf("livekit location accepted with no LiveKit configured: %d", code)
	}

	settingsCall(t, h, h.PatchLiveKitSettings, http.MethodPatch, path, `[]`, apiKey, http.StatusBadRequest)
	for _, bad := range []string{
		`{"url":"ftp://10.0.0.5","api_key":"k","api_secret":"s"}`,
		`{"url":"not a url","api_key":"k","api_secret":"s"}`,
		// The cloud metadata address is the one private target refused.
		`{"url":"http://169.254.169.254","api_key":"k","api_secret":"s"}`,
	} {
		body := settingsCall(t, h, h.PatchLiveKitSettings, http.MethodPatch, path, bad, apiKey, http.StatusBadRequest)
		if msg, _ := body["error"].(string); !strings.Contains(msg, "server URL") {
			t.Errorf("%s: error %q does not name the server URL", bad, msg)
		}
	}

	// A URL and key with no secret ever stored: saved, but not usable yet.
	got := settingsCall(t, h, h.PatchLiveKitSettings, http.MethodPatch, path,
		`{"url":" wss://10.0.0.5 ","api_key":" key-1 "}`, apiKey, http.StatusOK)
	if got["url"] != "wss://10.0.0.5" || got["api_key"] != "key-1" || got["configured"] != false {
		t.Errorf("url and key only (trimmed): %v", got)
	}
	if code, _ := patchET(t, h, apiKey, slug, `{"location_type":"livekit"}`); code != http.StatusBadRequest {
		t.Errorf("livekit location accepted with no API secret: %d", code)
	}

	got = settingsCall(t, h, h.PatchLiveKitSettings, http.MethodPatch, path,
		`{"url":"wss://10.0.0.5","api_key":"key-1","api_secret":"lk-secret-value"}`, apiKey, http.StatusOK)
	if got["configured"] != true || got["api_secret_set"] != true {
		t.Errorf("full config: %v", got)
	}
	noSecretIn(t, got, "lk-secret-value")
	if code, out := patchET(t, h, apiKey, slug, `{"location_type":"livekit"}`); code != http.StatusOK {
		t.Errorf("livekit location refused with LiveKit configured: %d: %v", code, out)
	}

	// Moving the server keeps the stored secret.
	got = settingsCall(t, h, h.PatchLiveKitSettings, http.MethodPatch, path,
		`{"url":"https://10.0.0.6","api_key":"key-2"}`, apiKey, http.StatusOK)
	if got["configured"] != true || got["url"] != "https://10.0.0.6" {
		t.Errorf("url change without the secret: %v", got)
	}

	got = settingsCall(t, h, h.PatchLiveKitSettings, http.MethodPatch, path, `{"url":""}`, apiKey, http.StatusOK)
	if got["configured"] != false || got["api_secret_set"] != false {
		t.Errorf("after clear: %v", got)
	}
	slug2 := "video2-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug2+`","name":"Video 2","duration_minutes":30}`)
	if code, _ := patchET(t, h, apiKey, slug2, `{"location_type":"livekit"}`); code != http.StatusBadRequest {
		t.Errorf("livekit location accepted after LiveKit was cleared: %d", code)
	}
}
