package worker

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/calnode/calnode/internal/branding"
	"github.com/calnode/calnode/internal/crashreport"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/i18n"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/netutil"
	"github.com/calnode/calnode/internal/webhook"
)

// webhookDeliveryRetention is how long a finished webhook delivery is kept before the
// purge sweeps it. Long enough to still be useful when someone investigates a failure
// days later, short enough that the table cannot grow without bound. The deliveries UI
// only ever shows the 50 most recent, so this is not what limits what anyone can see.
const webhookDeliveryRetention = 30 * 24 * time.Hour

// TenantDeps is everything processing a job needs that differs per workspace: the
// bound database handle, and the two services built from that workspace's own
// server_settings row.
//
// ⛔ It exists because the claim loop and the work are on opposite sides of the
// tenancy boundary. Claiming has to see every workspace's jobs — the queue is one
// queue, ordered by run_at globally — so it runs on the PLATFORM handle. Doing the
// work has to see exactly one workspace, so it runs on ForWorkspace(job's id) with
// that workspace's mailer and webhook secret. Running the work on the platform
// handle would read across tenants; running the claim on a bound handle would claim
// only one tenant's jobs and starve the rest.
type TenantDeps struct {
	DB      *db.DB
	Mailer  mailer.Mailer
	Webhook *webhook.Service
	// PublicURL resolves the workspace's booker-facing base URL, which reminder
	// emails load their branding images from. A func rather than a value so the
	// lookup runs only for a job that sends email. Nil falls back to WithPublicURL.
	PublicURL func(context.Context) string
}

// Worker polls the jobs table and processes pending jobs (webhooks, reminders).
type Worker struct {
	// db is the PLATFORM handle: the claim loop, the reaper and the housekeeping
	// sweeps all run across every workspace through it.
	db         *db.DB
	svc        *webhook.Service
	mailer     mailer.Mailer
	logger     *slog.Logger
	httpClient *http.Client
	publicURL  string                                                 // single-tenant booker-facing base URL; see WithPublicURL
	handlers   map[string]func(context.Context, string, string) error // custom job types; (workspaceID, payload)
	tenant     func(workspaceID string) TenantDeps
	// httpsOnlyRedirects refuses webhook redirects to anything but https; see
	// WithHTTPSOnlyRedirects.
	httpsOnlyRedirects bool
	// refundSweep turns the refund backstop's report into queued refunds; see
	// WithRefundSweep. Off, the default, it only reports.
	refundSweep bool
	// refundReported holds the bookings the report-only sweep logged and that were
	// still due on its last pass, so each is logged once rather than on every poll.
	// Each pass replaces it with that pass's due set, so it never outgrows the 7-day
	// window.
	refundReported map[string]bool
	done           chan struct{}
}

// RegisterHandler registers a processor for a custom job type whose logic lives outside this
// package (e.g. the notetaker jobs in the handler package, which need LLM/S3/encKey). Call before
// Run; processJob falls back to these for any type it doesn't handle natively.
//
// The handler receives the claimed job's workspace id as well as its payload, so
// it can bind its own database handle and per-tenant clients. In single-tenant mode
// the id is "default".
func (w *Worker) RegisterHandler(typ string, fn func(ctx context.Context, workspaceID, payload string) error) {
	w.handlers[typ] = fn
}

// WithHTTPClient overrides the default SSRF-safe HTTP client. Intended for testing only.
func WithHTTPClient(c *http.Client) func(*Worker) {
	return func(w *Worker) { w.httpClient = c }
}

// WithMailer configures the mailer used to send reminder emails. In multi-tenant
// mode it is only the fallback: WithTenantResolver's mailer wins.
func WithMailer(m mailer.Mailer) func(*Worker) {
	return func(w *Worker) { w.mailer = m }
}

// WithPublicURL sets the booker-facing base URL used to turn stored relative
// branding image paths into absolute URLs in reminder emails (upstream a2bdcf1).
// server.New passes what handler.publicURL() resolves single-tenant
// (PUBLIC_BASE_URL, falling back to BASE_URL). Multi-tenant, each workspace has
// its own public host, so TenantDeps.PublicURL wins.
func WithPublicURL(url string) func(*Worker) {
	return func(w *Worker) { w.publicURL = url }
}

// WithTenantResolver supplies the per-workspace dependencies a claimed job is
// processed with. Unset — single-tenant mode — every job is processed with the one
// handle and the one mailer the Worker was built with, exactly as before.
func WithTenantResolver(fn func(workspaceID string) TenantDeps) func(*Worker) {
	return func(w *Worker) { w.tenant = fn }
}

