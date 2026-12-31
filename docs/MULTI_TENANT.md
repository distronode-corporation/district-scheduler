# Multi-tenant mode

One process, many isolated workspaces. `MULTI_TENANT` unset behaves exactly as it always has:
SQLite and single-tenant PostgreSQL are unchanged, and every existing test passes without
modification. That is a gate, not an aspiration.

## What it is

A `workspaces` table is the tenant root. Every application table carries a `workspace_id`, and
**PostgreSQL row-level security — not the query author — is what keeps one workspace out of
another's rows.** A query that forgets its predicate returns nothing rather than everything.

The tenant of a request is resolved from the request `Host` (each workspace has its own public
hostname) or from the credential it carries (API key, session, OAuth token, manage token, invite,
magic link), and every route says which of the two it uses.

## What it requires

- **PostgreSQL.** SQLite has no row-level security, so there is nothing to express the isolation
  with. Startup refuses `MULTI_TENANT` without a `postgres://` DSN.
- **Two roles, two DSNs.**

  | variable | role | used for |
  |---|---|---|
  | `DATABASE_URL` | application: `NOBYPASSRLS`, owns no table in the schema | every request |
  | `DATABASE_ADMIN_URL` | platform: schema owner, `BYPASSRLS` | migrations, RLS setup, cross-tenant reads, the worker's claim loop, the platform API |

  ⛔ **The two must not be the same role.** One role means the application owns the tables and
  every policy is inert against it — and nothing breaks: every request works, and it can also read
  every other workspace. That is the misconfiguration hardest to notice, so startup refuses it
  outright, along with an application role that is a superuser, has `BYPASSRLS`, or owns any table
  (`VerifyRoles`). The platform role is checked to genuinely bypass, because a platform role that
  does not silently does no background work at all.
- **Demo mode off.** Demo mode periodically wipes the database, which here is every tenant's data.
  The two are mutually exclusive and startup refuses both.

## Environment

