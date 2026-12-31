package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/calnode/calnode/internal/crashreport"
	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/metrics"
)

type contextKey string

const requestIDKey contextKey = "request_id"

// clientIPKey carries the client IP resolved by TrustClientIP. Absent unless
// TRUSTED_PROXY_CIDRS is configured, in which case remoteIP falls back to the peer.
const clientIPKey contextKey = "client_ip"

func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			id = hex.EncodeToString(b)
		}
		w.Header().Set("X-Request-Id", id)
		ctx := context.WithValue(r.Context(), requestIDKey, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func Logging(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rw, r)

		// Counted here rather than in a middleware of its own: this is already the one
		// place that knows the final status and the elapsed time, and a second wrapper
		// measuring the same thing would drift from the log line it is supposed to match.
		elapsed := time.Since(start)
		metrics.HTTPRequest(metrics.ClassifyPath(r.URL.Path), rw.status, elapsed)

		reqID, _ := r.Context().Value(requestIDKey).(string)
		logger.InfoContext(r.Context(), "request",
			"method", r.Method,
			"path", redactTokenPaths(r.URL.Path),
			"status", rw.status,
			"duration_ms", elapsed.Milliseconds(),
			"remote_addr", r.RemoteAddr,
			"request_id", reqID,
		)
	})
}

// tokenPathPrefixes are the path prefixes whose next segment is a bearer credential:
//
//	/manage/{token}        the booker's manage link (server.go)
//	/room/{room}           the video-room join URL (server.go)
//	/v1/invites/{token}    the invite lookup and claim API (server.go); the admin-only
//	                       /v1/invites/{id} routes share the prefix and are redacted too
//	/admin/invite/{token}  the admin SPA's invite page, the link the invite email
//	                       carries (frontend/src/routes/invite/[token])
//
// TestTokenRoutesNeverReachLogsOrCrashReports derives the token routes from server.go
// and from the SPA's route tree and fails when one is not covered here, so a new token
// route cannot be added without its prefix.
var tokenPathPrefixes = []string{"/manage/", "/room/", "/v1/invites/", "/admin/invite/"}

// redactTokenPaths replaces bearer credentials carried in URL paths before they
// reach the logs or a crash report: the tokens above would otherwise land verbatim
// in stdout, any log drain, and Sentry's path tag. Query strings are never logged
// here (only Path is).
func redactTokenPaths(path string) string {
	for _, prefix := range tokenPathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return prefix + "[redacted]"
		}
	}
	return path
}