// WithHTTPSOnlyRedirects makes webhook deliveries follow a redirect only to an https
// URL. The server sets it from MULTI_TENANT, where a webhook URL must be https, so the
// rule holds for every hop and not just the configured URL. Off (the default) keeps
// following redirects as net/http does, http included.
func WithHTTPSOnlyRedirects(on bool) func(*Worker) {
	return func(w *Worker) { w.httpsOnlyRedirects = on }
}

// HTTPSOnlyRedirects reports whether WithHTTPSOnlyRedirects is on.
func (w *Worker) HTTPSOnlyRedirects() bool { return w.httpsOnlyRedirects }

// WithRefundSweep lets the refund backstop in Poll queue stripe.refund jobs. The
// server sets it from REFUND_SWEEP_ENABLED. Off, the default, the backstop only
// logs the bookings it would refund, so a person reviews that list before any
// money moves; refunds queued by the cancel path are not affected either way.
func WithRefundSweep(on bool) func(*Worker) {
	return func(w *Worker) { w.refundSweep = on }
}

// RefundSweep reports whether WithRefundSweep is on.
func (w *Worker) RefundSweep() bool { return w.refundSweep }

func New(db *db.DB, svc *webhook.Service, logger *slog.Logger, opts ...func(*Worker)) *Worker {
	w := &Worker{
		db:             db,
		svc:            svc,
		mailer:         &mailer.Noop{},
		logger:         logger,
		handlers:       map[string]func(context.Context, string, string) error{},
		refundReported: map[string]bool{},
		httpClient: &http.Client{
			Timeout:   10 * time.Second,
			Transport: netutil.SafeTransport(logger, "worker: webhook SSRF block"),
		},
		done: make(chan struct{}),
	}
	for _, o := range opts {
		o(w)
	}
	// Fork-only: a 307 or 308 resends the POST body, so with WithHTTPSOnlyRedirects the
	// https rule applies to every hop. The client is copied so a caller's own
	// (WithHTTPClient) is not changed.
	if w.httpsOnlyRedirects {
		c := *w.httpClient
		c.CheckRedirect = httpsOnlyRedirects(c.CheckRedirect)
		w.httpClient = &c
	}
	return w
}

// errInsecureRedirect is returned when a delivery under WithHTTPSOnlyRedirects is
// redirected to a URL that is not https; the delivery is then retried like any transport failure.
var errInsecureRedirect = errors.New("worker: webhook redirected to a non-https URL")

// httpsOnlyRedirects refuses a redirect to anything but https, then applies next, or
// net/http's default limit of 10 redirects when next is nil.
func httpsOnlyRedirects(next func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errInsecureRedirect
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
}

// Run polls for pending jobs every 5 seconds until ctx is cancelled.
// When ctx is cancelled the current Poll cycle (if any) runs to completion
// before Run returns, so in-progress jobs are not abandoned mid-delivery.
// Call Wait to block until Run has exited.
func (w *Worker) Run(ctx context.Context) {
	defer close(w.done)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Poll uses a background context so that a shutdown signal does not
			// cancel an in-progress webhook delivery or reminder email mid-flight.
			w.Poll(context.Background())
		}
	}
}

// Wait blocks until Run has returned. It returns immediately if Run was never
// started or has already exited.
func (w *Worker) Wait() {
	<-w.done
}