| key | meaning |
|---|---|
| `MULTI_TENANT` | `1`, `t` or `true` turns it on. The value is parsed with `strconv.ParseBool`, and anything it rejects (`yes`, `on`) silently means off |
| `DATABASE_URL` / `DATABASE_ADMIN_URL` | the pair above |
| `CALNODE_PLATFORM_TOKEN` | bearer for `/v1/platform/*`. Unset ⇒ those routes 404 |
| `CALNODE_SSO_SHARED_SECRET` | HMAC key for the session hand-off. **Required** if Google or Microsoft login is configured: the callbacks hand off through it |
| `TRUSTED_PROXY_CIDRS` | networks whose forwarded headers are believed. Unset behind a proxy makes each workspace a single rate-limit bucket. The proxy has to pass `X-Forwarded-For` on, see [Rate-limit buckets](#rate-limit-buckets) |
| `CALNODE_ENCRYPTION_KEY` | as before, and it must travel with any workspace moved between instances |
| `BASE_URL` | the identity host (below) |
| `PUBLIC_BASE_URL` | **ignored**; each workspace's `public_host` replaces it |
| `PLATFORM_RETURN_ORIGINS` | comma-separated origins the calendar OAuth round trip may return the browser to. Unset ⇒ off, and a `return_to` is **refused**, not ignored |
| `ADMIN_SPA` | `on` (default) or `off`. `off` stops serving the embedded admin console, so the platform's own dashboard is the only admin UI. Multi-tenant only |
| `MEETING_RECORDING` | `off` (the multi-tenant default) or `on`. Off, there is no meeting recording, notetaker, or stored notes and transcripts on any workspace: the routes 404, the MCP server does not offer `get_meeting_notes`/`get_transcript`, and a workspace delete returns no `recording_object_keys`. A platform that hosts other organisations' meetings decides about recording them in its own terms, not through a per-workspace toggle. See DEPLOY.md |
| `METRICS_ALLOW_UNAUTHENTICATED_FROM` | comma-separated CIDRs whose requests may scrape `GET /metrics` with no bearer. Empty ⇒ off, and the bearer is the only way in |

### `METRICS_ALLOW_UNAUTHENTICATED_FROM`

`GET /metrics` is bearer-gated on `METRICS_TOKEN` and answers **404** without it. This
setting is for a collector that cannot send that token.

Set it to the networks the collector dials from, as a comma-separated list of CIDRs or
single IP addresses, and those requests are served without a bearer. The bearer still
works, and outside these networks the answer is still the 404.

⛔ **Matched against the TCP peer, never a forwarded header** — not `X-Forwarded-For`, not
`CF-Connecting-IP`, and not the trusted-proxy-resolved client IP that
`TRUSTED_PROXY_CIDRS` produces for the rate limiter. Here the address *is* the credential,
so it has to be the one value in a request a client cannot choose; reading a header would
let anyone who can reach the endpoint claim to be the collector by asserting it. The rate
limiter can afford the opposite trade because the worst outcome of a forged value there is
a shared bucket.

⚠️ **So the endpoint must not be reachable THROUGH a proxy inside the allowed range**, or
every request arrives wearing that proxy's address. Let the collector dial the instance
directly, and keep the proxy's own address out of the list.

An unparseable entry is logged and dropped rather than fatal, following
`TRUSTED_PROXY_CIDRS`: that network cannot scrape anonymously, and the other entries stay
in use. When every entry parses, the boot log names the list.

### `ADMIN_SPA`

A platform whose own console already has every admin surface does not want a second,
parallel one on each tenant host. `ADMIN_SPA=off` answers **404** on `GET /admin`,
`GET /admin/` and every path under it. Nothing else moves: `/favicon.ico`, the public
booking pages, the embed widget, the LiveKit room and the whole `/v1` tree are untouched,
and the routes stay **registered** — the 404 is served through the same middleware chain
as every other response, so request ids, logging and the security headers are unchanged.

⚠️ **The bare root is the exception.** `GET /{$}` used to redirect
to `/admin/`, so with the console off it was a bare 404 — on a tenant's own public host,
where a 404 says "no such path" and what is true is "the console that used to be here is
gone". Trimming a booking link back to the domain is a thing people do, and it read as a
broken host. The root now serves a **neutral index**: the workspace's public, active event
types, each linking to `/book/<slug>`, on the booking pages' own stylesheet and branding,
translated through the same plumbing, `noindex`, under the strict public CSP. A workspace
with nothing public gets the same page and one sentence — an empty workspace is not a
missing one, and the unknown-host 404 (which still fires, in `Scoped`, before the handler
runs) already carries that other answer. It lists nothing the booking pages do not already
publish to the same audience: no host names, no descriptions, no counts.

⛔ **No route was added or removed.** `GET /{$}` is the same registration; only the handler
behind it changes, and the classification totals still read **185 routes: 30 host-scoped,
108 credential-scoped, 39 platform, 8 allowlisted**. With the console **on**, in either
mode, the root is the redirect to `/admin/` it has always been, and a single-tenant
instance never reaches the index at all because `ADMIN_SPA=off` is ignored there.

Values are `on` and `off` only. `true`/`false` are refused at boot, along with anything
else that is neither: the fallback is `on`, so a value nobody can read exactly would
serve the console the operator wrote the variable to remove.

⛔ **It is ignored on a single-tenant instance**, which has no other admin UI — a
self-hoster would be locked out of their own installation. A stray `ADMIN_SPA=off`
there is a startup warning saying it did nothing, not a refusal.

⛔ **With the console off, an SSO hand-off needs an explicit `next` OUTSIDE `/admin`.**
The default destination is `/admin/`, which now 404s, so a hand-off without one answers
404 **before minting the session** rather than seating a session and landing the person
on a dead end — the token is single-use, so a redirect into a 404 could not even be
retried. The calendar connect round trip
(`?next=/v1/calendar/connect?provider=…&return_to=…`) is unaffected, and so is any other
explicit `next` that lands outside the console.

⛔ **An explicit `next` under `/admin` is refused too.** A client that sends `next=/admin/`
would otherwise pass the guard, and the person would land on the 404 with the token spent
and the session already seated. The comparison is on the
normalised path (percent-decoded, `..` resolved, case-sensitive because `ServeMux`
matches bytes), so `/%61dmin/` is refused and `/admin/../book/x` is allowed — it lands
outside the console, which is what the browser would do with it too.

### `PLATFORM_RETURN_ORIGINS`

A platform that has replaced the admin SPA with its own pages still sends the person through
this instance for a calendar connection, because the OAuth redirect needs the session cookie
that lives here. Without this setting the callback finishes on `/admin/calendar`, which is a
page that platform no longer shows. Set it to the console's own origins
(`https://console.example.com,https://console.eu.example.com`) and
`GET /v1/calendar/connect?provider=…&return_to=…` will finish the round trip there instead,
with `?calendar=connected` or `?calendar=error&reason=…`. Each entry is `scheme://host[:port]`
with no path, query or fragment, `https` unless the host is `localhost`/`127.0.0.1`, and a
malformed one is fatal at boot rather than a silently dead allowlist.

The security rule is that the destination is only ever a value that came **out of the
encrypted OAuth state**. `return_to` is checked against this list at connect time, by an
authenticated request, and then carried inside the state the provider hands back; the callback
never reads it from its own URL. The match is the whole origin compared byte for byte — a
prefix match would accept `https://console.example.com.evil.test`, and an open redirect out of
an OAuth callback is a better prize than most bugs in a scheduler. With the list empty, a
`return_to` is a 400 rather than a no-op, so a platform pointed at an instance nobody
configured for it finds out on the first attempt instead of on the landing page.

## The isolation model

Three layers, and each catches what the others cannot.

1. **Row-level security.** Every tenant table has `ENABLE ROW LEVEL SECURITY` and one policy
   comparing `workspace_id` to `current_setting('app.workspace_id', true)`. An unset or empty
   setting matches no row, so an unbound statement is silently empty rather than silently global.
   ⚠️ Both `ENABLE` and `FORCE ROW LEVEL SECURITY` are set at boot (`db.EnableRLS`), and only
   with `MULTI_TENANT`, never in the migration. `FORCE` applies the policy to the table owner
   too, and in single-tenant mode the ordinary DSN *is* the owner: a deployment whose DSN is
   not a superuser would go blind. `workspaces` and `refunds_returned_outside` are enabled
   without `FORCE` (item 3).
2. **Per-statement binding.** A handle from `OpenPair` carries a workspace. Before each statement
   it takes a pooled connection, runs `SELECT set_config('app.workspace_id', $1, false)`, runs the
   statement there, and releases the connection when the statement finishes. Nothing is pinned
   between statements, so a handle is safe to copy into a goroutine that outlives its request.
   ⛔ `Prepare` is refused on a bound handle: a prepared statement is re-prepared on whatever
   connection the pool hands it, which would run unbound — silently empty rather than an error.
3. **Explicit predicates where there is no policy.** Four tables have no `workspace_id` and no
   row-level security, because they hold no tenant data: `crypto_keystore` (one wrapped key per
   process), `goose_db_version` (migration bookkeeping), `oauth_clients` (a registration belongs
   to the client application; the grant per tenant is in `oauth_access_tokens`) and `sso_nonces`
   (a token id is global: the question "has this token been spent" must not depend on which
   workspace it names). Statements on them use the table's own columns.
   `workspaces`, the tenant root, has no `workspace_id` either, its `id` is the workspace: every
   role may read it under a SELECT-only policy, and only the platform handle writes it.
   `refunds_returned_outside` names a workspace and still has no policy: row-level security is on
   for it, so the application role neither reads nor writes it, and its rows outlive the
   workspace. It is looked up by the payment, not by the workspace.
   The platform handle bypasses the policies, so there the statement itself has to keep to the
   tenant: the platform API's handlers name `workspace_id`. What works for all tenants at once
   does not, on purpose: the worker's queue and cleanups, and the lookups that find out the
   tenant (below).

### The platform handle, and the one rule about it

The platform handle bypasses the policies. Two consequences that have each caused a real bug here:

- ⛔ **Every INSERT through it must name `workspace_id`.** It binds the empty string, so an unnamed
  column resolves to `''` and the row fails its foreign key. A route that writes on the platform
  handle and omits the column does not silently misfile the row — it fails — but it fails at the
  database, far from the omission.
- ⛔ **A tenant-scoped handle must be derived from the APPLICATION handle, never from the platform
  one.** Binding a workspace onto a bypassing role produces a handle that *names* a tenant without
  being *confined* to it: `WHERE id = 1` then matches every workspace's row and returns an
  arbitrary one. Reads are the failure mode, and they are silent.

### Reads that must not be bound

**A read whose job is to discover the tenant cannot be bound to it.** Credential lookups —
`api_keys`, `sessions`, OAuth bearer tokens — run on the platform handle and select the user's
`workspace_id` alongside. This is why those uniques stay global while `users(workspace_id, email)`,
`event_types(workspace_id, slug)` and `teams(workspace_id, slug)` become composite.

## Route classification

Every registration declares its class, and a source-scanning test fails on one that does not:

| class | tenant from | examples |
|---|---|---|
| host-scoped | `Host` → `workspaces.public_host` | the booking pages, public event-type reads, `POST /v1/bookings`, `/manage/{token}`, `/admin/*` |
| credential-scoped | the verified caller | the whole authenticated API |
| platform | nothing, on purpose | `/healthz`, `/readyz`, `/version`, `/metrics`, `/.well-known/*`, `/oauth/*`, `/mcp`, `/v1/platform/*`, the OAuth login callbacks, the vendor webhooks |

An unrecognised host is a **404**, never a fallback to a default tenant: falling back would serve
one tenant's booking page on any domain pointed at the instance. A credential that resolves
workspace A on workspace B's host is **403 `{"error":"workspace mismatch"}`**. A suspended
workspace answers **503** with `Retry-After` on its public and admin surfaces.

## What a tenant credential cannot do

Every route below is an ordinary credential route that a workspace admin's session or
`cno_` API key reaches. In **single-tenant mode nothing here applies**: the operator is the
instance, and these are the only surfaces they have to configure it with. In multi-tenant
mode the platform owns each of them, and the refusal lives in the fork rather than only in
the platform's own console — because a workspace admin can mint a raw API key for
themselves and call the fork directly, so a console-side allowlist protects the console and
not the instance.

| surface | multi-tenant answer |
|---|---|
| `GET`/`PATCH /v1/settings/{email,google,zoom,livekit,stripe}`, `POST /v1/settings/email/test` | **403** `{"error":"managed_by_platform"}` |
| `POST /v1/settings/llm/test` | **403** `{"error":"managed_by_platform"}` |
| `PATCH /v1/settings/llm` naming `endpoint`, `model` or `api_key` | **403** `{"error":"managed_by_platform"}`; `enabled` and `extra_instructions` are the tenant's and are unaffected |
| `GET /v1/settings/llm` | answers without `endpoint`, `model` or `api_key_set`; `enabled`, `configured`, `active` and `extra_instructions` stay |
| `PATCH /v1/settings/notetaker` naming `stt_api_key` | **403** `{"error":"managed_by_platform"}`; the `enabled` toggle is the tenant's and is unaffected |
| `GET /v1/settings/notetaker` | answers without `stt_api_key_set` or `stt_base_url`; `enabled` stays |
| `PATCH /v1/settings/tracking` with a non-empty `head_html` | **400** `{"error":"managed_by_platform"}`; the GA4/GTM id fields stay |
| `POST /v1/webhooks` with an `http://` URL | **400**; https only |
| `POST /v1/calendar/caldav/connect` with an `http://` `server_url` | **400**, naming the field and the accepted scheme |
| `POST /v1/calendar/caldav/connect` to a private, loopback, link-local or metadata address | the ordinary "could not reach the CalDAV server", with no address in it |
| `PATCH /v1/event-types/{slug}` changing `slug` | **409** `{"error":"renaming an event type's booking link is not available on this deployment"}`, booked or not; resubmitting the current slug is the no-op it always was, and every other field is the tenant's |

The reasoning, per row:

- **The five credential pages configure the PROCESS, not the workspace.** `server_settings`
  is per workspace, so they look self-scoped; what each one names is not. The SMTP account
  every tenancy sends through, the OAuth client every tenancy's calendar connect and login
  uses, the Zoom app, the LiveKit server, the Stripe account. `PatchGoogleSettings` made
  that concrete: it hot-reloaded `calendar.Service` and the Google OAuth config on the
  process, so one workspace's PATCH re-pointed every other workspace's calendar and login
  until the next restart. That hot reload is now skipped entirely in this mode, as a second
  guard behind the 403 — the row is still written and still applies to that workspace.
- **The LLM split is by field because the page is.** `enabled` and `extra_instructions` are
  the workspace's own summariser settings; `endpoint`, `model` and `api_key` name the model
  provider the platform pays for. An empty `api_key` is refused too: `""` is how the handler
  spells "keep the stored one", so a tenant that can send the field can clear the
  instance's. ⛔ **`POST /v1/settings/llm/test` is blanket-refused rather than split**, and
  it is the sharpest route in the set: it dials whatever `endpoint` the body names, and an
  empty `api_key` makes it read the STORED key and dial with it — a request to a
  tenant-chosen host, carrying the platform's credential. With the PATCH's fields managed
  there is nothing left here for a tenant to test.
- **The notetaker splits the same way.** `stt_api_key` is written to the singleton
  `server_settings` row, so a tenant-supplied speech-to-text credential is what every OTHER
  tenancy on the deployment would then transcribe through; the `enabled` toggle beside it is
  the workspace's own and is the only thing the console offers on that page, which is why
  refusing the route was not an option. ⚠️ The GET drops `stt_base_url` as well as the key
  flag, and the URL is the less obvious of the two: `sttBaseURL()` answers the workspace's
  own value when it has one and the process value otherwise, and the response cannot say
  which — so a workspace that never set one read the instance's vendor host back as if it
  were its own.
- **`head_html` is refused AND ignored.** It injects raw HTML into the `<head>` of the
  workspace's booking pages and relaxes that page's CSP to fit it — on the operator's
  domain, on a page that collects card details. A row that already holds one stops
  rendering at read time, so a value written before this shipped (or restored by an import)
  needs nobody to save the page.
- **Webhook URLs must be https.** A booking payload carries the attendee's name, email
  address and intake answers. A self-hoster posting to their own machine over plaintext is
  their own data on their own network; a tenant's URL sends the operator's customers'
  details off the operator's network. The rule holds at delivery too: the worker's client
  refuses a redirect to anything but https (`httpsOnlyRedirects`, `internal/worker`),
  because a 307 or 308 would resend the payload to the new URL.
- **CalDAV requires https, and resolves through the strict guard.** Two separate checks
  answering two separate questions: whether the credential travels in clear, and which
  addresses may be reached. CalDAV authenticates with HTTP Basic, so the app-specific
  password is on the wire in every request — over `http://` to a permitted public host that
  is a disclosure the address guard has no opinion about, so the connect form takes only
  https here (single-tenant keeps `http`, where it is the operator's own password on their
  own network). The scheme check runs BEFORE the dial; run after, it would be a nicer error
  message on a password already sent. `server_url` is a bring-your-own-server
  field, so single-tenant keeps the narrow metadata-only block: a Nextcloud or Radicale on
  the operator's LAN is the intended configuration. Here the string is a tenant's and the
  private network it reaches is the operator's, so every dial and every redirect hop goes through `netutil.ResolveSafe`, the
  guard webhook delivery already uses. ⛔ The error text is part of the fix: connect-success
  versus connect-failure, times a hostname the caller controls, is a port scan, so a refused
  dial produces the same sentence an unreachable server produces and names no address.
- **A booking link is never renamed.** Upstream lets an event type's slug change until its
  first booking, because a booking is the first evidence the URL reached anyone. Here the
  platform is that evidence from the moment the event type exists: it addresses each
  tenant's event types by slug and builds booking URLs from them, so a rename breaks booking with no booking row to have
  warned about it. ⚠️ The refusal is on a CHANGE, not on the field: the embedded editor
  submits every field on every save, so the current slug (or a spelling slugify maps onto
  it) is accepted and ignored. The admin SPA still shows the field, because nothing it
  already fetches tells it which mode it is in; the server's answer is the guard.

⛔ **Everything NOT on that list is deliberately reachable, and it is what the platform's own
console calls**: branding, the storage toggle, the notetaker toggle, the tracking ids, the
two LLM fields, and every `/v1/{event-types,bookings,users,teams,availability-*,webhooks,
api-keys,calendar,recordings}` route. Guarding one of them would break the console in
multi-tenant mode only, which is the mode nobody runs locally.
`internal/server/routes_platform_managed_test.go` reads `server.go` and asserts both
directions, and fails on a `/v1/settings` route that is in neither table.

### Rate-limit buckets

In multi-tenant mode a request that `RequireAuth` has checked counts per **user**: the bucket
is the workspace id and the user id, so all of a user's API keys and sessions share it. Every
other request counts per **workspace host and resolved client IP**, with or without an API key, a
bearer value or a session cookie. An IPv6 client counts per /64, on a single-tenant instance too.

The address is the right identity for an anonymous booker and the wrong one for an API
caller. A platform reaches every tenant host from a small number of egress addresses, so
keyed on the address alone all of its authenticated traffic to one tenant would share a
single budget, and the busiest caller would spend it for everyone else. That is why a rate
limited route that needs a sign-in puts `RequireAuth` outside the limiter.

The platform's own routes (sign-in with a provider, the session hand-off, OAuth registration and
tokens) count by client address across all workspaces. The sign-in and hand-off handlers still
enforce their own workspace checks. Starting a provider sign-in, its callback and the hand-off have a limit of 60 a minute
each, so that an office behind one address can sign in at the same time. Each limiter remembers at most 10,000
callers; when it is full, a new caller takes another one's place. Single-tenant is unchanged:
the client IP alone.

