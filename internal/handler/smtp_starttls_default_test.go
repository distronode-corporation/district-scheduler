package handler_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// An omitted STARTTLS field gets the same default as EMAIL_SMTP_STARTTLS: on unless
// implicit TLS is chosen. Plaintext is only ever an explicit false.
var starttlsDefaultCases = []struct {
	name     string
	tls      bool
	starttls *bool // nil: field omitted
	want     int
}{
	{"omitted, no implicit TLS", false, nil, 1},
	{"omitted, implicit TLS", true, nil, 0},
	{"explicit false", false, ptrBool(false), 0},
	{"explicit true", false, ptrBool(true), 1},
}

func ptrBool(b bool) *bool { return &b }

func TestPatchEmailSettings_starttlsDefault(t *testing.T) {
	for _, c := range starttlsDefaultCases {
		t.Run(c.name, func(t *testing.T) {
			h, db, key, _ := setupWorkspaceWithDB(t)
			body := fmt.Sprintf(`{"smtp_host":"smtp.example.com","smtp_tls":%v,"email_from":"from@example.com"`, c.tls)
			if c.starttls != nil {
				body += fmt.Sprintf(`,"smtp_starttls":%v`, *c.starttls)
			}
			body += `}`
			rec := httptest.NewRecorder()
			h.RequireAuth(h.PatchEmailSettings)(rec, authReq(http.MethodPatch, "/v1/settings/email", body, key))
			if rec.Code != http.StatusOK {
				t.Fatalf("PATCH: %d %s", rec.Code, rec.Body)
			}
			var got int
			if err := db.QueryRow(`SELECT smtp_starttls FROM server_settings WHERE id = 1`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("stored smtp_starttls = %d, want %d", got, c.want)
			}
		})
	}
}

func TestPlatform_createSMTPStartTLSDefault(t *testing.T) {
	for i, c := range starttlsDefaultCases {
		t.Run(c.name, func(t *testing.T) {
			routes, _, platform := newPlatformAPI(t)
			id := fmt.Sprintf("tls%d", i)
			body := platformCreateBody(id, id+".example")
			smtp := body["defaults"].(map[string]any)["smtp"].(map[string]any)
			smtp["tls"] = c.tls
			if c.starttls != nil {
				smtp["starttls"] = *c.starttls
			}
			rec := doPlatform(t, routes["create"], http.MethodPost, "/v1/platform/workspaces", body, platformToken)
			if rec.Code != http.StatusCreated {
				t.Fatalf("create: %d %s", rec.Code, rec.Body)
			}
			var got int
			if err := platform.QueryRow(`SELECT smtp_starttls FROM server_settings WHERE workspace_id = ? AND id = 1`, id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("stored smtp_starttls = %d, want %d", got, c.want)
			}
		})
	}
}

// Leaving the field out of a later save keeps the stored choice for the same server, and
// takes the default for a different one.
func TestPatchEmailSettings_omittedStarttlsKeepsStoredChoice(t *testing.T) {
	h, db, key, _ := setupWorkspaceWithDB(t)
	for _, step := range []struct {
		name, body string
		want       int
	}{
		{"explicit plaintext relay", `{"smtp_host":"relay.example.com","smtp_starttls":false}`, 0},
		{"same server, omitted", `{"smtp_host":"relay.example.com","email_from":"new@example.com"}`, 0},
		{"new server, omitted", `{"smtp_host":"smtp.example.com"}`, 1},
		{"implicit TLS, omitted", `{"smtp_host":"smtp.example.com","smtp_tls":true}`, 0},
		{"implicit TLS off again, omitted", `{"smtp_host":"smtp.example.com"}`, 1},
	} {
		rec := httptest.NewRecorder()
		h.RequireAuth(h.PatchEmailSettings)(rec, authReq(http.MethodPatch, "/v1/settings/email", step.body, key))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", step.name, rec.Code, rec.Body)
		}
		var got int
		if err := db.QueryRow(`SELECT smtp_starttls FROM server_settings WHERE id = 1`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != step.want {
			t.Errorf("%s: stored smtp_starttls = %d, want %d", step.name, got, step.want)
		}
	}
}

func TestPlatform_createWithoutSMTPStoresStartTLSOn(t *testing.T) {
	routes, _, platform := newPlatformAPI(t)
	body := platformCreateBody("nosmtp", "nosmtp.example")
	delete(body["defaults"].(map[string]any), "smtp")
	rec := doPlatform(t, routes["create"], http.MethodPost, "/v1/platform/workspaces", body, platformToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var got int
	if err := platform.QueryRow(`SELECT smtp_starttls FROM server_settings WHERE workspace_id = 'nosmtp' AND id = 1`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Errorf("stored smtp_starttls = %d, want 1", got)
	}
}
