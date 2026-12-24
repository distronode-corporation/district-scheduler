package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/calnode/calnode/internal/db"
)

// Unfinished refunds on the platform API: what keeps a workspace from being deleted, and
// the way to queue one again that will not finish by itself.
//
// Platform-wrapped like the rest of the platform API, so h.db is unscoped and every
// statement names workspace_id.

// unfinishedRefundWhere is a booking whose money is held and is owed back: cancelled,
// paid, and not refunded, whatever its stripe.refund job says and however old it is. It is
// the worker's refundDueWhere without the 7-day window and without the "no job" condition.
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
			"Wait until every refund is finished, or retry it, then delete the workspace.",
		"count":   total,
		"refunds": list,
	})
}

// refundRetry is the body of the route below. The platform token names no person,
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

// RetryRefund handles POST /v1/platform/workspaces/{id}/refunds/{bookingId}/retry.
//
// It queues the stripe.refund job again with fresh attempts: one that failed for good, or
// one that was never queued. Stripe is not called here. The job keeps the refund's
// idempotency key, and once Stripe has forgotten that key, a refund it already made is
// still not made twice: the job asks for a full refund, which Stripe refuses on a charge
// already refunded, and stripe.Client.Refund then returns the refund that is there.
//
// Refused while an attempt is queued or running. The booking row and then the job row are
// locked before either is acted on, so a worker claiming the job at the same moment is seen
// as running, or finds the job changed.
func (h *Handler) RetryRefund(w http.ResponseWriter, r *http.Request) {
	if !h.platformAuthorized(w, r) {
		return
	}
	workspaceID, bookingID := r.PathValue("id"), r.PathValue("bookingId")
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var req refundRetry
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if msg := req.validate(); msg != "" {
		h.writeError(w, http.StatusBadRequest, msg)
		return
	}
	ctx := r.Context()
	fail := func(what string, err error) {
		h.logger.ErrorContext(ctx, "platform: retry refund: "+what, "error", err, "booking_id", bookingID)
		h.writeError(w, http.StatusInternalServerError, "internal error")
	}

	// READ COMMITTED by name, as in DeleteWorkspace: the job is read after a wait.
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		fail("begin tx", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck

	var currency string
	var amount int64
	var unfinished bool
	err = tx.QueryRowContext(ctx, `
		SELECT b.amount_paid_cents, b.amount_paid_currency, (`+unfinishedRefundWhere+`)
		FROM bookings b WHERE b.workspace_id = ? AND b.id = ? FOR UPDATE`, workspaceID, bookingID).
		Scan(&amount, &currency, &unfinished)
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, http.StatusNotFound, "booking not found")
		return
	}
	if err != nil {
		fail("read booking", err)
		return
	}
	if !unfinished {
		h.writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "no_unfinished_refund",
			"message": "This booking has no unfinished refund.",
		})
		return
	}

	var jobStatus string
	err = tx.QueryRowContext(ctx, `SELECT status FROM jobs WHERE workspace_id = ? AND id = ? FOR UPDATE`,
		workspaceID, refundJobType+":"+bookingID).Scan(&jobStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		fail("read job", err)
		return
	}
	if jobStatus == "pending" || jobStatus == "running" {
		h.writeRefundInProgress(w)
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
		"actor", req.Actor, "reason", req.Reason,
		"amount_paid_cents", amount, "currency", currency)
	if err := tx.Commit(); err != nil {
		fail("commit", err)
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"booking_id": bookingID, "state": "waiting"})
}

// writeRefundInProgress refuses a retry because an attempt is already queued or running.
func (h *Handler) writeRefundInProgress(w http.ResponseWriter) {
	h.writeJSON(w, http.StatusConflict, map[string]any{
		"error":   "refund_in_progress",
		"message": "A refund attempt for this booking is queued or running. Wait for it to finish.",
	})
}
