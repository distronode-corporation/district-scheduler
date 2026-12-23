package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/calnode/calnode/internal/stripe"
)

// checkoutHoldWindow is how long the slot is held while the booker pays. Stripe requires a
// Checkout session to expire between 30 minutes and 24 hours from creation.
const checkoutHoldWindow = 31 * time.Minute

// startBookingCheckout creates a Stripe Checkout session for a held (pending) booking, marks
// the booking pending_payment, and returns the hosted Checkout URL to redirect the booker to.
func (h *Handler) startBookingCheckout(ctx context.Context, sc *stripe.Client, bookingID string, priceCents int, currency, productName, slug, email string) (string, error) {
	if currency == "" {
		currency = "usd"
	}
	base := h.publicURL()
	sess, err := sc.CreateCheckoutSession(ctx, stripe.CheckoutParams{
		AmountCents:   int64(priceCents),
		Currency:      currency,
		ProductName:   productName,
		CustomerEmail: email,
		// Stripe substitutes {CHECKOUT_SESSION_ID}; the page shows a "payment received" banner.
		SuccessURL: base + "/book/" + slug + "?paid=1&session_id={CHECKOUT_SESSION_ID}",
		CancelURL:  base + "/book/" + slug,
		ExpiresAt:  time.Now().Add(checkoutHoldWindow),
		Metadata:   map[string]string{"booking_id": bookingID},
	})
	if err != nil {
		return "", err
	}
	res, err := h.db.ExecContext(ctx,
		`UPDATE bookings SET payment_status = 'pending', stripe_session_id = ? WHERE id = ?`,
		sess.ID, bookingID)
	if err != nil {
		return "", err
	}
	// The workspace can be deleted during the call to Stripe. Without the link nobody pays.
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return "", errors.Join(errors.New("stripe: the booking was deleted before its checkout was saved"), err)
	}
	return sess.URL, nil
}

// StripeWebhook handles POST /v1/stripe/webhook — Stripe's payment notifications. Public, but
// authenticated by the signing secret (no session cookie, so CSRF middleware doesn't apply).
func (h *Handler) StripeWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "could not read body")
		return
	}

	// ⛔ Resolve the tenant from the booking the session belongs to, then verify with THAT
	// workspace's signing secret. The secret is in server_settings, i.e. per workspace, and
	// this Platform-wrapped route's handle bypasses the policies — so "the" settings row is
	// an arbitrary tenant's, and a signature checked against it proves nothing. Single-tenant
	// keeps the original order (verify, then act): one workspace, one secret, nothing to
	// resolve. The argument in full, including why an unverified resolve is safe here, is in
	// internal/handler/vendor_webhook.go.
	scoped := h
	if h.multiTenant {
		sessionID, metaBooking := peekStripeIDs(body)
		resolved, ok, err := h.stripeEventWorkspace(r.Context(), sessionID, metaBooking)
		if err != nil {
			h.logger.ErrorContext(r.Context(), "stripe webhook: resolve workspace", "error", err, "session_id", sessionID)
			h.writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		if !ok {
			// No booking of ours owns this session. 200, because Stripe retries a 4xx for
			// days and no retry can make the row exist.
			h.logger.InfoContext(r.Context(), "stripe webhook: event for no known workspace",
				"session_id", sessionID, "metadata_booking_id", metaBooking)
			w.WriteHeader(http.StatusOK)
			return
		}
		scoped = resolved
	}
	sc := scoped.getStripe()
	if sc == nil || !sc.WebhookConfigured() {
		h.writeError(w, http.StatusServiceUnavailable, "payments not configured")
		return
	}
	ev, err := sc.VerifyWebhook(body, r.Header.Get("Stripe-Signature"), time.Now())
	if err != nil {
		// Bad signature → 400 so Stripe surfaces the failure (and a forged call is rejected).
		h.logger.WarnContext(r.Context(), "stripe webhook: verify failed", "error", err)
		h.writeError(w, http.StatusBadRequest, "signature verification failed")
		return
	}

	// Every write below is the resolved workspace's. ⚠️ These two calls deliberately use
	// context.Background(): they outlive the request, and the scoped handler is safe to carry
	// into them because a workspace handle pins no connection (D5).
	switch ev.Type {
	case "checkout.session.completed":
		sess, perr := ev.Session()
		if perr != nil {
			break
		}
		if sess.PaymentStatus == "paid" {
			if id := sess.Metadata["booking_id"]; id != "" {
				if err := scoped.confirmPaidBooking(context.Background(), id, sess.PaymentIntent, int(sess.AmountTotal), sess.Currency); err != nil {
					// The payment is not in the database. Anything but a 2xx makes Stripe
					// deliver the event again.
					h.writeError(w, http.StatusInternalServerError, "internal error")
					return
				}
			}
		}
	case "checkout.session.expired":
		if sess, perr := ev.Session(); perr == nil {
			if id := sess.Metadata["booking_id"]; id != "" {
				scoped.releaseUnpaidHold(context.Background(), id)
			}
		}
	}
	// Acknowledge so Stripe stops retrying: a payment is recorded by now, or the event is
	// one that is ignored or that another delivery would not help.
	w.WriteHeader(http.StatusOK)
}

