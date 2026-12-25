package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/uid"
)

// Unfinished refunds on the platform API: what keeps a workspace from being deleted, and
// the two ways out for one that will not finish by itself: queue it again, or record that
// the money went back without Stripe.
//
// Platform-wrapped like the rest of the platform API, so h.db is unscoped and every
// statement names workspace_id.

// unfinishedRefundWhere is a booking whose money is held and is owed back: cancelled,
// paid, and not refunded, whatever its stripe.refund job says and however old it is. It is
// the worker's refundDueWhere without the 7-day window, the "no job" condition and the one
// about a payment recorded as returned.
//
// A cancelled booking still at 'pending' is not in it: no money is held for it yet. While it
// can still be paid, openCheckouts keeps the workspace.
const unfinishedRefundWhere = `b.status = 'cancelled' AND b.payment_status IN ('paid', 'refunding')
		  AND COALESCE(b.stripe_payment_intent_id, '') <> ''`

// unfinishedRefundListLimit bounds the refunds a refusal lists; count has the total.
const unfinishedRefundListLimit = 50

// unfinishedRefund is one entry of that list. Nothing about the booker is in it.
type unfinishedRefund struct {
	BookingID       string `json:"booking_id"`
	AmountPaidCents int64  `json:"amount_paid_cents"`
	Currency        string `json:"amount_paid_currency"`
	State           string `json:"state"`
	LastError       string `json:"last_error,omitempty"`
}

// refundState names where a refund stands, from its stripe.refund job. A finished job, or
// none, on a booking that is still owed its money means nothing will try again by itself.
func refundState(jobStatus string, attempts int) string {
	switch {
	case jobStatus == "failed":
		return "failed"
	case jobStatus != "pending" && jobStatus != "running":
		return "not_queued"
	case attempts > 0:
		return "retrying"
	}
	return "waiting"
}

var stripeStatusError = regexp.MustCompile(`^stripe: [A-Z]+ \S+ returned (\d{3}):`)

// stripeRefundEnded matches refundEnded's text. The reason is one of Stripe's own codes.
var stripeRefundEnded = regexp.MustCompile(`^stripe refund: \S+ ended at Stripe \(([a-z_]{1,64})\)$`)

// refundErrorSummary reduces a job's last_error to a fixed sentence. The stored text
// carries Stripe's own message or response body, which can name a charge, the account or
// part of a key, so it stays in the jobs table and the server log.
func refundErrorSummary(raw string) string {
	if m := stripeStatusError.FindStringSubmatch(raw); m != nil {
		return "Stripe returned HTTP " + m[1]
	}
	if m := stripeRefundEnded.FindStringSubmatch(raw); m != nil {
		return "Stripe could not complete the refund (" + m[1] + ")"
	}
	switch {
	case raw == "":
		return ""
	case strings.HasPrefix(raw, "stripe refund: ") && strings.Contains(raw, " is waiting at Stripe"):
		return "Stripe has not finished the refund yet"
	case strings.HasPrefix(raw, "stripe: request:"):
		return "Stripe could not be reached"
	case strings.Contains(raw, "payments not configured"):
		return "payments are not configured"
	case strings.Contains(raw, "after crash"):
		return "the attempt was interrupted"
	}
	return "see the server log"
}

