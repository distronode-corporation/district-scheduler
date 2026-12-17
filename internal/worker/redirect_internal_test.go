package worker

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// redirectingPair starts a plain-http receiver and a TLS server that answers every
// POST with a 307 to it, and returns the TLS server's URL, a client that trusts it, and
// a counter of requests the plain receiver saw.
func redirectingPair(t *testing.T, location func(plain string) string) (string, *http.Client, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(plain.Close)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, location(plain.URL), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(tlsSrv.Close)
	return tlsSrv.URL, tlsSrv.Client(), &hits
}

func post(t *testing.T, w *Worker, url string) error {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"attendee":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := w.httpClient.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	return err
}

// A multi-tenant delivery must not follow a redirect to plain http: the 307 would
// resend the payload, attendee details included, in clear.
func TestMultiTenantWebhookRefusesRedirectToHTTP(t *testing.T) {
	url, client, hits := redirectingPair(t, func(plain string) string { return plain })
	w := New(nil, nil, slog.New(slog.DiscardHandler), WithHTTPClient(client),
		WithTenantResolver(func(string) TenantDeps { return TenantDeps{} }))

	err := post(t, w, url)
	if !errors.Is(err, errInsecureRedirect) {
		t.Fatalf("err = %v, want errInsecureRedirect", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the http receiver got %d request(s); want 0", n)
	}
	if client.CheckRedirect != nil {
		t.Fatal("the caller's client was modified; the worker must use a copy")
	}
}

// Single-tenant keeps upstream's behaviour: the operator may post to http on purpose.
func TestSingleTenantWebhookStillFollowsRedirectToHTTP(t *testing.T) {
	url, client, hits := redirectingPair(t, func(plain string) string { return plain })
	w := New(nil, nil, slog.New(slog.DiscardHandler), WithHTTPClient(client))

	if err := post(t, w, url); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("the http receiver got %d request(s); want 1", n)
	}
}

// An https hop is still followed, up to net/http's usual limit.
func TestHTTPSOnlyRedirectsAllowsHTTPSAndKeepsTheLimit(t *testing.T) {
	check := httpsOnlyRedirects(nil)
	next, _ := http.NewRequest(http.MethodGet, "https://example.com/next", nil)
	if err := check(next, make([]*http.Request, 9)); err != nil {
		t.Fatalf("9th https hop: %v, want nil", err)
	}
	if err := check(next, make([]*http.Request, 10)); err == nil {
		t.Fatal("11th hop was allowed; want the 10-redirect limit")
	}
	called := false
	custom := httpsOnlyRedirects(func(*http.Request, []*http.Request) error { called = true; return nil })
	if err := custom(next, nil); err != nil || !called {
		t.Fatalf("custom policy: err=%v called=%v, want nil and true", err, called)
	}
}