// confirmPaidBooking flips a held booking to paid, records the charged amount, and fires the
// deferred confirmation side-effects. Idempotent: the conditional UPDATE (payment_status=
// 'pending') ensures only the first delivery of a (possibly retried) webhook dispatches.
//
// It returns an error only when the payment was not recorded, which another delivery can
// repair. Once it is recorded a failure is logged and nil is returned: the same UPDATE
// makes a redelivery a no-op, so asking for one would not send the confirmation either.
func (h *Handler) confirmPaidBooking(ctx context.Context, bookingID, paymentIntentID string, amountCents int, currency string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	res, err := h.db.ExecContext(ctx,
		`UPDATE bookings SET payment_status = 'paid', stripe_payment_intent_id = ?,
		     amount_paid_cents = ?, amount_paid_currency = ?
		 WHERE id = ? AND status = 'confirmed' AND payment_status = 'pending'`,
		paymentIntentID, amountCents, currency, bookingID)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: mark booking paid", "error", err, "booking_id", bookingID)
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: mark booking paid: rows affected", "error", err, "booking_id", bookingID)
		return err
	}
	if n == 0 {
		// Already processed, or not a pending paid booking: don't double-dispatch.
		// A hold released before the payment arrived is refunded, never confirmed.
		return h.refundReleasedHold(ctx, bookingID, paymentIntentID, amountCents, currency)
	}

	b, err := h.bookingSvc.Get(ctx, bookingID)
	if err != nil || b == nil {
		h.logger.ErrorContext(ctx, "stripe: load paid booking", "error", err, "booking_id", bookingID)
		return nil
	}
	// Reconstruct the confirmation context from the booking's event type + organizer.
	var in bookingConfirmationInput
	if err := h.db.QueryRowContext(ctx, `
		SELECT et.name, et.slug, COALESCE(NULLIF(b.location_type, ''), et.location_type), a.name, a.email, a.iana_timezone, a.locale
		FROM bookings b
		JOIN event_types et ON et.id = b.event_type_id
		JOIN booking_attendees a ON a.booking_id = b.id AND a.is_organizer = 1
		WHERE b.id = ?`, bookingID).
		Scan(&in.EventTypeName, &in.EventTypeSlug, &in.LocationType, &in.OrganizerName, &in.OrganizerEmail, &in.OrganizerTimezone, &in.OrganizerLocale); err != nil {
		h.logger.ErrorContext(ctx, "stripe: load confirmation input", "error", err, "booking_id", bookingID)
		return nil
	}
	// Run the same side-effects a free booking gets (calendar, emails, Zoom/Meet, webhooks) in
	// the background, so the webhook is acknowledged immediately (well under Stripe's timeout).
	// dispatchBookingConfirmation manages its own context, so fire-and-forget is safe.
	go h.dispatchBookingConfirmation(b, in) // #nosec G118 -- deliberately its own context.Background(); see dispatchBookingConfirmation's doc comment
	return nil
}