// Recover converts a panicking handler into a structured 500 instead of a
// dropped connection: it logs the stack with the request id and writes a
// generic error (never the panic value, which may contain request data). The
// panic also goes to crash reporting when that is on (internal/crashreport),
// tagged with the same redacted path the log line uses.
func Recover(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				reqID, _ := r.Context().Value(requestIDKey).(string)
				logger.ErrorContext(r.Context(), "request panic recovered",
					"request_id", reqID,
					"method", r.Method,
					"path", redactTokenPaths(r.URL.Path),
					"panic", fmt.Sprintf("%v", v),
					"stack", string(debug.Stack()),
				)
				crashreport.Recovered(v, map[string]string{
					"method":     r.Method,
					"path":       redactTokenPaths(r.URL.Path),
					"request_id": reqID,
				})
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"error":"internal error"}`)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(status int) {
	rw.status = status
	rw.ResponseWriter.WriteHeader(status)
}

// Flush keeps this wrapper transparent to streaming handlers (SSE): embedding the
// http.ResponseWriter interface does not promote Flush, so without this the underlying
// flusher would be hidden and a streamed response (e.g. the booking assistant) would be
// buffered until the handler returns.
func (rw *responseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// SameOriginCheck is CSRF defense-in-depth layered on the session cookie's
// SameSite=Lax: for a state-changing request that carries the admin session cookie,
// it rejects the request when a present Origin (or, as a fallback, Referer) header
// names a different host than the one the request was sent to.
//
// Scope is deliberately narrow — it only fires when the `calnode_session` cookie is
// present, so the public booking POST, API-key clients, and manage-token actions
// (none of which carry that cookie) are untouched, as are all GET/HEAD requests.
// When neither Origin nor Referer is present it allows the request: SameSite=Lax is
// the primary guard, and non-browser clients legitimately omit both. The comparison
// is against the request Host header, so a reverse proxy must forward the original
// Host (the common default).
func SameOriginCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isStateChanging(r.Method) {
			if _, err := r.Cookie("calnode_session"); err == nil {
				if src := requestOriginHost(r); src != "" && !strings.EqualFold(src, r.Host) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `{"error":"cross-origin request blocked"}`)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isStateChanging(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// requestOriginHost returns the host[:port] of the request's Origin header, or its
// Referer host as a fallback, or "" if neither is present/usable (a "null" Origin
// from an opaque/sandboxed context counts as absent here).
func requestOriginHost(r *http.Request) string {
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		if u, err := url.Parse(o); err == nil && u.Host != "" {
			return u.Host
		}
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		if u, err := url.Parse(ref); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return ""
}

// PublicCORS wraps a public, unauthenticated endpoint to allow cross-origin browser
// access (for the embeddable booking widget). allowedOrigins empty ⇒ any origin
// (`*`); otherwise only a request whose Origin is in the list gets an
// Access-Control-Allow-Origin header (others are blocked browser-side). Credentials
// are never permitted — these endpoints carry no session — so a malicious page can't
// ride a logged-in admin's cookie. Note CORS only constrains browsers; it is not an
// access-control boundary (the routes are rate-limited regardless). Handles the
// OPTIONS preflight itself (returns 204).
func PublicCORS(allowedOrigins []string) func(http.HandlerFunc) http.HandlerFunc {
	return PublicCORSFor(func(*http.Request) ([]string, bool) { return allowedOrigins, true })
}

// PublicCORSFor is PublicCORS with the allowlist chosen per request. originsFor
// answers the list that applies to this request and whether one applies at all:
// known=false means the request names no tenant, and then NO
// Access-Control-Allow-Origin header is sent — not `*`, because "no workspace"
// must never read as "any origin". An empty list with known=true keeps
// PublicCORS's meaning: any origin.
//
// This is what lets a multi-tenant instance honour each workspace's own
// `embed_allowed_origins` (handler.EmbedOriginsFor) while a single-tenant instance
// keeps one process-wide list. The preflight is answered either way; the resolver
// only decides the origin header.
func PublicCORSFor(originsFor func(*http.Request) ([]string, bool)) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if origin := r.Header.Get("Origin"); origin != "" {
				if allowedOrigins, known := originsFor(r); known {
					if len(allowedOrigins) == 0 {
						w.Header().Set("Access-Control-Allow-Origin", "*")
					} else {
						want := strings.ToLower(strings.TrimRight(origin, "/"))
						for _, o := range allowedOrigins {
							if strings.ToLower(strings.TrimRight(o, "/")) == want {
								w.Header().Set("Access-Control-Allow-Origin", origin)
								w.Header().Add("Vary", "Origin")
								break
							}
						}
					}
				}
			}
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Idempotency-Key")
				w.Header().Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next(w, r)
		}
	}
}

// RateLimit returns middleware that allows limit requests per period per bucket, and
// rateLimitKey is what a bucket is: the remote IP in single-tenant mode; in multi-tenant
// mode it is either the authenticated workspace/user or, before authentication, the
// workspace host/client IP. Exceeding the limit returns 429 with a Retry-After header.
// Authenticated routes must put RequireAuth outside RateLimit so the limiter can use the
// canonical principal that authentication attached to the request.
//
// The body is deliberately fixed English, even though the public booking form renders it
// verbatim in its error slot. Translating it needs a locale, which this middleware has no
// good source for (no DB, so no operator fallback-locale, and these requests carry no
// ?lang=) — and RateLimit also guards login/token/invite/avatar/settings, where a
// translated body would put a stray non-English string into the untranslated admin SPA and
// make machine consumers' 429s vary by Accept-Language. A split constructor to thread a
// locale through only the public limiters was tried and reverted: too much shared-middleware
// surface for one string on an abuse path a booker reaches only by hammering the endpoint.
func RateLimit(limit int, period time.Duration) func(http.HandlerFunc) http.HandlerFunc {
	return rateLimit(limit, period, rateLimitKey)
}

// platformRateLimit is RateLimit for the platform's own routes (sign-in with a provider,
// OAuth registration and tokens). They answer on any Host without looking up a workspace,
// so the Host is not part of the bucket.
func platformRateLimit(limit int, period time.Duration) func(http.HandlerFunc) http.HandlerFunc {
	return rateLimit(limit, period, clientBucket)
}

func rateLimit(limit int, period time.Duration, keyFor func(*http.Request) string) func(http.HandlerFunc) http.HandlerFunc {
	rl := &rateLimiter{
		windows:    make(map[string]*rlWindow),
		limit:      limit,
		period:     period,
		maxWindows: maxRateLimitWindows,
	}
	go rl.cleanup()
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !rl.allow(keyFor(r)) {
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(period.Seconds())))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error":"rate limit exceeded"}`)
				return
			}
			next(w, r)
		}
	}
}