// Poll processes one batch of pending jobs. Exported for testing.
func (w *Worker) Poll(ctx context.Context) {
	now := time.Now().UTC().Format(time.RFC3339)

	// Purge expired manage tokens and sessions to keep tables small.
	if _, err := w.db.ExecContext(ctx,
		`DELETE FROM booking_manage_tokens WHERE expires_at < ?`, now); err != nil {
		w.logger.Error("worker: purge expired tokens", "error", err)
	}
	if _, err := w.db.ExecContext(ctx,
		`DELETE FROM sessions WHERE expires_at < ?`, now); err != nil {
		w.logger.Error("worker: purge expired sessions", "error", err)
	}
	// Magic-link tokens are single-use + short-lived; sweep expired/consumed ones.
	if _, err := w.db.ExecContext(ctx,
		`DELETE FROM magic_link_tokens WHERE expires_at < ? OR used_at IS NOT NULL`, now); err != nil {
		w.logger.Error("worker: purge magic link tokens", "error", err)
	}
	// SSO hand-off nonces exist only to refuse a replay inside the token's own validity
	// window (at most ~60s), so a row past its expires_at can never reject anything and
	// is pure growth. Nothing reads them back except the INSERT that claims one.
	if _, err := w.db.ExecContext(ctx,
		`DELETE FROM sso_nonces WHERE expires_at < ?`, now); err != nil {
		w.logger.Error("worker: purge sso nonces", "error", err)
	}
	// Idempotency keys are only useful for the retry window of the original
	// request; purge them 24h after creation so the table stays small.
	idemCutoff := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	if _, err := w.db.ExecContext(ctx,
		`DELETE FROM idempotency_keys WHERE created_at < ?`, idemCutoff); err != nil {
		w.logger.Error("worker: purge idempotency keys", "error", err)
	}
	// Expired MCP OAuth authorization codes are single-use and short-lived; sweep the
	// abandoned ones so the table doesn't accumulate dead rows.
	if _, err := w.db.ExecContext(ctx,
		`DELETE FROM oauth_auth_codes WHERE expires_at < ?`, now); err != nil {
		w.logger.Error("worker: purge oauth auth codes", "error", err)
	}
	// Webhook deliveries are a log: the UI shows the 50 most recent and nothing reads
	// them back for state. Nothing purged them, so on a busy instance they accumulated
	// for its entire life, inside the SQLite file Litestream replicates offsite.
	//
	// Only terminal rows are swept, and only ones with a recorded attempt time. A
	// pending delivery still has a jobs row pointing at it by id, and deleting one out
	// from under its job would turn a deliverable webhook into a permanent failure.
	// Reaching 'success' or 'failed' means the job already ran to completion.
	deliveryCutoff := time.Now().UTC().Add(-webhookDeliveryRetention).Format(time.RFC3339)
	if _, err := w.db.ExecContext(ctx,
		`DELETE FROM webhook_deliveries
		 WHERE status IN ('success', 'failed')
		   AND last_attempted_at IS NOT NULL
		   AND last_attempted_at < ?`, deliveryCutoff); err != nil {
		w.logger.Error("worker: purge webhook deliveries", "error", err)
	}
	// Purge terminal jobs older than 30 days. Every booking creates webhook +
	// reminder rows; without this the table (and its Litestream-replicated copy)
	// grows for the life of the instance. finished_at is set on every
	// done/failed transition below, so only completed work is swept. A failed
	// stripe.refund job is kept: it is the record of a refund an operator still has to
	// settle, and without it the refund backstop below could queue the booking again.
	jobCutoff := time.Now().UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	if _, err := w.db.ExecContext(ctx,
		`DELETE FROM jobs WHERE status IN ('done', 'failed') AND finished_at IS NOT NULL AND finished_at < ?
		   AND NOT (type = 'stripe.refund' AND status = 'failed')`, jobCutoff); err != nil {
		w.logger.Error("worker: purge old jobs", "error", err)
	}
	// Backstop for the Stripe checkout.session.expired webhook: release any payment hold
	// still pending well past the 31-min checkout window, freeing the slot. The webhook
	// normally does this promptly; this catches missed/late deliveries.
	holdCutoff := time.Now().UTC().Add(-45 * time.Minute).Format(time.RFC3339)
	if _, err := w.db.ExecContext(ctx,
		`UPDATE bookings SET status = 'cancelled', cancellation_reason = 'payment not completed'
		 WHERE status = 'confirmed' AND payment_status = 'pending' AND created_at < ?`, holdCutoff); err != nil {
		w.logger.Error("worker: release expired payment holds", "error", err)
	}

	// Backstop for refunds of cancelled, paid bookings. The cancel path queues the
	// stripe.refund job in the transaction that claims the refund
	// (handler.refundBookingPayment); this catches a booking that was cancelled, or
	// whose late payment was recorded, with no job queued (the queue write failed, or
	// the process stopped in between). Only bookings changed in the last 7 days are
	// looked at. See sweepRefunds for the report-only default.
	w.sweepRefunds(ctx)

	// Reaper: handle running jobs whose lock has expired (process crashed mid-job).
	// Jobs with retries remaining are reset to pending with a 1-minute delay so
	// they do not immediately re-enter this Poll cycle. Jobs that have already
	// exhausted max_attempts are marked failed directly.
	reaperRunAt := time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	if _, err := w.db.ExecContext(ctx, `
		UPDATE jobs SET status = 'pending', run_at = ?, last_error = 'recovered after crash'
		WHERE status = 'running' AND locked_until < ? AND attempts < max_attempts`,
		reaperRunAt, now); err != nil {
		w.logger.Error("worker: reaper: reset", "error", err)
	}
	if _, err := w.db.ExecContext(ctx, `
		UPDATE jobs SET status = 'failed', last_error = 'max attempts exceeded after crash', finished_at = ?
		WHERE status = 'running' AND locked_until < ? AND attempts >= max_attempts`, now, now); err != nil {
		w.logger.Error("worker: reaper: fail exhausted", "error", err)
	}

	// ⛔ No workspace predicate, deliberately. This is ONE queue ordered by run_at
	// across every tenant, which is why it runs on the platform handle and why
	// migration 00060 keeps a workspace-free idx_jobs_pending_global alongside the
	// workspace-leading one. A bound handle here would serve one tenant and starve
	// the rest.
	rows, err := w.db.QueryContext(ctx, `
		SELECT id, workspace_id, type, payload
		FROM jobs
		WHERE status = 'pending' AND run_at <= ?
		ORDER BY run_at ASC, id ASC
		LIMIT 10`, now)
	if err != nil {
		w.logger.Error("worker: poll", "error", err)
		return
	}

	type job struct {
		id, workspaceID, typ, payload string
		attempts, maxAttempts         int
	}
	var jobs []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.id, &j.workspaceID, &j.typ, &j.payload); err != nil {
			w.logger.Error("worker: scan job", "error", err)
			continue
		}
		jobs = append(jobs, j)
	}
	rows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error

	for _, j := range jobs {
		lockedUntil := time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339)
		// The counters come back from the claim, not from the batch read above: the job can
		// have failed and been queued again with fresh attempts since then.
		err := w.db.QueryRowContext(ctx,
			`UPDATE jobs SET status = 'running', attempts = attempts + 1, locked_until = ?
			 WHERE id = ? AND status = 'pending'
			 RETURNING attempts, max_attempts`,
			lockedUntil, j.id).Scan(&j.attempts, &j.maxAttempts)
		if errors.Is(err, sql.ErrNoRows) {
			continue // claimed by another worker
		}
		if err != nil {
			w.logger.Error("worker: claim job", "error", err, "job_id", j.id)
			continue
		}

		if err := w.processJob(ctx, j.workspaceID, j.typ, j.payload); err != nil {
			if d, ok := waits(err); ok {
				// Nothing failed: the job goes back with all its attempts. Conditional on this
				// claim, as below.
				w.logger.Info("worker: job waits", "reason", err, "job_id", j.id, "type", j.typ, "workspace", j.workspaceID)
				if _, uerr := w.db.ExecContext(ctx,
					`UPDATE jobs SET status = 'pending', attempts = 0, last_error = ?, run_at = ?
					 WHERE id = ? AND status = 'running' AND locked_until = ?`,
					err.Error(), time.Now().UTC().Add(d).Format(time.RFC3339), j.id, lockedUntil); uerr != nil {
					w.logger.Error("worker: put waiting job back", "error", uerr, "job_id", j.id)
				}
				continue
			}
			w.logger.Error("worker: process job", "error", err, "job_id", j.id, "type", j.typ, "workspace", j.workspaceID)
			finishedAt := time.Now().UTC().Format(time.RFC3339Nano)
			// Both updates name the claim (still running, same locked_until): if the lock
			// expired mid-job, the row may be waiting again with fresh attempts, or be another
			// worker's, and this late failure is not that attempt's. locked_until is the claim's
			// name because only an expired claim is ever taken over, so the next one's is later;
			// the attempt number can repeat, since a retry by hand starts it again.
			if j.attempts >= j.maxAttempts || permanent(err) {
				if _, uerr := w.db.ExecContext(ctx,
					`UPDATE jobs SET status = 'failed', last_error = ?, finished_at = ?
					 WHERE id = ? AND status = 'running' AND locked_until = ?`,
					err.Error(), finishedAt, j.id, lockedUntil); uerr != nil {
					w.logger.Error("worker: mark job failed", "error", uerr, "job_id", j.id)
				}
				if j.typ == "webhook.deliver" {
					w.markDeliveryFailed(ctx, j.workspaceID, j.payload)
				}
			} else {
				runAt := time.Now().UTC().Add(backoff(j.attempts)).Format(time.RFC3339)
				if _, uerr := w.db.ExecContext(ctx,
					`UPDATE jobs SET status = 'pending', last_error = ?, run_at = ?
					 WHERE id = ? AND status = 'running' AND locked_until = ?`,
					err.Error(), runAt, j.id, lockedUntil); uerr != nil {
					w.logger.Error("worker: requeue job", "error", uerr, "job_id", j.id)
				}
			}
		} else {
			// Conditional on this claim, as above: if the lock expired mid-job, the reaper
			// may have reset this row to pending and another pass may already own
			// the retry — a stale completion must not overwrite that state.
			res, uerr := w.db.ExecContext(ctx,
				`UPDATE jobs SET status = 'done', finished_at = ?
				 WHERE id = ? AND status = 'running' AND locked_until = ?`,
				time.Now().UTC().Format(time.RFC3339Nano), j.id, lockedUntil)
			if uerr != nil {
				w.logger.Error("worker: mark job done", "error", uerr, "job_id", j.id)
			} else if n, _ := res.RowsAffected(); n == 0 {
				w.logger.Error("worker: job left this claim mid-process", "job_id", j.id)
			}
		}
	}
}

