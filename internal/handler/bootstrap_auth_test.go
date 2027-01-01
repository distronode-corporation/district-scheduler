package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const bootstrapToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func callBootstrap(next http.HandlerFunc, method, path, body, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	next(rec, req)
	return rec
}

func TestBootstrapAuth_unconfiguredIsNotMounted(t *testing.T) {
	h, _ := newTestHandlerDB(t)
	called := false
	protected := h.RequireBootstrap(func(http.ResponseWriter, *http.Request) { called = true })

	rec := callBootstrap(protected, http.MethodPost, "/v1/setup", `{}`, "Bearer "+bootstrapToken)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d; want 404 when CALNODE_BOOTSTRAP_TOKEN is unset", rec.Code)
	}
	if called {
		t.Error("the privileged handler ran with HTTP bootstrap disabled")
	}
}

func TestBootstrapAuth_rejectsMissingMalformedAndWrongBearer(t *testing.T) {
	for name, auth := range map[string]string{
		"missing":        "",
		"empty bearer":   "Bearer ",
		"wrong token":    "Bearer wrong",
		"missing scheme": bootstrapToken,
		"wrong scheme":   "Basic " + bootstrapToken,
		"token prefix":   "Bearer " + bootstrapToken[:32],
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newTestHandlerDB(t)
			h.SetBootstrapToken(bootstrapToken)
			called := false
			protected := h.RequireBootstrap(func(http.ResponseWriter, *http.Request) { called = true })

			rec := callBootstrap(protected, http.MethodPost, "/v1/setup", `{}`, auth)

			if rec.Code != http.StatusUnauthorized {
				t.Errorf("status = %d; want 401", rec.Code)
			}
			if called {
				t.Error("the privileged handler ran with an invalid bootstrap bearer")
			}
		})
	}
}

func TestBootstrapAuth_setupConsumesCapabilityAtFirstUserCommit(t *testing.T) {
	h, database := newTestHandlerDB(t)
	h.SetBootstrapToken(bootstrapToken)
	setup := h.RequireBootstrap(h.Setup)
	claim := h.RequireBootstrap(h.Claim)

	setupBody := `{"name":"Owner","email":"owner@example.com","timezone":"UTC"}`
	first := callBootstrap(setup, http.MethodPost, "/v1/setup", setupBody, "Bearer "+bootstrapToken)
	if first.Code != http.StatusCreated {
		t.Fatalf("setup status = %d; want 201 — %s", first.Code, first.Body.String())
	}

	claimBody := `{"name":"Attacker","email":"attacker@example.com","password":"strongpass1","timezone":"UTC"}`
	second := callBootstrap(claim, http.MethodPost, "/v1/auth/claim", claimBody, "Bearer "+bootstrapToken)
	if second.Code != http.StatusConflict {
		t.Errorf("second bootstrap status = %d; want 409 after first-user commit", second.Code)
	}

	var users, keys int
	if err := database.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM api_keys`).Scan(&keys); err != nil {
		t.Fatalf("count API keys: %v", err)
	}
	if users != 1 || keys != 1 {
		t.Errorf("users/API keys = %d/%d; want exactly the first owner and key", users, keys)
	}
}

func TestBootstrapAuth_claimPreservesOwnerSessionFlow(t *testing.T) {
	h, _ := newTestHandlerDB(t)
	h.SetBootstrapToken(bootstrapToken)
	claim := h.RequireBootstrap(h.Claim)

	body := `{"name":"Owner","email":"owner@example.com","password":"strongpass1","timezone":"UTC"}`
	rec := callBootstrap(claim, http.MethodPost, "/v1/auth/claim", body, "Bearer "+bootstrapToken)

	if rec.Code != http.StatusCreated {
		t.Fatalf("claim status = %d; want 201 — %s", rec.Code, rec.Body.String())
	}
	foundSession := false
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == "calnode_session" {
			foundSession = true
		}
	}
	if !foundSession {
		t.Error("successful authorised claim did not preserve the owner session cookie")
	}
}
