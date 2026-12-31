package handler

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtime"
	"github.com/calnode/calnode/internal/livekit"
	"github.com/calnode/calnode/internal/llm"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/stripe"
	"github.com/calnode/calnode/internal/stt"
	"github.com/calnode/calnode/internal/webhook"
	"github.com/calnode/calnode/internal/zoom"
)

// Handler is a per-request value: the process-wide state behind *shared, plus the
// database handle and workspace this particular request is scoped to.
//
// In single-tenant mode there is one Handler and one workspace ("default"), and
// nothing copies it. In multi-tenant mode Scoped makes a copy per request whose
// db is bound to the resolved workspace, so a method body that reads h.db is
// tenant-scoped without being edited. The copy is a value with no locks in it,
// which is what keeps go vet copylocks clean — and it pins no connection, so a
// fire-and-forget goroutine may keep the copy it was started with (see
// db.DB.ForWorkspace).
type Handler struct {
	*shared

	db *db.DB
	ws *Workspace

	// bookingSvc and webhookSvc wrap a *db.DB, so they are per-request too:
	// forWorkspace rebuilds each from the scoped handle. Both are cheap structs
	// over a pool, not connections.
	bookingSvc *booking.Service
	webhookSvc *webhook.Service
}

// SetLiveKit swaps the active LiveKit client (nil disables built-in video rooms).
// Hot-reloadable from the LiveKit settings page.
func (h *Handler) SetLiveKit(c *livekit.Client) {
	h.livekitCache.set(h.cacheKey(), c)
	// Self-heal: any recording still 'active' is an orphan from before this restart (its egress
	// is no longer tracked), and would otherwise block the idempotent guard on its room forever.
	if c != nil {
		if _, err := h.db.Exec(
			`UPDATE recordings SET status = 'complete', updated_at = ? WHERE status = 'active'`,
			dbtime.Now()); err != nil {
			h.logger.Warn("livekit: sweep stale recordings", "error", err)
		}
	}
}

// getLiveKit returns this workspace's LiveKit client, or nil when video is
// unconfigured for it. Built lazily from the workspace's own settings row.
func (h *Handler) getLiveKit() *livekit.Client {
	return fromSettings(h, h.livekitCache, "livekit", func() (*livekit.Client, error) {
		cfg, err := LoadLiveKitSettingsFromDB(h.db, h.encKey)
		if err != nil || cfg == nil {
			return nil, err
		}
		return livekit.New(cfg.URL, cfg.APIKey, cfg.APISecret, h.encKey), nil
	})
}

// fromSettings returns what build makes of this workspace's settings, from c once they were read.
// A failed read is logged and never kept as "not configured": the caller goes on with what build
// returned beside the error, and c asks again after settingsRetryAfter.
func fromSettings[T any](h *Handler, c *tenantCache[T], what string, build func() (T, error)) T {
	v, _ := c.getOrErr(h.cacheKey(), func() (T, error) {
		v, err := build()
		if err != nil {
			h.logger.Warn(what+": could not load settings", "workspace", h.cacheKey(), "error", err)
		}
		return v, err
	})
	return v
}

// SetStripe swaps the active Stripe client (nil disables paid bookings). Hot-reloadable
// from the Payments settings page.
func (h *Handler) SetStripe(c *stripe.Client) {
	h.stripeCache.set(h.cacheKey(), c)
}

// getStripe returns this workspace's Stripe client, or nil when payments are
// unconfigured for it, or when its settings could not be read just now. Only the first
// nil is cached: caching the second would turn one database error into "payments not
// configured" for every payment and refund until a restart.
//
// The read has no deadline: a booking waits for a busy database instead of being told that
// payments are off. A caller with a deadline of its own uses loadStripe.
func (h *Handler) getStripe() *stripe.Client {
	sc, err := h.loadStripe(context.Background())
	if err != nil {
		h.logger.Warn("stripe: could not load settings", "workspace", h.cacheKey(), "error", err)
		return nil
	}
	return sc
}

