package server

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/dbtest"
	"github.com/calnode/calnode/internal/handler"
)

// credentialLimiterProbe drives an unauthenticated request through TrustClientIP and
// RateLimit. Credential-looking request values are deliberately accepted by the probe's
// downstream handler: public endpoints do the same, so the limiter itself must keep them
// on the anonymous IP budget.
type credentialLimiterProbe struct {
	serve func(host, peer string, headers map[string]string, cookie string) int
}

func newCredentialLimiterProbe(t *testing.T, multiTenant bool) credentialLimiterProbe {
	t.Helper()

	previous := multiTenantLimits
	SetMultiTenantLimits(multiTenant)
	t.Cleanup(func() { SetMultiTenantLimits(previous) })

	limited := RateLimit(1, time.Minute)(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	stack := TrustClientIP(nil)(limited)

	return credentialLimiterProbe{serve: func(host, peer string, headers map[string]string, cookie string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/auth/login/email", nil)
		req.Host = host
		req.RemoteAddr = peer
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "calnode_session", Value: cookie})
		}
		rec := httptest.NewRecorder()
		stack.ServeHTTP(rec, req)
		return rec.Code
	}}
}

func bearer(v string) map[string]string { return map[string]string{"Authorization": "Bearer " + v} }

// Random credential values on a public route are attacker input, not authenticated
// identities. Every representation must consume the same workspace-and-IP allowance.
func TestRateLimit_fakeCredentialsCannotRotateTheAnonymousBudget(t *testing.T) {
	tests := []struct {
		name          string
		firstHeaders  map[string]string
		firstCookie   string
		secondHeaders map[string]string
		secondCookie  string
	}{
		{
			name:          "API key",
			firstHeaders:  map[string]string{"X-API-Key": "random-one"},
			secondHeaders: map[string]string{"X-API-Key": "random-two"},
		},
		{
			name:          "bearer",
			firstHeaders:  bearer("random-one"),
			secondHeaders: bearer("random-two"),
		},
		{
			name:         "session cookie",
			firstCookie:  "random-one",
			secondCookie: "random-two",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newCredentialLimiterProbe(t, true)
			const egress = "203.0.113.7:52000"
			if got := p.serve("book.acme.test", egress, tc.firstHeaders, tc.firstCookie); got != http.StatusOK {
				t.Fatalf("first request = %d; want 200", got)
			}
			if got := p.serve("book.acme.test", egress, tc.secondHeaders, tc.secondCookie); got != http.StatusTooManyRequests {
				t.Errorf("rotated fake credential = %d; want 429 from the shared IP budget", got)
			}
		})
	}
}

// Anonymous callers still receive independent budgets by resolved address within a
// workspace; removing raw credential identity must not collapse distinct bookers.
func TestRateLimit_anonymousRequestsStillKeyOnTheAddress(t *testing.T) {
	p := newCredentialLimiterProbe(t, true)

	if got := p.serve("book.acme.test", "203.0.113.7:1234", nil, ""); got != http.StatusOK {
		t.Fatalf("first booker = %d; want 200", got)
	}
	if got := p.serve("book.acme.test", "203.0.113.7:9999", nil, ""); got != http.StatusTooManyRequests {
		t.Fatalf("same booker on another port = %d; want 429", got)
	}
	if got := p.serve("book.acme.test", "203.0.113.8:1234", nil, ""); got != http.StatusOK {
		t.Errorf("second booker = %d; want 200", got)
	}
}