// refundDueWhere is the backstop's predicate: a cancelled booking still paid or
// refunding, with a payment intent, changed since the first argument (twice), and
// with no stripe.refund job under the id the handler uses. It matches the partial
// index idx_bookings_refund_due (migration 00079).
//
// ⛔ Never a payment recorded as returned outside Stripe: a workspace restored from an export
// made before the record owes it again, and the money would go back twice.
const refundDueWhere = `b.status = 'cancelled' AND b.payment_status IN ('paid', 'refunding')
		  AND COALESCE(b.stripe_payment_intent_id, '') <> ''
		  AND (b.updated_at > ? OR b.created_at > ?)
		  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.id = 'stripe.refund:' || b.id)
		  AND NOT EXISTS (SELECT 1 FROM refunds_returned_outside r
		                  WHERE r.stripe_payment_intent_id = b.stripe_payment_intent_id)`

// sweepRefunds runs the refund backstop.
//
// ⛔ REPORT-ONLY UNLESS WithRefundSweep IS ON. Off (REFUND_SWEEP_ENABLED unset, the
// default), it queues nothing: each due booking is logged at warn, once while it stays
// due, as "worker: refund due (report only)" with its id, workspace, amount, currency
// and last change time, and nothing about the booker. On, it queues one stripe.refund job
// per due booking, a minute out (as the handler does, so it never overlaps an inline
// refund still claiming), under the handler's job id, so ON CONFLICT DO NOTHING leaves
// a booking one refund job, and one that ran out of attempts stays failed.
func (w *Worker) sweepRefunds(ctx context.Context) {
	since := time.Now().UTC().Add(-7 * 24 * time.Hour).Format(time.RFC3339)
	if w.refundSweep {
		runAt := time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
		if _, err := w.db.ExecContext(ctx, `
		INSERT INTO jobs (id, workspace_id, type, payload, run_at, status, attempts, max_attempts)
		SELECT 'stripe.refund:' || b.id, b.workspace_id, 'stripe.refund',
		       '{"booking_id":"' || b.id || '"}', ?, 'pending', 0, 10
		FROM bookings b
		WHERE `+refundDueWhere+`
		ON CONFLICT DO NOTHING`, runAt, since, since); err != nil {
			w.logger.Error("worker: queue missed refunds", "error", err)
		}
		return
	}
	rows, err := w.db.QueryContext(ctx, `
		SELECT b.id, b.workspace_id, b.amount_paid_cents, COALESCE(b.amount_paid_currency, ''), b.updated_at
		FROM bookings b
		WHERE `+refundDueWhere+`
		ORDER BY b.updated_at, b.id`, since, since)
	if err != nil {
		w.logger.Error("worker: report missed refunds", "error", err)
		return
	}
	defer rows.Close() //nolint:errcheck
	due := map[string]bool{}
	for rows.Next() {
		var id, workspace, currency, changed string
		var amount int64
		if err := rows.Scan(&id, &workspace, &amount, &currency, &changed); err != nil {
			w.logger.Error("worker: report missed refunds: scan", "error", err)
			return
		}
		due[id] = true
		if w.refundReported[id] {
			continue
		}
		w.logger.Warn("worker: refund due (report only)", "booking_id", id, "workspace", workspace,
			"amount_paid_cents", amount, "currency", currency, "updated_at", changed)
	}
	if err := rows.Err(); err != nil {
		w.logger.Error("worker: report missed refunds: rows", "error", err)
		return
	}
	// A booking that left the due set (refunded, queued, or older than 7 days) is
	// dropped here, and logged again if it is ever due again.
	w.refundReported = due
}

