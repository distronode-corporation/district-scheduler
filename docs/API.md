# Using the API

How to book over REST, receive webhooks, and provision workspaces. There is no OpenAPI
file yet. [ARCHITECTURE.md](ARCHITECTURE.md) explains how the parts work inside.

## Base URL

Single-tenant, every path below is under your instance's `BASE_URL`, for example
`https://booking.example.com`.

With `MULTI_TENANT` on, the host matters:

- **Public endpoints** need the workspace's own `public_host`. A host no workspace owns is a
  plain-text 404.
- **Endpoints that need an API key** work on the workspace's `public_host` and on the
  `BASE_URL` host. A key used on another workspace's host is 403
  `{"error":"workspace mismatch"}`.
- **The platform API** is on the `BASE_URL` host.

A suspended workspace answers 503 `{"error":"workspace suspended"}` with `Retry-After: 3600`.

## Authentication

The public booking endpoints need no credential. Everything else takes an API key, in either
header:

```
Authorization: Bearer cno_...
X-API-Key: cno_...
```

Create a key on the admin app's **API keys** page, or with `POST /v1/api-keys` and
`{"name": "my integration"}` from a signed-in session or another key. The response has the key
once, in `key`. In multi-tenant mode, provisioning a workspace also returns one.

A key acts as the user who created it. A member's key sees the bookings that member hosts. An
owner's or admin's key can see the whole workspace.

A wrong key is 401 `{"error":"invalid API key"}`. No credential is 401
`{"error":"authentication required"}`.

## Book a time

These endpoints are public. They work only for an event type that is active and public; any
other is 404 `{"error":"event type not found"}`.

| Endpoint | What it returns |
|---|---|
| `GET /v1/event-types/{slug}/public` | name, description, duration, location type, price and hosts |
| `GET /v1/event-types/{slug}/questions` | the intake questions, in `items`: `id`, `label`, `type`, `options`, `required` |
| `GET /v1/event-types/{slug}/slots` | the open times |
| `POST /v1/bookings` | creates the booking |

### 1. Get the open times

```bash
BASE=https://booking.example.com
curl -s "$BASE/v1/event-types/intro-call/slots?from=2026-06-16&to=2026-06-20&tz=Pacific/Auckland"
```

```json
{
  "slots": [
    { "start": "2026-06-18T09:00:00+12:00", "end": "2026-06-18T09:30:00+12:00", "host_ids": ["..."] }
  ],
  "hosts": { "...": { "name": "Sam" } }
}
```

`from` and `to` are days (`YYYY-MM-DD`) in `tz`, both included. Without them the range is today
to the event type's booking limit. `tz` is an IANA name. Without it the times are in UTC and the
days are each host's own.

`"degraded": true` means a host's calendar could not be checked, so a listed time may be refused
when you book it.

### 2. Book one

Send the slot's exact `start` as `start_at`.

```bash
curl -s -X POST "$BASE/v1/bookings" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: order-1042' \
  -d '{
    "event_type_slug": "intro-call",
    "start_at": "2026-06-18T09:00:00+12:00",
    "name": "Alex",
    "email": "alex@example.com",
    "timezone": "Pacific/Auckland",
    "answers": [{ "question_id": "...", "value": "Pricing" }]
  }'
```

| Field | Required | Notes |
|---|---|---|
| `event_type_slug`, `name`, `email` | yes | |
| `start_at` | yes | RFC 3339, with `Z` or an offset |
| `timezone` | no | the booker's IANA zone, `UTC` when left out |
| `language` | no | the language of the booker's emails, such as `es` |
| `answers` | when a question is required | one entry per question, by `question_id` |
| `phone` | no | only for an event type that allows a phone call |

The end time comes from the event type. The answer is **201** with the booking. Its times are in
UTC:

```json
{
  "id": "...",
  "event_type_id": "...",
  "host_id": "...",
  "start_at": "2026-06-17T21:00:00Z",
  "end_at": "2026-06-17T21:30:00Z",
  "status": "confirmed",
  "created_at": "...",
  "updated_at": "...",
  "hosts": [{ "id": "...", "name": "Sam" }]
}
```