**Every proxy in front has to pass the client's address on.** With a CDN and then your own proxy,
the header has to arrive as `X-Forwarded-For: <client>, <CDN address>`. Some proxies replace the
header instead of adding to it. Caddy does that unless the sender is listed in the
`trusted_proxies` of its `reverse_proxy` block, so list the CDN's ranges there as well as in
`TRUSTED_PROXY_CIDRS`. If the client's address does not arrive, all visitors of a workspace share
one bucket, a server that calls the public endpoints for that workspace shares it with them, and
all sign-ins with a provider share one for the whole instance.

## The platform API

Identity host, `Authorization: Bearer $CALNODE_PLATFORM_TOKEN`, constant-time compare. With the
token unset — or on a single-tenant instance — every route **404s**, so a prober cannot tell a
control plane from an instance that has none. A wrong token is 401.

### `POST /v1/platform/workspaces` → 201

```json
{
  "id": "acme", "slug": "acme", "public_host": "book.acme.example", "region": "us",
  "owner_email": "owner@acme.example", "owner_name": "Owner", "owner_timezone": "America/Toronto",
  "defaults": {
    "embed_allowed_origins": ["https://acme.example"],
    "webhook": { "url": "https://hooks.acme.example/in", "secret": "<optional hex>",
                 "fields": ["id", "start_at"] },
    "event_type": { "slug": "intro", "name": "Intro call", "duration_minutes": 30,
                    "min_notice_minutes": 60, "max_future_days": 60,
                    "availability": [{ "day_of_week": 1, "start_time": "09:00", "end_time": "17:00" }] },
    "livekit_url": "...", "livekit_api_key": "...", "livekit_api_secret": "...",
    "stt_base_url": "...",
    "smtp": { "host": "...", "port": "587", "user": "...", "pass": "...",
              "tls": true, "starttls": false, "from": "...", "from_name": "..." },
    "llm": { "endpoint": "...", "model": "...", "api_key": "...", "enabled": true,
             "extra_instructions": "..." }
  }
}
```