// lockWorkspaceForDelete locks the workspace and every booking in it until tx ends, so
// that what unfinishedRefunds then reads cannot change before the delete. Cancelling a
// booking, recording a payment and claiming a refund are all UPDATEs of a bookings row, so
// each either committed before its row was locked here, and is seen, or waits for tx.
//
// ⛔ Bookings before the workspace. The refund claim updates its booking and then inserts
// a job, whose foreign key takes a share lock on the workspaces row: locking in the other
// order deadlocks with it. The workspaces lock stops new bookings, and the second pass
// locks any inserted since the first.
//
// ⛔ The second pass does not wait (NOWAIT). It holds the workspace by then, so a payment
// that has already updated a new booking waits for this transaction before it can queue its
// refund. Waiting back is a deadlock, and PostgreSQL may end the payment: the delete would
// then see nothing owed, and Stripe's next delivery would find no booking.
//
// It returns sql.ErrNoRows when there is no such workspace, and an error that
// db.IsLockConflict matches when a booking is being changed.
func lockWorkspaceForDelete(ctx context.Context, tx *db.Tx, id string) error {
	lockBookings := func(wait string) string {
		return `SELECT COUNT(*) FROM (
			SELECT 1 FROM bookings WHERE workspace_id = ? ORDER BY id FOR UPDATE` + wait + `) locked`
	}
	var n int
	if err := tx.QueryRowContext(ctx, lockBookings(""), id).Scan(&n); err != nil {
		return err
	}
	var found string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM workspaces WHERE id = ? FOR UPDATE`, id).Scan(&found); err != nil {
		return err
	}
	return tx.QueryRowContext(ctx, lockBookings(" NOWAIT"), id).Scan(&n)
}

// unfinishedRefunds returns how many refunds the workspace still owes, and the
// unfinishedRefundListLimit of them that changed longest ago.
func unfinishedRefunds(ctx context.Context, tx *db.Tx, workspaceID string) (int, []unfinishedRefund, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT b.id, b.amount_paid_cents, b.amount_paid_currency,
		       COALESCE(j.status, ''), COALESCE(j.attempts, 0), COALESCE(j.last_error, ''),
		       COUNT(*) OVER ()
		FROM bookings b
		LEFT JOIN jobs j ON j.id = ? || b.id AND j.workspace_id = b.workspace_id
		WHERE b.workspace_id = ? AND `+unfinishedRefundWhere+`
		ORDER BY b.updated_at, b.id
		LIMIT ?`, refundJobType+":", workspaceID, unfinishedRefundListLimit)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close() //nolint:errcheck
	total := 0
	var list []unfinishedRefund
	for rows.Next() {
		var u unfinishedRefund
		var jobStatus, lastError string
		var attempts int
		if err := rows.Scan(&u.BookingID, &u.AmountPaidCents, &u.Currency,
			&jobStatus, &attempts, &lastError, &total); err != nil {
			return 0, nil, err
		}
		u.State = refundState(jobStatus, attempts)
		u.LastError = refundErrorSummary(lastError)
		list = append(list, u)
	}
	return total, list, rows.Err()
}

// writeUnfinishedRefunds answers a workspace delete refused because refunds are owed.
func (h *Handler) writeUnfinishedRefunds(w http.ResponseWriter, total int, list []unfinishedRefund) {
	what := fmt.Sprintf("%d refunds that are", total)
	if total == 1 {
		what = "1 refund that is"
	}
	h.writeJSON(w, http.StatusConflict, map[string]any{
		"error": "unfinished_refunds",
		"message": "This workspace has " + what + " not finished. " +
			"Wait until every refund is finished, retry it, or record that the money went back another way, then delete the workspace.",
		"count":   total,
		"refunds": list,
	})
}

// paymentReturnedOutside is the payment_status of a booking whose money went back to the
// booker another way than a Stripe refund. It is final: every refund statement asks for
// 'paid' or 'refunding', so nothing refunds such a booking again.
const paymentReturnedOutside = "returned_outside_stripe"

// refundRetry is the body of the retry route. The platform token names no person,
// so the caller has to: both values go to the log with the change.
type refundRetry struct {
	Actor  string `json:"actor"`
	Reason string `json:"reason"`
}

func (req *refundRetry) validate() string {
	req.Actor, req.Reason = strings.TrimSpace(req.Actor), strings.TrimSpace(req.Reason)
	if req.Actor == "" || utf8.RuneCountInString(req.Actor) > 200 {
		return "actor is required (1 to 200 characters): who is retrying this refund"
	}
	if req.Reason == "" || utf8.RuneCountInString(req.Reason) > 500 {
		return "reason is required (1 to 500 characters)"
	}
	return ""
}