// loadStripe is getStripe within ctx, telling a failed read (an error) from payments that
// are not configured (nil, nil).
func (h *Handler) loadStripe(ctx context.Context) (*stripe.Client, error) {
	return h.stripeCache.getOrErr(h.cacheKey(), func() (*stripe.Client, error) {
		cfg, err := LoadStripeSettingsFromDB(ctx, h.db, h.encKey)
		if err != nil || cfg == nil {
			return nil, err
		}
		return stripe.New(cfg.SecretKey, cfg.PublishableKey, cfg.WebhookSecret)
	})
}

// SetZoom swaps the active Zoom client (nil disables Zoom auto-minting). Hot-reloadable
// from the Zoom settings page.
func (h *Handler) SetZoom(c *zoom.Client) {
	h.zoomCache.set(h.cacheKey(), c)
}

// getZoom returns this workspace's Zoom client, or nil when it has no Zoom app.
//
// zoom.New captures the handle it is given, so it gets h.db — the BOUND one —
// and the per-host tokens it later reads are this workspace's.
func (h *Handler) getZoom() *zoom.Client {
	zc, err := h.loadZoom(context.Background())
	if err != nil {
		h.logger.Warn("zoom: could not load settings", "workspace", h.cacheKey(), "error", err)
	}
	return zc
}

// loadZoom is getZoom for a caller that has to tell settings that could not be read from no
// Zoom app. The failure is not cached, so the next call reads them again.
func (h *Handler) loadZoom(ctx context.Context) (*zoom.Client, error) {
	return h.zoomCache.getOrErr(h.cacheKey(), func() (*zoom.Client, error) {
		cfg, err := LoadZoomSettingsFromDB(ctx, h.db, h.encKey)
		if err != nil || cfg == nil || cfg.ClientID == "" || cfg.ClientSecret == "" {
			return nil, err
		}
		return zoom.New(h.db, cfg.ClientID, cfg.ClientSecret, h.baseURL+"/v1/zoom/callback", hex.EncodeToString(h.encKey[:]))
	})
}

// SetLLM swaps the active LLM client (nil disables AI features). Hot-reloadable from
// the settings page.
func (h *Handler) SetLLM(c *llm.Client) {
	h.llmCache.set(h.cacheKey(), c)
}

// getLLM returns this workspace's LLM client, or nil when AI is off for it —
// callers MUST nil-check and fall back to the deterministic path.
func (h *Handler) getLLM() *llm.Client {
	return fromSettings(h, h.llmCache, "llm", func() (*llm.Client, error) {
		cfg, err := LoadLLMSettingsFromDB(h.db, h.encKey)
		if err != nil || cfg == nil || !cfg.Enabled || cfg.Endpoint == "" {
			return nil, err
		}
		return llm.New(llm.Config{Endpoint: cfg.Endpoint, Model: cfg.Model, APIKey: cfg.APIKey}), nil
	})
}

// SetEnvMailer records the transport built from EMAIL_SMTP_* at boot as the region
// default for multi-tenant workspaces that have no email settings of their own.
//
// Boot calls it in addition to SetMailer, not instead of it: SetMailer installs the
// hot-swappable live wrapper, this keeps an unswappable reference to the ENV transport
// specifically. It is set in both modes and consulted only in multi-tenant mode — on a
// single-tenant instance the live entry SetMailer cached answers every send and the
// fallback below is never reached.
func (h *Handler) SetEnvMailer(m mailer.Mailer) { h.envMailer = m }

// unreadMailer stands in when the email settings could not be read just now and there is no shared
// transport. Its sends fail, so that a confirmation is tried again and a failure is recorded; Noop
// would report success.
type unreadMailer struct{ err error }

func (m unreadMailer) Send(context.Context, mailer.Message) error {
	return fmt.Errorf("%w: %w", errEmailUnread, m.err)
}

// errEmailUnread is the error of an unreadMailer. What it wraps is for the log only.
var errEmailUnread = errors.New("email settings could not be read")

