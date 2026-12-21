package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSetup_storesTheOwnerEmailAsSignInLooksItUp: every sign-in path (OAuth, magic
// link, password) and the invite duplicate check lowercase the address they look up,
// so Setup must store the owner's address the same way or the owner can never sign
// in with it.
func TestSetup_storesTheOwnerEmailAsSignInLooksItUp(t *testing.T) {
	h, database := newTestHandlerDB(t)
	rec := httptest.NewRecorder()
	h.Setup(rec, httptest.NewRequest(http.MethodPost, "/v1/setup",
		strings.NewReader(`{"name":"  Alice  ","email":"  Alice@Example.COM ","timezone":"UTC"}`)))
	mustStatus(t, rec, http.StatusCreated, "setup")

	var email, name string
	if err := database.QueryRow(`SELECT email, name FROM users WHERE is_owner = 1`).Scan(&email, &name); err != nil {
		t.Fatalf("owner row: %v", err)
	}
	if email != "alice@example.com" {
		t.Fatalf("owner email stored as %q; want alice@example.com", email)
	}
	if name != "Alice" {
		t.Fatalf("owner name stored as %q; want Alice", name)
	}
	// The lookup the sign-in paths run, with the address as a provider returns it.
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM users WHERE email = ?`,
		strings.ToLower(strings.TrimSpace("Alice@example.com"))).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("sign-in lookup found %d owners; want 1", n)
	}
}

// TestSetup_acceptsAnAddressInAnotherScript: the visible-text rule refuses invisible
// characters, not non-ASCII ones.
func TestSetup_acceptsAnAddressInAnotherScript(t *testing.T) {
	h, database := newTestHandlerDB(t)
	rec := httptest.NewRecorder()
	h.Setup(rec, httptest.NewRequest(http.MethodPost, "/v1/setup",
		strings.NewReader(`{"name":"Zoë","email":"Zoë@Exemple.ca"}`)))
	mustStatus(t, rec, http.StatusCreated, "setup")
	var email string
	if err := database.QueryRow(`SELECT email FROM users WHERE is_owner = 1`).Scan(&email); err != nil {
		t.Fatal(err)
	}
	if email != "zoë@exemple.ca" {
		t.Fatalf("owner email stored as %q; want zoë@exemple.ca", email)
	}
}

// TestSetup_refusesAnEmailThatIsNotABareAddress gives Setup hostile and malformed
// addresses: each is a 400 and creates no user, and a valid setup still succeeds after.
func TestSetup_refusesAnEmailThatIsNotABareAddress(t *testing.T) {
	h, database := newTestHandlerDB(t)
	for _, email := range []string{
		`not-an-email`,
		`alice@`,
		`@example.com`,
		`Alice <alice@example.com>`,
		`<alice@example.com>`,
		`alice@example.com, bob@example.com`,
		`alice@example.com\r\nBcc: bob@example.com`,
		`alice@example.com\u0000`,
		`alice\u200b@example.com`,
		`\ufeffalice@example.com`,
		`alice@example.com\u200e`,
		`alice@exa mple.com`,
		`   `,
	} {
		body := `{"name":"A","email":"` + email + `"}`
		rec := httptest.NewRecorder()
		h.Setup(rec, httptest.NewRequest(http.MethodPost, "/v1/setup", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("setup with email %q: status %d; want 400 (%s)", email, rec.Code, rec.Body.String())
		}
	}
	for _, name := range []string{"", "   "} {
		rec := httptest.NewRecorder()
		h.Setup(rec, httptest.NewRequest(http.MethodPost, "/v1/setup",
			strings.NewReader(`{"name":"`+name+`","email":"a@example.com"}`)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("setup with name %q: status %d; want 400", name, rec.Code)
		}
	}
	var users int
	if err := database.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users); err != nil {
		t.Fatal(err)
	}
	if users != 0 {
		t.Fatalf("%d users created by refused setups; want 0", users)
	}
	rec := httptest.NewRecorder()
	h.Setup(rec, httptest.NewRequest(http.MethodPost, "/v1/setup",
		strings.NewReader(`{"name":"A","email":"a@example.com"}`)))
	mustStatus(t, rec, http.StatusCreated, "setup after refusals")
}