// refundReleasedHold handles a payment that completed for a hold already
// released (the worker's backstop sweep, or a cancel, ran before the webhook
// arrived). The slot may belong to someone else by now, so the booking stays
// cancelled: the payment is recorded and refunded. The payment and its refund job are
// saved in one transaction: with neither saved, the error returned makes Stripe deliver
// the event again, and once both are, the conditional UPDATE makes a redelivery a no-op.
// updated_at moves with it, which brings an old booking into the worker's 7-day backstop.
func (h *Handler) refundReleasedHold(ctx context.Context, bookingID, paymentIntentID string, amountCents int, currency string) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: record payment for released hold: begin", "error", err, "booking_id", bookingID)
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.ExecContext(ctx,
		`UPDATE bookings SET payment_status = 'paid', stripe_payment_intent_id = ?,
		     amount_paid_cents = ?, amount_paid_currency = ?, updated_at = ?
		 WHERE id = ? AND status = 'cancelled' AND payment_status = 'pending'`,
		paymentIntentID, amountCents, currency, time.Now().UTC().Format(time.RFC3339Nano), bookingID)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: record payment for released hold", "error", err, "booking_id", bookingID)
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: record payment for released hold: rows affected", "error", err, "booking_id", bookingID)
		return err
	}
	if n == 0 {
		return nil
	}
	if err := enqueueRefundJob(ctx, tx, bookingID); err != nil {
		h.logger.ErrorContext(ctx, "stripe: queue refund for released hold", "error", err, "booking_id", bookingID)
		return err
	}
	if err := tx.Commit(); err != nil {
		h.logger.ErrorContext(ctx, "stripe: record payment for released hold: commit", "error", err, "booking_id", bookingID)
		return err
	}
	h.logger.WarnContext(ctx, "stripe: payment arrived for a released hold; refunding", "booking_id", bookingID)
	h.refundBookingPayment(ctx, bookingID)
	return nil
}

// releaseUnpaidHold cancels a still-pending booking whose Checkout session expired, freeing
// the slot. No-op if the booking already paid or was otherwise resolved. A failure is only
// logged: no money is involved, and the worker releases any hold still pending after 45
// minutes (worker.Poll).
func (h *Handler) releaseUnpaidHold(ctx context.Context, bookingID string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := h.db.ExecContext(ctx,
		`UPDATE bookings SET status = 'cancelled', cancellation_reason = 'payment not completed'
		 WHERE id = ? AND status = 'confirmed' AND payment_status = 'pending'`, bookingID)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: release unpaid hold", "error", err, "booking_id", bookingID)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		h.logger.InfoContext(ctx, "stripe: released unpaid hold", "booking_id", bookingID)
	}
}

// refundJobType is the worker job that retries a refund until Stripe accepts it.
const refundJobType = "stripe.refund"

// refundJobMaxAttempts bounds the retries: with the worker's backoff (1 min, then
// 5 min) ten attempts cover about 45 minutes of Stripe or network trouble. A job
// that runs out stays in jobs as failed, with Stripe's last error, and the
// booking stays at payment_status 'paid' on a cancelled row.
const refundJobMaxAttempts = 10