// Platform routes do not resolve Host to a workspace, so Host is attacker input there.
// Their fixed platform scope prevents Host rotation from creating registration budgets.
func TestPlatformRateLimit_hostRotationCannotCreateBudgets(t *testing.T) {
	previous := multiTenantLimits
	SetMultiTenantLimits(true)
	t.Cleanup(func() { SetMultiTenantLimits(previous) })

	limited := platformRateLimit(1, time.Minute)(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	serve := func(host string) int {
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", nil)
		req.Host = host
		req.RemoteAddr = "203.0.113.7:52000"
		rec := httptest.NewRecorder()
		limited(rec, req)
		return rec.Code
	}
	if got := serve("app.calnode.test"); got != http.StatusOK {
		t.Fatalf("first host = %d; want 200", got)
	}
	if got := serve("attacker-chosen.invalid"); got != http.StatusTooManyRequests {
		t.Errorf("rotated host = %d; want 429 from the fixed platform-and-IP budget", got)
	}
}

// An authenticated probe uses the real RequireAuth database lookup before RateLimit.
// Two keys belong to user A and one belongs to user B so the assertions distinguish raw
// credential identity from the canonical user principal.
func newAuthenticatedLimiterProbe(t *testing.T) func(apiKey, host string) int {
	t.Helper()

	previous := multiTenantLimits
	SetMultiTenantLimits(true)
	t.Cleanup(func() { SetMultiTenantLimits(previous) })

	database := dbtest.Open(t)
	h := handler.New(database, slog.New(slog.DiscardHandler))
	users := []struct {
		id, email string
		keys      []string
	}{
		{id: "user-a", email: "a@example.test", keys: []string{"cno_a_one", "cno_a_two"}},
		{id: "user-b", email: "b@example.test", keys: []string{"cno_b_one"}},
	}
	for _, user := range users {
		if _, err := database.Exec(
			`INSERT INTO users (id, workspace_id, email, name) VALUES (?, 'default', ?, 'Rate Limit User')`,
			user.id, user.email); err != nil {
			t.Fatalf("insert %s: %v", user.id, err)
		}
		for _, key := range user.keys {
			sum := sha256.Sum256([]byte(key))
			if _, err := database.Exec(
				`INSERT INTO api_keys (id, user_id, name, key_hash) VALUES (?, ?, 'test', ?)`,
				user.id+"-"+key, user.id, hex.EncodeToString(sum[:])); err != nil {
				t.Fatalf("insert key for %s: %v", user.id, err)
			}
		}
	}

	limited := RateLimit(1, time.Minute)(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	stack := h.RequireAuth(limited)
	return func(apiKey, host string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/settings/branding", nil)
		req.Host = host
		req.RemoteAddr = "203.0.113.7:52000"
		req.Header.Set("X-API-Key", apiKey)
		rec := httptest.NewRecorder()
		stack(rec, req)
		return rec.Code
	}
}

// RequireAuth resolves both keys for user A to one canonical user, while user B retains
// an independent legitimate budget despite sharing the same egress address.
func TestRateLimit_authenticatedUsersUseCanonicalPrincipalBudgets(t *testing.T) {
	serve := newAuthenticatedLimiterProbe(t)
	if got := serve("cno_a_one", "book.acme.test"); got != http.StatusOK {
		t.Fatalf("user A's first key = %d; want 200", got)
	}
	if got := serve("cno_a_two", "book.acme.test"); got != http.StatusTooManyRequests {
		t.Fatalf("user A's rotated key = %d; want 429 from the same principal budget", got)
	}
	if got := serve("cno_b_one", "book.acme.test"); got != http.StatusOK {
		t.Errorf("user B = %d; want 200 from an independent principal budget", got)
	}
}

// The canonical workspace/user pair, not Host, identifies an authenticated caller.
func TestRateLimit_authenticatedHostRotationDoesNotCreateBudgets(t *testing.T) {
	serve := newAuthenticatedLimiterProbe(t)
	if got := serve("cno_a_one", "book.acme.test"); got != http.StatusOK {
		t.Fatalf("first host = %d; want 200", got)
	}
	if got := serve("cno_a_two", "attacker-chosen.invalid"); got != http.StatusTooManyRequests {
		t.Errorf("rotated host = %d; want 429 from the same principal budget", got)
	}
}

// Single-tenant mode remains keyed only by IP, including authenticated-looking traffic.
func TestRateLimit_singleTenantIgnoresTheCredential(t *testing.T) {
	p := newCredentialLimiterProbe(t, false)

	if got := p.serve("cal.example.test", "203.0.113.7:1234", bearer("cno_alpha"), ""); got != http.StatusOK {
		t.Fatalf("first request = %d; want 200", got)
	}
	if got := p.serve("cal.example.test", "203.0.113.7:1234", bearer("cno_beta"), ""); got != http.StatusTooManyRequests {
		t.Errorf("another credential from the same address = %d; want 429", got)
	}
}

// The anonymous key contains only workspace Host and resolved IP; raw credential values
// cannot appear in or influence the retained map key.
func TestRateLimitKey_unauthenticatedCredentialsAreIgnored(t *testing.T) {
	previous := multiTenantLimits
	SetMultiTenantLimits(true)
	t.Cleanup(func() { SetMultiTenantLimits(previous) })

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "book.acme.test"
	req.RemoteAddr = "203.0.113.7:1234"
	req.Header.Set("Authorization", "Bearer cno_supersecret")
	key := rateLimitKey(req)

	if strings.Contains(key, "cno_supersecret") {
		t.Fatalf("key = %q; raw request credentials must never appear in a bucket key", key)
	}
	if key != "book.acme.test|ip:203.0.113.7" {
		t.Errorf("key = %q; want the anonymous workspace-and-IP bucket", key)
	}
}