// emailUnreadMessage is what a person is told then.
const emailUnreadMessage = "The email settings could not be read just now. Try again in a moment."

// emailUnread reports whether email cannot be sent because its settings could not be read.
func (h *Handler) emailUnread() bool {
	_, unread := h.getMailer().(unreadMailer)
	return unread
}

// getMailer returns this workspace's mailer.
//
// In single-tenant mode the entry is the process-wide *mailer.Live that boot
// installed, so nothing changes. In multi-tenant mode each workspace's transport
// is chosen by BuildMailer from its OWN settings row — which is what keeps one
// tenant's SMTP credentials and From address out of another's email.
//
// ⛔ A workspace with NO settings row falls back to the env transport rather than to
// Noop, and the difference is whether a provisioned tenancy sends mail at all. The
// platform client provisions without defaults.smtp on purpose (the region's SMTP is
// the operator's, not the tenant's), so every such tenancy resolved to Noop and its
// bookings were confirmed to nobody — silently, because Noop reports success. A tenant
// that HAS settings still wins: the fallback is only reached when there is nothing to
// build from.
func (h *Handler) getMailer() mailer.Mailer {
	return fromSettings(h, h.mailerCache, "mailer", func() (mailer.Mailer, error) {
		cfg, err := LoadEmailSettingsFromDB(h.db, h.encKey)
		if err != nil {
			// Whether the workspace has a transport of its own is unknown for now. An email that
			// goes out through the shared one beats an email that is lost.
			if h.multiTenant && h.envMailer != nil {
				return h.envMailer, err
			}
			return unreadMailer{err}, err
		}
		if cfg == nil {
			if h.multiTenant && h.envMailer != nil {
				h.logger.Debug("mailer: no workspace settings, using the environment transport",
					"workspace", h.cacheKey())
				return h.envMailer, nil
			}
			return &mailer.Noop{}, nil
		}
		m, _ := h.BuildMailer(*cfg)
		return m, nil
	})
}

func New(database *db.DB, logger *slog.Logger) *Handler {
	whs, _ := webhook.New(database, "") // ephemeral key when no encryption key configured
	return &Handler{
		shared: &shared{
			logger:        logger,
			calNudge:      make(chan struct{}, 1),
			skipsLogged:   make(map[string]struct{}),
			mailerCache:   newSettingsCache[mailer.Mailer](),
			calCache:      newTenantCache[*calendar.Service](),
			llmCache:      newSettingsCache[*llm.Client](),
			zoomCache:     newTenantCache[*zoom.Client](),
			stripeCache:   newTenantCache[*stripe.Client](),
			livekitCache:  newSettingsCache[*livekit.Client](),
			settingsCache: newTenantCache[tenantSettings](),
			appDB:         database,
		},
		db:         database,
		ws:         DefaultWorkspace,
		bookingSvc: booking.New(database),
		webhookSvc: whs,
	}
}

// SetMailer configures the email sender and the base URL used in email links.
// If m is a *mailer.Live, it is also stored as h.live for hot-swap support.
func (h *Handler) SetMailer(m mailer.Mailer, baseURL string) {
	h.mailerCache.set(h.cacheKey(), m)
	h.baseURL = baseURL
	if l, ok := m.(*mailer.Live); ok {
		h.live = l
	}
}

// SetEncKey stores the AES-256 encryption key used for secrets in the DB.
func (h *Handler) SetEncKey(hexKey string) {
	if b, err := hex.DecodeString(hexKey); err == nil && len(b) == 32 {
		copy(h.encKey[:], b)
	}
	// If empty or invalid, encKey stays zero — suitable for dev/test.
}

// SetBaseURL sets the identity host used for OAuth redirects, admin UI links,
// and team invites.
func (h *Handler) SetBaseURL(url string) {
	h.baseURL = url
}