// refundBookingPayment issues a Stripe refund when a PAID booking is cancelled.
// Two concurrent cancels must not double-refund, and a Stripe failure must not
// silently keep the money: the row is claimed first with a conditional UPDATE
// (only one claimant wins), the Stripe call carries an idempotency key so a
// retried request returns the original refund, and a failed Stripe call reverts
// the claim.
//
// The booking is already cancelled when this runs, so no later cancel can retry
// it. Before the Stripe call, a stripe.refund job is queued for the worker
// (JobStripeRefund), in the transaction that claims the refund; it finds the row refunded and
// does nothing, or retries the
// refund under the same idempotency key when the call failed or never finished.
//
// ctx bounds reading the settings and calling Stripe. Each group of database statements
// has its own few seconds instead, so a ctx that ran out still leaves the refund queued.
func (h *Handler) refundBookingPayment(ctx context.Context, bookingID string) {
	recordCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), refundJobRecordTimeout)
	}
	var intentID string
	readCtx, readDone := recordCtx()
	defer readDone()
	if err := h.db.QueryRowContext(readCtx,
		`SELECT COALESCE(stripe_payment_intent_id, '') FROM bookings WHERE id = ?`,
		bookingID).Scan(&intentID); err != nil {
		h.logger.ErrorContext(ctx, "stripe: refund on cancel: read booking", "error", err, "booking_id", bookingID)
		return
	}
	if intentID == "" {
		return
	}
	sc, err := h.loadStripe(ctx)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: refund on cancel: load settings", "error", err, "booking_id", bookingID)
	}
	claimCtx, claimDone := recordCtx()
	defer claimDone()
	if sc == nil {
		// Payments were switched off after this booking was paid, or their settings could
		// not be read now. The job keeps trying, and fails visibly, rather than the refund
		// vanishing unlogged.
		var paymentStatus string
		if err := h.db.QueryRowContext(claimCtx,
			`SELECT payment_status FROM bookings WHERE id = ?`, bookingID).Scan(&paymentStatus); err == nil && paymentStatus == "paid" {
			h.logger.ErrorContext(ctx, "stripe: refund on cancel: no client, queueing the refund", "booking_id", bookingID)
			if err := enqueueRefundJob(claimCtx, h.db, bookingID); err != nil {
				h.logger.ErrorContext(ctx, "stripe: queue refund retry", "error", err, "booking_id", bookingID)
			}
		}
		return
	}
	// Claim the refund and queue its retry in one transaction: only a row still
	// marked paid flips to refunding (a concurrent cancel updates zero rows and
	// stops), and Stripe is called only once the retry is durably queued.
	tx, err := h.db.BeginTx(claimCtx, nil)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: claim refund: begin", "error", err, "booking_id", bookingID)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	claimed, err := tx.ExecContext(claimCtx,
		`UPDATE bookings SET payment_status = 'refunding'
		 WHERE id = ? AND payment_status = 'paid'`, bookingID)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: claim refund", "error", err, "booking_id", bookingID)
		return
	}
	if n, _ := claimed.RowsAffected(); n == 0 {
		return // already refunded/refunding, or never paid
	}
	if err := enqueueRefundJob(claimCtx, tx, bookingID); err != nil {
		h.logger.ErrorContext(ctx, "stripe: queue refund retry", "error", err, "booking_id", bookingID)
		return
	}
	if err := tx.Commit(); err != nil {
		h.logger.ErrorContext(ctx, "stripe: claim refund: commit", "error", err, "booking_id", bookingID)
		return
	}
	refundErr := sc.Refund(ctx, intentID, "refund:"+bookingID)
	endCtx, endDone := recordCtx()
	defer endDone()
	if err := refundErr; err != nil {
		h.logger.ErrorContext(ctx, "stripe: refund on cancel", "error", err, "booking_id", bookingID)
		// Revert the claim; the money was not moved and the queued job retries.
		// If the revert itself fails, the row stays 'refunding', which the job
		// also retries.
		_, _ = h.db.ExecContext(endCtx,
			`UPDATE bookings SET payment_status = 'paid'
			 WHERE id = ? AND payment_status = 'refunding'`, bookingID)
		return
	}
	// Stripe has the refund, so the row is refunded even if an overlapping job was
	// refused under the same key and reverted the claim to paid (as in JobStripeRefund).
	if _, err := h.db.ExecContext(endCtx,
		`UPDATE bookings SET payment_status = 'refunded'
		 WHERE id = ? AND payment_status IN ('paid', 'refunding')`, bookingID); err != nil {
		h.logger.ErrorContext(ctx, "stripe: mark refunded", "error", err, "booking_id", bookingID)
	}
}

