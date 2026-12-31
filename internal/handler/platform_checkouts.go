package handler

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/calnode/calnode/internal/db"
)

// checkoutSettleWindow is how long after a booking is made its checkout may still be under way:
// the checkout itself (checkoutHoldWindow), and time for Stripe's webhook. It is the age at which
// the worker releases a hold that was not paid.
const checkoutSettleWindow = 45 * time.Minute

// slowPaymentWindow is how long after a booking is made the outcome of its checkout is waited
// for. A bank debit takes up to about a week; the rest allows for events that arrive late. It
// ends the wait for one whose outcome Stripe never told us.
const slowPaymentWindow = 21 * 24 * time.Hour

// createdAfter is what a created_at less than window ago sorts after. It has no "Z": that
// sorts after the "." of a fraction, which would leave out the whole second it names.
func createdAfter(now time.Time, window time.Duration) string {
	return now.UTC().Add(-window).Format("2006-01-02T15:04:05")
}

// checkouts are a workspace's bookings a payment may still arrive for.
type checkouts struct {
	open     int
	underWay int       // of them, those we know the booker has paid with a method that takes longer
	over     time.Time // when the last of them is over, whatever Stripe says until then
}

// openCheckouts returns the bookings of the workspace that may still be paid for: a checkout
// Stripe has not told us the outcome of, and a booking inside its settle window whose checkout is
// not saved yet. A cancelled one counts: cancelling a booking does not close its page at Stripe,
// or call a bank debit back. It runs under lockWorkspaceForDelete, like unfinishedRefunds.
//
// The end of the hold says nothing about a bank debit: the event that names its payment intent
// (paymentUnderWay) may be the one that was lost. An expired or failed checkout ends the wait at
// once (closeCheckout).
func openCheckouts(ctx context.Context, tx *db.Tx, workspaceID string) (checkouts, error) {
	var c checkouts
	var newest, newestAtStripe string
	now := time.Now()
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(MAX(created_at), ''),
		       COALESCE(SUM(CASE WHEN stripe_payment_intent_id <> '' THEN 1 ELSE 0 END), 0),
		       COALESCE(MAX(CASE WHEN stripe_session_id <> '' OR stripe_payment_intent_id <> '' THEN created_at END), '')
		FROM bookings
		WHERE workspace_id = ? AND payment_status = 'pending'
		  AND (created_at > ? OR ((stripe_session_id <> '' OR stripe_payment_intent_id <> '') AND created_at > ?))`,
		workspaceID, createdAfter(now, checkoutSettleWindow), createdAfter(now, slowPaymentWindow)).
		Scan(&c.open, &newest, &c.underWay, &newestAtStripe); err != nil {
		return c, err
	}
	for _, last := range []struct {
		created string
		window  time.Duration
	}{{newest, checkoutSettleWindow}, {newestAtStripe, slowPaymentWindow}} {
		if last.created == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, last.created)
		if err != nil {
			return c, fmt.Errorf("created_at of an open checkout: %w", err)
		}
		// The next whole second, so that a caller who waits for exactly this time gets through.
		if at = at.Add(last.window).Truncate(time.Second).Add(time.Second); at.After(c.over) {
			c.over = at
		}
	}
	return c, nil
}

// writeOpenCheckouts answers a workspace delete refused because a payment may still arrive.
func (h *Handler) writeOpenCheckouts(w http.ResponseWriter, c checkouts) {
	what, whose := fmt.Sprintf("%d bookings", c.open), "their checkouts"
	if c.open == 1 {
		what, whose = "1 booking", "its checkout"
	}
	slow := ""
	if c.underWay > 0 {
		slow = fmt.Sprintf("For %d of them a payment is under way, which can take several days. ", c.underWay)
		if c.open == 1 {
			slow = "Its payment is under way, which can take several days. "
		}
	}
	at := c.over.UTC().Format(time.RFC3339)
	h.writeJSON(w, http.StatusConflict, map[string]any{
		"error": "open_checkouts",
		"message": "This workspace has " + what + " that can still be paid for. Nothing was deleted. " + slow +
			"Try again when Stripe has said how " + whose + " ended, at the latest after " + at + ".",
		"count":              c.open,
		"payments_under_way": c.underWay,
		"retry_at":           at,
	})
}
