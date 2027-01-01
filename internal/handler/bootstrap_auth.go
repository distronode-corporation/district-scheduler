package handler

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
)

// SetBootstrapToken configures the out-of-band capability required to create the
// first privileged user. Empty leaves HTTP bootstrap off. It is set once at boot
// from CALNODE_BOOTSTRAP_TOKEN and is never exposed through an application API.
func (h *Handler) SetBootstrapToken(token string) { h.bootstrapToken = token }

// RequireBootstrap guards both first-user routes before either parses attacker
// input or reaches its privileged database writes. The successful request still
// goes through lockBootstrap and the users-empty check in Setup or Claim: that
// transaction is what consumes the capability by making every later attempt fail.
func (h *Handler) RequireBootstrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// An operator who did not provision an out-of-band capability did not opt
		// in to network bootstrap. Use the mux's ordinary 404 response so an
		// unconfigured instance does not advertise a privileged endpoint.
		if h.bootstrapToken == "" {
			http.NotFound(w, r)
			return
		}
		if !h.bootstrapBearerValid(r) {
			h.writeError(w, http.StatusUnauthorized, "invalid bootstrap token")
			return
		}
		next(w, r)
	}
}

// bootstrapBearerValid compares fixed-length digests so guesses of different
// lengths do not make the comparison return at a token-length-dependent point.
func (h *Handler) bootstrapBearerValid(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return false
	}
	presented := sha256.Sum256([]byte(strings.TrimPrefix(auth, "Bearer ")))
	expected := sha256.Sum256([]byte(h.bootstrapToken))
	return subtle.ConstantTimeCompare(presented[:], expected[:]) == 1
}