The calendar event, the emails and the webhooks run after the response, so a meeting link may not
be in it yet.

**A paid event type** answers **200** instead. Send the booker to `checkout_url`; the booking is
confirmed when the payment arrives:

```json
{ "payment_required": true, "booking_id": "...", "checkout_url": "https://..." }
```

### Idempotency

`Idempotency-Key` works on `POST /v1/bookings` only. Use one key per booking, up to 255
characters.

| You send | You get |
|---|---|
| the same key and the same body | the first response again, with `Idempotency-Replayed: true` |
| the same key while the first request runs | 409, try again shortly |
| the same key and a different body | 422 |

A request that failed releases its key, so you can send it again. Keys are kept for 24 hours. The
body is compared byte for byte.

## Manage bookings

These need an API key.

| Endpoint | Notes |
|---|---|
| `GET /v1/bookings` | the bookings you host. An owner or admin adds `scope=all` for the whole workspace. `limit` is 50 by default and 200 at most; page with `offset` |
| `GET /v1/bookings/{id}` | one booking |
| `POST /v1/bookings/{id}/cancel` | `{"reason": "..."}`, optional. 409 when it is already cancelled |
| `PATCH /v1/bookings/{id}/reschedule` | `{"start_at": "..."}`. Only for the booking's own host: an admin's key gets 404 for someone else's booking |

A booking you may not see is 404, the same as one that does not exist.

## Webhooks

### Subscribe

```bash
curl -s -X POST "$BASE/v1/webhooks" \
  -H "Authorization: Bearer $API_KEY" -H 'Content-Type: application/json' \
  -d '{"url": "https://hooks.example.com/in", "events": ["booking.created", "booking.cancelled"]}'
```

The answer is **201** with the webhook and its `secret`. The secret is shown once.

The URL must not resolve to a private or loopback address. In multi-tenant mode it must be https.

⚠️ **A webhook gets only the bookings hosted by the user who created it.** To hear about every
host, create one with each host's key.

`GET /v1/webhooks` lists your own, `PATCH /v1/webhooks/{id}` changes `events` and `fields`,
`DELETE /v1/webhooks/{id}` removes one, and `GET /v1/webhooks/{id}/deliveries` shows the latest
deliveries.

### Events

| Event | When |
|---|---|
| `booking.created` | a booking is confirmed |
| `booking.rescheduled` | its time or its host changed |
| `booking.cancelled` | it was cancelled |
| `booking.reminder` | a reminder is due |
| `booking.rsvp` | the booker answered the calendar invite |
| `recording.completed`, `transcript.ready`, `notes.ready` | only while `MEETING_RECORDING` is on |

```json
{
  "event": "booking.created",
  "created_at": "2026-06-10T08:00:00Z",
  "data": {
    "id": "...",
    "event_type_slug": "intro-call",
    "host_id": "...",
    "start_at": "2026-06-17T21:00:00Z",
    "end_at": "2026-06-17T21:30:00Z",
    "status": "confirmed",
    "created_at": "2026-06-10T08:00:00Z"
  }
}
```

By default `data` says nothing about the booker. To choose what it holds, send `fields` when you
create or change the webhook. The list replaces the default one, and an unknown name is dropped
without an error. The names are:

- `id`, `status`, `start_at`, `end_at`, `created_at`, `location_value`, `event_type_slug`,
  `host_id`, `cancellation_reason`, `previous_start_at`, `previous_end_at`, `payment_status`,
  `amount_paid_cents`, `amount_paid_currency`, `hours_before`, `rsvp_status`: the default set.
  One that has no value is left out.
- `event_type_name`, `host_name`, `host_email`, `attendee_name`, `attendee_email`,
  `attendee_timezone`, `answers`: only when you ask for them.

### Verify the signature

Each delivery is a `POST` with these headers:

| Header | Value |
|---|---|
| `X-Calnode-Signature` | `sha256=` and the hex HMAC-SHA256 of the raw body |
| `X-Calnode-Event` | the event name |
| `X-Calnode-Delivery` | the delivery's id, the same on every retry |

