# Security model and assurance case

This document argues why District Scheduler meets its security requirements: what it
protects, from whom, where the trust boundaries are, how the design applies secure design
principles, and how it counters the common classes of implementation weakness. Each claim
names the code that implements it, and most are also entries in
[audit/claims.yaml](../audit/claims.yaml). Some of those entries are checked by CI on every
pull request (the "Deterministic claims guard" job in
[audit.yml](../.github/workflows/audit.yml)); the rest are for a reader to verify.

Related documents: [AUDIT.md](../AUDIT.md) (how to audit it yourself),
[MULTI_TENANT.md](MULTI_TENANT.md) (the multi-tenant contract in full),
[ARCHITECTURE.md](ARCHITECTURE.md) (how the system fits together),
[SECURITY.md](../SECURITY.md) (how to report a vulnerability).

## 1. What is protected

| asset | why it matters |
|---|---|
| Bookers' personal data: names, email addresses, intake answers, booking times | It belongs to the operator's customers, who never agreed to share it beyond the booking. |
| Calendar access: OAuth tokens for Google and Microsoft, CalDAV passwords | They grant read and write access to a host's whole calendar. |
| Service credentials: SMTP password, LLM and speech-to-text keys, Stripe, Zoom and LiveKit secrets, webhook signing secrets | Each one lets an attacker act as the operator toward a vendor. |
| Admin authority: sessions, API keys, MCP OAuth tokens | They control every setting and booking in a workspace. |
| Tenant separation (multi-tenant mode) | One workspace must never read or change another's rows. |
| The encryption root: `CALNODE_ENCRYPTION_KEY` and `CALNODE_RECOVERY_SECRET` | They unwrap every encrypted column. |

## 2. Threat model

Actors considered, and what each can reach:

- **An anonymous booker or visitor.** Reaches the public booking pages, the embed widget,
  `POST /v1/bookings`, the manage link they were emailed, and the optional booking
  assistant. Goals: book or cancel what they should not, read other bookings, inject
  content into pages or emails, exhaust resources.
- **A third-party page embedding the widget.** Runs its own script beside the widget. Goal:
  read or act through the booker's session on the scheduler.
- **A signed-in member or admin of one workspace.** Holds a session or a `cno_` API key.
  Goals in multi-tenant mode: reach another workspace's data, reconfigure the process for
  every tenant, or use the server to reach the operator's private network (SSRF).
- **A network attacker** between the scheduler and its vendors (calendars, SMTP, webhooks).
  Goal: read or alter traffic, or capture credentials.
- **A compromised or malicious vendor response** (calendar API, LLM, webhook receiver).
  Goal: get the server to act on attacker-chosen data.
- **A supply-chain attacker** targeting dependencies, the build or the published image.

Out of scope: an attacker with shell access to the host or the database superuser, the
operator's own TLS proxy, and the security of the vendors' services themselves.

## 3. Trust boundaries

1. **Internet to the server.** The server speaks HTTP behind the operator's TLS-terminating
   proxy. Everything arriving here is untrusted: headers, bodies, query strings, cookies.
   The client address is taken from forwarding headers only when the peer is in
   `TRUSTED_PROXY_CIDRS`.
2. **Public surface to authenticated surface.** `RequireAuth` (`internal/handler/auth.go`)
   accepts an `X-API-Key`, an `Authorization: Bearer` token or the session cookie, and
   every authenticated REST route sits behind it. The MCP endpoint (`/mcp`) has its own
   guard, an OAuth bearer token checked by `RequireBearerToken` and
   `MCPCallerMiddleware`. The manage page is authorized by an unguessable per-booking
   token, not by a session.