// SetPublicBaseURL sets the booker-facing host used for booking-page links and
// outbound email links. When empty, publicURL falls back to baseURL.
func (h *Handler) SetPublicBaseURL(url string) {
	h.publicBaseURL = url
}

// publicURL returns the booker-facing base URL.
//
// In multi-tenant mode each workspace has its own public host and that replaces
// PUBLIC_BASE_URL entirely (D11): booking links, emails, embed snippets and the
// admin UI all live there, while BASE_URL stays the identity host of the whole
// process for OAuth callbacks, /.well-known/*, /oauth/*, /mcp and the platform
// API. Single-tenant behaviour is unchanged: PUBLIC_BASE_URL if set, else
// BASE_URL.
func (h *Handler) publicURL() string {
	if h.multiTenant && h.ws != nil && h.ws.PublicHost != "" {
		return "https://" + h.ws.PublicHost
	}
	if h.publicBaseURL != "" {
		return h.publicBaseURL
	}
	return h.baseURL
}

// workspaceURL is the origin of a link to a page of this workspace that is not a booking page: a
// video room, or a sign-in, password or invitation link. Single-tenant it is BASE_URL, where the
// admin console lives. Multi-tenant it is the workspace's own public host: those routes are
// HostWorkspace-scoped, so on the identity host they find no workspace (404), and row-level
// security hides the token from it.
func (h *Handler) workspaceURL() string {
	if h.multiTenant && h.ws != nil && h.ws.PublicHost != "" {
		return "https://" + h.ws.PublicHost
	}
	return h.baseURL
}

// SetSTTBaseURL sets the speech-to-text endpoint host used by the notetaker. Empty keeps
// the provider default.
func (h *Handler) SetSTTBaseURL(url string) {
	h.sttBaseURLCfg = url
}

// sttBaseURL returns the effective endpoint host. Resolved on read rather than at set
// time so a Handler built without SetSTTBaseURL (every test) still reports the real
// default rather than an empty string.
//
// In multi-tenant mode a workspace's own `stt_base_url` (written by the platform
// API, see tenant_settings.go) comes first, so an EU tenant's recordings go to the
// EU speech-to-text host regardless of what the process was booted with. Empty
// falls through to the process value, then the provider default — the same ladder
// single-tenant mode has always had, with one rung added on top of it.
func (h *Handler) sttBaseURL() string {
	if h.multiTenant && h.ws != nil {
		if v := h.tenantSettings().sttBaseURL; v != "" {
			return v
		}
	}
	if h.sttBaseURLCfg != "" {
		return h.sttBaseURLCfg
	}
	return stt.DefaultBaseURL
}

// SetDemoMode marks this instance as the public, self-resetting demo, which
// disables calendar/Zoom connect and is surfaced to the frontend via
// GET /v1/auth/status. Never set this on a real deployment.
func (h *Handler) SetDemoMode(v bool) {
	h.demoMode = v
}

// SetDemoResetInterval records how often the demo wipes and re-seeds, purely
// so DemoReset (an on-demand reset) can recompute the same "next reset at"
// estimate the periodic ticker uses.
func (h *Handler) SetDemoResetInterval(d time.Duration) {
	h.demoResetInterval = d
}

// SetDemoNextResetAt records when the next scheduled demo reset will fire,
// surfaced to the frontend via GET /v1/auth/status for a countdown.
func (h *Handler) SetDemoNextResetAt(t time.Time) {
	h.demoMu.Lock()
	h.demoNextResetAt = t
	h.demoMu.Unlock()
}

// getDemoNextResetAt returns the next scheduled demo reset time (zero value
// when not in demo mode).
func (h *Handler) getDemoNextResetAt() time.Time {
	h.demoMu.RLock()
	defer h.demoMu.RUnlock()
	return h.demoNextResetAt
}

// SetCalendar installs the platform-level provider registry (nil disables calendar
// integration). Every cached per-workspace copy is dropped, because each was
// derived from the registry being replaced.
func (h *Handler) SetCalendar(c *calendar.Service) {
	h.calMu.Lock()
	h.calBase = c
	h.calMu.Unlock()
	h.calCache.invalidate(h.cacheKey())
}