Response: `{"api_key": "cno_…", "webhook_secret": "…"}` — **shown once**. One transaction creates
the workspace row, its `server_settings` row (`id = 1` per workspace, so existing `WHERE id = 1`
reads need no change), the owner (with `iana_timezone = owner_timezone`, because availability is
local `HH:MM` and defaulting the zone would move the workspace's hours), the first API key, the
webhook subscribed to every event except `booking.rsvp`, the default event type, and the owner's
working hours. Either the tenant exists complete or it does not exist.

`defaults.smtp.starttls` left out means on unless `tls` is true, the same default as
`EMAIL_SMTP_STARTTLS`; plaintext SMTP needs an explicit `false`. `PATCH /v1/settings/email`
treats an omitted `smtp_starttls` the same way for a new server, and keeps the stored
choice while `smtp_host` and `smtp_tls` stay the same.

⛔ **`defaults.event_type.availability` becomes the OWNER's working hours, not the event type's.**
The rules are written as global rules (`event_type_id` NULL) belonging to the owner, despite where
the field sits in the body. Slot generation offers the union of a host's global rules and the event
type's own, so hours seeded against the event type would stay on offer whatever the owner sets as
their working hours. The owner is created in the same transaction, so there are never existing
global rules for these to collide with.

`defaults.embed_allowed_origins` and `defaults.stt_base_url` are per workspace and are READ: the public
booking endpoints' CORS allowlist is the one stored for the workspace whose host the request names (an
empty list means any origin, and a host no workspace owns gets no `Access-Control-Allow-Origin` at all,
never `*`), and the notetaker sends that workspace's recordings to its own speech-to-text host, falling
through to `STT_BASE_URL` and then the provider default when the column is empty. In this mode
`EMBED_ALLOWED_ORIGINS` is not consulted.