// maxRateLimitWindows bounds how many callers one middleware instance remembers. When the
// map is full, a new caller takes the place of another one, whose count starts again. New
// callers are not refused: then whoever fills the map would turn everybody else away.
const maxRateLimitWindows = 10_000

// rateLimitKey is the bucket a request counts against.
//
// ⛔ In multi-tenant mode it is (workspace, caller), not the IP alone. Two tenants'
// bookers routinely arrive from the same address — a shared office, a corporate NAT, a
// CDN — and with one bucket the busier workspace would spend the quieter one's
// allowance, which is one tenant degrading another's service through no fault of either.
//
// ⛔ A credential in the request is not an identity until RequireAuth has checked it. A
// request that has not passed RequireAuth counts against the resolved client IP, also when
// it carries an API key, a bearer value or a session cookie: nothing has checked those yet.
//
// Authenticated routes keep independent dashboard budgets without trusting those raw
// values: RequireAuth runs first and attaches the canonical workspace and user IDs read
// from the database. All of a user's API keys and hosts count against one bucket.
//
// ⚠️ The IP half — still used for anonymous requests — has to be the RESOLVED client IP,
// not the peer, or the workspace prefix makes things WORSE: behind a shared proxy every
// request from a workspace would key on the proxy's address, so one workspace would
// become one bucket and its first 20 bookers a minute would exhaust it for everyone else
// in that tenant. TrustClientIP (TRUSTED_PROXY_CIDRS) is what makes remoteIP the
// client's own address; without it configured, remoteIP is the peer and that half
// degrades to exactly the behaviour that existed before.
//
// For an anonymous request the workspace comes from Host rather than a resolved
// *Workspace so rejection does not cost a database read. maxRateLimitWindows bounds what
// unrecognised hosts can add.
func rateLimitKey(r *http.Request) string {
	if !multiTenantLimits {
		// Single-tenant is byte-for-byte what it always was: one instance, one
		// operator, and no fleet of origins sharing an egress address.
		return clientBucket(r)
	}
	if workspaceID, userID, ok := handler.AuthenticatedPrincipal(r.Context()); ok {
		return "ws:" + workspaceID + "|u:" + userID
	}
	host := strings.ToLower(r.Host)
	if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.Contains(host[i+1:], ".") {
		host = host[:i]
	}
	return host + "|ip:" + clientBucket(r)
}

// multiTenantLimits mirrors config.MultiTenant. It is a package variable rather than
// a parameter because RateLimit is called ~15 times at registration and every caller
// would otherwise thread the same boolean; SetMultiTenantLimits is called once from
// New before any of them.
var multiTenantLimits bool

// SetMultiTenantLimits switches rate-limit buckets to (workspace host, client IP).
func SetMultiTenantLimits(v bool) { multiTenantLimits = v }

type rlWindow struct {
	count     int
	expiresAt time.Time
}

type rateLimiter struct {
	mu         sync.Mutex
	windows    map[string]*rlWindow
	limit      int
	period     time.Duration
	maxWindows int
}

func (rl *rateLimiter) allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	w, ok := rl.windows[key]
	if !ok || now.After(w.expiresAt) {
		if !ok && rl.maxWindows > 0 && len(rl.windows) >= rl.maxWindows {
			for other := range rl.windows { // any one: the map's order is random
				delete(rl.windows, other)
				break
			}
		}
		rl.windows[key] = &rlWindow{count: 1, expiresAt: now.Add(rl.period)}
		return true
	}
	if w.count >= rl.limit {
		return false
	}
	w.count++
	return true
}