// getCal returns this workspace's calendar service, or nil when the instance has
// no providers configured.
//
// ⛔ It must not return calBase. Every provider operation reads
// calendar_connections and connection_calendars, which are TENANT tables, and the
// registry holds whichever handle boot gave it — the unbound one on a multi-tenant
// instance, which matches no row. Service.ForDB rebinds the Service and every
// provider in it, keeping the OAuth app configuration (D7).
func (h *Handler) getCal() *calendar.Service {
	return h.calCache.get(h.cacheKey(), func() *calendar.Service {
		h.calMu.RLock()
		base := h.calBase
		h.calMu.RUnlock()
		if base == nil {
			return nil
		}
		if !h.multiTenant {
			// One workspace, one handle: rebinding would allocate a second Service
			// and every provider in it for no behaviour change.
			return base
		}
		return base.ForDB(h.db)
	})
}

// getGoogleAuth returns the current Google OAuth config under a read lock.
func (h *Handler) getGoogleAuth() *oauth2.Config {
	h.authMu.RLock()
	defer h.authMu.RUnlock()
	return h.googleAuth
}

// getMicrosoftAuth returns the current Microsoft OAuth config under a read lock.
func (h *Handler) getMicrosoftAuth() *oauth2.Config {
	h.authMu.RLock()
	defer h.authMu.RUnlock()
	return h.microsoftAuth
}

// SetWebhookSvc replaces the default ephemeral-key webhook service with one
// backed by the configured encryption key.
func (h *Handler) SetWebhookSvc(svc *webhook.Service) {
	h.webhookSvc = svc
}

// isEmailEnabled reports whether this workspace has a real email sender; see sender.
func (h *Handler) isEmailEnabled() bool {
	_, enabled := h.sender()
	return enabled
}

// sender returns what this workspace's emails go out with at this moment, and whether it is a real
// sender. It is getMailer's, since in multi-tenant mode h.live says nothing about a single workspace,
// without the wrapper that a save of the settings swaps: an email sent with it goes where the check
// looked. While the settings cannot be read and there is no shared one, there is no real sender:
// nothing it sends goes out.
func (h *Handler) sender() (mailer.Mailer, bool) {
	m := h.getMailer()
	if live, ok := m.(*mailer.Live); ok {
		m = live.Current()
	}
	switch m.(type) {
	case *mailer.Noop, unreadMailer:
		return m, false
	}
	return m, true
}

func (h *Handler) writeError(w http.ResponseWriter, status int, msg string) {
	h.writeJSON(w, status, map[string]string{"error": msg})
}

// platformManagedMessage is the body of a refusal on a route whose subject is an
// INSTANCE credential rather than a tenant's own data (H1).
//
// Deliberately not managedRowMessage ("managed by your platform"), which answers a
// caller who reached a managed ROW they own the user of. This one is about a whole
// route, the caller has nothing there to own, and the platform's dashboard matches on
// the token — so it is a token, not a sentence.
const platformManagedMessage = "managed_by_platform"

// platformManagedBodyLimit caps what PlatformManagedFields reads before deciding. It
// matches the MaxBytesReader every settings handler applies to its own body, so this
// wrapper never truncates a body the handler would have accepted.
const platformManagedBodyLimit = 8 << 10