`day_of_week` is 0 = Sunday. A duplicate `id`, `slug` or `public_host` is 409, and the losing
attempt leaves nothing behind.

### The rest

| route | notes |
|---|---|
| `GET /v1/platform/workspaces/{id}` | the row: `id, slug, public_host, region, status, created_at, updated_at` |
| `PATCH …/{id}` | `public_host`, `status` (`active`\|`suspended`), `slug`. Nothing else: the id is referenced by every tenant row and the region is where the data physically is |
| `DELETE …/{id}` | cascades every tenant table; responds `{"recording_object_keys": [...]}` because objects in storage cannot cascade and deleting them is the caller's job. **409** `unfinished_refunds` while a refund is owed, and **409** `open_checkouts` while a booking can still be paid for, see below. **409** `workspace_busy` when a booking is being changed at that moment: nothing was deleted, send it again |
| `POST …/{id}/refunds/{bookingId}/retry` | queue a refund again that will not finish by itself, see below |
| `POST …/{id}/refunds/{bookingId}/returned` | record that an unfinished refund's money went back without Stripe, see below |
| `POST …/{id}/export` | one JSON document, tables in replay order |
| `POST …/{id}/import` | 409 unless the workspace is empty |
| `DELETE …/{id}/attendees?email=` | erasure, counts per table |

### Unfinished refunds

A workspace is not deleted while it owes a booker money: the cascade would take the booking,
its payment intent and the job that retries the refund. `DELETE …/{id}` then answers **409**
and changes nothing:

```json
{
  "error": "unfinished_refunds",
  "message": "This workspace has 1 refund that is not finished. Wait until every refund is finished, retry it, or record that the money went back another way, then delete the workspace.",
  "count": 1,
  "refunds": [
    { "booking_id": "…", "amount_paid_cents": 5000, "amount_paid_currency": "usd",
      "state": "failed", "last_error": "Stripe returned HTTP 400" }
  ]
}
```

An unfinished refund is a cancelled booking with a payment intent whose `payment_status` is
still `paid` or `refunding`, however old it is and whatever its `stripe.refund` job says.
`refunds` lists the 50 that changed longest ago; `count` is all of them. No booker details are
in it, and `last_error` (absent when there is none) is one of a few fixed sentences: Stripe's
own message is in the `jobs` row and the server log.

| `state` | meaning |
|---|---|
| `waiting` | queued, not tried by the worker yet; or, with a `last_error`, accepted by Stripe and read again every hour until it ends, which can take days: `Stripe has not finished the refund yet`, or why it could not be read last time |
| `retrying` | the worker has tried and will try again, or is trying now |
| `failed` | every attempt failed, or Stripe could not complete the refund (`last_error` has its reason); nothing will try again |
| `not_queued` | no job is queued now; with `REFUND_SWEEP_ENABLED` on (DEPLOY.md), the worker may queue one for a booking changed in the last 7 days |

`failed` needs a retry, and so does `not_queued` unless the worker queues the refund itself:

**`POST …/{id}/refunds/{bookingId}/retry`** → 200 `{"booking_id": "…", "state": "waiting"}`
queues the refund again with ten fresh attempts. The body is `{"actor": "...", "reason":
"..."}`, both required (up to 200 and 500 characters), because the platform token names no
person. The change is logged with them, the booking, the amount and the time. Keep booker
details out of `reason`.

If the refund itself failed at Stripe, the retry makes a new one, once. Otherwise the
idempotency key does not change, so within about a day of the first attempt Stripe may
repeat the answer it stored for it, a refusal included. After that the retry is a new request,
and a payment already refunded in full is recorded as refunded, never refunded twice. So when
the money can only go back another way, refund the payment in the Stripe dashboard if Stripe
allows it, then retry. A refund Stripe cannot complete at all keeps the workspace from being
deleted until the money went back another way and that is recorded:

**`POST …/{id}/refunds/{bookingId}/returned`** → 200 `{"booking_id": "…", "payment_status":
"returned_outside_stripe", "record_id": "…", "amount_paid_cents": 5000, "amount_paid_currency":
"usd", "recorded_at": "…", "existing_record": false}` records that the booker has the money back, by a bank transfer for
example. Look the payment up in Stripe first: this server sends nothing to Stripe and cannot
check the claim, and it never refunds the booking afterwards. The body is `{"actor": "...",
"reason": "..."}` with fixed values, and anything else is **400**:

- `actor`, the work role that says so: `finance`, `support` or `other`;
- `reason`, the way the money went back: `bank_transfer`, `cash` or `other`.

The amount recorded is the full amount paid; there is no partial record. Details belong in your
own ticket, not here. The booking's `payment_status` becomes
`returned_outside_stripe`, which the booking API, the MCP tools, the admin app and the export
show, and it no longer blocks the delete.

The record goes into `refunds_returned_outside` together with that change. Its columns are the
record's id, the workspace id, the booking id, the Stripe payment intent id, the amount, the
currency, `actor`, `reason` and the time. **It stays after the workspace is deleted, and nothing
removes it automatically.** It has no name, no email address and no free text, so erasing an
attendee does not touch it; the payment intent id can lead to the payer for someone with access to
that Stripe account. It is not in the export, and no route reads it: it is there for whoever has
the platform role's access to the database. If Stripe reports later that a refund of this payment
did succeed, the server logs a warning with the booking and refund ids and changes nothing. It can
do so only for a refund this server made and whose id it saved, and only while the booking is there,
not after its workspace is deleted: no warning proves nothing. After a delete, look in Stripe.

**A payment has one record.** Export the workspace again after recording, and never import a
document made before the record: the money can then go back twice (see Import below).

If that did happen, the record still helps in one case: on the instance that holds it, for a
booking that was already cancelled in the document. The booking is `paid` again and blocks the
delete. Send the `returned` request again: the
booking is marked with the first record, whose `actor`, `reason` and time stay as they are, and
the answer has that record's id and time and `"existing_record": true`. A retry is refused with
**409** `recorded_as_returned`, and the worker's sweep (`REFUND_SWEEP_ENABLED`) leaves such a
payment alone. When the restored booking's id, amount or
currency is not the recorded one, the answer is **409** `record_differs` and nothing changes.