// logLine puts a value from a request on one line for the log.
func logLine(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
}

// The only values a record of a returned payment takes: a work role, and the way the money
// went back. Migration 00081 has the same lists. ⛔ No free text: the record is kept when its
// workspace is deleted, so it must not be able to hold a person's name.
var (
	returnedActors  = []string{"finance", "support", "other"}
	returnedReasons = []string{"bank_transfer", "cash", "other"}
)

// refundReturned is the body of the route that records one.
type refundReturned struct {
	Actor  string `json:"actor"`
	Reason string `json:"reason"`
}

func (req *refundReturned) validate() string {
	if !slices.Contains(returnedActors, req.Actor) {
		return "actor must be one of: " + strings.Join(returnedActors, ", ")
	}
	if !slices.Contains(returnedReasons, req.Reason) {
		return "reason must be one of: " + strings.Join(returnedReasons, ", ")
	}
	return ""
}

// owedRefund is an unfinished refund that no attempt is working on.
type owedRefund struct {
	workspaceID, bookingID string
	intentID, currency     string
	amount                 int64
}

// lockOwedRefund reads a request about one unfinished refund into req, checks that nothing
// is trying that refund, and keeps it so until the transaction ends. When it answers the
// request itself, tx is nil; otherwise the caller has to end tx.
//
// The booking row and then the job row are locked before either is acted on, so a worker
// claiming the job at the same moment is seen as running, or finds the job or the booking
// changed.
func (h *Handler) lockOwedRefund(w http.ResponseWriter, r *http.Request, req interface{ validate() string },
	fail func(string, error)) (tx *db.Tx, owed owedRefund) {
	owed.workspaceID, owed.bookingID = r.PathValue("id"), r.PathValue("bookingId")
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := json.NewDecoder(r.Body).Decode(req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid JSON")
		return nil, owed
	}
	if msg := req.validate(); msg != "" {
		h.writeError(w, http.StatusBadRequest, msg)
		return nil, owed
	}
	ctx := r.Context()

	// READ COMMITTED by name, as in DeleteWorkspace: the job is read after a wait.
	locked, err := h.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		fail("begin tx", err)
		return nil, owed
	}
	defer func() {
		if tx == nil {
			_ = locked.Rollback()
		}
	}()

	var paymentStatus string
	var unfinished bool
	err = locked.QueryRowContext(ctx, `
		SELECT b.amount_paid_cents, b.amount_paid_currency, COALESCE(b.stripe_payment_intent_id, ''),
		       b.payment_status, (`+unfinishedRefundWhere+`)
		FROM bookings b WHERE b.workspace_id = ? AND b.id = ? FOR UPDATE`, owed.workspaceID, owed.bookingID).
		Scan(&owed.amount, &owed.currency, &owed.intentID, &paymentStatus, &unfinished)
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, http.StatusNotFound, "booking not found")
		return nil, owed
	}
	if err != nil {
		fail("read booking", err)
		return nil, owed
	}
	if !unfinished {
		message := "This booking has no unfinished refund."
		if paymentStatus == paymentReturnedOutside {
			message = "This booking has no unfinished refund: its payment is recorded as returned outside Stripe."
		}
		h.writeJSON(w, http.StatusConflict, map[string]any{"error": "no_unfinished_refund", "message": message})
		return nil, owed
	}

	var jobStatus string
	err = locked.QueryRowContext(ctx, `SELECT status FROM jobs WHERE workspace_id = ? AND id = ? FOR UPDATE`,
		owed.workspaceID, refundJobType+":"+owed.bookingID).Scan(&jobStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		fail("read job", err)
		return nil, owed
	}
	if jobStatus == "pending" || jobStatus == "running" {
		h.writeRefundInProgress(w)
		return nil, owed
	}
	return locked, owed
}

