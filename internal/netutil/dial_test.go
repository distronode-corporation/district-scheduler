package netutil

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// TestGuardedTransport_triesEveryAddress: a name with an address nothing answers on and one that
// works is reached, as with a host that has no IPv6.
func TestGuardedTransport_triesEveryAddress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	c := &http.Client{Transport: GuardedTransport(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.3")}, {IP: net.ParseIP("127.0.0.1")}}, nil
	}, slog.New(slog.DiscardHandler), "blocked")}
	resp, err := c.Get("http://two.example:" + port)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("status %d", resp.StatusCode)
	}
}

func TestDialFirst(t *testing.T) {
	refused := errors.New("refused")
	addrs := []net.IPAddr{{IP: net.ParseIP("2001:db8::1")}, {IP: net.ParseIP("192.0.2.1")}, {IP: net.ParseIP("192.0.2.2")}}
	for _, c := range []struct {
		name    string
		silent  int // the first addresses never answer
		answers string
		within  time.Duration // the caller's own limit
		tried   int
		took    time.Duration
		err     error
	}{
		{"the first answers", 0, "[2001:db8::1]:443", time.Minute, 1, 0, nil},
		{"the second answers, the first is silent", 1, "192.0.2.1:443", 10 * time.Second, 2, addressDialTimeout, nil},
		{"all refuse", 0, "", time.Minute, 3, 0, refused},
		{"the caller gives up", 3, "", time.Second, 1, time.Second, context.DeadlineExceeded},
		{"the last address has all the time that is left", 3, "", 10 * time.Second, 3, 10 * time.Second, context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var tried []string
				dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
					tried = append(tried, addr)
					if len(tried) <= c.silent {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					if addr != c.answers {
						return nil, refused
					}
					conn, other := net.Pipe()
					other.Close()
					return conn, nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), c.within)
				defer cancel()
				start := time.Now()
				conn, err := dialFirst(ctx, dial, "tcp", "443", addrs)
				if (conn != nil) != (c.err == nil) || !errors.Is(err, c.err) {
					t.Errorf("connection %v, error %v; want error %v", conn, err, c.err)
				}
				if len(tried) != c.tried || time.Since(start) != c.took {
					t.Errorf("tried %v in %v; want %d addresses in %v", tried, time.Since(start), c.tried, c.took)
				}
				if c.answers != "" && !slices.Contains(tried, c.answers) {
					t.Errorf("tried %v, not %s", tried, c.answers)
				}
			})
		})
	}
}