// jobExecer is what enqueueRefundJob writes through: the handle, or the
// transaction that claims the refund.
type jobExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// enqueueRefundJob queues the stripe.refund retry for a booking. It runs a minute
// out, so it does not race the inline attempt that follows it.
//
// The job id is "stripe.refund:<booking id>", the id the worker's sweep for
// cancelled, paid bookings uses too (worker.Poll), so a booking gets one refund job
// however many paths queue it: ON CONFLICT DO NOTHING keeps the first. A job that
// ran out of attempts is therefore not queued again; an operator decides.
func enqueueRefundJob(ctx context.Context, ex jobExecer, bookingID string) error {
	payload, _ := json.Marshal(map[string]string{"booking_id": bookingID})
	runAt := time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	_, err := ex.ExecContext(ctx, `
		INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
		VALUES (?, ?, ?, ?, 'pending', 0, ?)
		ON CONFLICT DO NOTHING`,
		refundJobType+":"+bookingID, refundJobType, string(payload), runAt, refundJobMaxAttempts)
	return err
}

// refundJobTimeout bounds one attempt of JobStripeRefund, and refundJobRecordTimeout the
// write that records how it ended (refundBookingPayment uses it too). Together they stay
// below the worker's 30-second job lock, past which the job is taken for crashed.
var (
	refundJobTimeout       = 15 * time.Second
	refundJobRecordTimeout = 5 * time.Second
)

// JobStripeRefund (worker job) finishes the refund of a cancelled, paid booking.
// It acts only on a cancelled row still at 'paid' or 'refunding' and returns an
// error, so the worker retries, while Stripe has not accepted the refund. The
// idempotency key is the one refundBookingPayment used, so a refund Stripe already
// made is returned, not made twice.
func (h *Handler) JobStripeRefund(ctx context.Context, workspaceID, payload string) error {
	// Scoped first, before anything reads a row: the worker calls this on the
	// unbound receiver (see JobNotetakerTranscribe).
	h = h.workspaceForJob(workspaceID)
	var p struct {
		BookingID string `json:"booking_id"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil || p.BookingID == "" {
		return nil // a payload no retry can fix
	}
	// The worker's own context has no deadline. The outcome is recorded on a context of
	// its own: an attempt that ran out of time still has to give its claim back.
	jobCtx := ctx
	ctx, cancel := context.WithTimeout(jobCtx, refundJobTimeout)
	defer cancel()
	record := func(query string) error {
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(jobCtx), refundJobRecordTimeout)
		defer rcancel()
		_, err := h.db.ExecContext(rctx, query, p.BookingID)
		return err
	}
	var status, paymentStatus, intentID string
	err := h.db.QueryRowContext(ctx,
		`SELECT status, payment_status, COALESCE(stripe_payment_intent_id, '') FROM bookings WHERE id = ?`,
		p.BookingID).Scan(&status, &paymentStatus, &intentID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "cancelled" || intentID == "" || (paymentStatus != "paid" && paymentStatus != "refunding") {
		return nil // refunded already, or nothing this job may refund
	}
	sc, err := h.loadStripe(ctx)
	if err != nil {
		return fmt.Errorf("stripe refund: read settings: %w", err)
	}
	if sc == nil {
		return errors.New("stripe refund: payments not configured")
	}
	claimed, err := h.db.ExecContext(ctx,
		`UPDATE bookings SET payment_status = 'refunding'
		 WHERE id = ? AND status = 'cancelled' AND payment_status IN ('paid', 'refunding')`, p.BookingID)
	if err != nil {
		return err
	}
	n, err := claimed.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return nil // refunded by another attempt since it was read above
	}
	if err := sc.Refund(ctx, intentID, "refund:"+p.BookingID); err != nil {
		h.logger.ErrorContext(ctx, "stripe: refund retry", "error", err, "booking_id", p.BookingID)
		if rerr := record(`UPDATE bookings SET payment_status = 'paid'
			 WHERE id = ? AND payment_status = 'refunding'`); rerr != nil {
			h.logger.ErrorContext(ctx, "stripe: refund retry: give the claim back", "error", rerr, "booking_id", p.BookingID)
		}
		return err
	}
	// Stripe has made (or returned) the refund, so the row is refunded whether it is
	// still this job's claim or an overlapping inline attempt reverted it to paid
	// after Stripe refused that attempt's concurrent request under the same key.
	return record(`UPDATE bookings SET payment_status = 'refunded'
		 WHERE id = ? AND payment_status IN ('paid', 'refunding')`)
}