// cleanup removes expired windows every period to bound memory usage.
func (rl *rateLimiter) cleanup() {
	for range time.Tick(rl.period) {
		rl.mu.Lock()
		now := time.Now()
		for k, w := range rl.windows {
			if now.After(w.expiresAt) {
				delete(rl.windows, k)
			}
		}
		rl.mu.Unlock()
	}
}

// FrameAncestors returns middleware that sets `Content-Security-Policy:
// frame-ancestors <origins>` on the responses it wraps, so an operator can embed the
// admin SPA in their own console. An empty list is a pass-through.
//
// ⛔ Scoped to the admin SPA on purpose, and it must stay that way. The public booking
// pages set `frame-ancestors 'none'` plus `X-Frame-Options: DENY` in their own handlers
// (book.go, manage_handler.go, tracking_settings.go's publicCSP) and this must never
// reach them: they are unauthenticated pages that collect names, emails and card
// details, and clickjacking one is worth more to an attacker than framing an admin UI
// nobody can reach without a session.
//
// No `X-Frame-Options` is set beside the CSP. That header has no allow-list form — its
// `ALLOW-FROM` was only ever implemented by one browser and is dead — so the only value
// it could carry here is `SAMEORIGIN`, which every browser that reads it would apply
// INSTEAD of honouring the CSP, breaking the embedding this exists to enable. Every
// browser that can frame anything today supports frame-ancestors.
//
// ⚠️ With the list empty the wrapped handler sends no frame header at all, which is what
// /admin/ has always sent: this middleware does not add a default deny, because that
// would be a behaviour change smuggled in on an opt-in setting. See
// TestAdminSPA_sendsNoFrameHeadersWhenUnset, which pins it.
func FrameAncestors(origins []string) func(http.Handler) http.Handler {
	if len(origins) == 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	policy := "frame-ancestors " + strings.Join(origins, " ")
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Set before next writes: a header added after the first Write is dropped.
			w.Header().Set("Content-Security-Policy", policy)
			next.ServeHTTP(w, r)
		})
	}
}

// clientBucket is the client half of a rate-limit key: remoteIP, with an IPv6 address
// widened to its /64. One host is routinely given a whole /64 and picks new addresses in
// it, so a single address says little about who is asking. Hosts that share a /64 share a
// budget, as clients behind one IPv4 address do.
func clientBucket(r *http.Request) string {
	return addressBucket(remoteIP(r))
}

// addressBucket maps one client address onto its bucket. An IPv4-mapped IPv6 address is
// the IPv4 address it maps. A value that is not an IP (peerIP returns RemoteAddr unchanged
// when it cannot split it) is its own bucket.
func addressBucket(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap().WithZone("")
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(64) // fails only for more bits than an address has
	return p.String()
}

// remoteIP returns the IP a per-IP limit keys on.
//
// By default that is the TCP-level remote address, stripped of its port, and the
// forwarded headers are ignored: without a configured trusted-proxy allowlist those
// headers can be forged by any client and would bypass the rate limit entirely.
// Operators behind a reverse proxy should strip proxy headers at the proxy and rely on
// the TCP address the proxy connects with. See audit/claims.yaml's
// rate-limit-keys-on-tcp-source-address claim, recorded specifically because a prior
// Layer 2 audit pass mistook this deliberate behavior for a spoofable gap.
//
// When TRUSTED_PROXY_CIDRS is set, TrustClientIP has already resolved the client IP for
// this request and left it in the context — see resolveClientIP for what that means and
// what it deliberately does not do. This function reads that value when it is there, so
// the untrusted-peer path stays byte-for-byte the old behaviour.
func remoteIP(r *http.Request) string {
	if ip, ok := r.Context().Value(clientIPKey).(string); ok && ip != "" {
		return ip
	}
	return peerIP(r)
}