Both answer **404** for a booking that is not in that workspace, **409**
`{"error": "no_unfinished_refund", "message": "…"}` when nothing is owed, and **409**
`{"error": "refund_in_progress", "message": "…"}` while an attempt is queued or running.

A booking that is paid and not cancelled does **not** block the delete, because it is not owed
back: cancel the ones that will not take place first, which refunds them.

### Open checkouts

A booker can pay for up to 31 minutes after the checkout opened, also when the booking was
cancelled meanwhile, and a payment that arrives after the workspace is gone has no booking to
be recorded on. With no refund unfinished, `DELETE …/{id}` therefore answers **409** while a
booking waits for its payment, until Stripe has said how its checkout ended: paid, expired or
failed. As a rule that is half an hour after the last booking, when an unpaid checkout has expired.
A bank debit, or another payment that takes longer, can take days. The delete is refused for 21 days
after the booking at most, and for 45 minutes when the booking has no checkout yet:

```json
{
  "error": "open_checkouts",
  "message": "This workspace has 1 booking that can still be paid for. Nothing was deleted. Try again when Stripe has said how its checkout ended, at the latest after 2026-10-15T10:00:01Z.",
  "count": 1,
  "payments_under_way": 0,
  "retry_at": "2026-10-15T10:00:01Z"
}
```

`payments_under_way` counts the bookings among them we know a slow payment of: Stripe has said
that the checkout is complete and the money is not there yet. `retry_at` is when the last of them
is over at the latest, so ask again before that: after half an hour, then once a day. The delete
goes through as soon as Stripe has said how each checkout ended. A payment that comes after the hold
is refunded first, which the delete waits for as well (`unfinished_refunds`). A new paid booking
moves `retry_at`, so suspend the workspace (`PATCH …/{id}` with `{"status": "suspended"}`) or
deactivate its paid event types first. A booking paid meanwhile is an ordinary paid booking: cancel
it if it will not take place.

Up to version 0.10.1 an expired checkout was not recorded. After the upgrade such a booking still
holds the delete for the rest of its 21 days. Resend its `checkout.session.expired` event in the
Stripe dashboard if you cannot wait.

⚠️ The delete waits for Stripe's events. After an outage, or with failed deliveries in the Stripe
dashboard, resend those: that ends the wait. A payment whose event arrives after the delete has to
be refunded in Stripe.

A delete also ends the retries of a Zoom meeting that could not be deleted yet (`zoom.delete`
jobs), and of a reassigned booking's event on its former host's calendar, or an event that could
not be saved (`calendar.delete` jobs). It is not refused for that; such a meeting has to be
deleted in Zoom, and such an event in that calendar.

### The member API

The identity provider — not this instance's credential routes — owns who is in a workspace
and what they may do there. Each of its people acts here as their own user, holding a
platform-minted key, so a booking, a log line and an API call all name a person rather than
a shared service account.

#### `POST …/{id}/users` → 200

```json
{ "email": "ada@acme.example", "name": "Ada Lovelace", "role": "admin", "timezone": "America/Toronto" }
```

Response: `{"id": "...", "email": "ada@acme.example", "name": "Ada Lovelace", "role": "admin", "created": true}`.

An upsert on `(workspace_id, email)`. The address is lower-cased and trimmed; an empty or
malformed address, an empty name, a role outside `owner|admin|member`, or a `timezone` that
is not an IANA name is **400**. `timezone` is optional.

On an existing user: `name` is overwritten, the role is applied, and `archived_at` is
cleared — an upsert is the statement "this person is in this workspace", so a returning
member comes back. `iana_timezone` is written **only when `timezone` was sent**, because a
zone is something a person sets in their own profile and a sync that omits it must not
reset it. `email_login` is never touched: whether somebody may sign in with a password is a
fact about this instance's login, not about the directory.

⛔ **`role: "owner"` is a TRANSFER.** The same transaction sets `is_owner = 0` on every
other user of the workspace, so exactly one owner exists before and after — the invariant
the workspace's own `POST /v1/users/{id}/transfer-ownership` maintains holds here too.

⛔ **Demoting the only owner is refused: 409 `{"error":"owner_demotion_requires_transfer"}`,
and nothing changes.** Obeying it would leave a workspace with no owner, which nothing on
the instance can repair, because every route that grants ownership requires an owner to
call it. Upsert the new owner with `role: "owner"` first — that demotes the incumbent — and
re-send the demotion if it is still wanted.

#### `POST …/{id}/users/{uid}/api-keys` → 201

Body `{"name": "console"}` (1–64 characters). Response
`{"id": "...", "name": "console", "api_key": "cno_…"}` — the plaintext is **shown once**.
The key is **managed** (below). **404** when the user is not that workspace's, or is
archived.

⛔ **A mint with a name the user already has ROTATES.** The earlier *managed* key of that
name is deleted in the same transaction, so a caller that lost a key and re-mints never
accumulates credentials, and the old key stops working at the instant the new one starts.
Two live keys therefore need two names. A key the person minted for themselves under the
same name is theirs and is left alone.

#### `DELETE …/{id}/users/{uid}/api-keys/{keyId}` → 204

Managed or not. **404** when the key is not that user's in that workspace, so the route
cannot be used to learn which key ids exist elsewhere.

#### `POST …/{id}/users/{uid}/archive` → 200 `{"archived": true}`

The offboarding path, with the platform as actor: it is not a member, so the "not yourself"
and "only the owner may archive an admin" guards do not apply to it. What does apply is
carried over exactly — **409 `{"error":"upcoming_bookings","count": n}`** while the person
still hosts a booking that has not happened (reassign or cancel first), **409
`{"error":"owner_cannot_be_archived"}`** for the owner, and their event types are
deactivated so the public pages stop taking bookings.

The same transaction deletes their **managed** API keys, their sessions and their MCP
access tokens. Archiving already blocks a key (`RequireAuth` requires `archived_at IS
NULL`), but leaving the rows would mean an un-archive through the upsert route silently
brings a live credential back on whatever host still holds it. Their own unmanaged keys are
left alone: those are the person's, not the platform's.

#### `PATCH …/{id}/webhooks` → 200 `{"updated": n}`

Body `{"url": "https://hooks.acme.example/in", "managed": true}`. Sets `managed = 1` on
every webhook in that workspace whose `url` matches exactly. Idempotent.

This is how a workspace provisioned before the `managed` column existed gets its
provisioning webhook marked. The migration could not do it: unlike the API key, whose name
(`platform-provisioned`) is written by exactly one statement in the codebase, a webhook row
carries nothing that distinguishes the platform's from one the workspace created — url,
events and fields are all values the caller chose. The platform knows which url it gave;
the database does not.