3. **Workspace to workspace (multi-tenant mode).** PostgreSQL row-level security under an
   application role that cannot bypass it is the boundary, not application code. See
   [MULTI_TENANT.md, "The isolation model"](MULTI_TENANT.md#the-isolation-model).
4. **Server to outside services.** Outbound calls to calendars, SMTP, webhooks, LLMs and
   CalDAV cross from the operator's network to someone else's; URLs a tenant can choose go
   through an address guard first.
5. **Process to database.** Secret columns are encrypted before they reach the database,
   so a database dump or backup alone does not disclose them.
6. **Source to published image.** CI builds the image from the reviewed commit and signs
   its provenance (see [VERIFYING.md](VERIFYING.md)).

## 4. Secure design principles, as applied

Saltzer and Schroeder's principles, with where each shows up:

- **Economy of mechanism.** One Go binary, no Redis, no broker, no separate API server
  (AUDIT.md section 1). Background work is an in-process queue on the same database.
  There is no LiveKit SDK on the server; its tokens are signed by a few dozen lines of
  code that can be read whole (`internal/livekit`).
- **Fail-safe defaults.** An unset `app.workspace_id` matches no row, so an unbound query
  returns nothing rather than everything. Startup refuses `MULTI_TENANT` on SQLite, without
  a second admin DSN, or with two DSNs naming one role. Production
  refuses to start without `CALNODE_ENCRYPTION_KEY` (`internal/keyvault`). An unknown
  `Host` is a 404, never a default tenant. When a selected conflict calendar cannot
  be read, the booking itself fails closed: it is re-checked against the external calendars
  before it is created and refused if that check fails (the slot list stays visible, marked
  as incomplete). Outgoing SMTP upgrades with STARTTLS unless the operator
  turns it off.
- **Complete mediation.** Every route registration declares its class (host-scoped,
  credential-scoped, platform), and a source-scanning test fails on one that does not
  (MULTI_TENANT.md, "Route classification"). A credential that resolves workspace A on
  workspace B's host gets 403. Host actions in a video room are re-authorized on each call
  (`authorizeHost`), not inferred from a badge.
- **Open design.** The code, the threat model and the claims manifest are public; nothing
  depends on the design being secret. Secrets are keys, not algorithms.
- **Separation of privilege.** Multi-tenant mode needs two database roles: an application
  role that is `NOBYPASSRLS` and owns no table, and a platform role used only for the few
  reads that must discover the tenant. Unwrapping the data key needs the platform secret;
  the recovery secret is a separate escrow path.
- **Least privilege.** The image is distroless and runs as UID 10001 with no shell
  (`Dockerfile.district`). Workflows start read-only and widen per job: only the `publish`
  job in `docker-publish.yml` may push packages, and it, the `tag` job in `release.yml`
  and the `scorecard` job in `audit.yml` are the only ones that may request an OIDC token
  (to sign the image's provenance, to sign a release tag with gitsign, and to publish the
  Scorecard result). In multi-tenant mode the routes that
  configure the whole process answer 403 to a tenant (MULTI_TENANT.md, "What a tenant
  credential cannot do").
- **Least common mechanism.** Rate-limit buckets key on the signed-in user, or on the
  workspace host and the client address, so on those routes one tenant cannot spend
  another's budget. The platform's own routes (sign-in with a provider, the session
  hand-off, OAuth registration and tokens) key on the client address alone, so there everyone
  behind one address shares a budget, across workspaces too. Visitors behind one address, or in
  one IPv6 /64, share the budget of a workspace's public routes. Credential lookups run on a
  separate handle from tenant-bound queries.
- **Psychological acceptability.** Safe paths are the easy ones: one environment variable
  enables a feature, the admin UI defaults to STARTTLS, and refusals name the field and the
  accepted value instead of failing silently.

## 5. How common weaknesses are countered

By class, following the OWASP Top 10 and the CWE Top 25:

| weakness | countermeasure | where |
|---|---|---|
| Broken access control (CWE-284, 639, 862, 863) | `RequireAuth` on every credential route; role checks for admin actions; row-level security per workspace; per-booking manage tokens; route-class test | `internal/handler/auth.go`, `internal/db/pair.go`, `internal/db/rls_proof_test.go`, `internal/server/routes_platform_managed_test.go` |
| SQL injection (CWE-89) | Every query uses placeholders (`?`, rebound to `$n` for PostgreSQL); no query is built from request text; the rebinder is fuzzed | `internal/db/rebind.go`, `internal/db/rebind_fuzz_test.go` |
| Cross-site scripting (CWE-79) | Public pages are rendered with `html/template`, which escapes by context; the admin app is Svelte, which escapes by default; a Content-Security-Policy limits where scripts load from | `internal/handler/templates`, `internal/server/security_headers.go` |
| Cross-site request forgery (CWE-352) | Session cookie is `HttpOnly`, `SameSite=Lax` and `Secure` on https; a same-origin check on state-changing requests that carry it; API keys are headers, not cookies | `internal/handler/session.go`, `internal/server/middleware.go` (`SameOriginCheck`) |
| Clickjacking (CWE-1021) | `frame-ancestors` and `X-Frame-Options: DENY` on pages that must not be framed; embedding is opt-in through `FRAME_ANCESTORS` | `internal/server/middleware.go` (the CSP), `internal/handler/book.go`, `manage_handler.go`, `tenant_index.go`, `mcp_oauth_authorize.go` (`X-Frame-Options`) |
| Open redirect (CWE-601) | Redirect targets (`next`, `return_to`) are checked against an allowlist; both validators are fuzzed in CI | `FuzzSSONextPath`, `FuzzReturnToFromRequest` in `internal/handler` |
| Server-side request forgery (CWE-918) | Webhooks, CalDAV on a multi-tenant instance and the download of an incoming email resolve through `netutil.ResolveSafe`, which refuses private, loopback, link-local and metadata addresses on every dial and redirect hop; refusals do not echo the address. CalDAV on a single-workspace instance, the AI endpoint and the video server may be on the operator's own network, so `ResolveNotMetadata` refuses only link-local and metadata addresses for them. A Microsoft user's token goes to the Graph API's own address only, also for the next page of a list and a redirect | `internal/netutil/netutil.go` |
| Credential storage (CWE-256, 257, 916) | Passwords hashed with bcrypt; API keys, magic-link and reset tokens stored as SHA-256 digests; secret columns sealed with AES-256-GCM under a data key wrapped by an Argon2id-derived key | `internal/handler/email_auth.go`, `internal/handler/apikey.go`, `internal/handler/magic_link.go`, `internal/keyvault/keyvault.go` |
| Weak randomness (CWE-330) | Tokens, keys, salts and nonces come from `crypto/rand` (256-bit session ids and API keys) | `internal/handler/session.go`, `internal/uid` |
| Timing side channels (CWE-208) | The metrics bearer token is compared with `subtle.ConstantTimeCompare` over digests; API keys and one-time tokens are looked up by their SHA-256 digest, so the comparison never touches the secret itself; login hashes a dummy password for unknown users so the response time does not reveal which emails exist | `internal/handler/metrics.go`, `internal/handler/email_auth.go` |
| Cleartext transmission (CWE-319) | Outbound HTTP clients verify certificates (no `InsecureSkipVerify` anywhere); SMTP defaults to STARTTLS and refuses to send AUTH credentials over an unencrypted connection, except to `localhost`, which Go's `smtp.PlainAuth` allows; in multi-tenant mode, webhooks require https for the configured URL and every redirect hop, and CalDAV requires https for every request; CalDAV follows redirects itself and sends credentials only while they stay on the original origin; HSTS on https responses | `internal/mailer/smtp.go`, `internal/handler/webhook_handler.go`, `internal/worker/worker.go` (`httpsOnlyRedirects`), `internal/caldav/caldav.go` (`WithHTTPSOnly`), `internal/caldav/webdav.go` |
| Authentication flaws (CWE-287, 307) | Rate limits on login, token, invite and reset endpoints; sessions expire and can all be revoked; the MCP OAuth server supports only PKCE with S256 | `internal/server/middleware.go` (`RateLimit`), `internal/handler/session.go`, `internal/handler/mcp_oauth.go` |
| Resource exhaustion (CWE-400, 770) | Request bodies are capped with `http.MaxBytesReader`, and replies of outside services with `netutil.DecodeReply` or an `io.LimitReader`; outbound dials and SMTP conversations have deadlines; per-bucket rate limits | handlers throughout, `internal/mailer/smtp.go` |
| Webhook forgery (CWE-345) | Outgoing webhooks carry an HMAC-SHA256 signature; incoming vendor webhooks (LiveKit, Stripe) are verified before they are acted on | `internal/webhook/webhook.go`, `internal/handler/livekit_*.go` |
| LLM prompt injection | The optional booking assistant only turns language into constraints; it sees computed availability, never raw calendar data, and books through the same deterministic code as the form | `internal/handler/booking_assistant.go` |
| Memory-safety weaknesses (CWE-119 family) | Go, built without cgo | `Dockerfile.district` (`CGO_ENABLED=0`) |
| Vulnerable or tampered dependencies (CWE-1104, 494) | Versions selected in `go.mod` and verified against `go.sum`; `pnpm-lock.yaml` with a frozen install; base images and GitHub Actions pinned by digest; Dependabot; `govulncheck`; gitleaks over the full history | `.github/dependabot.yml`, `audit.yml` |

## 6. How an algorithm is replaced

Every algorithm below except the incoming vendor webhooks and TLS is a standard one
chosen in code, not negotiated at run time, and none of those is configurable by an
operator. Incoming vendor webhooks are verified with whatever each vendor signs with, and
follow the vendor's protocol (second-last row). Replacing one is a code change;
what else it takes depends on whether stored values say which algorithm made them. TLS is
the exception: its versions and cipher suites are negotiated per connection, inbound by
the operator's proxy and outbound by Go's defaults (last row).

| where | algorithm today | marker on stored values | how it would be replaced |
|---|---|---|---|
| Session ids, API keys, one-time and manage tokens (`internal/handler/session.go`, `apikey.go`, `magic_link.go`, `password_reset.go`, `internal/booking`) | Random bytes from `crypto/rand` (256 bits for session ids and API keys); all but session ids stored as SHA-256 digests | none | Changing the generator alone needs nothing more: stored digests stay valid. Changing the digest is different, because a presented token is hashed with the current digest only, so every outstanding magic-link, reset and manage link stops working at once. To keep them valid until they expire, look up both digests for the longest lifetime in play (15 minutes for magic links, an hour for reset links, 60 days for manage links); sessions are stored as issued and are not affected. MCP OAuth codes, access tokens and refresh tokens (`internal/handler/mcp_oauth*.go`) use the same digest: codes and access tokens end with their expiry, but a refresh token has none, so both digests stay accepted until every refresh token issued under the old one is revoked or replaced. API keys never expire: a new digest would need a column naming the digest per key (or a new key prefix beside `cno_`), and both digests accepted until old keys are rotated. |
| Passwords (`internal/handler/email_auth.go` and the other `bcrypt` callers) | bcrypt at the library's default cost | yes: the hash string names the scheme and cost | Verify with whichever scheme the stored hash names and rehash with the new one after a successful login. The rehash-on-login step is not written yet; until it is, a new scheme reaches a user only when they set a password. |
| Secret columns (`*_enc`, `internal/secret` and the per-package copies in `gcal`, `caldav`, `calendar/microsoft`, `webhook`) | AES-256-GCM under the data key, nonce prepended, base64 | none on each value | No in-place switch exists. It would need a version prefix on new ciphertexts first, then a migration that decrypts every `*_enc` value and writes it back under the new scheme. The same applies to replacing the data key itself: `calnode rotate-key` (next row) re-wraps the data key but keeps it, and no command replaces it. A new data key also stops video room join links verifying, since they are signed with it and no migration re-signs them: accept both keys until the newest outstanding link expires (video row). |
| Data-key wrapping (`internal/keyvault`, table `crypto_keystore` from migration 00017) | Argon2id derives a key from the platform (or recovery) secret; AES-256-GCM wraps the data key | yes: each row stores `kdf`, its salt and `kdf_params`, plus a `dek_version` | Stronger Argon2id parameters: change the default and run `calnode rotate-key`, which re-wraps the data key without touching the data. It re-wraps the primary row only: where a recovery secret is configured, the recovery row keeps the old parameters, and no command re-wraps it yet, so that needs a code change as well. A different KDF: the stored `kdf` name is written but not yet read, so the unwrap code would have to start dispatching on it. `dek_version` is likewise recorded but unused. |
| Outgoing webhook signatures (`internal/webhook`, `internal/worker`) | HMAC-SHA256 over the body, per-webhook secret, sent as `X-Calnode-Signature: sha256=<hex>` | none: signatures are computed per delivery and not stored. On the wire, the header's `sha256=` prefix names the algorithm | Keep `X-Calnode-Signature: sha256=<hex>` exactly as it is and send the new signature in a separate header for a transition window, because a receiver that compares the whole header value would reject a header carrying two signatures. Drop the old header once receivers have moved. A webhook's secret is replaced by creating a new webhook and deleting the old one. |
| Video room join tokens and LiveKit tokens (`internal/livekit`) | Join links: HMAC-SHA256 under the data key. LiveKit access and admin tokens: HS256 JWTs under the LiveKit API secret, as LiveKit's protocol requires | join links: none; JWTs: `alg` header, which verification ignores (it accepts only HS256) | Join links carry an expiry but sit in emails and calendar events until the meeting, so a change invalidates the outstanding ones unless both are accepted until they expire. LiveKit token algorithms follow LiveKit; the API secret is replaced in the video settings, and tokens are short-lived. |
| Incoming vendor webhooks (Stripe, LiveKit, Resend) | Whatever each vendor signs with | the vendor's | Follow the vendor's own change, usually a header carrying several signatures during a transition. |
| TLS | Inbound: the operator's proxy. Outbound: Go's `crypto/tls` defaults (no cipher suites or versions pinned here) | n/a | Inbound is the operator's proxy configuration. Outbound changes with the Go version the image is built with. |

## 7. Evidence that the arguments hold

- **Tests that try to break the boundary.** The row-level security proof tests run against
  a real PostgreSQL in CI and assert that a bound handle cannot read or write another
  workspace's rows; the route-classification test reads the server's own route table.
- **Fuzzing.** Three validators that guard redirects and SQL rebinding are fuzzed on every
  pull request.
- **Static analysis.** `go vet`, `gosec`, CodeQL, `govulncheck` and `svelte-check` (which
  also fails on accessibility warnings) run in CI; gosec findings are fixed or annotated at
  the line with the reason.
- **Race detection.** CI runs the Go tests under the race detector for every package
  except `internal/handler`, and for a name-selected subset of the handler tests: the
  ones that exercise concurrent requests. The rest of the handler suite runs without it,
  because it takes over 20 minutes under the detector.
- **Coverage.** Statement coverage is measured on every pull request
  ([TESTING-COVERAGE.md](TESTING-COVERAGE.md)).
- **The claims guard.** `audit/claims.yaml` maps each security claim to the code and a
  way to check it. On every pull request the guard job re-runs the mechanical ones: no
  second server-database driver, every tenant table under a row-level security policy with
  its proof tests present, and clean `govulncheck`, `gosec` and `gitleaks` runs. The other
  claims are reviewed by people, not by CI.

## 8. Residual risk and assumptions

- The operator terminates TLS in front of the server and forwards the original `Host`.
  Without that proxy, sessions and booker data travel unencrypted between the browser and
  the server.
- In single-tenant mode the operator is trusted with everything: one deployment is one
  workspace, and the operator may point webhooks or CalDAV at plain http on their own
  network, or turn off SMTP encryption.
- Vendor services (calendar providers, email, LLM, speech-to-text) are trusted with the
  data the operator chooses to send them.
- The encryption root lives in the environment. Whoever can read the process environment
  can unwrap the secret columns.

This document changes in the same pull request as any change to the mechanisms it
describes (see [CONTRIBUTING.md](../.github/CONTRIBUTING.md), "Keep the docs honest").
