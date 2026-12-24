package handler

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/calnode/calnode/internal/db"
)

// checkoutSettleWindow is how long after a booking is made its payment may still arrive: the
// checkout itself (checkoutHoldWindow), and time for Stripe's webhook. It is the age at which
// the worker releases a hold that was not paid.
const checkoutSettleWindow = 45 * time.Minute

// checkoutCutoff is what a created_at still inside the window sorts after. It has no "Z": that
// sorts after the "." of a fraction, which would leave out the whole second it names.
func checkoutCutoff(now time.Time) string {
	return now.UTC().Add(-checkoutSettleWindow).Format("2006-01-02T15:04:05")
}

// openCheckouts returns how many bookings of the workspace may still be paid for, and when
// the last of them is over. A cancelled one counts: cancelling a booking does not close its
// page at Stripe. It runs under lockWorkspaceForDelete, like unfinishedRefunds.
func openCheckouts(ctx context.Context, tx *db.Tx, workspaceID string) (int, time.Time, error) {
	var n int
	var newest string
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(MAX(created_at), '') FROM bookings
		WHERE workspace_id = ? AND payment_status = 'pending' AND created_at > ?`,
		workspaceID, checkoutCutoff(time.Now())).Scan(&n, &newest); err != nil {
		return 0, time.Time{}, err
	}
	if n == 0 {
		return 0, time.Time{}, nil
	}
	created, err := time.Parse(time.RFC3339Nano, newest)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("created_at of an open checkout: %w", err)
	}
	// The next whole second, so that a caller who waits for exactly this time gets through.
	return n, created.Add(checkoutSettleWindow).Truncate(time.Second).Add(time.Second), nil
}

// writeOpenCheckouts answers a workspace delete refused because a payment may still arrive.
func (h *Handler) writeOpenCheckouts(w http.ResponseWriter, n int, retryAt time.Time) {
	what := fmt.Sprintf("%d bookings", n)
	if n == 1 {
		what = "1 booking"
	}
	at := retryAt.UTC().Format(time.RFC3339)
	h.writeJSON(w, http.StatusConflict, map[string]any{
		"error": "open_checkouts",
		"message": "This workspace has " + what + " that can still be paid for. " +
			"Nothing was deleted. Try again after " + at + ".",
		"count":    n,
		"retry_at": at,
	})
}