⚠️ **The HMAC key is the secret decoded from hex to bytes**, not the text you were given. Compute
it over the body as received, before you parse the JSON.

```js
import { createHmac, timingSafeEqual } from "node:crypto";

// rawBody is the request body as a Buffer.
export function verify(rawBody, signatureHeader, secret) {
  const key = Buffer.from(secret, "hex");
  const expected = "sha256=" + createHmac("sha256", key).update(rawBody).digest("hex");
  const a = Buffer.from(expected);
  const b = Buffer.from(signatureHeader ?? "");
  return a.length === b.length && timingSafeEqual(a, b);
}
```

The signature has no timestamp. To ignore a repeated delivery, remember the
`X-Calnode-Delivery` ids you have handled.

Answer with a 2xx within 10 seconds. Anything else is tried again: three attempts in all, the
second after about a minute and the third about five minutes later.

## The platform API

Only with `MULTI_TENANT` on. It creates and manages workspaces. The credential is
`Authorization: Bearer $CALNODE_PLATFORM_TOKEN`, not a `cno_` key. While that variable is unset,
or on a single-tenant instance, every route here is 404. A wrong token is 401.

```bash
curl -s -X POST "https://scheduling.example.com/v1/platform/workspaces" \
  -H "Authorization: Bearer $CALNODE_PLATFORM_TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "id": "acme", "slug": "acme", "public_host": "book.acme.example",
    "owner_email": "owner@acme.example", "owner_name": "Owner",
    "owner_timezone": "America/Toronto",
    "defaults": { "webhook": { "url": "https://hooks.acme.example/in" } }
  }'
```

The answer is **201** with `api_key` and `webhook_secret`, each shown once. `webhook_secret` is
empty when you sent no webhook URL. An `id`, `slug` or `public_host` that is taken is 409. The
webhook belongs to the owner, so it gets the owner's bookings.

| Under `/v1/platform/workspaces` | What it does |
|---|---|
| `GET`, `PATCH`, `DELETE /{id}` | read, change or suspend, delete |
| `POST /{id}/export`, `POST /{id}/import` | move a workspace |
| `DELETE /{id}/attendees?email=` | erase one booker |
| `POST /{id}/users` | create or update a member |
| `POST /{id}/users/{uid}/api-keys`, `DELETE /{id}/users/{uid}/api-keys/{keyId}` | create or delete a member's key |
| `POST /{id}/users/{uid}/archive` | remove a member |
| `PATCH /{id}/webhooks` | mark a webhook as the platform's |
| `POST /{id}/refunds/{bookingId}/retry`, `POST /{id}/refunds/{bookingId}/returned` | settle an unfinished refund |

[MULTI_TENANT.md](MULTI_TENANT.md#the-platform-api) has every field and rule.

## Errors

An error is JSON with one sentence or code: `{"error": "..."}`. Some platform API errors add
`message` and other fields. A path that does not exist is a plain-text 404. Every response has an
`X-Request-Id`, which is also in the server log.

`POST /v1/bookings` can answer:

| Status | Meaning |
|---|---|
| 400 | a field is missing or wrong, or a required question has no answer |
| 404 | no such event type, or it is not active and public |
| 409 | the time is no longer free: get the slots again. Or the idempotency key is in use |
| 422 | the booker has too many active bookings, a question no longer exists, or the idempotency key was used with another body |
| 429 | too many requests |
| 502, 503 | the payment could not start, or a calendar or the payment provider is unavailable: try again later |

**Rate limits**, per minute: 60 for slots, 20 for bookings. A bucket is one client IP, an IPv6
client counting per /64; in multi-tenant mode it is one client IP per workspace host. An API key
does not change that on these two endpoints. A limited endpoint that needs a sign-in counts per
user in multi-tenant mode. Over the limit the answer is 429 with `Retry-After: 60`. One email
address can also make at most 10 bookings an hour; that 429 has no `Retry-After`.

**From a browser**, the public endpoints allow any origin unless a list is set:
`EMBED_ALLOWED_ORIGINS`, or in multi-tenant mode the workspace's `embed_allowed_origins`. The other
endpoints send no CORS headers, so call them from a server.
