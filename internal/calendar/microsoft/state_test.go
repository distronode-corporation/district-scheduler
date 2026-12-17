package microsoft

import (
	"encoding/base64"
	"strings"
	"testing"
)

// TestOAuthState_roundTripsAndRefusesAnythingElse: the connect flow's state carries the
// user id through Microsoft's redirect; it must be URL-safe, different every time, and
// refuse anything this server did not issue.
func TestOAuthState_roundTripsAndRefusesAnythingElse(t *testing.T) {
	c := newTestClient(t)
	a, err := c.EncryptState("user-1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := c.EncryptState("user-1")
	if a == b {
		t.Error("two states for the same user are identical")
	}
	if strings.ContainsAny(a, "+/") {
		t.Errorf("state %q is not URL-safe", a)
	}
	if got, err := c.DecryptState(a); err != nil || got != "user-1" {
		t.Fatalf("round trip = %q, %v", got, err)
	}

	raw, _ := base64.URLEncoding.DecodeString(a)
	raw[len(raw)-1] ^= 1
	other, err := New(newTestDB(t), "client-id", "client-secret", "common", "http://localhost/cb",
		strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]string{
		"tampered":        base64.URLEncoding.EncodeToString(raw),
		"not base64":      "%%%not-base64%%%",
		"too short":       base64.URLEncoding.EncodeToString([]byte("short")),
		"standard base64": base64.StdEncoding.EncodeToString(raw) + "+/",
	} {
		if got, err := c.DecryptState(state); err == nil {
			t.Errorf("%s state accepted as %q", name, got)
		}
	}
	if got, err := other.DecryptState(a); err == nil {
		t.Errorf("a state from another server key was accepted as %q", got)
	}
}