⛔ **`{"managed": false}` is 400.** Managed is one-way on purpose: the flag's value is that
a credential caller cannot reach the row, and an un-manage route is a way to reach it.
Deleting the row and re-creating it is the reversal.

### Managed rows

`api_keys.managed` and `webhooks.managed` mark a row the **platform** owns rather than the
workspace. Two rows created by `POST /v1/platform/workspaces` are managed from the moment
they are written: the `platform-provisioned` API key an integration spends, and the webhook
the platform receives bookings on. Both used to sit on the owner user, listed with a delete
button on the workspace's own settings pages, where one click broke the integration with
nothing on either side to say so.

| surface | managed row |
|---|---|
| `GET /v1/api-keys`, `GET /v1/webhooks` | omitted |
| `DELETE /v1/api-keys/{id}`, `PATCH`/`DELETE /v1/webhooks/{id}` | **403** `{"error":"managed by your platform"}` |
| authentication (`RequireAuth`) | accepted, unchanged |
| webhook **delivery** | delivered, unchanged |

403 rather than 404: the row exists and the caller owns the user it hangs off, so "not
found" is a lie they can disprove, and the actionable answer is that the platform minted it.

⛔ **`managed` governs administration, never delivery.** The dispatcher's read
(`WHERE user_id = ? AND is_active = 1`) deliberately does not filter on it. A `managed = 0`
predicate added there for symmetry would stop the provisioning webhook delivering the
moment the row was marked — silently, with the row still present and still active.

Managed rows exist only in multi-tenant mode: nothing a credential caller can reach sets
the flag, and the only writers are the platform routes, which 404 on a single-tenant
instance.

## The SSO hand-off

The identity host cannot set a cookie for a tenant's domain, so after a Google or Microsoft login
the callback mints a short-lived token and redirects to the workspace's own host.

`GET https://<public_host>/v1/auth/sso?token=<compact HS256 JWS>[&next=/path]`

Claims: `iss`, `aud`, `sub` (email), `name`, `role` (`owner`\|`admin`\|`member`), `iat`, `exp`,
`jti`, `wid`. Verified with the shared secret; only HS256 is accepted, checked before the signature
is looked at.

- `exp - iat` ≤ 60 s, 30 s of clock skew allowed either way. The mint side uses 30 s.
- `jti` is claimed in `sso_nonces` **before** the session is created, so a replay inside the
  validity window loses on the primary key.
- ⛔ **The workspace comes from the HOST, and `wid` is checked against it.** Resolving from `wid`
  alone would let a token for workspace A, presented on B's host, create A's session on B's domain
  — a good signature, a resolvable `wid` and a matching audience, and the wrong outcome. A mismatch
  is 403.
- `aud` must equal `https://<that workspace's public_host>`, with no trailing slash.
- The user is created or resolved **in that workspace**, with `workspace_id` named, and the session
  row carries it too — every later request runs on a bound handle that could otherwise neither read
  nor delete it.
- `role` from the token applies only to a user it creates; an existing user's role is never
  rewritten by a sign-in.
