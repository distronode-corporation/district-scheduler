# Changelog

All notable changes to District Scheduler are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/), and versions follow
[Semantic Versioning](https://semver.org/).

**This fork ships by digest, not by a release line.** A push to `district` publishes
`ghcr.io/distronode-corporation/district-scheduler:edge` and `:sha-<short>`. Fork
release tags (`vX.Y.Z`, which move `:latest` unless a newer release exists) are cut only on demand by the Release
workflow, and there are no backports. The
headings `[0.9.1]`, `[0.10.0]` and `[0.10.1]` are this repository's own releases. From `[0.9.0]`
down they are **upstream Calnode's**, kept so the two histories line up and so an entry
can sit in the release it actually belongs to. Pin the digest of the image you tested.
`[Unreleased]` is what `district` carries beyond its own newest release.

**Pre-1.0 note:** while the `0.x` series lasts, a **minor** bump (e.g. `0.1` → `0.2`)
may include breaking changes to the API, schema, or config. `1.0.0` will mark the
point at which the API and schema are declared stable.

## [Unreleased]

Payments that take a few days are handled, replies of connected services have a size limit, and
links, payments and addresses are checked for what they belong to.

### Before you upgrade

- **You take payments: add the events `checkout.session.async_payment_succeeded` and
  `checkout.session.async_payment_failed` to your Stripe webhook endpoint.** DEPLOY.md section 12
  lists all six.
- **A client of your own that calls `POST /v1/livekit/consent`** has to send the room link's token
  (`t`) as well as the meeting token (`at`), both for the same room. Without `t` it gets a 403. The
  room page has always sent both.
- **You delete workspaces with the platform API:** a checkout nobody paid in the 21 days before the
  upgrade can hold the delete for the rest of its 21 days, because its end was not recorded until
  now (docs/MULTI_TENANT.md, "Open checkouts").
- There is no database change and no new setting.

### Payments

- **A payment method that takes longer, such as a bank debit, works.** While the time is still held,
  the money that arrives confirms the booking. After that, or when the appointment is over, it is
  given back. The checkout ends after 31 minutes, and a time whose money has not arrived is
  released about 45 minutes after the booking. A bank debit takes days, so as a rule it is given
  back: switch such methods off in Stripe if you do not want them.
- **A workspace is not deleted while Stripe has not said how a checkout ended.** `DELETE
  /v1/platform/workspaces/{id}` answers 409 `open_checkouts` until it has, at most 21 days after the
  booking. An unpaid checkout ends after 31 minutes, a bank debit can take days. The new field
  `payments_under_way` counts the bookings we know such a debit of, and `retry_at` is now the latest
  moment: ask again before it. A checkout that has expired no longer holds the delete.
- **A second booking on the page a booker came back to from Stripe shows its own confirmation**, not
  the payment of the first one.
- **An appointment is saved in whole seconds**, and the calendars, the opening hours and the minimum
  notice are checked for that second. A `start_at` with a fraction is accepted as before.
- **The confirmation on the booking page names the time that was booked**, also when another day is
  picked while the booking is on its way.
- **A booking whose checkout expired, or whose bank debit failed, no longer has the
  `payment_status` `pending`.** It is cancelled, with the reason "payment not completed".
- **After the checkout, the page says "Payment received" when the payment is there.** Until then it
  says that it waits, looks again for about a minute, and says so when the time is no longer held.
  The page address with `paid=1` alone shows the calendar. On a phone the page opens on this
  answer, not on the calendar.
- **A payment counts for the booking whose checkout it belongs to.** The id of the checkout is saved
  before the booker gets its address, so bookings that wait for a payment during the upgrade are
  confirmed as before. A booking without that id, from a restored or edited database, is not:
  DEPLOY.md section 12 has the query that finds them.

### Video rooms

- **A room link works in the workspace of its booking.** A link that opened the room before still
  does.

### Several workspaces on one server

- **The confirmation of a paid booking links to the workspace's own host.** Its link to move or
  cancel the booking led to the host of `BASE_URL`, where no booking page is.
- **So do the links to a video room, an invitation to the team and a sign-in by email.** For a link
  that was sent before, put the workspace's host in place of the other one: the rest of the address
  is still right. Moving a booking also makes a new room link. With one workspace nothing changes.

### Connected services

- **A JSON reply of a calendar, meeting, sign-in or AI service is read up to 4 MB,** a streamed AI
  answer up to 16 MB and a transcript up to 64 MB. A list of calendars ends after 100 pages, and
  Microsoft lists also after 20,000 entries. Whatever is larger is an error. A calendar is never
  read in part.
- **A busy time in a Microsoft calendar that cannot be read is an error.** It was left out before, so
  the time was offered as free.
- **A request with a Microsoft user's token goes to the Graph API only,** also for the next page of
  a list and after a redirect.
- **When a name has several addresses, the next one is tried if the first does not answer.** This
  helps a server without IPv6. It applies to webhooks, CalDAV, AI, video and incoming email.

### Incoming email

- **A message is downloaded from a public https address only,** which is what Resend gives. As for
  webhooks, a proxy set with `HTTPS_PROXY` is not used.
- **A message over 5 MB is not read, and the log says so.** Its answer to the invitation is not
  recorded.

### Event types

- **`PATCH /v1/event-types/{slug}` takes `archived` and `is_active` in one request** on PostgreSQL
  too. An archived event type is never active, also when a later request switches it on: restore it
  first.

## [0.10.1] - 2026-12-31

Rate limits count per signed-in user or per client address, and an image upload has a limit on the
memory it may take.

### Before you upgrade

- **Several workspaces behind a CDN and a proxy of your own: check that the client's address
  arrives.** The server needs `X-Forwarded-For: <client>, <CDN address>` and both networks in
  `TRUSTED_PROXY_CIDRS`. Caddy replaces the header unless the CDN's ranges are in the
  `trusted_proxies` of its `reverse_proxy` block. Without that, all visitors of a workspace count
  as one client. That was so before, but now a server of yours that calls the public endpoints
  for that workspace counts with them, and all sign-ins with a provider count as one client too.
  docs/MULTI_TENANT.md ("Rate-limit buckets") has the details.
- **An instance with one workspace too:** a limited route that needs a sign-in now checks the
  sign-in first and counts afterwards, so a request without a valid one gets a 401, never a 429,
  and does not use up the limit. IPv6 clients in one /64 share a count.
- **There is no database change and no new setting.** You can go back to 0.10.0 by starting its
  image again.

### Rate limits

- **A limit on an instance with several workspaces counts per user after sign-in, and per
  workspace host and client address before it.** All API keys and sessions of one user share one
  count. On the public endpoints (slots, bookings, the assistant, manage links) an API key makes no
  difference to the count.
- **Sign-in with a provider, the session hand-off, and the MCP client registration and tokens count
  per client address only.** Their rate limits apply across workspace hosts. Provider sign-in starts
  and session hand-offs still validate the workspace host.
- **Provider sign-in and the hand-off have more room.** Starting a sign-in, its callback and the
  hand-off shared one limit of 10 a minute. Each now has 60 a minute of its own, so that an office
  behind one address can sign in at the same time.
- **An IPv6 client counts per /64,** on an instance with one workspace too.
- **Each limit remembers at most 10,000 clients at a time.** When it is full, a new client takes
  the place of another one, whose count starts again.

### Image uploads

- **An avatar, logo or banner is refused when opening it is expected to take more than 64 MB of
  memory.** That is an estimate for one image, made from the start of the file before it is opened,
  not a limit on the server: two can be open at once, resizing takes some more, and the server
  itself needs memory too. Give a container room above that, 512 MB for example. The answer is the
  same 400 as for more than 25 megapixels, and it names the size that would be accepted. The usual
  JPEG of a camera or phone is still accepted up to 25 megapixels, an 8-bit PNG up to about 14, a
  16-bit PNG or a lossless WebP up to about 7. A progressive JPEG takes several times more memory
  and is accepted up to about 7.8 megapixels; the answer says that saving it as a baseline JPEG
  helps.
- **Two uploads are opened at the same time.** Another one waits up to five seconds and then gets a
  503 with `Retry-After`.

## [0.10.0] - 2026-12-26

A refund or a calendar change that fails is tried again, up to ten times, a time that is offered
can also be booked, and the emails a booker gets say what really happened.

### Before you upgrade

- **Database.** Migrations 00079 to 00082 run at the first start: two columns and an index for
  refunds, a table for payments returned outside Stripe, and indexes on the tables that belong to
  a booking. Start one new instance at a time.
- **Stripe.** Add `refund.updated` and `refund.failed` to the events your Stripe webhook endpoint
  sends (DEPLOY.md section 12).
- **Old unfinished refunds are only listed.** Read the log lines `worker: refund due (report
  only)` first, settle what should not be refunded, then set `REFUND_SWEEP_ENABLED=true`. Both
  look back 7 days. The query under `REFUND_SWEEP_ENABLED` in DEPLOY.md finds older ones too.
- **A refund that could not be completed stays failed.** It is not tried again by itself. DEPLOY.md
  section 12 says how to start it again.
- **Clients of the API:**
  - `payment_status` can be `returned_outside_stripe`. Accept values you do not know, in
    webhook receivers too.
  - The `reason` sent when a booking is cancelled now reaches the booker. Do not put an
    internal note there.
  - `from` and `to` in `GET /v1/event-types/{slug}/slots` are days in the request's `tz`.
  - More requests answer 409: creating, moving or reassigning a booking into another one's
    buffer, the second of two reassignments at the same moment, transferring ownership to an
    archived member or as the second of two transfers, and deleting a workspace that owes a
    refund (`unfinished_refunds`) or has an open checkout (`open_checkouts`).
  - `POST /v1/availability-rules` answers 400 for a time that is not `HH:MM` (`9:00` has to
    be `09:00`), an end that is not after the start, and an unknown `event_type_id`.
    `POST /v1/setup` answers 400 for an owner email that is not a bare address.
- **Rolling back takes extra steps.** An older version does not know the new jobs for refunds,
  Zoom meetings and calendar events, and fails them. Before you go back, stop the application
  and follow DEPLOY.md section 12, or refunds can be lost.

### Availability and booking conflicts

- **Buffers are enforced when a booking is made, not only when times are listed.** A stale
  booking page, a direct API call or an assistant could still book a start inside the
  buffer around another booking. Create, reschedule and reassign now check the event
  type's buffers inside the booking transaction, with the same rule the slots page uses:
  the buffers of the event type being booked count, not those of the booking already
  there. Reassigning a booking to a host with another booking inside the buffer now
  answers 409. Existing bookings are not touched (#123).
- **A negative buffer is refused, and one already stored counts as none.** It shrank the
  time checked, so two bookings of one host could overlap. An event type that already has
  one can still be saved without changing it. Saving it never writes the negative value
  again, and a duplicate or an imported workspace gets no buffer in its place.
- **Overlaps are compared as times, not as text.** A start or end with a fraction of a
  second could be judged on the wrong side of a neighbouring booking.
- **The slots page reads external calendars for the host's days, not the UTC days.** A host
  east of UTC could be shown as free in the morning of the first day asked for, and one
  west of UTC in the late afternoon of the last, although their calendar was busy; the
  booking was then refused. The same window now covers a buffer that reaches in from just
  outside those days (#122).
- **An all-day event on a CalDAV calendar blocks the host's day, not a UTC day.** For a
  host in California a day off used to block the end of the working day before it and leave
  the last hour of the day off open for booking; hosts east of UTC had the mirror of that.
  Times without a timezone in a CalDAV event are read in the host's timezone too (#133).
  An event given as a start and a length in days or weeks ends at the same time of day when
  the clocks change in between.
- **No slot is lost at a month boundary when the booker is far from the host.** `from` and
  `to` in `GET /v1/event-types/{slug}/slots` are now days in the request's `tz`. They were
  read as the host's days, so for a New York host and a Tokyo booker the last afternoon of a
  month appeared in neither month. The response has the same fields; a request with `tz` no
  longer returns slots on days outside the range it asked for, and one without `tz` answers
  as before (#136).
- **A day on which the clocks skip midnight starts at 01:00.** In Chile, Egypt and a few
  other places the last hour of the day before was counted to the wrong day once a year: it
  could be missing from its own day, or be offered although it was booked.
- **A weekly rule with a time that cannot be read is refused.** `POST
  /v1/availability-rules` stored any text as a time, and one rule ending at `24:00` made
  every booking page of that host answer 500. Creating a rule now makes the same checks as
  changing one: both times are `HH:MM`, so `9:00` has to be `09:00`, and the end is after the
  start. An `event_type_id` that matches no event type answers 400 instead of 500. A rule
  stored before this that cannot be read opens no hours and is named in the log (#129).
- **A CalDAV event blocks its whole length in three more cases.** An event that gives its
  length before its start was read as having no length, or as one day if it was all-day.
  The pause between two alerts of a repeating reminder was taken for the length of the
  event. And a start or end inside the hour that the change to summer time skips, or that the
  change back repeats, could be read an hour off (#158).

### Event types and team pages

- **A team's public page lists the event types its members host.** It listed only event
  types carrying the team's id, which only the demo data and a copy of such an event type
  have, so the page showed the members and nothing to book. The id no longer counts. Only
  public, active event types appear, and an archived member does not count (#131).
- **A paid event type can still be edited after Stripe is disconnected.** The editor sends
  the price with every save, and any price was refused without Stripe, so such an event
  type could not be renamed or even switched off. Only a changed price is refused now
  (#127).

### CalDAV event text

- **A long event line no longer splits an accented letter or emoji.** Lines sent to a
  CalDAV server are folded at 75 octets, and a fold could fall inside a multi-octet UTF-8
  character, which a strict client shows as replacement characters or refuses. A fold now
  moves back to the start of the character (RFC 5545 section 3.1) (#118).

### Booking side effects

- **A slow or unreachable mail server no longer costs a booking its reminders, its webhook
  or its failure flag.** Creating, moving, cancelling or reassigning a booking did
  everything on one 30-second limit, email first and the database writes last, so a mail
  server that did not answer used it all up: no reminder was ever queued, `booking.created`
  was never sent, and `confirm_failed` stayed off. Reminders are now queued first, the
  webhook before any email, and every calendar, meeting and mail call has its own time. An
  email that waited is not sent when the booking was cancelled or moved meanwhile, and a
  reassigned booking that moves meanwhile gets its event at the new time (#130).
- **`booking.created` carries the meeting link the calendar made.** It left out a generated
  Google Meet or Teams link. When the calendar reconciler made the first host's event before
  the confirmation did, the emails and the events the confirmation makes for the other hosts
  have the link too (#161).
- **A checkout nobody has paid for is no longer put on the calendar.** After five minutes
  the calendar reconciler created the event for it and invited the booker. Paying then
  created a second event and left the first one behind with nothing pointing at it. The
  reconciler now waits for the payment, gives a paid booking the same five minutes from
  that moment, and a host who already has the event does not get another. Reassigning an
  unpaid checkout still removes such an event from the old host's calendar (#134).
- **Reassigning a booking to the host it already has changes nothing.** It deleted that
  host's calendar event, made another, and told the booker again (#134).
- **Two reassignments of one booking at the same moment no longer mix up its calendar events.**
  The later one could delete the wrong host's event, or leave one behind. It now works with
  the host it really replaces, and is refused with a 409 when another host got the booking
  first (#134).
- **Deleting a workspace with many bookings is faster.** Attendees, answers and webhook
  deliveries now have an index on their booking; without one, each deleted booking read all
  three tables. Migration 00082 adds the indexes at the first start. On PostgreSQL an instance
  that is still running can take bookings while they are built. Start one new instance at a
  time.
- **A calendar event that cannot be saved is removed again.** Its id is kept in two places,
  written one after the other. When only one of the writes succeeded, or neither, the
  calendar reconciler made a second event and the first stayed for good. The same happened
  when two parts of the server made the event of one host at the same time. The id is now
  written to both places or to none, and an event the booking does not have is deleted. One
  case is left: when it is not known whether the save worked, and the deletion cannot be
  queued either, the event stays (#161).
- **A booking moved while its calendar events are being made or moved has them corrected.**
  A calendar call that was under way during the change left that host's event at the old
  time, and the calls for the other hosts used the old time as well. The booking is now read
  again before each host's call, and an event that turns out to be late is corrected by the
  reconciler. So is one that two moves changed at the same time, where the calendar may have
  applied the older one last. An older version does not repeat a move that was under way when
  this one stopped (#160).
- **No reminder is sent once the meeting has started.** A reminder that was still queued
  after an outage, or while the mail server was down, went out whenever its job ran, even
  after the meeting. It is dropped now, and `booking.reminder` is not sent for it (#162).
- **Deleting the old host's calendar event after a reassignment is tried again.** It was one
  call, so when the calendar did not answer, or the process stopped first, the event stayed
  on the old host's calendar and nothing knew of it any more. Reassigning now queues a
  `calendar.delete` worker job in the same transaction. It makes up to ten attempts over
  about 45 minutes, then ends as failed with the last error. It also fails when the
  calendar is disconnected, or when new events now go to a calendar of another provider. An
  older version does not know the job and fails it (#166).
- **Moving a checkout nobody has paid for yet tells nobody.** The booker got an email about
  the new time with a manage link, and `booking.rescheduled` was sent, for a booking that
  had never been confirmed. The confirmation sent after the payment has the new time
  (#163).

### Ownership transfer

- **Ownership can no longer be transferred to an archived member.** An archived member cannot
  sign in, so the workspace was left with an owner nobody could use or restore.
  `POST /v1/users/{id}/transfer-ownership` now answers 409 and changes nothing; restore the
  member first. Archiving and transferring to the same member at the same moment can no
  longer end in an archived owner either (#126).
- **Of two ownership transfers at the same time, the second now gets a 409.** It was already
  refused, and the workspace kept one owner, but the answer was 500 "internal error". It now
  says that the owner has changed and to reload (#168).

### Paid booking refunds

- **A refund on cancellation is retried for about 45 minutes.** Cancelling a paid
  booking queues a `stripe.refund` worker job, in the transaction that claims the refund
  and before the Stripe call, under the same `refund:<booking id>` idempotency key, so a
  failed or interrupted refund is retried instead of only logged. A refund Stripe still
  refuses after ten attempts stays in `jobs` as a failed `stripe.refund` job with Stripe's
  last error, and the booking stays at `payment_status = 'paid'` for an operator. That
  failed job is kept, not purged after 30 days like other finished jobs. A refund goes
  through the Stripe account configured when it runs, so let queued refunds finish before
  you change that account or turn payments off. The
  worker also looks for any cancelled booking changed in the last 7 days that is still
  paid or refunding with no `stripe.refund` job; migration 00079 adds the partial index
  that lookup uses (#124).
- **That backstop only reports until you turn it on.** With `REFUND_SWEEP_ENABLED`
  unset (the default), the worker queues nothing for those bookings: it logs each one
  as `worker: refund due (report only)` with `booking_id`, `workspace`,
  `amount_paid_cents`, `currency` and `updated_at` (the booking's last change), and no
  booker details, once while it stays due (again after a restart). Review that list
  (search the logs for the line, or run the query in DEPLOY.md), settle any booking that
  should not be refunded, then set `REFUND_SWEEP_ENABLED=true` and restart to have the
  worker queue them. A booking cancelled through the app still gets its refund job at
  once, whatever the flag says (#124).
- **Rolling back past this version takes a few extra steps.** An older worker does not know
  `stripe.refund` jobs: it fails them without calling Stripe, and deletes failed ones after
  30 days. Save them before you roll back and requeue them afterwards, as described in
  DEPLOY.md section 12 (#124).
- **A payment that completes after its hold was released is refunded, not confirmed.**
  The booking stays cancelled, no confirmation is sent, and the payment is recorded and
  refunded (#125).
- **A payment is no longer lost to a database error.** When a completed payment could not
  be recorded, the webhook still answered 200, so Stripe never sent it again. It now answers
  500 and Stripe retries. A payment for a released hold is saved together with its refund
  job, so neither is kept without the other. A database error while reading the Stripe settings no longer turns
  payments off until a restart, and one refund attempt is limited to 15 seconds.
- **A workspace that still owes a refund cannot be deleted.** Deleting a workspace also
  deletes its bookings and the jobs that retry their refunds, so a refund that had not gone
  through was lost without a trace. `DELETE /v1/platform/workspaces/{id}` now answers 409
  `unfinished_refunds` with a list of them, and deletes nothing. With nothing owed it works
  as before.
- **A new platform route retries a refund that will not finish by itself.** `POST
  /v1/platform/workspaces/{id}/refunds/{bookingId}/retry` queues it again. It asks who is
  doing it and why, and logs it. See docs/MULTI_TENANT.md, "Unfinished refunds".
- **A payment returned outside Stripe can be recorded.** A refund Stripe can never complete
  kept its workspace from being deleted for good. `POST
  /v1/platform/workspaces/{id}/refunds/{bookingId}/returned` records that the money went back
  another way, which work role says so and how; nothing is sent to Stripe. The record has no
  free text, stays after the workspace is deleted and is not removed automatically. A payment
  has one record. **Never import a document exported before the record: export again after
  recording.** The record protects only on the instance that holds it, and only a booking that was
  already cancelled in the export. On another instance, for a booking cancelled after the import,
  or with a refund job still queued in the document, the money can go back twice. Migration 00081
  adds the table. See docs/MULTI_TENANT.md, "Unfinished refunds" (#150).
- **`payment_status` has a new value, `returned_outside_stripe`**, for such a booking. The booking
  API and the MCP tools answer with it. No webhook is sent for the change; `booking.cancelled` can
  carry it only when the return is recorded in the moment between the cancellation and its event.
  Accept values you do not know in this field, in webhook receivers too.
- **A payment Stripe has already refunded in full counts as refunded.** Refunding it in the
  Stripe dashboard first, or retrying after Stripe forgot the first request, used to end as
  a failed refund.
- **A refund counts as done only when Stripe says it succeeded.** Some payment methods take
  days, and Stripe answers such a refund with `pending`; the booking was marked `refunded`
  at once, and a refund that failed later went unnoticed. The booking now stays `refunding`
  and the refund is read again every hour until it ends. One that fails, even after it had
  succeeded, puts the booking back to `paid`, and shows in the unfinished refunds with
  Stripe's reason. A refund whose state cannot be read stays `refunding` and is read again
  every hour too. **Add `refund.updated` and `refund.failed` to your Stripe webhook
  endpoint's events** (DEPLOY.md section 12). Migration 00080 adds two columns and an index.
  Refunds recorded before this version are not looked at again (#154).

### Zoom meetings and workspace moves

- **Deleting the Zoom meeting of a cancelled booking is retried.** It was one call, so when
  Zoom refused it, or the process stopped before it, the meeting stayed on the host's
  account and its link kept working. Cancelling now queues a `zoom.delete` worker job in the
  same transaction. It makes up to ten attempts over about 45 minutes, then ends as
  failed with the last error, also when Zoom was switched off or the host disconnected it.
  A meeting that Zoom makes while its booking is being cancelled is deleted too. An older
  version does not know the job and fails it, which leaves the meeting as before (#152).
- **Zoom settings that could not be read are read again.** A database error at that moment
  used to turn Zoom off until a restart.
- **A workspace is not deleted while a booker can still pay.** A payment that completed after
  the delete found no booking, so nothing recorded that a refund was owed.
  `DELETE /v1/platform/workspaces/{id}` now answers 409 `open_checkouts` with `retry_at` while
  a booking that waits for its payment is less than 45 minutes old, and a booking deleted
  while its checkout page is being made gives no link to pay (#155).
- **A workspace export is one snapshot.** Each table was read on its own, so a change saved
  while the export ran could be in one table and not in another, such as a refund job without
  its payment. docs/MULTI_TENANT.md, "Export, import, erasure", now says when to stop writes
  before a move (#151).

### Stored email settings

- **A stored Resend API key that cannot be read no longer gets SMTP settings saved beside
  it.** When a single-tenant instance could not read the key at startup (for example after
  the encryption key changed), it used the `EMAIL_SMTP_*` settings, as it should, but also
  stored them. Now they serve that run only, and the stored email settings stay as they
  were. `DEPLOY.md` described the order of stored and environment settings the wrong way
  round and is corrected.
- **A failed read of a workspace's settings is tried again instead of being remembered as not
  configured.** On an instance with several workspaces, one failed read of the settings for
  email, video or AI counted as "not configured" until the next restart. For email, a workspace
  with a mail server of its own then sent through the shared one; without a shared one its
  emails went nowhere and counted as sent. A failed read is now logged and stands for a second
  at most, and calls at the same moment share one read. Emails go through the shared mail server
  meanwhile, and without one they fail: a confirmation is then sent again once and a reminder up
  to twice. During that time a booking does not announce an email, and a test email says that
  the settings could not be read. A read that takes longer than five seconds counts as failed.
  The same goes for settings that cannot be used, for example a stored key that cannot be opened:
  the workspace's emails go out through the shared mail server until its own settings work again.
- **A workspace's saved email settings are used at once on an instance with several workspaces.** The
  server went on sending with those it had read before, until a restart.
- **`email_sent` in the answer to a new or resent invite is true only when the mail server took the
  email.** It said true whenever email was configured. The Members page then shows the link to pass
  on by hand, and no longer gives missing SMTP settings as the only reason. The log names the kind
  of failure and the invite, not the address.

### Setup

- **`POST /v1/setup` stores the owner's email lowercased and trimmed, as `/v1/claim` does**,
  so the owner can sign in through OAuth and magic links, and an invite to the same
  address is recognised as a duplicate. An address that is not a bare address (a display
  name, a list, a control or invisible character) is refused with 400 (#128). An
  instance set up before this change keeps the owner address it stored: if it has
  capitals, lowercase that `users.email` row by hand, after removing or renaming any
  invited account that already holds the lowercased address (an invite to the owner's
  address created one), since the address is unique within a workspace.

### Cancellation reasons and email notices

- **The reason a host types when cancelling reaches the booker.** It was dropped, and the
  email said only who cancelled. It now says "Cancelled by <name>: <reason>", in one line of
  at most 1,000 characters for the reason, and so do the API and the `booking.cancelled`
  webhook. The name still comes from the signed-in account. The reasons a booker or an
  assistant gives are cleaned the same way.
- **For API clients: a `reason` sent to `POST /v1/bookings/{id}/cancel` now reaches the booker.**
  It was accepted and ignored before. Do not put an internal note there.
- **The pages no longer promise an email that is not sent.** The booking page, the embedded
  widget and the manage page said that a confirmation email had been sent even when no mail
  server was set up or the host had turned that email off. The answers to booking, moving
  and cancelling carry the new `will_email_attendee`, and the sentence shows only when it is
  true. The cancel question on the manage page promises an email to the booker and the host
  only when both get one.
- **Cancelling an archived member's bookings sends no reason.** The Members page sent "Host is
  being archived", which the booker would now have read.

### Email invite text

- **A long line in a booking email's `.ics` invite no longer splits an accented letter or
  emoji.** Invite lines are folded at 75 octets, and a fold could fall inside a
  multi-octet UTF-8 character in an event type name, host name, location or translated
  string, which a strict client shows as replacement characters or refuses. A fold now
  moves back to the start of the character (RFC 5545 section 3.1).

### Merge queue and code scanning

- **CI is ready for a merge queue.** The workflows behind the required checks (`check` and
  `postgres` in CI, `Deterministic claims guard` in Audit, `build` in Docker publish) also
  run on `merge_group`, so once a merge queue is turned on for `district`, a queued pull
  request is tested on the merged result. Docker publish's `build` job, which pull requests
  and queue entries run, now builds with a read-only token and pushes nothing; pushing,
  signing and attesting moved to a separate `publish` job that runs only on a branch push
  or a release tag. Scorecard and the SBOM still run only on the branch.
- **CodeQL moves to `.github/workflows/codeql.yml`**, an advanced setup with GitHub's
  default setup's languages (actions, Go and JavaScript/TypeScript) and build modes, and the
  `security-extended` queries. Default setup does not analyse a pull request from a fork,
  so a fork's pull request had no CodeQL results for the code scanning rule on `district`;
  the workflow analyses it like any other. It takes over once default setup is turned off.

## [0.9.1] - 2026-12-18

What this repository carries beyond upstream's 0.9.0, up to its own release v0.9.1.

### Fork

Entries below are a mixture, and which is which decides where a patch should go:

- **Fork-authored, merged upstream.** Written here, sent upstream, and merged there,
  so they also appear in upstream's own changelog. Listed once, here, because on this
  branch they have never been in a tagged release: duplicating an event type, the
  empty-day and minimum-notice explanations, `TRUSTED_PROXY_CIDRS`, constraint
  violations by error code, and the event-type creation fixes (all in upstream's
  `[0.9.0]`), plus `FRAME_ANCESTORS` ([#40]) and the Zoom setup text ([#52]), which
  merged upstream after 0.9.0 was tagged.
- **Fork-authored, merged upstream since 0.9.0** (arrived back with the 2026-09-21 sync,
  already present here): `fr-CA` ([#39]), sign-out-everywhere ([#41]), the disclosure
  policy and Dependabot config ([#44]; this fork keeps its own `SECURITY.md` and
  `dependabot.yml`), booker-address validation ([#45]), Microsoft calendars being
  writable ([#55]) and moving or cancelling a CalDAV event as the account that holds it
  ([#56]).
- **Fork-authored, declined or superseded upstream.** `GET /metrics`, `STT_BASE_URL` and
  the `booking.reminder` webhook event were offered in [#30], which was stacked on
  PostgreSQL support and closed with it, so they stay fork-only; no fork pull request is
  open upstream. Four were closed once upstream [#57] merged a different patch for the
  same problem: the emailed password reset ([#53]), booking emails naming the booking's
  host ([#50]; upstream #48), the booking-page honeypot ([#51]; upstream #33) and listing
  every calendar on a CalDAV account ([#54]; upstream #42). The sync keeps this fork's
  CalDAV listing (origin-pinned, selection-validated, no migration) and does not take
  #42's `caldav_home_url` column; it takes #33's API field name (`hp_extra`) under this
  fork's autofill-proof markup; and #48 and #50 were the same fix.
- **Fork-only, and staying that way.** PostgreSQL support, `MULTI_TENANT` and
  everything under it (the platform API, the signed session hand-off, `ADMIN_SPA`,
  `MEETING_RECORDING`,
  `PLATFORM_RETURN_ORIGINS`, the neutral tenant root, the booking link that cannot be
  renamed), crash reporting (`SENTRY_DSN`), and the
  `Dockerfile.district` image. PostgreSQL ([#29]) and `MULTI_TENANT` ([#31]) were
  declined upstream in September 2026 on architectural grounds, so these will never
  appear in an upstream changelog.
- Anything carrying no note is upstream's, inherited.

[#29]: https://github.com/Calnode/calnode/pull/29
[#30]: https://github.com/Calnode/calnode/pull/30
[#31]: https://github.com/Calnode/calnode/pull/31
[#39]: https://github.com/Calnode/calnode/pull/39
[#40]: https://github.com/Calnode/calnode/pull/40
[#41]: https://github.com/Calnode/calnode/pull/41
[#44]: https://github.com/Calnode/calnode/pull/44
[#45]: https://github.com/Calnode/calnode/pull/45
[#50]: https://github.com/Calnode/calnode/pull/50
[#51]: https://github.com/Calnode/calnode/pull/51
[#52]: https://github.com/Calnode/calnode/pull/52
[#53]: https://github.com/Calnode/calnode/pull/53
[#54]: https://github.com/Calnode/calnode/pull/54
[#55]: https://github.com/Calnode/calnode/pull/55
[#56]: https://github.com/Calnode/calnode/pull/56
[#57]: https://github.com/Calnode/calnode/pull/57

### Signed release tags

Fork-only.

- **Version tags are created and signed by a workflow.** The new Release workflow tags
  `district`, signs the tag keyless with gitsign under its own GitHub Actions identity,
  and starts the image publish, which refuses a version tag that does not verify. The
  GitHub Release now always includes GitHub's generated notes, after the CHANGELOG
  section when there is one. docs/VERIFYING.md shows how to verify a tag.

### Admin app on SvelteKit 3

- **The admin app builds with SvelteKit 3** (3.4.1, with `@sveltejs/adapter-static` 4,
  Svelte 5.59 and TypeScript 6). It clears GHSA-3r8g-jcqq-3p5j and GHSA-6cf5-gc4q-fm3x,
  which are in SvelteKit's server runtime for remote functions; the admin app is a
  static single-page app and never ran that code, but the version is no longer flagged.
- What moved: the configuration from `frontend/svelte.config.js` into the `sveltekit()`
  plugin in `frontend/vite.config.ts` (the commit-based version name comes with it, and
  SvelteKit 3's new hourly version polling is turned off, as before); `$lib` imports
  became `#lib` subpath imports declared in `frontend/package.json`; `$app/stores`
  became `$app/state`; `base` from `$app/paths` became `resolve()`, so links are now
  checked against the app's routes; `goto`'s `replaceState` option is now `replace`.
- Renaming an event type's slug and then saving again now addresses the new slug: the
  page reads its slug from the route's typed `params`, which follow the rename, and
  reloads the event type, so its booking link and embed snippet are the new ones.
- Building the admin app now needs Node 22.17 or newer.
- **Vite is 8.3.8**, which clears GHSA-p4f5-76q4-ffq7 (remote code execution through a
  development server that is exposed to the network; fixed in 8.3.7). Vite builds the app,
  locally and in the image's build stage, and serves it only on a developer's machine,
  where `pnpm dev` listens on localhost. The published image does not contain Vite.

### OpenSSF Best Practices, silver

Fork-only. Operators: the first item changes a default.

- **⚠️ SMTP now upgrades with STARTTLS by default.** `EMAIL_SMTP_STARTTLS` defaults to
  `true` unless `EMAIL_SMTP_TLS=true`. An instance that relied on plaintext SMTP (a local
  mail catcher, for instance) must now set `EMAIL_SMTP_STARTTLS=false`. Settings already in
  the database are not changed, whether saved in the admin console or seeded from the
  environment on first boot, because they are the operator's recorded choice: an instance
  first booted before this release with only `EMAIL_SMTP_HOST` keeps the plaintext setting
  it stored then, so check Settings → Email and turn STARTTLS on there. New settings saved in the console
  already defaulted to STARTTLS.
  The same default now applies when a request leaves the field out: `smtp_starttls` in
  `PATCH /v1/settings/email` and `defaults.smtp.starttls` in `POST /v1/platform/workspaces`
  mean on unless implicit TLS is set. Stored rows are still not changed, and a later
  `PATCH` without the field keeps the stored choice for the same server.
- **CI measures statement coverage** for Go (both database lanes, merged) and the admin
  app, and fails when the Go number is below a recorded floor (the admin app's number is
  reported, not gated) ([docs/TESTING-COVERAGE.md](docs/TESTING-COVERAGE.md)).
  CI also runs the Go tests under the race detector: every package except
  `internal/handler`, plus the handler tests that exercise concurrency.
- **CI builds the binary twice and compares the bytes** (the `repeatable` job;
  [docs/REPRODUCIBLE-BUILDS.md](docs/REPRODUCIBLE-BUILDS.md)). The admin app's SvelteKit
  version name is now the commit rather than the build time, which was the one input that
  made two builds differ.
- **Multi-tenant webhook deliveries refuse a redirect to a non-https URL.** The
  https-only rule applied to the URL a tenant configured; a 307 or 308 from that URL
  could still move the delivery to `http://`. Single-tenant instances still follow any
  redirect.
- **The webhook target check understands NAT64 addresses**: one in `64:ff9b::/96` is
  judged by the IPv4 address it carries, and `64:ff9b:1::/48` (local use) is treated like
  Teredo and 6to4.
- **Go statement coverage is at 81%, and the CI floor is now 80** (it was 70). The new tests
  found three bugs, fixed here:
  - Recording consent and AI meeting notes failed on every save: two upserts named a
    conflict target that has not matched an index since migration 00060.
  - `calnode mcp` did not exit when its client closed the session.
  - The streaming booking assistant could show the start of a reasoning tag that
    arrived split across two chunks.
- **How to verify a published image** is documented in [docs/VERIFYING.md](docs/VERIFYING.md).
- **New documents:** [ROADMAP.md](ROADMAP.md) and [docs/SECURITY-MODEL.md](docs/SECURITY-MODEL.md)
  (threat model and assurance case).
- **Contributions carry a DCO sign-off**, checked on pull requests for the fork's own
  commits; `svelte-check` now fails on any warning, accessibility warnings included.

### Upstream picks, 2026-11

Nine fixes from upstream v0.11.2 to v0.14.0, taken as commits (`git cherry-pick -x`,
so each records its upstream SHA) rather than by a sync merge, which waits on the
`ADMIN_SPA` decision. No migration is involved. Not taken: admins editing other
members' event types (`bfa5a5e` and its follow-ups), by decision.

- **Slots align to the host's local wall clock** (`b2857fa`), so hosts at a non-whole-hour
  offset get 09:00 rather than 09:30, and 35- or 50-minute intervals no longer drift.
- **Microsoft free/busy ignores free, cancelled and declined entries** (`d6c7bc3`).
- **Reassigning a booking moves the primary seat inside the transaction** (`e7e5b91`).
  `POST /v1/bookings/{id}/reassign` keeps its request and response; it newly answers 409
  when the chosen host already attends the booking.
- **Host calendars are checked concurrently at booking time** (`1e155a3`). Upstream's
  semantics come with it: an unreadable round-robin candidate is skipped and an
  unreadable optional host is left off, while required and fixed/collective hosts still
  fail closed.
- **SMTP messages carry `Date` and `Message-ID`** (`7e679f2`, `e334f89`).
- **`/mcp` is served statelessly** (hand port of `e0a942f`), so `server/discover`
  advertises protocol 2026-07-28 and ChatGPT-style connectors can discover actions. The
  per-workspace server factory now runs on every request; `GET` and `DELETE /mcp`
  answer 405.
- **Reminder emails use absolute logo and banner URLs** (fork port of `a2bdcf1`), built
  from the job's own workspace host. A host that cannot be resolved leaves the images
  out rather than pointing at the identity host.
- **The booking page and widget cap the host face stack at three plus a "+N" chip**
  (`86c983b`; the chip's colours are tokens here).
- **`@sveltejs/kit` 2.70.4** (`6091935`, lockfile regenerated with pnpm 10.32.1).

### Upstream sync, 2026-09-21

`upstream/main` at `2c1c1e3f` merged (not rebased) onto `district`. What it brought, and
what this fork had to do to take it:

- **Availability now fails CLOSED.** A selected conflict calendar that cannot be read
  (provider error, partial response, undecryptable credentials) makes the availability
  check an error rather than free time, and a booking is re-checked against external
  calendars before it is created. One unreachable calendar can therefore block a host's
  booking until it is reconnected or deselected. This is upstream's decision
  (`0877f7a6`, `3bb9e178`, `f909ee2c`), taken as is.
- **Shared-calendar conflicts** (`0391583c`): a local booking of another host whose
  destination calendar this host checks now blocks the slot. On PostgreSQL the booking
  transaction now also takes an advisory lock per calendar the hosts check or book into
  (`lockHosts`), so two hosts sharing a calendar are serialised against each other; with
  host locks alone upstream's own race test let both bookings through.
- **Self-service password reset** (`659626dc`): `POST /v1/auth/password/forgot` and
  `/reset`, registered HostWorkspace-scoped like the magic link, with
  `password_reset_tokens` as a tenant table (migration 00066, RLS policy, export order).
  In multi-tenant mode the emailed link uses the workspace's public host, since a link on
  the identity host could never find its token. The login page still has no link to the
  new pages (this fork removed the dead one on 2026-09-17); `/admin/forgot-password` is
  reachable by URL only. Only accounts with `email_login = 1` are ever emailed, which
  excludes every account created by provisioning or the SSO hand-off.
- **SMTP relay** (`EMAIL_SMTP_CONNECT_HOST`/`_PORT`): honoured by the environment
  transport, the per-workspace mailers and the multi-tenant region default alike.
- **Per-user booking accent, optional phone call, time-of-day grouping, ownership
  transfer, timezone picker**: migrations 00067 and 00068 (upstream's 00060 and 00061,
  renumbered because 00058-00065 are this fork's). The accent colours the hosted pages
  only when a host picked one; the column default leaves the District palette in charge.
  The ownership transfer's "no upcoming bookings" check binds the clock instead of
  SQLite's `strftime('now')`, so it also runs on PostgreSQL.
- Dependency bumps (Go modules, the frontend toolchain, Actions and base images).
  `.github/`, `Dockerfile`, `README.md` and `SECURITY.md` keep this fork's versions;
  the pullfrog workflow and CLA signatures stay deleted.

### Upstream sync, 2026-09-29

`upstream/main` at `7f73d7d2` (0.10.0 plus the fixes after it) merged onto `district`.
Upstream's migrations 00062-00067 are this fork's 00069-00074, each in both dialects.

- **A second Microsoft account no longer replaces the first** (upstream #99, `56fa877d`).
  This fork had the bug, with Microsoft calendar live in production: the connection was
  keyed on an email the id_token did not always carry, and an empty key deleted the other
  row. The scopes now request `profile` and `email`, the key falls back to `tid:oid`, and a
  token identifying no account is refused at connect. The refusal reaches the website's
  return URL as `reason=no_account_identity`. A test here drives `Exchange` against a fake
  token endpoint to prove the refusal deletes nothing.
- **LiveKit host takeover is explained, not silent** (#101), and **room join URLs are
  re-minted on reschedule** (#98).
- **Per-person and team booking pages** (`GET /u/{handle}`, `GET /team/{slug}`), both
  HostWorkspace-scoped like `/book/{slug}`. `users.handle` is unique per WORKSPACE
  (`idx_users_handle (workspace_id, handle)`), not instance-wide as upstream has it.
- **Multiple custom-hours blocks per override date**, cancellations attributed
  server-side, reschedule/cancel routed to the provider holding the event (new
  `bookings.external_provider`), calendar lists that follow pagination, and SMTP AUTH LOGIN
  when a server does not offer PLAIN.
- **Deleting a user cascades** to their booking-host rows and OAuth codes and tokens
  (00070). Orphaned OAuth rows are deleted first, or adding the foreign keys would fail on
  any database that already has them.
- **A failed confirmation email is retried and then flagged** (`bookings.confirm_failed`).
- **Jobs record `finished_at`**, and the job uniqueness index is now partial
  (`ux_jobs_type_payload_live`, pending and running rows only), so a finished job no longer
  blocks the same payload. Every upsert against it names the predicate, which both engines
  require. That fixed a bug of this fork's own: the notetaker's enqueue still targeted
  `(type, payload)` after 00060 made the index per workspace, so it failed on every call.
- **Two SQLite-only constructs ported:** the new in-transaction hourly throttle used
  `COLLATE NOCASE`, which fails on PostgreSQL and would have made every booking a 500; it
  is `LOWER() = LOWER()`, as this fork's pre-check already was. The webhook worker's
  "mark delivery failed" now runs on the job's workspace handle, since
  `webhook_deliveries` is a tenant table under RLS.
- `signatures/version1/cla.json` stays deleted.

### Upstream sync, 2026-10-16

Upstream Calnode's `v0.11.1` tag (`39954841`: releases 0.10.1, 0.11.0 and 0.11.1) merged
onto `district`. Upstream's migrations 00068-00070 are this fork's 00076-00078, each in
both dialects.

- **Calnode-sent calendar invites and RSVP tracking** (`invite_delivery` per event type,
  copied onto each booking; `booking_attendees.rsvp_status`; the `booking.rsvp` webhook
  event; `POST /v1/settings/email/rsvp-webhook`; `POST /v1/email/inbound/resend`). Off by
  default: the column default keeps every event type on the host's calendar. The webhook
  setup route reads the instance's Resend key, so it is `PlatformManaged` like the rest of
  Settings -> Email. The inbound route is HostWorkspace-scoped, and the webhook it creates
  points at the workspace's public host (`publicURL`), so the signing secret and the
  bookings an answer can reach are one workspace's. The reply-address lookup used
  `COLLATE NOCASE` (a syntax error on PostgreSQL); it is `LOWER() = LOWER()`. The RSVP
  address save used `datetime('now')`; it binds `dbtime.Now()`. 00077 leaves out
  upstream's `invite_organizer` backfill: it can match no row here (00076 and 00077 ship
  together) and its uncorrelated `server_settings WHERE id = 1` subquery returns one row
  per workspace since 00060. `rsvp_at` is `COLLATE "C"` on PostgreSQL.
- **Directory display order** (`event_types.display_order`) and **business branding on
  the person and team directories** through upstream's shared `businessHeader` partial,
  which keeps this fork's `var(--bk-fg)` name colour. Upstream's branding test now stores
  the logo and avatar rows (00075), since a `/branding/` URL with no stored image reads
  as unset here.
- **Security fixes from 0.10.1**: `GET /v1/bookings/{id}` rate limiting is moot here (the
  route is credential-scoped since F4 and keeps that); CalDAV no longer sends Basic
  credentials across origins on a redirect (upstream #105, merged with this fork's
  redirect pinning, which stays); a failed CalDAV connect answers one generic sentence
  and logs the detail (#104); a short `GOOGLE_CLIENT_ID` no longer panics at boot.
- **Fixes from 0.11.1**: deleting an event type with bookings answers 409, not 500
  (SQLite's `ON DELETE RESTRICT` code 1811 is classified, beside PostgreSQL's 23503);
  round-robin never assigns an unavailable host (#146); the dashboard stops listing
  inactive event types.
- **Not taken**: upstream's NethServer 8 module workflows (`ns8-module.yml`,
  `test-module.yml`) are deleted here, like pullfrog: they publish upstream's NS8 image,
  run on every pull request, and use floating action tags. `packaging/ns8/` itself is kept
  as inherited, inert source. Upstream's toolchain line (`go1.26.9`) yields to this fork's
  `go1.27.2`; `.github/` and `Dockerfile` keep this fork's pinned SHAs and digests.
  Litestream stays 0.3.13 (upstream did not move it, and `Dockerfile.district` carries
  none).

### Security
- **Upstream's NethServer 8 module (`packaging/ns8/`) is removed.** The 0.11 sync kept it as
  inert source, but its Vue 2 / Vue CLI 4 settings UI brought a 1,321-package `yarn.lock`
  that this fork never installs or builds (neither Dockerfile copies it, no workflow runs
  it) and that carried 85 of the 90 advisories OpenSSF Scorecard counted. Upstream merges
  touching it are resolved with `git rm -r packaging/ns8`.
- **Scanner residuals recorded in `osv-scanner.toml`**, each with its reason and an
  `ignoreUntil` 90 days out so it is read again: GHSA-q7pp-wcgr-pffx (`imaging`, TIFF
  only; uploads are sniffed and anything but JPEG, PNG, GIF or WebP is refused before a
  decoder runs), GO-2026-5932 (`x/crypto/openpgp`, never imported; govulncheck reports no
  reachable symbol) at the root, and GHSA-gcqx-w48m-w2h4 (`deepmerge` 4.3.1, reached only
  through `@sveltejs/vite-plugin-svelte` at build time; no fixed release) in `frontend/`.
- **Go toolchain 1.27.5** (`toolchain` in `go.mod`, and the `golang:1.27.5-alpine` builder
  in both Dockerfiles, pinned by its image index digest). Go 1.27.4's standard library
  carries six advisories that `govulncheck` reports as reachable from this module:
  GO-2026-7037 (media type parsing allocations in `net/http` and `mime/multipart`),
  GO-2026-7038 (`encoding/json` memory from unused decode errors), GO-2026-7039
  (`mime/multipart` header pinning), GO-2026-7049 (`net/http` HTTPS-proxy HTTP/2
  connection pooling), GO-2026-7051 (`net/http` IDNA CPU) and GO-2026-7052
  (`httputil.ReverseProxy` trailer CPU); all are fixed in 1.27.5. No code or dependency
  changed.
- **Go toolchain 1.27.4** (superseded by 1.27.5 above; `toolchain` in `go.mod`, and the
  `golang:1.27.4-alpine` builder in both Dockerfiles, pinned by digest). Go 1.27.3's `net/http` carries GO-2026-6859 (an
  HTTP/1 server crash from a `MaxBytesReader` header race), which `govulncheck` reports as
  reachable from this module (60 traces, among them `handler.Handler.CreateBooking`); it is
  fixed in 1.27.4. No code or dependency changed.
- **Go toolchain 1.27.3** (superseded by 1.27.4 above). Go 1.27.2's `crypto/x509` carries GO-2026-6809
  (compromised intermediate certificates are not distrusted), which `govulncheck` reports
  as reachable through `mailer.SMTP.Send` (the implicit-TLS dial to the operator's SMTP
  server verifies its certificate chain); it is fixed in 1.27.3. No code or dependency
  changed.
- **Go toolchain 1.27.2** (superseded by 1.27.3 above). Go 1.27.1's standard library
  carries 12 published vulnerabilities that `govulncheck` reports as reachable from this module, all fixed in
  1.27.2: GO-2026-6599 and GO-2026-6600 (`html/template`), GO-2026-6603, GO-2026-6610,
  GO-2026-6611, GO-2026-6612 and GO-2026-6617 (`net/http/internal/http2`), GO-2026-6605,
  GO-2026-6609 and GO-2026-6613 (`net/http`), GO-2026-6607 (`crypto/tls`) and GO-2026-6608
  (`net/textproto`). No code or dependency changed.
- **The admin frontend's `devalue` is 5.9.4** (GHSA-9rgm-9g3h-6x36, a denial of service on
  malformed input, fixed in 5.9.1). `@sveltejs/kit` had resolved 5.8.1; the lockfile now
  carries one version. Lockfile only; no direct dependency changed.
- **A booker's email address is validated where it enters, and is never written into an
  email header unparsed.** The `To:` header was the one header field assembled from
  caller-supplied input with no encoder in front of it: `buildRaw` parsed each recipient
  with `net/mail` and, when that failed, appended the raw string anyway, so a CR/LF inside
  an address would have ended the `To:` line and started a header of the sender's
  choosing. Subject and the `From` display name already go through `mime.QEncoding`
  (which renders CR/LF as `=0D`/`=0A`) and attachment filenames through `%q`.

  Not exploitable as shipped: `Send` issues `c.Rcpt(to)` before `DATA`, and `net/smtp`
  runs `validateLine` inside `Rcpt`, refusing any CR or LF - so a CRLF-bearing address
  aborted the exchange at `RCPT TO` and never reached the body. That protection is
  incidental, lives one call away in the standard library, and covers only this
  transport. `buildRaw` now refuses an unparsed address (and an empty recipient list)
  outright, returning `mailer.ErrInvalidRecipient` before anything is dialed; the
  rejected value is kept out of the error, which is logged.

  The public booking paths validate at intake rather than relying on the mailer: the REST
  handler (`POST /v1/bookings`) answers 400 "email must be a valid email address", and
  the shared core behind the conversational assistant's `book` tool and the MCP
  `create_booking` tool checks the address before it persists anything. Both store the
  parsed bare address, so a pasted `Bob <bob@example.com>` is recorded as
  `bob@example.com` - a small deliberate behaviour change, matching what the hourly
  throttle, the per-invitee cap and the `To:` header already assume they hold.

- **Archiving a member ends their connected agent's access.** Sessions and API keys
  already stopped authenticating the moment a member was archived, but an MCP OAuth
  bearer did not, so an agent the member had connected kept working after they were
  offboarded, and the refresh grant would mint it a fresh pair. `/mcp` now refuses an
  OAuth bearer whose user is archived, and `POST /oauth/token` refuses to refresh one.
  Nothing is deleted by an ordinary archive, so restoring the member brings back a
  connection that has not expired; the platform's own archive route
  (`POST /v1/platform/workspaces/{id}/users/{uid}/archive`) still deletes the tokens
  outright, as before. From upstream
  ([#49](https://github.com/Calnode/calnode/pull/49)), which shipped it without a
  changelog entry.

- **Moving or cancelling a CalDAV booking no longer sends another account's app password
  to the server holding the event.** A host can connect several CalDAV accounts, and
  rescheduling or cancelling authenticated as whichever account was the destination at
  the time, not the one the event was written to. After a host moved their destination
  from an account on one server to an account on another, every reschedule or cancel of
  an older booking sent the new account's username and app password to the old account's
  server. A server that refused them left the calendar unchanged and the reconciler
  retried, sending them again every sweep for a cancelled booking and until the end time
  for a moved one. A server that answered 404 instead was taken at its word: the event
  counted as already gone and stayed where it was.

  Update and cancel now authenticate as the account that holds the event, found from what
  the booking stored: the calendar recorded at creation, or failing that the connected
  calendar whose URL contains the event's URL (same scheme, host and port). If no single
  account can be established, nothing is sent, and the reconciler logs one warning and stops
  retrying that event rather than refusing it again every sweep; the event stays where it
  is. Hosts who moved a CalDAV destination between accounts on different servers should
  consider rotating the app password of the account they moved to.

  The new lookups read `calendar_connections` and `connection_calendars` through the
  workspace-bound handle, like every other CalDAV read, so in `MULTI_TENANT` mode a
  workspace can only ever act as its own accounts.
- **Invite tokens no longer reach the request logs.** The path redaction matched
  `/invites/`, a prefix no route has, so `/v1/invites/{token}` and the email's
  `/admin/invite/{token}` link were logged with the token in full until this change;
  both are redacted now, in the logs and in crash reports.

### Added
- **Crash reporting to Sentry, off unless `SENTRY_DSN` is set (fork).** A panic in an
  HTTP handler (already turned into a 500 by `Recover`), in a background job, or on the
  main goroutine is sent with its stack and a few tags: method, the redacted path,
  request id, job type, workspace id. The request itself is never handed to the SDK, so
  no headers, cookies, query strings, bodies or IP addresses are sent. Release is the
  build's commit; `SENTRY_ENVIRONMENT` defaults to `production`. With no DSN the SDK is
  never initialised. All of it is in `internal/crashreport`.
- **A panicking background job is a failed attempt, not a crashed process (fork).** It
  is recovered, logged with its stack and requeued on the normal backoff until
  `max_attempts`. Before, it took the process down and the reaper retried it after the
  restart, so one bad payload could crash-loop an instance.
- **`MEETING_RECORDING` (fork).** `on` or `off`; unset it is on for a single-tenant
  instance, which is upstream's behaviour unchanged, and off under `MULTI_TENANT`. Off
  removes meeting recording and everything that exists only because of a recording: the
  Record button and egress, the consent notice, the Recordings page and downloads,
  Settings → Storage, the notetaker, the stored notes and transcripts behind
  `GET /v1/bookings/{id}/notes` and `/transcript` and the `get_meeting_notes` and
  `get_transcript` MCP tools, and the three media webhook events. Those routes are left
  unregistered (404). The LiveKit webhook still answers 200 and acts on nothing, a queued
  notetaker job completes as a no-op, webhook subscriptions naming the media events are
  still accepted, a platform workspace delete no longer returns `recording_object_keys`,
  and `GET /v1/auth/status` carries `meeting_recording` so the admin console hides the
  surfaces. No migration: the `recordings`, `meeting_consents`, `transcripts` and `notes`
  tables stay, so export and erasure still cover rows written before the switch. A switch
  rather than a deletion because the code is upstream's and the fork is kept close enough
  to sync; District AI runs multi-tenant and records no meetings.
- **Canadian French (`fr-CA`) on the booker-facing surfaces.** A visitor whose browser asks
  for `fr-CA` now gets Canadian French rather than the France copy; `fr` and `fr-FR` are
  unaffected. It is the first regional locale, and a separate file rather than a fallback
  because the differences are real: `courriel` rather than `e-mail`, `reporter`/`report`
  rather than `reprogrammer`, `renseignements personnels` (the Quebec statutory term) rather
  than `données personnelles`, no space before `!` `?` `;` where France puts one, and CLDR
  itself spells July `juill.` here against `juil.` in France.

  ⚠️ **The wording is an unreviewed draft**, like every non-English locale in this
  repository: the structure is verified by the same three guards (same keys, printf-verb
  parity, date tables cross-checked against CLDR), but no native Canadian French speaker has
  read the copy. Corrections are welcome and easy to merge — see CONTRIBUTING.

- **`booking.reminder` webhook event.** Reminders were email-only, so an integration had no
  way to know one had gone out — you could hear about a booking being made, moved or
  cancelled, but not about the nudge before it. Subscribe to it in Settings → Webhooks.

  The payload is booking-shaped like the other booking events plus `hours_before`, because
  an event type can configure several reminders and a subscriber needs to know which one
  fired. It is sent after the email and only when the email succeeded: the event means the
  attendee has been reminded, and the job retries, so firing it on a failed send would be
  both untrue and eventually duplicated. A host who has reminder emails switched off sends
  no reminder, so there is no event either.

- **`STT_BASE_URL`: choose which speech-to-text endpoint transcribes your recordings.**
  The host was hardcoded, so meeting audio always went to the provider's global endpoint —
  a problem if you need it transcribed inside one jurisdiction. The default is unchanged.

  Only the host is configurable; the path, model and transcription options stay ours, so
  this picks a region rather than a different request. The effective value is reported
  read-only as `stt_base_url` in `GET /v1/settings/notetaker`, because an admin should be
  able to see where audio is sent without reading a running container's environment — and
  should not be able to repoint it from a browser session, which is why it is not a
  settings field.

- **`GET /metrics`: Prometheus metrics, off until you set `METRICS_TOKEN`.** Build
  identity, requests by surface and status, a request-duration histogram, pending and
  failed job counts, bookings created/cancelled/rescheduled, process start time and two Go
  runtime gauges. No new dependency — the exposition format is a page of text, and a
  scrape endpoint is not worth a dependency tree in a binary you self-host.

  Without the token, and with a wrong one, it answers 404 rather than 401: these numbers
  are a business feed, and an operator who has not configured a token has not agreed to
  publish it, so there is nothing to advertise either. The `class` label comes from the
  path prefix and nothing else, so the series count is fixed at five times the handful of
  status codes and a request cannot invent a new one.

- **`FRAME_ANCESTORS`: embed the admin UI in your own console.** Space-separated origins
  (`https://console.example.com 'self'`); when set, `/admin/` sends
  `Content-Security-Policy: frame-ancestors <list>`. The public booking pages are
  untouched and still deny framing outright — this is about the console, not the pages
  that take card details.

  Two deliberate refusals. An entry that is not `https://host[:port]` or `'self'` stops
  the app booting rather than being ignored, because a browser drops a source list it
  cannot parse, which would leave the admin UI *more* embeddable than the setting being
  unset. And no `X-Frame-Options` is sent beside it: that header has no allow-list form,
  so the only value it could carry is `SAMEORIGIN`, which browsers honour instead of the
  CSP and would break the embedding this exists for.
- **Duplicate an event type.** `POST /v1/event-types/{slug}/duplicate`, and a Duplicate
  action on each row of the event-types list. Closes
  [#17](https://github.com/Calnode/calnode/issues/17).

  The copy carries everything that hangs off the original - intake questions, host
  assignments, event-type-specific availability rules, the reminder schedule, and the
  custom email subjects and notes - as a single transaction, so a half-built copy can
  never be left behind. It is created inactive, under a generated `<slug>-copy` (then
  `-copy-2`, `-copy-3`, …) slug, and keeps `price_cents`/`currency` verbatim: zeroing a
  copied price is how a paid meeting quietly starts selling for nothing. Bookings are not
  copied.
- **Empty days and minimum-notice gaps now explain themselves** on all three booking
  surfaces (booking page, manage/reschedule page, embed widget). Closes
  [#20](https://github.com/Calnode/calnode/issues/20).

  A day with nothing on it names the day, and the host when the event type has exactly
  one, instead of the bare "No available times." that never said whether another day would
  help. And when `min_notice_minutes` is what removed the nearest starts, the surfaces say
  so rather than leaving the visitor to guess - the most common "why can't I see those
  times".

  The engine decides that, not the front ends: `GET /slots` gains
  `min_notice: {minutes, dates}` listing the booker-local days the policy actually cost
  something. A start that is simply in the past, one a booking took away, and one no host
  pool could satisfy are all excluded, so the explanation never appears attached to the
  wrong cause. Three new/changed keys in all eight locales.


- **`TRUSTED_PROXY_CIDRS`: per-IP rate limits that work behind a CDN.** Rate limits key
  on the TCP peer, which is right for a directly-reachable instance and useless behind a
  fronting CDN, where every visitor arrives from the same handful of addresses and shares
  one bucket. List the networks you control, a fronting CDN's own ranges included, and
  the client IP is taken from `X-Forwarded-For` walked right to left past those hops.

  Nothing changes if you do not set it: a header from a peer you have not listed is still
  not read at all, because it is a value the client chose. Within the header the *leftmost*
  entry is likewise client-chosen, so the walk stops at the rightmost address one of your
  proxies actually observed, and a malformed hop ends the walk on the peer rather than
  being stepped over. Repeated `X-Forwarded-For` field lines are joined in order rather
  than only the first being read, so a client's own line in front of a proxy that adds a
  second one cannot hide the hop that matters. Single-value vendor headers (`CF-Connecting-IP`, `X-Real-IP`,
  `True-Client-IP`) are never read, from any peer: the setting names networks rather than
  CDNs, and a plain reverse proxy in the list forwards whatever the client sent.


- **Sign out everywhere.** `POST /v1/auth/sessions/revoke-all` ends every session you
  have except the one you asked from, so losing a laptop no longer means waiting out a
  30-day cookie. Pass `{"user_id": "..."}` and an admin can do the same for someone
  else: an admin may revoke a member, only the owner may revoke another admin, and the
  owner's own sessions can only be ended by the owner.

  It also revokes that person's MCP OAuth tokens, which is the part that makes it an
  offboarding tool rather than a convenience. A connected agent authenticates with a
  bearer token and not the session cookie, so ending the sessions alone would have left
  it holding exactly the access that was just withdrawn.

- **Signed session hand-off, so an identity system you already run can sign people in.**
  `GET /v1/auth/sso?token=<jwt>` accepts a short-lived HS256 JWT signed with a shared
  secret and starts an ordinary Calnode session, redirecting to `/admin/` (or to a
  same-origin `?next=` path). Off unless `CALNODE_SSO_SHARED_SECRET` is set — an
  unconfigured instance answers 404, so it cannot be turned on by accident.

  The token must carry `iss`, `aud` (your `BASE_URL`), `sub` (email), `name`, `role`,
  `iat`, `exp` and a unique `jti`. It may live at most 60 seconds, 30 seconds of clock
  skew is tolerated either way, and the `jti` is recorded in a new `sso_nonces` table
  before the session is created, so a replay inside that window is refused rather than
  handed a second session. A `wid` claim is accepted and ignored today.

  This is the only path that creates a user without an invite, which is the trade the
  shared secret buys: the caller is your own identity system, not a visitor with a
  Google account. On creation the claimed role is applied; for someone who already
  exists the role is left alone, except that a claim asking for `owner` bootstraps
  ownership when the instance has none. Archived accounts are still refused.

### Changed
- **Go toolchain pinned to 1.27.3** in `go.mod`, the version both Dockerfiles build with,
  so CI tests the toolchain that ships (it tested 1.26.6). The `go` directive stays 1.26.0.
- **On a multi-tenant instance an event type's booking link cannot be renamed.**
  `PATCH /v1/event-types/{slug}` answers 409 "renaming an event type's booking link is not
  available on this deployment" to any request that would change `slug`, whether or not the
  event type has bookings. The platform in front of this mode addresses each tenant's event
  types by slug and builds booking URLs from them, so upstream's "until the first booking"
  window would let a rename break booking with nothing here to warn about it. Sending the
  current slug back (the editor does, on every save) is still accepted and changes nothing,
  including a stored slug that slugify would have spelled differently. Single-tenant
  instances keep upstream's rule unchanged. The admin SPA still shows the field in this
  mode: nothing it already loads says which mode it is running in, so the server's refusal
  is the guard.

### Fixed
- **Uploaded images are stored in the database, per workspace, and no longer vanish on a
  restart or leak between tenants.** The logo, the banner and member avatars were files
  under `DATA_DIR` (`branding/logo.png`, `branding/banner.png`, `avatars/<id>.jpg`). The
  branding directory was not workspace-scoped, so on a multi-tenant instance one tenant's
  upload overwrote another's file, the other tenant's booking pages and emails served it,
  and one tenant's "Remove logo" deleted the other's. And on the fleet `/data` is an
  emptyDir, so every restart or rollout deleted the files while `logo_url` and
  `avatar_url` still pointed at them (`/branding/logo` answered 404 in production).

  Migration 00075 adds `workspace_assets`, a tenant table under the same row-level
  security as every other: one row per (workspace, kind, owner) holding the re-encoded
  bytes, content type and SHA-256, with the 5 MiB and JPEG/PNG/GIF/WebP limits restated
  as CHECKs. Upload and remove write the row and the URL in one transaction; the URL is
  still the relative serve path, now with a `?v=` taken from the content hash. The serve
  routes read the row of the workspace whose public host was asked for and answer with
  its `Content-Type`, an ETag (304 on `If-None-Match`), the previous `Cache-Control` and
  `nosniff`, or 404. Removing a member removes their avatar. The table travels in a
  workspace export, its bytes as base64.

  Nothing is imported from disk. A stored URL that names one of these paths with no row
  behind it now reads as unset everywhere it is shown, so booking emails and pages fall
  back to the unbranded layout instead of a broken image; the columns themselves are left
  untouched. ⚠️ Every image uploaded before this has to be uploaded again, including on a
  single-tenant instance whose files were on a persistent volume. `DATA_DIR` is no longer
  read and `Dockerfile.district` no longer sets it. Fork-authored; upstream still writes
  files.

- **Constraint violations are recognised by SQLite's error code rather than by its
  English message.** Thirteen call sites asked `strings.Contains(err.Error(), "UNIQUE
  constraint failed")`, and SQLite reports a PRIMARY KEY collision
  (`SQLITE_CONSTRAINT_PRIMARYKEY`, 1555) with that exact message while giving it a
  different code from an ordinary unique violation (`SQLITE_CONSTRAINT_UNIQUE`, 2067).
  The text could not tell the two apart, so nothing that needed to distinguish them
  could.

  `db.IsUniqueViolation`, `db.IsCheckViolation` and `db.IsForeignKeyViolation` answer
  from the driver's code, falling back to the message only for an error that arrives
  without its driver type still attached. A driver error whose code does not match is a
  definite no rather than a fall-through, so an error cannot be classified by whether
  its text happened to contain an English phrase.

  Each class is provoked against the real schema in a test rather than constructed by
  hand, including the primary-key case, which is the one a code match written from the
  message alone would get wrong.

- **An event type can no longer be created in a state the editor refuses to save.** Three
  related fixes: creating one without a location defaulted to Zoom without checking whether
  the owner had connected Zoom (it now falls back to in-person, which needs nothing);
  `PATCH` validated the location whenever the request mentioned it, which the editor does on
  every save, so a stored value the current rules reject locked the operator out of every
  other field (it now validates only when the location actually changes); and the demo
  seeder wrote `link` with no URL, so a demo visitor's first edit failed on a field they had
  never touched.

- **A provisioned tenant's default event type can be saved from the admin editor.**
  `POST /v1/platform/workspaces` seeded it as `link` with no meeting URL — the schema's own
  column default, and a state the editor refuses to save. Because the editor submits the
  whole form on every save, the tenant's first edit of any field came back "enter a valid
  meeting URL (https://…)" about a location they had never chosen, and no other field could
  be saved either. The seed now writes in-person with no value, which is the one location
  that needs nothing configured, and migration `00065` repairs the event types already in
  that state (a `link` that carries a URL is left alone).

  A provisioning caller that knows how the tenant meets can now say so:
  `defaults.event_type` takes `location_type` and `location_value`, both optional and both
  checked before anything is written, so a value the editor would reject is answered 400
  with the reason rather than provisioned and discovered later.

- **A provisioned tenant's working hours are the hours its dashboard shows and edits.**
  `POST /v1/platform/workspaces` wrote `defaults.event_type.availability` as availability
  rules of the seeded event type. Slots are offered from the union of a host's global
  rules and the event type's own, and the District dashboard's Working Hours editor reads
  and writes global rules only, so the seeded Monday to Friday 09:00-17:00 was invisible
  there and could not be removed. In production a tenant set its hours to 09:00-13:00 and
  kept selling afternoons. The seed now writes those rules as the owner's global working
  hours (`event_type_id` NULL); the request field keeps its name, and the slots a new
  tenant is offered are unchanged. This change repairs nothing already provisioned, and
  there is no migration: existing tenancies keep their event-type rules until an operator
  data fix moves them. Fork-only (`MULTI_TENANT`).

- **The Zoom setup text no longer promises that an unpublished app works for "your own
  team".** Zoom only lets users inside the Zoom account that owns an unpublished app
  authorize it, so a member with their own Zoom account was refused on a Zoom error page
  that Calnode never sees. Settings → Zoom now says so, and `DEPLOY.md` gains a Zoom
  section with Zoom's three ways around it (same account, beta sharing, publishing) and
  the link-only fallback that needs no Zoom app. Answers
  [#35](https://github.com/Calnode/calnode/issues/35).

- **Microsoft calendars can be chosen as the one bookings are written into.** Since 0.5.0
  the calendar picker marked every Microsoft calendar "(read-only)" and disabled its Book
  option. The calendar list read Graph's `canEdit` but left it out of `$select`, so Graph
  never returned it and every calendar decoded as not writable. It is now requested, and a
  test fails if that request omits any property the response decodes.

  `GET /v1/calendar/connections/{id}/calendars` now reports `writable: true` for a Microsoft
  calendar the user can edit, where it reported `false` for every one.

- **Booking no longer fails with a 400 for people whose browser autofills the hidden
  honeypot field.** The booking page's anti-bot field was labelled "Company" and named
  `company`, which is exactly what Chrome looks for when filling an organisation from an
  address profile, so autofill filled it despite `autocomplete="off"` and the server
  rejected a real person as a bot. Fixes
  [#33](https://github.com/Calnode/calnode/issues/33), diagnosed by
  [@MinosChatzidakis](https://github.com/MinosChatzidakis).

  The input now has no label and a neutral `name="hp"`/`id="f-hp"`, checked against
  Chromium's own field-classification patterns. The API is unchanged: the page still
  posts the value as `company`, so the embed widget and any third-party client keep
  working, and a filled value is still rejected. The embed widget needed no change; its
  honeypot never had a label, name or id.

- **Booking emails name the host a booking was assigned to, not the owner of its event
  type.** On a round-robin or multi-host event type those are different people, and the
  owner may not attend at all, but the host was looked up through `event_types.user_id`.
  Fixes [#48](https://github.com/Calnode/calnode/issues/48), reported with the fix by
  [@MinosChatzidakis](https://github.com/MinosChatzidakis).

  - The **reminder** told the attendee they were meeting the owner, and was sent or
    skipped by the owner's `notify_reminder` preference rather than the host's.
  - The host's **reschedule** notice went to the owner, so the host who was actually
    attending was never told the meeting had moved. The attendee's reschedule email and
    its `.ics` organizer named the owner too. This applies to every reschedule path:
    admin, manage link and MCP.
  - The **cancellation** and **reassign** emails loaded the owner first and replaced
    them before sending, so neither was visibly wrong. Both now start from the booking's
    host, and reassign no longer needs its own second lookup.
  - The **manage page** named the owner in the one case where it could not read the
    booking's hosts; it now names the booking's primary host there too. This part is
    fork-only.

  An event type whose owner is also its only host is unaffected.

- **A CalDAV event is moved or deleted even after the destination moves to Google or
  Microsoft.** The event was handed to the new destination's provider, which could not
  find an id it never issued, so the event stayed on the CalDAV calendar at its old time,
  or after its booking was cancelled. A CalDAV event id is the event's URL, which is now
  enough to route it back to the CalDAV provider whatever the destination is.

- **A CalDAV account now offers every calendar in it, not only the one it connected with.**
  Closes [#42](https://github.com/Calnode/calnode/issues/42).

  Connecting binds one collection, and the calendar picker could only ever show that one, so
  an account with several calendars (the report was Synology Calendar) could be checked and
  booked into through its default calendar alone. The picker now lists every calendar under
  the account's calendar home that can hold events, marks read-only shares (from
  `DAV:current-user-privilege-set`) so they can be checked but not booked into, and free/busy
  reads every calendar ticked for conflicts. Accounts that never saved a selection keep
  reading only the calendar they were bound to, and nothing needs reconnecting: the list is
  rediscovered from the stored calendar URL. The picker also says what Check and Book mean,
  and why Book moves rather than unticks.

  Two refusals come with it, both CalDAV-only. A calendar listed on a different origin from
  its calendar home is skipped, because a CalDAV calendar id is the URL that later receives the
  account's credentials; listing an existing account's calendars goes further and never sends a
  request, or follows a principal, calendar home or redirect, off the origin of the calendar it
  connected with. This changes connecting for one setup: a server behind a reverse proxy
  that reports its internal scheme or host in every href used to connect and now does not, with
  an error naming both addresses and pointing at the proxy or base URL settings. And saving a
  selection that names a CalDAV calendar the server did not list is refused with a 400, where
  the endpoint used to store whatever the client sent. Google and Microsoft selections save
  exactly as before, with no call to the provider: their ids carry no credentials anywhere, so
  there is nothing for the check to protect.

  What an API client sees, CalDAV accounts only: `GET /v1/calendar/connections/{id}/calendars`
  now talks to the server, so it can list several calendars (with `writable` from the server),
  and can answer 409 for an app password the server rejects or 502 when the server cannot be
  reached, where it used to return the one bound calendar without a request.
  `PUT /v1/calendar/connections/{id}/calendars` answers 400 for a calendar id the server does
  not list, 409 for a rejected app password and 502 for an unreachable server, and saves
  nothing in each case. In `MULTI_TENANT` mode the listing dials through the same strict
  address guard as connect.

- **The admin sign-in page no longer links to a password reset page that does not exist.**
  Whenever SMTP was configured, the password field carried a "Forgot password?" link to
  `/admin/forgot-password`, a route this build has never had. For a signed-out visitor, the
  only one who would click it, the admin shell's session check sent them straight back to the
  sign-in page, so the link appeared to do nothing. The link is gone. There is still no self-service password reset: the emailed one-time login
  link on the same page, which appears under the same condition, is the way back in. Fork-only:
  upstream is adding a reset flow of its own
  ([Calnode/calnode#53](https://github.com/Calnode/calnode/pull/53)), which this does not port.

## [0.9.0] - 2026-09-10

**Upstream's release.** Five of its entries were authored on this fork, sent upstream
and merged there, so they are already written out under `[Unreleased]` above and are
not repeated: duplicating an event type ([#17]), the empty-day and minimum-notice
explanations ([#20]), constraint violations recognised by error code,
`TRUSTED_PROXY_CIDRS`, and the event-type creation fixes. The entries below are the
rest of it, which were upstream's own and reached this fork with the sync that merged
upstream `eb04dca`.

⚠️ **Upstream's copy of this section also lists `FRAME_ANCESTORS`, and it is not part
of 0.9.0.** It merged upstream a week after `v0.9.0` was tagged (the tag's own
`CHANGELOG.md` does not mention it), from a branch whose entry sat under `[Unreleased]`
before the release heading existed, and the merge carried it into the released section.
It is under `[Unreleased]` here.

### Fixed
- **An event type's booking link can be renamed until its first booking.** `PATCH
  /v1/event-types/{slug}` now accepts `slug`, and the editor exposes it as "Booking link".
  Refused with 409 once bookings exist, because by then the link is in circulation and
  somebody's manage link resolves through it. Mainly this is what makes a duplicate
  usable: it arrives as `<slug>-copy` and there was previously no way to give it a real
  name short of deleting and recreating it. On this fork's multi-tenant mode the rename is
  refused outright; see `[Unreleased]`.

- **The empty-day and minimum-notice explanations, finished.** The empty-day message
  keeps its call to action as well as naming the day ("No available times on Monday, 14
  September. Try another date."), in all eight locales (and in `fr-CA` on this fork); the
  minimum-notice line gets its own `.notice-hint` style, a shade darker than the
  placeholder text it used to be indistinguishable from; and the notice gap is now
  computed only for callers that asked for it, so the MCP tool and the booking assistant
  stop paying for a presentation aid they never render.

### Removed
- `BookingLogic.bookableDayKeys` and `book.html`'s `bookableDates`, which were written in
  0.8.0 and never read by anything.

[#17]: https://github.com/Calnode/calnode/issues/17
[#20]: https://github.com/Calnode/calnode/issues/20

## [0.8.0] - 2026-09-03

### Added
- **Booked times can be shown struck through instead of hidden.** Off by default, and
  enabled per event type under Visibility. Requested in
  [#14](https://github.com/Calnode/calnode/discussions/14), tracked as
  [#19](https://github.com/Calnode/calnode/issues/19).

  For a public-hours use case - an intro call, a clinic, a tutor - a visibly busy
  calendar communicates demand, and an empty-looking list reads as "nothing here". It
  stays off by default because the slots endpoint is public and unauthenticated, so
  turning it on makes a host's booked hours legible to anyone with the link. That is a
  fair trade when the hours are already public and a privacy regression when they are
  not, so it is never inherited by upgrading.

  Only starts a booking or calendar conflict removed are shown. Times outside the host's
  working hours are never rendered, and times withheld by the minimum-notice rule are
  never shown as taken - nobody booked those, and saying so would corrupt the signal the
  feature exists to send. Booked times cannot be selected on any surface, and agents
  using the MCP tools or the booking assistant continue to see only bookable times.

  `GET /v1/event-types/{slug}/slots` gains a `taken` array for opted-in event types,
  absent otherwise. Event types gain `show_taken_slots` (migration 00057).

## [0.7.0] - 2026-09-03

### Added
- **Filter and page the bookings list.** The bookings page now filters by event type,
  host, team and status alongside the existing Upcoming/Past and Mine/All toggles, and
  pages through results 25 at a time instead of rendering everything at once. Requested
  in [#15](https://github.com/Calnode/calnode/discussions/15), tracked as
  [#18](https://github.com/Calnode/calnode/issues/18).

  `GET /v1/bookings` gained `event_type`, `host`, `team`, `status`, `when`, `from`,
  `to`, `order`, `limit` and `offset` query parameters, and its response now carries
  `total`, `counts` and the active `limit`/`offset` beside `items`. MCP `list_bookings`
  gained `team_id`, `limit` and `offset`, and returns `total`.

### Fixed
- **A running instance now reports which commit it is.** `/version` reported
  `commit: unknown` on every container, because the image is built from a copied
  source tree with no `.git` for the Go toolchain to read VCS metadata from. That was
  survivable while only tagged releases were deployed; it is not now that branch
  images can be, since those report `version: dev` and nothing else identified the
  build. The commit is stamped explicitly at build time instead.
- **Webhook deliveries are no longer kept forever.** Nothing ever purged
  `webhook_deliveries`, so on a busy instance the table grew for the life of the
  deployment, inside the SQLite file Litestream replicates offsite. The worker now
  sweeps finished deliveries after 30 days, alongside the five other tables it already
  purged. Only rows that reached `success` or `failed` are removed: a pending delivery
  still has a job pointing at it, and deleting one would turn a deliverable webhook
  into a permanent failure. The deliveries view only ever showed the 50 most recent, so
  nothing visible changes.
- **`status=cancelled` returned nothing, on every surface.** Both booking list queries
  hardcoded an exclusion of cancelled bookings and then filtered on top of that result,
  so asking for cancelled bookings could never match anything - including through the
  MCP tool whose own schema advertises `cancelled` as a valid value. There was no way at
  all to view a cancelled booking. An explicit status now replaces the default exclusion
  instead of being applied after it; omitting it still hides cancelled bookings.
- **Filtering by host missed the meetings that person attends but doesn't lead.** The
  host filter compared `bookings.host_id` only, while visibility has always counted a
  user as hosting a booking if they are the primary host *or* an assigned host. Group
  meetings someone was on were therefore invisible when filtering to them.

### Changed
- **Bookings are selected in SQL rather than in the browser.** `GET /v1/bookings` and
  MCP `list_bookings` previously loaded every booking the caller could see and then
  filtered and sorted the result in Go or in Svelte, running follow-up queries whose
  `IN` clause held every booking id returned, against a single-connection pool. Both now
  share one filtered, ordered, paginated query.
- **Indexed the bookings list.** The only indexes on `bookings` both led on `host_id`
  and were partial, so every listing planned as a full scan plus a temporary B-tree
  sort of the whole matching set to return one page. Paginating the API alone would
  have made the response smaller without making the work smaller. `(start_at, id)` and
  `(event_type_id, start_at, id)` (migration 00056) turn the page query into an index
  walk that stops at the limit. The Upcoming/Past counts are an aggregate and still
  scan by design.

## [0.6.0] - 2026-08-30

### Fixed
- **Slot interval is now configurable, and defaults to the meeting length.** Reported as
  "bookable timeslots are always 30 minutes apart regardless of duration" (#13). Interval
  and duration are deliberately separate settings - interval is how often a booking may
  *start*, duration is how long it *runs* - but the interval was not exposed anywhere in
  the admin UI, so every event type was stuck on the schema default of 30 unless you drove
  the REST API by hand. It now appears in the event-type editor, and new event types
  default it to their duration instead of a fixed 30, which was the wrong guess in both
  directions: a 15-minute event offered slots every 30 minutes, and a 90-minute one offered
  starts it could not honour. **Existing event types keep their stored value** until edited.
- `slot_interval_minutes` is validated on create and update. Slot generation refuses a
  non-positive interval, so a `0` previously left an event type with no bookable times and
  nothing explaining why.

### Added
- **The Connected apps page now shows the MCP connector URL, with a copy button.** It
  listed what was connected but never said how to connect anything: the only guidance was
  in the empty state, referred to "its URL" without showing one, and vanished once the
  first app was approved.

## [0.5.0] - 2026-08-26

### Fixed
- **"calendar connection not found" when choosing where bookings are written.** The
  destination endpoint looked the account up by its `calendar_connections` row id, but that
  id is recreated on every OAuth token refresh - and opening the calendar picker can trigger
  one - so a page loaded moments earlier held a dead id. Now keyed on the account identity,
  as the calendar endpoints already were.
- **Disconnecting a calendar could silently do nothing.** The same stale-id lookup, but its
  miss branch returned success, so the API answered `204` having deleted nothing and the
  account simply stayed on the page with no error. Now keyed on account identity, and a
  genuinely unknown account is reported rather than swallowed.
- **Disconnecting left the account's calendar selections behind.** `connection_calendars`
  has no foreign key on purpose (one would cascade-delete a user's selections on every token
  refresh), so disconnect flows have to clear the rows themselves - and none did, despite
  migration 00049 stating they did. Reconnecting the same address silently inherited stale
  picks, including a write target pointing at a calendar the user may no longer have.
- **The public booking page rendered blank for any event type with a dropdown
  question.** `book.html` built the dropdown's placeholder with `.T` inside the questions
  range, where the dot is the question rather than the page, so the template aborted
  partway through writing the response. The result was a **200 with correct headers and a
  truncated body**: everything up to the dropdown was present and the calendar, the slot
  picker and every script were silently missing, so the event type could not be booked at
  all. Introduced in 0.3.0 with the i18n work and not caught because no test rendered a
  select question.

## [0.4.0] - 2026-08-24

### Added
- **Email can now be delivered over Resend's HTTPS API instead of SMTP.** Set a Resend
  API key under Settings → Email and mail goes out over port 443. This exists because
  **several hosting platforms block outbound SMTP on their cheaper plans** (Railway below
  Pro among them) by dropping the packets rather than refusing the connection - which
  looks like a hang, then like a wrong password, and cannot be fixed by changing any SMTP
  setting. Ports 25/465/587/2525 are all affected and it is not provider-specific.
- The transport follows the credentials you supply: an API key selects HTTPS, otherwise
  SMTP, otherwise nothing. It does **not** probe and silently switch. Settings → Email
  badges which path is actually live, so filled-in SMTP fields are never mistaken for SMTP
  delivery, and "Remove key" switches back.

### Security
- **All three image uploads now check dimensions before decoding.** The 5 MB body limit
  bounds bytes on the wire, not pixels: a highly compressed PNG of 30000x30000 is a few
  hundred KB and decodes to gigabytes. Both the logo and banner endpoints now read the
  image header first and reject anything over 25 megapixels. The branding logo and banner
  are admin-only, but **the user avatar upload is not** - any authenticated member could
  send a ~160 KB file that decoded to hundreds of megabytes, and an out-of-memory kill
  takes down the process holding the single SQLite connection. It did not need a malicious
  user either: a genuine large camera photo is well under 5 MB compressed.

### Fixed
- Checkbox answers in the admin bookings list are matched liberally. Answers are
  canonicalised to `yes`/`no` on the way in, but rows created before that landed hold
  whatever the surface sent (the embed widget sent `Yes`), and a strict comparison rendered
  those as **No** - the opposite of what the guest ticked, which matters for consent
  checkboxes. Historic rows now display correctly without rewriting stored data.
- Branding uploads read the content-type sniff buffer with `io.ReadFull`. A short read
  could hand the sniffer a truncated prefix and reject a valid image.
- **A failed SMTP dial could hang for ~2 minutes.** `defaultSMTPTimeout` was applied only
  after the connection was established, so the dial itself fell back to the OS SYN-retry
  limit. Against a host that drops SMTP packets this stalled the background job queue,
  which shares a single SQLite connection, delaying every queued email behind it; the
  email test button also appeared to hang rather than fail.
- The email test button now explains failures instead of reporting "failed to send test
  email". An unreachable server names the platform-block possibility and points at the API
  key; a timeout after connecting points at the port/TLS mode; provider rejections are
  shown verbatim.

## [0.3.0] - 2026-08-20

### Added
- **Multi-language public surfaces (8 locales).** The booking page, the manage
  (reschedule/cancel) page, the embed widget, all four emails, the calendar invite
  title/description, and the conversational booking assistant are now translated into
  **English, Spanish, French, German, Italian, Portuguese, Dutch and Swedish**. The
  locale is negotiated from `Accept-Language` (so `de-AT` resolves to `de`), overridable
  by a footer language switcher (`?lang=`), with an operator-configurable fallback
  language in Settings → Branding for visitors whose language is not shipped.
- **The booker's locale is stored on the booking** (migration 00051), so later emails -
  reminders, cancellations, reschedule notices - arrive in the language they booked in
  rather than the language of whoever triggered the send. Host-facing sends stay English.
- **Editable assistant greeting** (migration 00052) and **fallback-language setting**
  (migration 00053).
- Adding a language requires **no code change** - dropping
  `internal/i18n/locales/<code>.json` in place is the entire task; the switcher, the
  fallback dropdown and the public API payload all read `SupportedLocales()`. See
  `docs/ARCHITECTURE.md` §23.

### Fixed
- Paid (Stripe) bookings always sent English email regardless of the language the booker
  used, because the confirmation query did not select the stored attendee locale.
- **Required checkboxes were not enforced.** A custom question of type `checkbox` marked
  required could be submitted unticked, on both the booking page and the embed widget.
  Now enforced client- and server-side, and the stored answer is canonicalised to
  `yes`/`no` instead of varying by surface.
- The public event-type endpoint returned language-dependent content without a `Vary`
  header, so a shared cache could serve one visitor's language to another.

### Notes
- **Non-English translations are LLM drafts without native review.** Structure is
  verified in CI (key parity, printf-verb parity, and a CLDR cross-check of the date
  tables against `Intl`); wording is not. Corrections via PR are welcome.
- The **built-in video room and the admin UI remain English-only.**

## [0.2.3] - 2026-08-18

### Security
- Bumped the Go toolchain from 1.26.5 to 1.26.6, closing 8 known stdlib CVEs
  (`net/http`, `encoding/xml`, `encoding/asn1`, `golang.org/x/net/idna`) that were
  reachable from Calnode's own code paths (CalDAV free/busy parsing, DB schema
  version checks, Zoom/Google HTTP clients).
- Bumped `golang.org/x/image` to v0.45.0, closing a VP8L (WebP) decode
  memory-exhaustion CVE (GO-2026-6222) reachable through the branding logo/banner
  upload endpoints, which accept WebP images.

### Added
- **Banner option on the Branding settings page.** Same upload/crop/opacity flow
  as the logo, shown full width below the logo (matching the email content
  container and the public booking form's width) on the booking page, manage
  page, and confirmation emails. Hidden entirely when not set; independent of the
  logo (either, both, or neither can be shown).
- A small link to the GitHub releases page in the admin sidebar footer, so
  self-hosted operators always have an easy way to check what version they're
  running against. The released Docker image now stamps its actual version at
  build time (`-ldflags -X buildinfo.Version=...`), which it previously didn't -
  every image, including past tagged releases, reported "dev".

## [0.2.2] - 2026-08-12

### Security
- **Fixed a LiveKit host-control leak.** For a booking held on a host's connected Google or
  Microsoft calendar, the calendar event added the attendee as a guest — and the provider then
  sent its own native invite email using that event's Location, which was the host's
  *privileged* join link. An attendee opening that invite (not Calnode's own confirmation email,
  which was never affected) got instant host controls in the room. CalDAV bookings were not
  exposed (its ICS never listed the attendee as a scheduling participant, so no native invite
  was ever sent). If you've run LiveKit bookings with a Google- or Microsoft-connected host
  before this release, treat any prior host links as having been shared more widely than
  intended.

### Fixed
- The SMTP mailer had no timeout past the initial connection — a stalled or misconfigured
  server (e.g. a port/TLS-mode mismatch) could hang a send indefinitely, surfacing in the admin
  UI as "Send test email" stuck on **Sending…** forever with no error. Now bounded to 30s (or
  the caller's own deadline, if shorter).
- `Settings → Google OAuth` now warns when the page is being viewed at a different domain than
  the server's configured `BASE_URL` — the usual cause of `redirect_uri_mismatch` after moving
  to a custom domain without updating `BASE_URL` to match.

### Added
- **Storage setup instructions.** `Settings → Storage` had a status badge but no real
  instructions for configuring the recording/backups bucket; now shows a full numbered guide
  (provider suggestions, exact env vars, including `LITESTREAM_ENDPOINT`/`REGION` which weren't
  documented anywhere before). `.env.example` documents the full `LITESTREAM_*` set for the
  first time, and the previously-undocumented `MICROSOFT_CLIENT_ID`/`SECRET`/`TENANT` set.
- `Settings → Video` now explains when meeting recordings need the storage bucket set up, with
  a link straight to `Settings → Storage`.
- The Recordings page's "no notes yet" message now says precisely which of the notetaker's three
  requirements (recording on, a Deepgram key, an LLM configured) is missing, instead of a
  generic message that only ever mentioned the first.

[0.2.2]: https://github.com/Calnode/calnode/releases/tag/v0.2.2

## [0.2.1] - 2026-08-12

Compliance and admin-UX polish.

### Added
- **AI-disclosure notice** on the booking-assistant chat panel ("Book by chat"), pinned above
  the conversation and visible before the first message, satisfying the EU AI Act's Article
  50(1) requirement that a person be told they're talking to an AI. Shown on both surfaces
  the assistant appears on: the hosted booking page and the embeddable widget.
- **Google and Microsoft now show up on the Calendar page even when unconfigured.** Previously
  an instance with no OAuth credentials for a provider simply omitted it from "Connect a
  calendar," with no indication it was ever an option. Each now renders a clearly-labelled
  "Not set up on this instance" row with a next step — a link to Settings → Google OAuth, or
  to the Microsoft setup docs.

[0.2.1]: https://github.com/Calnode/calnode/releases/tag/v0.2.1

## [0.2.0] - 2026-07-24

Adds per-account calendar selection and a set of admin-UX refinements from early user feedback.

### Added
- **Per-account sub-calendar selection.** Each connected account (Google, Microsoft 365, CalDAV)
  can expose several calendars; a per-connection **Manage calendars** picker chooses which are
  checked for conflicts, and free/busy honours the selection. Accounts connected before upgrading
  keep their existing behaviour (their bound calendar stays checked).
- **Out-of-office date ranges** in availability — block a multi-day span in one step.
- **Event-type archiving** with an Active / Archived filter, replacing outright deletion for
  event types you want to keep but hide.
- **Upcoming / Past filter** for bookings, keyed on the booking end time.
- Users can edit their own display name from the profile page.
- Calendar connections whose OAuth grant has been revoked or expired are now flagged
  **"Reconnect needed"** instead of surfacing a generic provider error.

### Changed
- Simplified the favicon to the plain logomark (dropping the rounded-square badge), matching
  the sign-in and invite marks.

### Fixed
- Corrected the Google OAuth redirect path in `.env.example`.

[Unreleased]: https://github.com/Calnode/calnode/compare/v0.2.2...HEAD
[0.2.0]: https://github.com/Calnode/calnode/releases/tag/v0.2.0

## [0.1.0] - 2026-07-23

First tagged, pinnable release. Calnode had already been running in production before
this tag — `0.1.0` marks the start of versioned releases and published, immutable
image tags (previously only `:latest` and commit SHAs existed).

Highlights of what ships in `0.1.0` (see the [README](README.md) for the full list):

- Event types, DST-correct availability, team routing (fixed / round-robin / collective / priority)
- Google Calendar, Microsoft 365 / Outlook, and CalDAV (iCloud / Fastmail / Nextcloud) — native free/busy + event write-back
- Sign in with Google / Microsoft, email + password, or passwordless magic-link
- REST API (88 endpoints) + API keys, HMAC-signed webhooks configured via API
- Native **MCP server** compiled into the binary (stdio + Streamable HTTP; OAuth 2.1)
- **Conversational booking** ("Book by chat"), BYO-LLM, off by default
- **Paid bookings** via Stripe Checkout (pay-then-book, auto-refund on cancel)
- **Zoom** (per-host OAuth) and **built-in video meetings (LiveKit)** — in-browser rooms, host controls, recording to your Litestream backup bucket, recording consent, and an AI notetaker (Deepgram transcript → LLM notes), consumable via MCP tools + webhooks
- Embeddable Shadow-DOM booking widget
- Envelope encryption at rest; SQLite WAL + optional Litestream point-in-time backup
- Multi-arch image (`linux/amd64` + `linux/arm64`)

[0.1.0]: https://github.com/Calnode/calnode/releases/tag/v0.1.0