// waits reports whether a handler's error says "not yet": the job did its part and has to
// look again after the returned time, however often that takes. A handler says so with an
// error that has a RetryIn method.
func waits(err error) (time.Duration, bool) {
	var w interface{ RetryIn() time.Duration }
	if errors.As(err, &w) {
		return w.RetryIn(), true
	}
	return 0, false
}

// permanent reports whether a handler's error says that no further attempt can help, with
// an error that has a Permanent method. The job is failed at once.
func permanent(err error) bool {
	var p interface{ Permanent() bool }
	return errors.As(err, &p) && p.Permanent()
}

func backoff(attempt int) time.Duration {
	if attempt == 1 {
		return 60 * time.Second
	}
	return 5 * time.Minute
}

// depsFor returns the dependencies a job of workspaceID is processed with. Without
// a resolver — single-tenant mode — it is the Worker's own handle and mailer, so
// nothing changes.
func (w *Worker) depsFor(workspaceID string) TenantDeps {
	if w.tenant == nil {
		return TenantDeps{DB: w.db, Mailer: w.mailer, Webhook: w.svc}
	}
	d := w.tenant(workspaceID)
	if d.DB == nil {
		d.DB = w.db
	}
	if d.Mailer == nil {
		d.Mailer = w.mailer
	}
	if d.Webhook == nil {
		d.Webhook = w.svc
	}
	return d
}