- With `ADMIN_SPA=off` no route under `/admin` exists, so a hand-off carrying no `next` —
  **or one whose `next` lands under `/admin`** — is a 404 **before** the nonce is claimed
  and before the session is created. See [`ADMIN_SPA`](#admin_spa).

The login start carries the workspace in the state **cookie** (`<nonce>|<workspace_id>`) and sends
only the nonce to the provider. The nonce is compared, the workspace is read: a visitor can rewrite
the query parameter and achieve a failed login, and the value that selects the tenant never left
the server.

## Export, import, erasure

**Export** is one JSON document: `format_version`, `exported_at`, the workspace row, a
`dek_fingerprint`, and `tables` as an **ordered array** — parents before children, because import
replays it in the order it receives. Secrets and API-key hashes travel **verbatim**, because a
tenant whose keys and manage links stopped working on migration has not been migrated. The document
is therefore as sensitive as the database.

The table list is checked against the schema's own tenant-table list at request time, so a table
added by a later migration cannot be silently absent from every backup.

Uploaded images travel too: `workspace_assets` (the logo, the banner and each member's avatar)
is a tenant table, and its `data` column is the one binary column in the schema, so the document
carries it as **base64** and import decodes it. Written as text it would come back damaged
(encoding/json replaces invalid UTF-8 with U+FFFD) and still compare equal on a second export.

**Import** refuses (409) unless the workspace is empty, runs in one transaction, and **forces
`workspace_id` to the id in the URL** — the document's own value is discarded, or an export of any
workspace would be a way to write into any other.

⚠️ Row ids are global primary keys, so **import is a move, not a copy**: replaying a document into a
second workspace while the first still holds its rows collides on the primary key. The supported
sequence is export → delete → import, normally into another instance.

The export reads every table from **one snapshot**: a change that commits while it runs is in none
of them, so a payment and the job that refunds it are both there or both missing.

⛔ **Stop the writes before the export.** What is saved after the snapshot is not in the document,
and the delete then removes it. To move a workspace:

1. **Suspend it** with `PATCH …/{id}` and `{"status": "suspended"}`. Its public pages, manage links
   and admin app answer 503, so nobody can book, cancel or change anything. Stripe's webhook and
   the queued jobs of that workspace still run, on purpose: a payment is still recorded, and a
   refund still goes through.
2. **Wait until every checkout that was open is over** (above), as a rule for half an hour. A bank
   debit can take days: step 4 is refused until it is decided, and then goes back to step 3.
3. **Export, and check the document before you delete.** A `stripe.refund`, `zoom.delete` or
   `calendar.delete` job that is `pending` or `running`, or a booking still at `refunding`, can
   finish between the export and the delete, which then goes through while the document says it
   has not. Wait until it is done, then export again. A `zoom.delete` job that `failed` can leave
   its meeting at Zoom: check there, and delete it by hand if it still exists, because nothing
   will after the move. The same goes for a failed `calendar.delete` job and the event its payload
   names.
4. **Delete at once.** Reminders and webhooks sent since the export are still queued in the
   document, and are sent again after the import.
5. **Import** into the new instance. A new workspace is `active`; the document does not change that.

⚠️ **Export again if the delete was refused** (`unfinished_refunds` or `open_checkouts`), once what
blocked it is over, or if a refund was recorded as returned outside Stripe after the export. The
first document still has the refund as owed, or the payment as missing, and the import would restore
it so.

⛔ **Never import a document made before a payment was recorded as returned outside Stripe.** The
record is not in any export, and it stops a second refund only on the instance that holds it and
only for a booking that was already cancelled in the document. The money can go back twice when:

- the document is imported into another instance, the usual case: there is no record there, so a
  retry or the worker's sweep refunds the payment;
- the document was made before the booking was cancelled: it comes back paid, and cancelling it
  refunds it at once, without a look at the record;
- the document has the refund's job still queued: the worker runs it after the import, also without
  a look at the record.

⛔ **The DEK fingerprint rule.** `crypto_keystore` holds one wrapped data key per **process**, not
per workspace, so the key itself does not travel — an export of one tenant containing the key that
decrypts every tenant would be the opposite of isolation. Instead the document carries a SHA-256 of
the *already-encrypted* wrapped key, and **import refuses 409 when it differs**. Without that
check the rows import perfectly and then every secret in them fails at first use, one integration
at a time, long after anyone is watching. Moving a workspace means moving
`CALNODE_ENCRYPTION_KEY` with it.

**Erasure** (`DELETE …/attendees?email=`) removes the attendee rows for that address in that
workspace and returns counts. It cancels nothing: the bookings, the host's calendar and the other
attendees' records are not the erased person's data. Answers are keyed `(booking_id, question_id)`
and carry no attendee, so they are erased only for bookings where that person was the **only**
attendee — with anyone else on the booking, deleting them would erase a third party's data.

## Vendor webhooks

LiveKit and Stripe call in with their own signature and no tenant Host, so both routes are platform
routes that resolve the workspace from **our** row: the egress id or room on a recordings row, the
booking a room name encodes, or `bookings.stripe_session_id`. No resolver consults a `workspace_id`
in a vendor payload. An event no row owns is **2xx and ignored** — a 4xx would make the vendor retry
for days and no retry can make the row exist.

⚠️ In multi-tenant mode the resolve necessarily precedes the signature check, because the signing
credentials are per workspace: there is no instance-wide secret to verify against, and verifying
against an arbitrary tenant's is not verification. Nothing is written before the signature verifies
and nothing is disclosed either way. Single-tenant keeps the original verify-then-act order.

## What is NOT per tenant

| thing | why, and what it costs |
|---|---|
| **the data encryption key** | one wrapped DEK per process. An operator who can read the database can decrypt every workspace, and a workspace cannot move between instances without its key. The import fingerprint check makes the coupling loud rather than silent |
| **the OAuth app credentials** | Google/Microsoft client id and secret identify the *instance* to the provider, not the tenant |
| **rate-limit windows** | keyed on the user, or on the workspace host and the client IP — see [Rate-limit buckets](#rate-limit-buckets) — but the counters live in one process |
| **retention sweeps** | expired sessions, tokens and deliveries are purged globally: they are retention rules, not tenant logic |
| **the security headers** | `nosniff`, `Referrer-Policy`, `Permissions-Policy` and conditional HSTS are set at the mux root for every response — see below. They describe the browser's relationship with this origin, which is a property of the deployment, not of the tenant whose host it happens to be |

## Response headers

Every response from this instance carries four headers, set by one middleware at the mux
root rather than by the handlers, so `/embed.js`, `/booking.css`, every JSON error and
every 404 carry them too:

| header | value |
|---|---|
| `X-Content-Type-Options` | `nosniff` |
| `Referrer-Policy` | `strict-origin-when-cross-origin` |
| `Permissions-Policy` | `camera=(), microphone=(), geolocation=()` |
| `Strict-Transport-Security` | `max-age=31536000; includeSubDomains`, **only** on a request that arrived over TLS |

Two exceptions, both deliberate:

- **The LiveKit room** (`/room/…`) gets `camera=(self), microphone=(self), geolocation=()`.
  It is a video meeting, and a Permissions-Policy denial cannot be recovered from in
  JavaScript — `getUserMedia` simply rejects.
- **A handler that sets one of these keys keeps its own value.** The middleware sets before
  calling through, so the room's `Referrer-Policy: no-referrer` survives, and so does
  anything a future surface tightens.

⛔ **HSTS is conditional on the request scheme** — a real TLS connection, or
`X-Forwarded-Proto: https` from the terminating proxy. Never on plain http: this binary is
also run by self-hosters on a LAN, and an accidental `includeSubDomains` pinned against a
hostname reachable only over http locks that operator out of their own installation for a
year with nothing to retract it with. The forwarded header is believed without consulting
`TRUSTED_PROXY_CIDRS`, unlike the rate limiter's client IP: forging it yields an HSTS
header that browsers honour only over https, i.e. only where it was true anyway, and
requiring the allowlist would leave HSTS off on every deployment that has not set one.

The public booking pages additionally set their own `Content-Security-Policy` and
`X-Frame-Options: DENY`; those are per surface. The strict policy carries `'self'` in
`script-src`, so a same-origin script, such as one a CDN in front of the instance injects,
is not refused.

## Operator checklist

1. PostgreSQL 17 (the version CI tests) with two roles: an owner (`BYPASSRLS`) and an application role (`NOBYPASSRLS`,
   owning nothing, granted DML on the schema's tables).
2. Set `MULTI_TENANT`, both DSNs, `CALNODE_PLATFORM_TOKEN`, `CALNODE_SSO_SHARED_SECRET` (if social
   login is configured), `TRUSTED_PROXY_CIDRS` (if behind a proxy), and `BASE_URL`.
3. Start. Boot order is: migrate on the platform handle → enable RLS → suspend the seeded `default`
   workspace → verify both roles. The first, second and fourth are fatal; the third is logged.
4. Point DNS for each tenant's `public_host` at the instance and terminate TLS for it.
5. Provision each workspace through `POST /v1/platform/workspaces`; store the `api_key` and
   `webhook_secret` from the response, which are shown once.
6. Verify with a request to each tenant's own host, and confirm an unknown host 404s.
7. Before moving a workspace between instances, move `CALNODE_ENCRYPTION_KEY` too, or import will
   refuse the document.

## Cost

Measured with 200 workspaces provisioned through the API in one process: RSS 28.9 MB → 35.9 MB,
i.e. **~35 KB per tenant**, with the connection pool unchanged at one connection per role.
`ForWorkspace` returns a value over a shared pool, so tenants cost cache entries and rows, not
connections.
