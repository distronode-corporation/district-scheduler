package handler

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/stripe"
)

// checkoutHoldWindow is how long the slot is held while the booker pays. Stripe requires a
// Checkout session to expire between 30 minutes and 24 hours from creation.
const checkoutHoldWindow = 31 * time.Minute

// startBookingCheckout creates a Stripe Checkout session for a held (pending) booking, marks
// the booking pending_payment, and returns the hosted Checkout URL to redirect the booker to.
func (h *Handler) startBookingCheckout(ctx context.Context, sc *stripe.Client, b *booking.Booking, priceCents int, currency, productName, slug, email string) (string, error) {
	if currency == "" {
		currency = "usd"
	}
	base := h.publicURL()
	paid := "?paid=1"
	if !*h.willEmailAttendee(ctx, b.ID, b.HostID, confirmationPref) {
		paid += "&email=0" // the page must not announce a confirmation email
	}
	sess, err := sc.CreateCheckoutSession(ctx, stripe.CheckoutParams{
		AmountCents:   int64(priceCents),
		Currency:      currency,
		ProductName:   productName,
		CustomerEmail: email,
		// Stripe substitutes {CHECKOUT_SESSION_ID}; the page shows a "payment received" banner.
		SuccessURL: base + "/book/" + slug + paid + "&session_id={CHECKOUT_SESSION_ID}",
		CancelURL:  base + "/book/" + slug,
		ExpiresAt:  time.Now().Add(checkoutHoldWindow),
		Metadata:   map[string]string{"booking_id": b.ID},
	})
	if err != nil {
		return "", err
	}
	res, err := h.db.ExecContext(ctx,
		`UPDATE bookings SET payment_status = 'pending', stripe_session_id = ? WHERE id = ?`,
		sess.ID, b.ID)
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
	// A payment that takes longer (a bank debit) is unpaid when its checkout completes, and
	// async_payment_succeeded or async_payment_failed says how it ended, days later sometimes.
	case "checkout.session.completed", "checkout.session.async_payment_succeeded",
		"checkout.session.async_payment_failed", "checkout.session.expired":
		sess, perr := ev.Session()
		if perr != nil || sess.Metadata["booking_id"] == "" {
			break
		}
		if err := scoped.checkoutChanged(context.Background(), ev.Type, sess); err != nil {
			// The change is not in the database. Anything but a 2xx makes Stripe deliver the
			// event again.
			h.writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	case "refund.updated", "refund.failed", "charge.refund.updated":
		refund, perr := ev.Refund()
		if perr != nil {
			break
		}
		if err := scoped.refundChanged(context.Background(), refund); err != nil {
			h.logger.WarnContext(r.Context(), "stripe webhook: refund event not handled yet", "error", err)
			h.writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	// Acknowledge so Stripe stops retrying: a payment is recorded by now, or the event is
	// one that is ignored or that another delivery would not help.
	w.WriteHeader(http.StatusOK)
}

// checkoutChanged records what an event says about a booking's checkout. The error it returns
// is one another delivery of the event can repair.
func (h *Handler) checkoutChanged(ctx context.Context, eventType string, sess *stripe.CheckoutSession) error {
	id := sess.Metadata["booking_id"]
	switch {
	case eventType == "checkout.session.expired", eventType == "checkout.session.async_payment_failed":
		return h.closeCheckout(ctx, id, sess.ID)
	case sess.PaymentStatus == "paid":
		return h.confirmPaidBooking(ctx, id, sess.ID, sess.PaymentIntent, int(sess.AmountTotal), sess.Currency)
	case sess.PaymentStatus == "unpaid":
		return h.paymentUnderWay(ctx, id, sess.ID, sess.PaymentIntent)
	}
	return nil
}

// paymentUnderWay records the payment intent of a booking whose booker has finished the
// checkout with a payment that takes longer. A booking still at 'pending' with an intent is one
// whose money may arrive after the hold is over, which openCheckouts asks about.
func (h *Handler) paymentUnderWay(ctx context.Context, bookingID, sessionID, paymentIntentID string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := h.db.ExecContext(ctx,
		`UPDATE bookings SET stripe_payment_intent_id = ?
		 WHERE id = ? AND stripe_session_id = ? AND payment_status = 'pending'`,
		paymentIntentID, bookingID, sessionID)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: record a payment under way", "error", err, "booking_id", bookingID)
	}
	return err
}

// confirmPaidBooking records the payment of a held booking and fires the deferred
// confirmation side-effects, or gives the money back when there is no appointment left to
// confirm (recordPayment). Only the first delivery of a (possibly retried) webhook does either.
//
// It returns an error only when the payment was not recorded, which another delivery can
// repair. Once it is recorded a failure is logged and nil is returned: recordPayment
// makes a redelivery a no-op, so asking for one would not send the confirmation either.
func (h *Handler) confirmPaidBooking(ctx context.Context, bookingID, sessionID, paymentIntentID string, amountCents int, currency string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	status, err := h.recordPayment(ctx, bookingID, sessionID, paymentIntentID, amountCents, currency)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: record payment", "error", err, "booking_id", bookingID)
		return err
	}
	switch status {
	case "":
		return nil // recorded before, or not a payment this booking waits for
	case "cancelled":
		h.logger.WarnContext(ctx, "stripe: payment arrived for a released or finished appointment; refunding", "booking_id", bookingID)
		h.refundBookingPayment(ctx, bookingID)
		return nil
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

// recordPayment writes a completed payment to the booking that waits for it and returns the
// booking's status, or "" when none does: a redelivery finds the payment recorded. A booking whose
// checkout was closed (closeCheckout) still takes it, so money that comes against what Stripe
// said before is not kept.
//
// The same statement decides what the payment is for. A hold can be released before it arrives
// (the worker's backstop sweep, or a cancel), and the slot may belong to someone else by now; and
// a payment that takes longer can arrive when the appointment is over. Either way the booking is
// cancelled, and its refund job is queued in this transaction: with neither saved, the error
// returned makes Stripe deliver the event again.
//
// updated_at moves with it. That holds the calendar reconciler back while the events are created
// (reconcileCreations), and brings an old cancelled booking into the worker's 7-day backstop.
func (h *Handler) recordPayment(ctx context.Context, bookingID, sessionID, paymentIntentID string, amountCents int, currency string) (status string, err error) {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback() //nolint:errcheck
	// end_at is text in whole seconds (booking.Create), as what it is compared with: a fraction
	// would not sort.
	now := bookingNow().UTC().Truncate(time.Second).Format(time.RFC3339)
	err = tx.QueryRowContext(ctx,
		`UPDATE bookings SET payment_status = 'paid', stripe_payment_intent_id = ?,
		     amount_paid_cents = ?, amount_paid_currency = ?, updated_at = ?,
		     status = CASE WHEN end_at <= ? THEN 'cancelled' ELSE status END,
		     cancellation_reason = CASE WHEN status <> 'cancelled' AND end_at <= ?
		         THEN 'payment came after the appointment' ELSE cancellation_reason END
		 WHERE id = ? AND stripe_session_id = ?
		   AND (payment_status = 'pending' OR (payment_status = 'none' AND status = 'cancelled'))
		 RETURNING status`,
		paymentIntentID, amountCents, currency, time.Now().UTC().Format(time.RFC3339Nano), now, now,
		bookingID, sessionID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if status == "cancelled" {
		if err := enqueueRefundJob(ctx, tx, bookingID); err != nil {
			return "", fmt.Errorf("queue its refund: %w", err)
		}
	}
	return status, tx.Commit()
}

// closeCheckout ends the wait for a payment that will not come: the checkout expired, or a
// payment that takes longer failed. The booking is cancelled, which frees its time, and no longer
// waits for money, also when it was cancelled before. No-op once it is paid.
func (h *Handler) closeCheckout(ctx context.Context, bookingID, sessionID string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := h.db.ExecContext(ctx,
		`UPDATE bookings SET payment_status = 'none', status = 'cancelled',
		     cancellation_reason = CASE WHEN status = 'cancelled' THEN cancellation_reason
		         ELSE 'payment not completed' END
		 WHERE id = ? AND stripe_session_id = ? AND payment_status = 'pending'`, bookingID, sessionID)
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: close checkout", "error", err, "booking_id", bookingID)
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		h.logger.InfoContext(ctx, "stripe: checkout ended without a payment", "booking_id", bookingID)
	}
	return nil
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
	err = enqueueRefundJob(claimCtx, tx, bookingID)
	var job refundJobMark
	if err == nil {
		job, err = readRefundJobMark(claimCtx, tx, bookingID)
	}
	if err != nil {
		h.logger.ErrorContext(ctx, "stripe: queue refund retry", "error", err, "booking_id", bookingID)
		return
	}
	if err := tx.Commit(); err != nil {
		h.logger.ErrorContext(ctx, "stripe: claim refund: commit", "error", err, "booking_id", bookingID)
		return
	}
	refundErr := h.askForRefund(ctx, sc, bookingID, intentID)
	endCtx, endDone := recordCtx()
	defer endDone()
	if refundUnfinished(refundErr) {
		// Still owed: the row stays 'refunding', and the queued job reads the refund again.
		h.logger.InfoContext(ctx, "stripe: refund on cancel is not finished yet", "reason", refundErr)
		return
	}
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
	if err := h.finishInlineRefund(endCtx, bookingID, job); err != nil {
		h.logger.ErrorContext(ctx, "stripe: mark refunded", "error", err, "booking_id", bookingID)
	}
}

// refundJobMark is a refund job as it was queued. Whatever acts on the refund later, a
// refund event or an attempt of the job, changes it.
type refundJobMark struct {
	status, runAt string
	attempts      int
}

func readRefundJobMark(ctx context.Context, tx *db.Tx, bookingID string) (m refundJobMark, err error) {
	err = tx.QueryRowContext(ctx, `SELECT status, run_at, attempts FROM jobs WHERE id = ?`,
		refundJobType+":"+bookingID).Scan(&m.status, &m.runAt, &m.attempts)
	return m, err
}

// finishInlineRefund records that the refund made by refundBookingPayment succeeded, unless
// something newer is known: Stripe does not send its events in order or wait for us, so the
// refund may have failed since it answered. Then the job has changed, the row is left as it
// is, and the job reads the refund's current state.
//
// The no-op UPDATE locks the booking first, as refundChanged does, so the event is either
// seen here or finds the row refunded.
func (h *Handler) finishInlineRefund(ctx context.Context, bookingID string, queued refundJobMark) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `UPDATE bookings SET payment_status = payment_status WHERE id = ?`, bookingID); err != nil {
		return err
	}
	job, err := readRefundJobMark(ctx, tx, bookingID)
	if err != nil {
		return err
	}
	if job != queued {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE bookings SET payment_status = 'refunded'
		 WHERE id = ? AND payment_status IN ('paid', 'refunding')`, bookingID); err != nil {
		return err
	}
	return tx.Commit()
}

// refundPollInterval is how often a refund that waits at Stripe is read again. Stripe's
// refund events, when the endpoint gets them, bring the next read forward (refundChanged).
const refundPollInterval = time.Hour

// refundWaiting says that Stripe has the refund and has not finished it. The worker keeps
// the job and runs it again after RetryIn, without using up an attempt.
type refundWaiting struct{ id, status string }

func (e refundWaiting) Error() string {
	return "stripe refund: " + e.id + " is waiting at Stripe (" + e.status + ")"
}
func (refundWaiting) RetryIn() time.Duration { return refundPollInterval }

// refundUnknown says that Stripe has the refund, and that its id could not be saved. The
// money may be on its way, so the booking stays 'refunding'.
type refundUnknown struct{ error }

func (e refundUnknown) Unwrap() error { return e.error }

// refundUnread says that the state of a refund whose id is saved could not be read. The
// booking stays 'refunding', and like a refundWaiting it is read again for as long as it
// takes: nothing else would find out how the refund ended.
type refundUnread struct{ error }

func (e refundUnread) Unwrap() error        { return e.error }
func (refundUnread) RetryIn() time.Duration { return refundPollInterval }

// refundUnfinished reports whether err leaves the refund with Stripe, to be read again.
func refundUnfinished(err error) bool {
	return errors.As(err, new(refundWaiting)) || errors.As(err, new(refundUnknown)) || errors.As(err, new(refundUnread))
}

// refundEnded says that Stripe gave up on the refund. Asking again on its own could move
// money an operator is already returning another way, so the job fails at once, and only
// RetryRefund lets it create another refund.
type refundEnded struct{ id, status, reason string }

func (e refundEnded) Error() string {
	return "stripe refund: " + e.id + " ended at Stripe (" + cmp.Or(e.reason, e.status) + ")"
}
func (refundEnded) Permanent() bool { return true }

// askForRefund moves the refund of a booking forward at Stripe: it reads the refund the
// booking has, or creates one and saves its id. It returns nil only when the refund
// succeeded and its id is saved, without which a later refund.failed could not find the
// booking. It returns a refundWaiting or refundEnded for the other states, a refundUnread or
// refundUnknown when there is a refund whose state or id it could not read or save, and any
// other error when Stripe did not answer the request for one.
//
// A refund that ended is replaced only when an operator allowed it for that very refund
// (stripe_refund_retry_of). The new one has an idempotency key of its own, because Stripe
// answers the old key with the old refund.
func (h *Handler) askForRefund(ctx context.Context, sc *stripe.Client, bookingID, intentID string) error {
	var id, retryOf string
	if err := h.db.QueryRowContext(ctx,
		`SELECT stripe_refund_id, stripe_refund_retry_of FROM bookings WHERE id = ?`, bookingID).Scan(&id, &retryOf); err != nil {
		return err
	}
	key := "refund:" + bookingID
	var r *stripe.Refund
	var err error
	if id != "" {
		if r, err = sc.GetRefund(ctx, id); err != nil {
			return refundUnread{err}
		}
		if r.Ended() && retryOf == id {
			key, r = key+":after:"+id, nil
		}
	}
	if r == nil {
		if r, err = sc.Refund(ctx, intentID, key); err != nil {
			return err
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refundJobRecordTimeout)
		defer cancel()
		if _, err := h.db.ExecContext(rctx,
			`UPDATE bookings SET stripe_refund_id = ? WHERE id = ?`, r.ID, bookingID); err != nil {
			// The next attempt gets the same refund back under the same key.
			return refundUnknown{fmt.Errorf("stripe refund: save its id: %w", err)}
		}
		if r.Succeeded() {
			// An event before the id was saved found no booking and was acknowledged, so the
			// refund can have failed unnoticed since Stripe answered.
			if r, err = sc.GetRefund(ctx, r.ID); err != nil {
				return refundUnread{err}
			}
		}
	}
	switch {
	case r.Succeeded():
		return nil
	case r.Ended():
		return refundEnded{r.ID, r.Status, r.FailureReason}
	}
	return refundWaiting{r.ID, r.Status}
}

// errRefundBusy asks Stripe to deliver a refund event again later.
var errRefundBusy = errors.New("stripe: the refund's job is running")

// warnReturnedTwice logs a refund that succeeded at Stripe although its booking's payment is
// recorded as returned another way: the booker may have the money twice, and only a person can
// tell.
func (h *Handler) warnReturnedTwice(ctx context.Context, tx *db.Tx, refundID string) error {
	var bookingID, savedID string
	err := tx.QueryRowContext(ctx, `SELECT id, stripe_refund_id FROM bookings WHERE stripe_refund_id = ? AND payment_status = ?`,
		refundID, paymentReturnedOutside).Scan(&bookingID, &savedID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	h.logger.WarnContext(ctx, "stripe: a refund succeeded for a payment recorded as returned outside Stripe",
		"booking_id", bookingID, "refund_id", savedID)
	return nil
}

// refundChanged handles Stripe's refund events. The event is only a reason to look: the
// booking's refund job reads the refund's current state from Stripe, so events that come
// twice or out of order do no harm. A refund this app did not make is ignored.
//
// A refund that succeeded can still fail later. Such a booking owes the money again: it
// goes back to 'refunding' in the transaction that queues its job.
func (h *Handler) refundChanged(ctx context.Context, r *stripe.Refund) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	// This locks the booking whatever its state, so that a refund being recorded as done at
	// the same moment sees the job changed below, or is seen here (finishInlineRefund).
	reopen := 0
	if !r.Succeeded() {
		reopen = 1
	}
	if _, err := tx.ExecContext(ctx, `UPDATE bookings
		 SET payment_status = CASE WHEN payment_status = 'refunded' AND ? = 1 THEN 'refunding' ELSE payment_status END
		 WHERE stripe_refund_id = ? AND stripe_refund_id <> ''`, reopen, r.ID); err != nil {
		return err
	}
	var bookingID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM bookings
		 WHERE stripe_refund_id = ? AND stripe_refund_id <> ''
		   AND status = 'cancelled' AND payment_status IN ('paid', 'refunding')`, r.ID).Scan(&bookingID)
	if errors.Is(err, sql.ErrNoRows) {
		if r.Succeeded() {
			return h.warnReturnedTwice(ctx, tx, r.ID)
		}
		return nil
	}
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]string{"booking_id": bookingID})
	res, err := tx.ExecContext(ctx, `
		INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
		VALUES (?, ?, ?, ?, 'pending', 0, ?)
		ON CONFLICT (id) DO UPDATE SET status = 'pending', attempts = 0, run_at = excluded.run_at,
			locked_until = NULL, finished_at = NULL
		WHERE jobs.status <> 'running'`,
		refundJobType+":"+bookingID, refundJobType, string(payload),
		time.Now().UTC().Format(time.RFC3339), refundJobMaxAttempts)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		// The attempt may have read the refund before this change.
		return fmt.Errorf("%w (booking %s)", errRefundBusy, bookingID)
	}
	return tx.Commit()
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
// error, so the worker retries, until Stripe reports the refund as succeeded. The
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
	if err := h.askForRefund(ctx, sc, p.BookingID, intentID); err != nil {
		if refundUnfinished(err) {
			return err // the row stays 'refunding'
		}
		h.logger.ErrorContext(ctx, "stripe: refund retry", "error", err, "booking_id", p.BookingID)
		if rerr := record(`UPDATE bookings SET payment_status = 'paid'
			 WHERE id = ? AND payment_status = 'refunding'`); rerr != nil {
			h.logger.ErrorContext(ctx, "stripe: refund retry: give the claim back", "error", rerr, "booking_id", p.BookingID)
		}
		return err
	}
	// The refund succeeded, so the row is refunded whether it is
	// still this job's claim or an overlapping inline attempt reverted it to paid
	// after Stripe refused that attempt's concurrent request under the same key.
	return record(`UPDATE bookings SET payment_status = 'refunded'
		 WHERE id = ? AND payment_status IN ('paid', 'refunding')`)
}
