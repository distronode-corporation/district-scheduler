package server

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// One IPv6 client is a /64: a single host is routinely given all of it and picks new
// addresses in it. IPv4 stays per address, and an
// IPv4-mapped IPv6 address (`::ffff:192.0.2.1`, what a dual-stack listener reports for
// an IPv4 peer) is the IPv4 address it maps.
func TestRateLimit_ipv6ClientsGroupBySlash64(t *testing.T) {
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	kinds := map[string]func(int, time.Duration) func(http.HandlerFunc) http.HandlerFunc{
		"RateLimit":         RateLimit,
		"platformRateLimit": platformRateLimit,
	}
	cases := []struct {
		name, first, second string
		shared              bool
	}{
		{"two addresses in one /64", "2001:db8:1:2::1", "2001:db8:1:2:ffff:ffff:ffff:fffe", true},
		{"another /64", "2001:db8:1:2::1", "2001:db8:1:3::1", false},
		{"IPv4 stays per address", "192.0.2.1", "192.0.2.2", false},
		{"IPv4-mapped is the IPv4 address", "192.0.2.1", "::ffff:192.0.2.1", true},
		{"IPv4-mapped, another address", "192.0.2.1", "::ffff:192.0.2.2", false},
	}
	for _, multi := range []bool{false, true} {
		for kindName, kind := range kinds {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("multiTenant=%v/%s/%s", multi, kindName, tc.name), func(t *testing.T) {
					previous := multiTenantLimits
					SetMultiTenantLimits(multi)
					t.Cleanup(func() { SetMultiTenantLimits(previous) })

					limited := kind(1, time.Minute)(ok)
					serve := func(ip string) int {
						req := httptest.NewRequest(http.MethodGet, "/", nil)
						req.Host = "book.acme.test"
						req.RemoteAddr = net.JoinHostPort(ip, "443")
						rec := httptest.NewRecorder()
						limited(rec, req)
						return rec.Code
					}
					if got := serve(tc.first); got != http.StatusOK {
						t.Fatalf("first request from %s = %d; want 200", tc.first, got)
					}
					want := http.StatusOK
					if tc.shared {
						want = http.StatusTooManyRequests
					}
					if got := serve(tc.second); got != want {
						t.Errorf("then %s = %d; want %d (shared bucket: %v)", tc.second, got, want, tc.shared)
					}
				})
			}
		}
	}
}

// The same grouping applies to a client address resolved through a trusted proxy's
// X-Forwarded-For.
func TestRateLimit_forwardedIPv6ClientsGroupBySlash64(t *testing.T) {
	trusted, err := ParseTrustedProxies([]string{"10.42.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	previous := multiTenantLimits
	SetMultiTenantLimits(true)
	t.Cleanup(func() { SetMultiTenantLimits(previous) })

	stack := TrustClientIP(trusted)(RateLimit(1, time.Minute)(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	serve := func(client string) int {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "book.acme.test"
		req.RemoteAddr = "10.42.0.9:5000"
		req.Header.Set("X-Forwarded-For", client)
		rec := httptest.NewRecorder()
		stack.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := serve("2001:db8:9:9::1"); got != http.StatusOK {
		t.Fatalf("first forwarded client = %d; want 200", got)
	}
	if got := serve("2001:db8:9:9::2"); got != http.StatusTooManyRequests {
		t.Errorf("a second address in the same /64 = %d; want 429", got)
	}
	if got := serve("2001:db8:9:a::1"); got != http.StatusOK {
		t.Errorf("an address in another /64 = %d; want 200", got)
	}
}

// addressBucket's edges: a value that is not an IP is its own bucket, and a zoned
// link-local address loses its zone with the rest of its interface half.
func TestAddressBucket_edges(t *testing.T) {
	for in, want := range map[string]string{
		"not-an-ip":            "not-an-ip",
		"fe80::1%eth0":         "fe80::/64",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"::ffff:198.51.100.7":  "198.51.100.7",
		"198.51.100.7":         "198.51.100.7",
	} {
		if got := addressBucket(in); got != want {
			t.Errorf("addressBucket(%q) = %q; want %q", in, got, want)
		}
	}
}