// peerIP returns the TCP-level remote address, stripped of its port. This is the only
// value in a request that a client cannot choose.
func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ParseTrustedProxies parses TRUSTED_PROXY_CIDRS entries. A bare address is accepted and
// treated as a single-host range (/32 or /128), because "10.0.0.7" is what an operator
// naming one proxy will write.
//
// Every parseable entry is returned even when others fail, and the error names the ones
// that did not: one typo should cost that hop's trust, not the whole list's. The caller
// is expected to log the error — an unparsed entry means that proxy's headers are NOT
// believed, which degrades to per-proxy rate limiting rather than to trusting a forgery.
func ParseTrustedProxies(entries []string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	var bad []string
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if _, n, err := net.ParseCIDR(e); err == nil {
			nets = append(nets, n)
			continue
		}
		if ip := net.ParseIP(e); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		bad = append(bad, e)
	}
	if len(bad) > 0 {
		return nets, fmt.Errorf("not a CIDR or IP address: %s", strings.Join(bad, ", "))
	}
	return nets, nil
}

// TrustClientIP returns middleware that resolves the client IP once per request and
// stores it in the request context for remoteIP to read. With no trusted proxies it is a
// pass-through, so an instance that has not configured any is unchanged.
//
// It is middleware rather than a package-level setting because the trust list belongs to
// one server instance: a mutable global would leak between instances in a test binary
// and would make "which requests are affected" unanswerable from the wiring.
func TrustClientIP(trusted []*net.IPNet) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if len(trusted) == 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), clientIPKey, resolveClientIP(r, trusted))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// resolveClientIP applies the forwarded headers, but only for a peer inside a trusted
// CIDR. A header from an untrusted peer is never read at all — that is the whole point,
// and it is why the default (no trusted proxies) cannot be weakened by a header.
//
// For a trusted peer the answer comes from X-Forwarded-For, walked RIGHT TO LEFT past
// trusted hops, returning the first untrusted address. ⛔ Not the leftmost entry: the
// left of that header is whatever the original client sent, so a client that pre-seeds
// "X-Forwarded-For: 1.2.3.4" gets it prepended and preserved by every well-behaved
// proxy. The rightmost non-trusted hop is the last address a trusted proxy actually
// observed, which is the only one in the header that anything vouched for. The peer is
// the answer whenever the header is absent or unusable.
//
// ⛔ Single-value vendor headers (CF-Connecting-IP, X-Real-IP, True-Client-IP) are NOT
// consulted, and that is deliberate rather than an omission. Trusting one means
// trusting it from every peer in the list, and the list is a list of *networks* rather
// than a list of CDNs: an ordinary reverse proxy inside it forwards whatever headers
// the client sent, so a client could name its own rate-limit bucket by sending one. The
// header carries nothing that says which hop set it, so there is no way to tell the
// value a CDN wrote from the value a visitor typed.
//
// Nothing is lost by leaving them out. A CDN sets X-Forwarded-For as well, and its own
// ranges belong in TRUSTED_PROXY_CIDRS anyway, so the walk steps over its edge address
// and lands on the visitor. That is the same answer the vendor header would have given,
// reached without having to believe a header for a reason the code cannot check.
//
// A hop that does not parse ends the walk and falls back to the peer rather than being
// skipped. Skipping it would let a client inject one malformed entry to push the walk
// past the real hop and onto a value it chose. Note this also means a proxy that appends
// "ip:port" (rather than a bare address) reads as malformed and lands on the peer, which
// is the safe direction to be wrong in.
func resolveClientIP(r *http.Request, trusted []*net.IPNet) string {
	peer := peerIP(r)
	if !ipInAny(peer, trusted) {
		return peer
	}

	// ⛔ Values, not Get. A header may arrive as several field lines, and Get returns
	// only the FIRST. A client that sends its own "X-Forwarded-For: 1.2.3.4" followed by
	// a proxy that ADDS a line rather than appending to the existing one leaves two
	// lines, and Get would hand the walk the client's line alone — no trusted hop in it,
	// so the walk returns the client's chosen address on its first step. RFC 9110 says
	// repeated field lines are equivalent to one comma-joined value in the order
	// received, so joining them is both correct and what the walk already assumes.
	if xff := strings.Join(r.Header.Values("X-Forwarded-For"), ","); xff != "" {
		hops := strings.Split(xff, ",")
		for i := len(hops) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(hops[i]))
			if ip == nil {
				break
			}
			if ipInAny(ip.String(), trusted) {
				continue // a trusted hop of our own; keep walking left
			}
			return ip.String()
		}
	}

	return peer
}

// ipInAny reports whether ip (a textual address) falls inside any of nets.
func ipInAny(ip string, nets []*net.IPNet) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(parsed) {
			return true
		}
	}
	return false
}
