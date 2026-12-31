package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/calnode/calnode/internal/config"
)

// An office is one address to the platform's sign-in routes. A sign-in is a start and a
// callback, so 30 people signing in at the same minute, half of them twice, must all get
// through, and so must 30 session hand-offs beside them. Whoever uses up one of the three
// limits still has the other two.
func TestSignInRoutes_anOfficeBehindOneAddress(t *testing.T) {
	mux := newAdminMux(t, &config.Config{})
	get := func(path string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "203.0.113.7:52000"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	// No provider and no hand-off secret are configured here: the answer behind the limiter
	// is an error of its own, never a 429.
	for i := range 45 {
		start, callback := "/v1/auth/login", "/v1/auth/callback"
		if i%2 == 1 { // both providers share the two limits
			start, callback = "/v1/auth/microsoft/login", "/v1/auth/microsoft/callback"
		}
		for _, path := range []string{start, callback, "/v1/auth/sso?token=x"} {
			if got := get(path); got == http.StatusTooManyRequests {
				t.Fatalf("person %d: GET %s = 429", i+1, path)
			}
		}
	}

	for _, path := range []string{"/v1/auth/microsoft/login", "/v1/auth/microsoft/callback", "/v1/auth/sso?token=x"} {
		for i := 46; i <= 60; i++ {
			if got := get(path); got == http.StatusTooManyRequests {
				t.Fatalf("%s request %d unexpectedly limited", path, i)
			}
		}
		if got := get(path); got != http.StatusTooManyRequests {
			t.Errorf("%s request 61 = %d; want 429", path, got)
		}
	}
}