// processJob runs one job. A panic in it is recovered, sent to crash reporting
// (internal/crashreport, a no-op unless SENTRY_DSN is set) and returned as the
// job's error, so the job takes the normal retry and max-attempts path. Before
// this, a panic here took the whole process down and the reaper retried the job
// after the restart, so one bad payload could crash-loop the pod until its
// attempts ran out.
func (w *Worker) processJob(ctx context.Context, workspaceID, typ, payload string) (err error) {
	defer func() {
		if v := recover(); v != nil {
			w.logger.Error("worker: job panic recovered", "type", typ, "workspace", workspaceID,
				"panic", fmt.Sprintf("%v", v), "stack", string(debug.Stack()))
			crashreport.Recovered(v, map[string]string{"job_type": typ, "workspace": workspaceID})
			err = crashreport.AsError(v)
		}
	}()
	if fn, ok := w.handlers[typ]; ok {
		return fn(ctx, workspaceID, payload)
	}
	deps := w.depsFor(workspaceID)
	switch typ {
	case "webhook.deliver":
		return w.deliverWebhook(ctx, deps, payload)
	case "reminder.send":
		return w.sendReminder(ctx, deps, payload)
	default:
		return fmt.Errorf("worker: unknown job type %q", typ)
	}
}

// reminderNow is a variable so that a test can stand at the exact start of a meeting.
var reminderNow = time.Now

