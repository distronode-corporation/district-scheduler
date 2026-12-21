package worker_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/dbtest"
)

// TestWorker_queuesARefundForACancelledPaidBookingWithNone: a cancelled booking still
// marked paid (or refunding) with no stripe.refund job gets one, under the id the
// handler uses; other bookings, old ones, and one whose job already ran out are left.
func TestWorker_queuesARefundForACancelledPaidBookingWithNone(t *testing.T) {
	database, svc := setup(t)
	ctx := context.Background()
	recent := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	old := time.Now().UTC().Add(-8 * 24 * time.Hour).Format(time.RFC3339Nano)
	if _, err := database.ExecContext(ctx,
		`INSERT INTO event_types (id, user_id, slug, name, duration_minutes) VALUES ('et-p','host-01','paid','Paid',30)`); err != nil {
		t.Fatal(err)
	}
	for _, b := range []struct{ id, status, payment, intent, changed string }{
		{"bk-missed", "cancelled", "paid", "pi_1", recent},
		{"bk-stuck", "cancelled", "refunding", "pi_2", recent},
		{"bk-live", "confirmed", "paid", "pi_3", recent},
		{"bk-done", "cancelled", "refunded", "pi_4", recent},
		{"bk-free", "cancelled", "none", "", recent},
		{"bk-nointent", "cancelled", "paid", "", recent},
		{"bk-old", "cancelled", "paid", "pi_5", old},
		{"bk-exhausted", "cancelled", "paid", "pi_6", recent},
	} {
		start := time.Now().UTC().Add(48 * time.Hour).Add(time.Duration(len(b.id)) * time.Hour).Format(time.RFC3339)
		if _, err := database.ExecContext(ctx, `
			INSERT INTO bookings (id, event_type_id, host_id, start_at, end_at, status, payment_status,
			                      stripe_payment_intent_id, created_at, updated_at)
			VALUES (?, 'et-p', 'host-01', ?, ?, ?, ?, ?, ?, ?)`,
			b.id, start, start, b.status, b.payment, b.intent, b.changed, b.changed); err != nil {
			t.Fatalf("booking %s: %v", b.id, err)
		}
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts, finished_at)
		VALUES ('stripe.refund:bk-exhausted', 'stripe.refund', '{"booking_id":"bk-exhausted"}', ?, 'failed', 10, 10, ?)`,
		recent, recent); err != nil {
		t.Fatal(err)
	}

	w := newWorker(t, database, svc)
	w.Poll(ctx)
	w.Poll(ctx) // a second sweep queues nothing more

	rows, err := database.QueryContext(ctx,
		`SELECT id, payload, workspace_id, max_attempts FROM jobs WHERE type = 'stripe.refund' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id, payload, ws string
		var maxAttempts int
		if err := rows.Scan(&id, &payload, &ws, &maxAttempts); err != nil {
			t.Fatal(err)
		}
		if ws != "default" || maxAttempts != 10 {
			t.Errorf("job %s: workspace %q, max_attempts %d; want default, 10", id, ws, maxAttempts)
		}
		got[id] = payload
	}
	want := map[string]string{
		"stripe.refund:bk-exhausted": `{"booking_id":"bk-exhausted"}`,
		"stripe.refund:bk-missed":    `{"booking_id":"bk-missed"}`,
		"stripe.refund:bk-stuck":     `{"booking_id":"bk-stuck"}`,
	}
	if len(got) != len(want) {
		t.Fatalf("stripe.refund jobs = %v; want %v", got, want)
	}
	for id, payload := range want {
		if got[id] != payload {
			t.Errorf("job %s payload = %q; want %q", id, got[id], payload)
		}
	}
	// Queued a minute out, so a sweep never overlaps an inline refund still claiming.
	var due int
	if err := database.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM jobs WHERE id = 'stripe.refund:bk-missed' AND status = 'pending' AND attempts = 0 AND run_at > ?`,
		time.Now().UTC().Format(time.RFC3339)).Scan(&due); err != nil {
		t.Fatal(err)
	}
	if due != 1 {
		t.Fatal("the swept refund job is not pending a minute out")
	}
	var status string
	if err := database.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = 'stripe.refund:bk-exhausted'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "failed" {
		t.Fatalf("the exhausted refund job is %q; want it left failed", status)
	}
}

// TestWorker_refundSweepUsesItsIndex: the sweep runs on every poll, so its lookup
// must use the partial index on refund-due bookings, not scan the table.
func TestWorker_refundSweepUsesItsIndex(t *testing.T) {
	database, _ := setup(t)
	ctx := context.Background()
	query := `SELECT b.id FROM bookings b
		WHERE b.status = 'cancelled' AND b.payment_status IN ('paid', 'refunding')
		  AND COALESCE(b.stripe_payment_intent_id, '') <> ''
		  AND (b.updated_at > ? OR b.created_at > ?)`
	plan := ""
	if dbtest.PostgresDSN() != "" {
		// One transaction, so the setting and the EXPLAIN share a connection. With
		// seqscan off the planner shows whether the index can serve the query at all,
		// which on an empty test table it would otherwise not bother to.
		tx, err := database.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.QueryContext(ctx, `EXPLAIN `+query, "x", "x")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan += line + "\n"
		}
	} else {
		rows, err := database.QueryContext(ctx, `EXPLAIN QUERY PLAN `+query, "x", "x")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plan += detail + "\n"
		}
	}
	if !strings.Contains(plan, "idx_bookings_refund_due") {
		t.Fatalf("the refund sweep does not use idx_bookings_refund_due:\n%s", plan)
	}
}