// RetryRefund handles POST /v1/platform/workspaces/{id}/refunds/{bookingId}/retry.
//
// It queues the stripe.refund job again with fresh attempts: one that failed for good, or
// one that was never queued. Stripe is not called here. The job keeps the refund's
// idempotency key, and once Stripe has forgotten that key, a refund it already made is
// still not made twice: the job asks for a full refund, which Stripe refuses on a charge
// already refunded, and stripe.Client.Refund then returns the refund that is there.
//
// Refused while an attempt is queued or running.
func (h *Handler) RetryRefund(w http.ResponseWriter, r *http.Request) {
	if !h.platformAuthorized(w, r) {
		return
	}
	ctx := r.Context()
	fail := func(what string, err error) {
		h.logger.ErrorContext(ctx, "platform: retry refund: "+what, "error", err, "booking_id", r.PathValue("bookingId"))
		h.writeError(w, http.StatusInternalServerError, "internal error")
	}
	var req refundRetry
	tx, owed := h.lockOwedRefund(w, r, &req, fail)
	if tx == nil {
		return
	}
	defer tx.Rollback() //nolint:errcheck
	workspaceID, bookingID := owed.workspaceID, owed.bookingID

	// A workspace restored from an export made before the record owes this refund again.
	var recorded int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM refunds_returned_outside
		 WHERE stripe_payment_intent_id = ?`, owed.intentID).Scan(&recorded); err != nil {
		fail("read the record", err)
		return
	}
	if recorded > 0 {
		h.writeJSON(w, http.StatusConflict, map[string]any{
			"error": "recorded_as_returned",
			"message": "This payment is recorded as returned outside Stripe, so it is not refunded again. " +
				"Send the returned request again to mark this booking with that record.",
		})
		return
	}

	// If the refund at Stripe failed, the job may make a new one in its place. It is this
	// refund's id that is allowed, so a new one that fails too needs a retry of its own.
	if _, err := tx.ExecContext(ctx, `UPDATE bookings SET stripe_refund_retry_of = stripe_refund_id
		 WHERE workspace_id = ? AND id = ?`, workspaceID, bookingID); err != nil {
		fail("allow a new refund", err)
		return
	}
	payload, _ := json.Marshal(map[string]string{"booking_id": bookingID})
	// With no row to lock above, the worker's sweep can queue the job first: the condition
	// leaves that one alone.
	queued, err := tx.ExecContext(ctx, `
		INSERT INTO jobs (id, workspace_id, type, payload, run_at, status, attempts, max_attempts)
		VALUES (?, ?, ?, ?, ?, 'pending', 0, ?)
		ON CONFLICT (id) DO UPDATE SET status = 'pending', attempts = 0,
			max_attempts = excluded.max_attempts, run_at = excluded.run_at,
			last_error = NULL, locked_until = NULL, finished_at = NULL
		WHERE jobs.status NOT IN ('pending', 'running')`,
		refundJobType+":"+bookingID, workspaceID, refundJobType, string(payload),
		time.Now().UTC().Format(time.RFC3339), refundJobMaxAttempts)
	if err != nil {
		fail("queue", err)
		return
	}
	if n, _ := queued.RowsAffected(); n == 0 {
		h.writeRefundInProgress(w)
		return
	}
	// Before the commit, so a retry the worker can act on always has its line. A failed
	// commit logs its own error after it.
	h.logger.WarnContext(ctx, "platform: retrying an unfinished refund by hand",
		"workspace_id", workspaceID, "booking_id", bookingID,
		"actor", logLine(req.Actor), "reason", logLine(req.Reason),
		"amount_paid_cents", owed.amount, "currency", owed.currency)
	if err := tx.Commit(); err != nil {
		fail("commit", err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"booking_id": bookingID, "state": "waiting"})
}

// ReturnRefund handles POST /v1/platform/workspaces/{id}/refunds/{bookingId}/returned.
//
// It records that the money of an unfinished refund went back to the booker another way,
// which Stripe cannot tell this server: a refund Stripe can never complete would otherwise
// keep its workspace for good. Nothing is sent to Stripe, neither here nor later.
//
// The record is written with the booking in one transaction and is there when the booking
// and its workspace are gone. The log line names the record, which has who and why.
//
// A payment has one record. A workspace restored from an export made before it owes the
// refund again: the booking is then marked with the record that is there, which stays as it is.
func (h *Handler) ReturnRefund(w http.ResponseWriter, r *http.Request) {
	if !h.platformAuthorized(w, r) {
		return
	}
	ctx := r.Context()
	fail := func(what string, err error) {
		h.logger.ErrorContext(ctx, "platform: record a returned payment: "+what, "error", err, "booking_id", r.PathValue("bookingId"))
		h.writeError(w, http.StatusInternalServerError, "internal error")
	}
	var req refundReturned
	tx, owed := h.lockOwedRefund(w, r, &req, fail)
	if tx == nil {
		return
	}
	defer tx.Rollback() //nolint:errcheck

	recordID, now := uid.New(), time.Now().UTC().Format(time.RFC3339)
	written, err := tx.ExecContext(ctx, `
		INSERT INTO refunds_returned_outside (id, workspace_id, booking_id, stripe_payment_intent_id,
			amount_cents, currency, actor, reason, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (stripe_payment_intent_id) DO NOTHING`,
		recordID, owed.workspaceID, owed.bookingID, owed.intentID,
		owed.amount, owed.currency, req.Actor, req.Reason, now)
	if err != nil {
		fail("write the record", err)
		return
	}
	n, err := written.RowsAffected()
	if err != nil {
		fail("write the record", err)
		return
	}
	existing, recordedAt := n == 0, now
	if existing {
		var same bool
		if err := tx.QueryRowContext(ctx, `
			SELECT id, created_at, booking_id = ? AND amount_cents = ? AND currency = ?
			FROM refunds_returned_outside WHERE stripe_payment_intent_id = ?`,
			owed.bookingID, owed.amount, owed.currency, owed.intentID).Scan(&recordID, &recordedAt, &same); err != nil {
			fail("read the record", err)
			return
		}
		if !same {
			h.writeJSON(w, http.StatusConflict, map[string]any{
				"error": "record_differs",
				"message": "This payment is already recorded as returned outside Stripe, for another booking, amount or currency. " +
					"Nothing was changed.",
				"record_id": recordID,
			})
			return
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE bookings SET payment_status = ?, updated_at = ?
		 WHERE workspace_id = ? AND id = ?`, paymentReturnedOutside, now, owed.workspaceID, owed.bookingID); err != nil {
		fail("update the booking", err)
		return
	}
	// Settled, so its job does not stay among the failed ones, which are never purged.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'done', finished_at = ?
		 WHERE workspace_id = ? AND id = ?`, now, owed.workspaceID, refundJobType+":"+owed.bookingID); err != nil {
		fail("settle the job", err)
		return
	}
	if err := tx.Commit(); err != nil {
		fail("commit", err)
		return
	}
	if existing {
		h.logger.WarnContext(ctx, "platform: booking marked again with an existing record of a payment returned outside Stripe",
			"workspace_id", owed.workspaceID, "booking_id", owed.bookingID, "record_id", recordID)
	} else {
		h.logger.WarnContext(ctx, "platform: payment recorded as returned outside Stripe",
			"workspace_id", owed.workspaceID, "booking_id", owed.bookingID, "record_id", recordID,
			"amount_paid_cents", owed.amount, "currency", owed.currency)
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"booking_id": owed.bookingID, "payment_status": paymentReturnedOutside, "record_id": recordID,
		"amount_paid_cents": owed.amount, "amount_paid_currency": owed.currency, "recorded_at": recordedAt,
		"existing_record": existing,
	})
}

// writeRefundInProgress refuses a change because an attempt is already queued or running.
func (h *Handler) writeRefundInProgress(w http.ResponseWriter) {
	h.writeJSON(w, http.StatusConflict, map[string]any{
		"error":   "refund_in_progress",
		"message": "A refund attempt for this booking is queued or running. Wait for it to finish.",
	})
}
