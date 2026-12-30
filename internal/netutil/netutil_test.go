package netutil_test

import (
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/calnode/calnode/internal/netutil"
)

func TestDecodeJSONResponse_enforcesByteLimit(t *testing.T) {
	var got struct {
		Value string `json:"value"`
	}
	if err := netutil.DecodeJSONResponse(strings.NewReader(`{"value":"ok"}`), 64, &got); err != nil {
		t.Fatalf("ordinary response: %v", err)
	}
	if got.Value != "ok" {
		t.Fatalf("value = %q; want ok", got.Value)
	}

	oversized := `{"value":"` + strings.Repeat("x", 64) + `"}`
	err := netutil.DecodeJSONResponse(strings.NewReader(oversized), 64, &got)
	if !errors.Is(err, netutil.ErrResponseTooLarge) {
		t.Fatalf("oversized response error = %v; want ErrResponseTooLarge", err)
	}
}

func TestDecodeJSONCollections_enforceItemLimits(t *testing.T) {
	items, err := netutil.DecodeJSONArray[int]([]byte(`[1,2]`), 2)
	if err != nil || len(items) != 2 {
		t.Fatalf("ordinary array = %v, %v; want two items", items, err)
	}
	if _, err := netutil.DecodeJSONArray[int]([]byte(`[1,2,3]`), 2); !errors.Is(err, netutil.ErrTooManyJSONItems) {
		t.Fatalf("oversized array error = %v; want ErrTooManyJSONItems", err)
	}
	if _, err := netutil.DecodeJSONObject[int]([]byte(`{"a":1,"b":2}`), 1); !errors.Is(err, netutil.ErrTooManyJSONItems) {
		t.Fatalf("oversized object error = %v; want ErrTooManyJSONItems", err)
	}
}

func TestIsPrivateIP(t *testing.T) {
	cases := []struct {
		ip      string
		private bool
	}{
		// Loopback
		{"127.0.0.1", true},
		{"::1", true},
		// Unspecified
		{"0.0.0.0", true},
		// Link-local
		{"169.254.1.1", true},
		{"fe80::1", true},
		// RFC 1918
		{"10.0.0.1", true},
		{"10.255.255.255", true},
		{"172.16.0.1", true},
		{"172.31.255.255", true},
		{"192.168.1.1", true},
		// "This" network — routes to loopback on Linux (RFC 1122)
		{"0.1.2.3", true},
		// CGNAT (RFC 6598)
		{"100.64.0.1", true},
		{"100.127.255.255", true},
		// IPv6 ULA (RFC 4193)
		{"fc00::1", true},
		{"fd00::1", true},
		// Teredo (2001::/32) — encodes IPv4 inside IPv6
		{"2001:0000::1", true},
		// 6to4 (2002::/16) — encodes IPv4 inside IPv6
		{"2002:7f00:0001::1", true},
		// NAT64 (RFC 6052 well-known 64:ff9b::/96, RFC 8215 local-use 64:ff9b:1::/48):
		// the low 32 bits are an IPv4 address, here 127.0.0.1 and 10.0.0.1
		{"64:ff9b::7f00:1", true},
		{"64:ff9b::a00:1", true},
		{"64:ff9b::a9fe:a9fe", true}, // 169.254.169.254
		{"64:ff9b::808:808", false},  // 8.8.8.8: how an IPv6-only network reaches it
		{"64:ff9b:1::a00:1", true},
		{"64:ff9b:1:ffff:ffff:ffff:ffff:ffff", true},
		// just outside both prefixes
		{"64:ff9b:0:0:0:1::1", false},
		{"64:ff9b:2::1", false},
		// Public addresses — must NOT be blocked
		{"1.1.1.1", false},
		{"8.8.8.8", false},
		{"93.184.216.34", false}, // example.com
		{"2001:4860:4860::8888", false},
	}
	for _, tc := range cases {
		ip := net.ParseIP(tc.ip)
		if ip == nil {
			t.Fatalf("invalid test IP %q", tc.ip)
		}
		got := netutil.IsPrivateIP(ip)
		if got != tc.private {
			t.Errorf("IsPrivateIP(%q) = %v; want %v", tc.ip, got, tc.private)
		}
	}
}

// TestIsLinkLocal_awsIPv6Metadata proves the narrow metadata-only guard
// (ResolveNotMetadata/CheckHostnameNotMetadata, used by CalDAV/BYO-LLM/LiveKit) blocks
// AWS's IPv6 IMDS address even though it's a ULA address (fc00::/7), not a link-local
// one — ip.IsLinkLocalUnicast() alone returns false for it, so without an explicit
// check it would slip past the narrow tier while the strict webhook tier (which blocks
// all of fc00::/7 via IsPrivateIP) already caught it.
func TestIsLinkLocal_awsIPv6Metadata(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"fd00:ec2::254", true},   // AWS IPv6 IMDS — must be blocked
		{"169.254.169.254", true}, // AWS/GCP/Azure IPv4 metadata — link-local
		{"fe80::1", true},         // generic link-local
		{"fd00::1", false},        // an ordinary ULA address is NOT metadata — must stay allowed
		{"fd12:3456:789a::254", false},
		{"10.0.0.1", false}, // RFC1918 — narrow tier deliberately allows this
		{"1.1.1.1", false},
		// NAT64 (64:ff9b::/96), judged by the IPv4 address in the low 32 bits
		{"64:ff9b::a9fe:a9fe", true}, // 169.254.169.254
		{"64:ff9b::a00:1", false},    // 10.0.0.1: allowed here, as above
		{"64:ff9b::808:808", false},  // 8.8.8.8
	}
	for _, tc := range cases {
		ip := net.ParseIP(tc.ip)
		if ip == nil {
			t.Fatalf("invalid test IP %q", tc.ip)
		}
		if got := netutil.IsLinkLocal(ip); got != tc.want {
			t.Errorf("IsLinkLocal(%q) = %v; want %v", tc.ip, got, tc.want)
		}
	}
}