func (w *Worker) sendReminder(ctx context.Context, deps TenantDeps, payload string) error {
	var p struct {
		BookingID   string `json:"booking_id"`
		HoursBefore int    `json:"hours_before"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return fmt.Errorf("worker: reminder: parse payload: %w", err)
	}

	// One query: join bookings → event_types, and users on the booking's own host.
	// The host is bookings.host_id (the primary host), not event_types.user_id: on a
	// round-robin or multi-host event type the owner may not be attending at all.
	// Also load that host's notify_reminder pref and the msg_reminder custom note.
	// Skip if booking is deleted, no longer confirmed or not paid yet.
	var d mailer.BookingData
	d.BookingID = p.BookingID
	var startAt, endAt, status, paymentStatus string
	var locVal, msgReminder, subjReminder sql.NullString
	var notifyReminder int
	// hostID and createdAt are for the booking.reminder webhook below, not the email:
	// Enqueue selects a subscriber's webhooks by the BOOKING's host, which is not
	// necessarily the event type's owner (a rotation or a reassignment moves it).
	var hostID, createdAt string
	// deps.DB, not w.db: the reminder job runs bound to its own workspace (B5), and
	// this read plus the booking.reminder Enqueue below must both stay inside it.
	err := deps.DB.QueryRowContext(ctx, `
		SELECT b.status, b.payment_status, b.start_at, b.end_at, b.location_value, b.host_id, b.created_at,
		       et.name, et.slug, et.msg_reminder, et.subj_reminder,
		       u.name, u.email, COALESCE(u.notify_reminder, 1)
		FROM bookings b
		JOIN event_types et ON et.id = b.event_type_id
		JOIN users u ON u.id = b.host_id
		WHERE b.id = ?`, p.BookingID).
		Scan(&status, &paymentStatus, &startAt, &endAt, &locVal, &hostID, &createdAt,
			&d.EventTypeName, &d.EventTypeSlug, &msgReminder, &subjReminder,
			&d.HostName, &d.HostEmail, &notifyReminder)
	if err == sql.ErrNoRows {
		return nil // booking deleted; skip silently
	}
	if err != nil {
		return fmt.Errorf("worker: reminder: load booking: %w", err)
	}
	if status != "confirmed" {
		return nil // cancelled or otherwise; skip silently
	}
	if paymentStatus == "pending" {
		return nil // nobody has been told of it yet; the payment queues its reminders
	}
	if notifyReminder == 0 {
		return nil // host has disabled reminder emails
	}

	var parseErr error
	if d.StartAt, parseErr = time.Parse(time.RFC3339Nano, startAt); parseErr != nil {
		return fmt.Errorf("worker: reminder: parse start_at %q: %w", startAt, parseErr)
	}
	if !reminderNow().Before(d.StartAt) {
		return nil // too late, after an outage or retries: the meeting has started
	}
	if d.EndAt, parseErr = time.Parse(time.RFC3339Nano, endAt); parseErr != nil {
		return fmt.Errorf("worker: reminder: parse end_at %q: %w", endAt, parseErr)
	}
	if locVal.Valid {
		d.LocationValue = locVal.String
	}
	if msgReminder.Valid {
		d.CustomNote = msgReminder.String
	}
	if subjReminder.Valid {
		d.SubjectOverride = subjReminder.String
	}

	// Load organizer attendee.
	var locale string
	orgErr := deps.DB.QueryRowContext(ctx, `
		SELECT name, email, iana_timezone, locale
		FROM booking_attendees WHERE booking_id = ? AND is_organizer = 1`, p.BookingID).
		Scan(&d.OrganizerName, &d.OrganizerEmail, &d.OrganizerTimezone, &locale)
	if orgErr == sql.ErrNoRows {
		return nil // no organizer attendee (data integrity gap); skip silently
	}
	if orgErr != nil {
		return fmt.Errorf("worker: reminder: load organizer: %w", orgErr)
	}
	d.Locale = i18n.Get(locale)

	// Brand the reminder email with the workspace's wordmark, logo and banner. This used
	// to read business_name and logo_url straight from server_settings, which skipped
	// the relative-to-absolute step the handler's applyBranding performs and never
	// loaded the banner, so mail clients showed a broken <img src="/branding/logo?...">
	// (upstream #167). internal/branding is now the one place that does this, on the
	// job's bound handle and with the job's workspace host.
	baseURL := w.publicURL
	if deps.PublicURL != nil {
		baseURL = deps.PublicURL(ctx)
	}
	branding.Load(ctx, deps.DB).ApplyTo(&d, baseURL)

	if err := mailer.SendReminder(ctx, deps.Mailer, d); err != nil {
		return fmt.Errorf("worker: reminder: send: %w", err)
	}

	// booking.reminder fires AFTER the email and only on success, because the event means
	// "this booking's attendee has been reminded". Emitting it beside a failed send would
	// tell a subscriber something untrue, and the job retries, which would then deliver it
	// twice for one reminder.
	//
	// Conversely, an enqueue failure here must NOT fail the job: the email has already
	// gone, and a retry would send a second one. Logged and dropped, the same trade every
	// other webhook enqueue in the tree makes after a committed side effect.
	//
	// The early returns above are all "no reminder happened" (booking deleted, no longer
	// confirmed, host has reminder emails off, meeting already started), so none of them
	// fires this either.
	// deps.Webhook, not w.svc: the subscriber lookup and the delivery row it writes
	// are this workspace's, and the secret it will be signed with is this
	// workspace's too (B5, deliverable 2).
	if deps.Webhook != nil {
		if err := deps.Webhook.Enqueue(ctx, "booking.reminder", webhook.BookingPayload{
			ID:            p.BookingID,
			EventTypeSlug: d.EventTypeSlug,
			HostID:        hostID,
			StartAt:       d.StartAt.UTC().Format(time.RFC3339),
			EndAt:         d.EndAt.UTC().Format(time.RFC3339),
			Status:        status,
			LocationValue: d.LocationValue,
			CreatedAt:     createdAt,
			HoursBefore:   p.HoursBefore,
		}); err != nil {
			w.logger.Error("worker: reminder: enqueue booking.reminder webhook",
				"error", err, "booking_id", p.BookingID)
		}
	}
	return nil
}

func (w *Worker) deliverWebhook(ctx context.Context, deps TenantDeps, jobPayload string) error {
	var p struct {
		WebhookDeliveryID string `json:"webhook_delivery_id"`
	}
	if err := json.Unmarshal([]byte(jobPayload), &p); err != nil {
		return fmt.Errorf("worker: parse job payload: %w", err)
	}

	var (
		deliveryPayload string
		event           string
		webhookURL      string
		secretEnc       string
	)
	err := deps.DB.QueryRowContext(ctx, `
		SELECT d.payload, d.event, wh.url, wh.secret_enc
		FROM webhook_deliveries d
		JOIN webhooks wh ON wh.id = d.webhook_id
		WHERE d.id = ?`, p.WebhookDeliveryID).
		Scan(&deliveryPayload, &event, &webhookURL, &secretEnc)
	if err == sql.ErrNoRows {
		return nil // delivery or webhook deleted; skip silently
	}
	if err != nil {
		return fmt.Errorf("worker: fetch delivery: %w", err)
	}

	secret, err := deps.Webhook.DecryptSecret(secretEnc)
	if err != nil {
		return fmt.Errorf("worker: decrypt secret: %w", err)
	}

	payloadBytes := []byte(deliveryPayload)
	sig := webhook.Sign(secret, payloadBytes)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL,
		bytes.NewReader(payloadBytes))
	if err != nil {
		return fmt.Errorf("worker: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Calnode-Signature", sig)
	req.Header.Set("X-Calnode-Event", event)
	req.Header.Set("X-Calnode-Delivery", p.WebhookDeliveryID)

	resp, err := w.httpClient.Do(req)
	now := time.Now().UTC().Format(time.RFC3339)
	if err != nil {
		// Transient transport failure: the job retries, so the delivery is
		// still in flight — record it as pending, not failed. Terminal state
		// is set by markDeliveryFailed when the job exhausts its attempts.
		if _, uerr := deps.DB.ExecContext(ctx, `
			UPDATE webhook_deliveries
			SET status = 'pending', attempt_count = attempt_count + 1, last_attempted_at = ?
			WHERE id = ?`, now, p.WebhookDeliveryID); uerr != nil {
			w.logger.Error("worker: mark webhook delivery pending", "error", uerr, "delivery_id", p.WebhookDeliveryID)
		}
		return fmt.Errorf("worker: http post: %w", err)
	}
	defer func() {
		// Draining/closing a response body we're done with — no action possible on either error.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20)) // #nosec G104
		resp.Body.Close()                                            // #nosec G104
	}()

	status := "success"
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		status = "pending"
	}
	if _, uerr := deps.DB.ExecContext(ctx, `
		UPDATE webhook_deliveries
		SET status = ?, response_status = ?, attempt_count = attempt_count + 1, last_attempted_at = ?
		WHERE id = ?`, status, resp.StatusCode, now, p.WebhookDeliveryID); uerr != nil {
		w.logger.Error("worker: record webhook delivery result", "error", uerr, "delivery_id", p.WebhookDeliveryID)
	}

	if status == "pending" && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		return fmt.Errorf("worker: endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// markDeliveryFailed flips a webhook delivery to terminal 'failed' when its job
// exhausts all attempts. Per-attempt failures stay 'pending' (still in flight),
// so the deliveries UI only shows failure when retries are done.
func (w *Worker) markDeliveryFailed(ctx context.Context, workspaceID, jobPayload string) {
	var p struct {
		WebhookDeliveryID string `json:"webhook_delivery_id"`
	}
	if err := json.Unmarshal([]byte(jobPayload), &p); err != nil {
		return
	}
	if p.WebhookDeliveryID == "" {
		return
	}
	// The workspace's own handle, like deliverWebhook: webhook_deliveries is a tenant table,
	// and on PostgreSQL the process-wide handle would match no row under RLS.
	if _, err := w.depsFor(workspaceID).DB.ExecContext(ctx,
		`UPDATE webhook_deliveries SET status = 'failed' WHERE id = ? AND status != 'success'`,
		p.WebhookDeliveryID); err != nil {
		w.logger.Error("worker: mark webhook delivery failed", "error", err, "delivery_id", p.WebhookDeliveryID)
	}
}