// PlatformManaged refuses a TENANT credential on a route that reads or writes an
// INSTANCE credential — the SMTP account, the Google OAuth client, Zoom, LiveKit,
// Stripe — every one of which is shared by every workspace on the process.
//
// ⛔ It is a multi-tenant-only refusal, and a single-tenant instance passes straight
// through: there the operator IS the instance, and these pages are the only way to
// configure it. On a multi-tenant instance the platform provisions those credentials
// (see docs/MULTI_TENANT.md) and a tenant admin has no business reading them, let
// alone replacing them: `PatchGoogleSettings` used to hot-reload the OAuth client
// PROCESS-WIDE, so one tenancy's PATCH re-pointed every other tenancy's calendar
// connect and OAuth login until the next restart.
//
// ⚠️ Applied at REGISTRATION rather than inside each handler, and named so a scan
// finds it: routes_platform_managed_test.go reads server.go and fails on any of these
// paths registered without a guard. A per-handler check would be invisible to that
// test, and the two settings handlers that shipped without `requireAdmin` are the
// standing evidence that copy-paste is how this class of check goes missing.
//
// Outside RequireAuth on purpose. The answer does not depend on WHICH credential the
// caller holds — no tenant credential may reach this route in this mode — so refusing
// before the credential lookup spends no database round trip on a request that cannot
// succeed. It costs the distinction between 401 and 403 for an anonymous caller, which
// discloses nothing the route table does not.
func (h *Handler) PlatformManaged(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.multiTenant {
			h.writeError(w, http.StatusForbidden, platformManagedMessage)
			return
		}
		next(w, r)
	}
}

// PlatformManagedFields is PlatformManaged for a route the platform owns only PART of.
//
// `PATCH /v1/settings/llm` carries both: `enabled` and `extra_instructions` are the
// tenant's (the dashboard's catalog offers exactly those two), while `endpoint`,
// `model` and `api_key` name the model provider this platform pays for. So the refusal
// is by FIELD PRESENCE, not by route: a body naming any of fields is 403, and a body
// naming none of them is the ordinary request it always was.
//
// ⚠️ Presence, not value. `{"api_key": ""}` is refused too, because a tenant that can
// send the key at all can CLEAR the instance's, and an empty string is how the existing
// handler spells "keep what is stored" — a refusal that only looked at non-empty values
// would let the least obvious of the three writes through.
//
// The body is read here and handed back to the handler as a fresh reader, because a
// consumed body is an empty one. The limit matches the handler's own MaxBytesReader so
// nothing this wrapper accepts is a body the handler would have rejected for size.
func (h *Handler) PlatformManagedFields(fields ...string) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !h.multiTenant || r.Body == nil {
				next(w, r)
				return
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, platformManagedBodyLimit+1))
			if err != nil {
				h.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			if len(body) > platformManagedBodyLimit {
				h.writeError(w, http.StatusRequestEntityTooLarge, "request body is too large")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))

			// A body this check cannot read as exactly one JSON object is refused here
			// with the 400 the handler would give, never passed through. The handler's
			// json.Decoder stops after the first value, so a body with trailing content
			// fails to parse here yet decodes there: forwarding it would let the handler
			// apply fields this check never saw. 400 rather than 403, because the
			// request is malformed, not forbidden.
			var named map[string]json.RawMessage
			if json.Unmarshal(body, &named) != nil {
				h.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			// ⛔ Case-insensitive, because the handler's decoder is: encoding/json binds
			// `"Endpoint"` or `"API_KEY"` to the `json:"endpoint"`/`json:"api_key"` fields,
			// so an exact-key lookup here let a tenant name a managed field in another case
			// and have the handler write it anyway.
			for k := range named {
				for _, f := range fields {
					if strings.EqualFold(k, f) {
						h.writeError(w, http.StatusForbidden, platformManagedMessage)
						return
					}
				}
			}
			next(w, r)
		}
	}
}

// requireAdmin resolves the authenticated caller and writes a 403 (returning
// ok=false, which the caller must check and return on) unless they're an admin.
// Every settings handler (branding/tracking/google/email/llm/storage/stripe/zoom/
// livekit/notetaker) must call this first, not repeat the check inline — copy-paste
// was exactly how GetEmailSettings shipped without it (a real, live gap, not a
// hypothetical one) while its sibling PATCH/test-connection handlers had it.
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) (AuthUser, bool) {
	user, ok := userFromContext(r.Context())
	if !ok || !user.IsAdmin {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return AuthUser{}, false
	}
	return user, true
}
