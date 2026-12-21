package worker_test

import (
	"context"
	"testing"
	"time"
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
	var status string
	if err := database.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = 'stripe.refund:bk-exhausted'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "failed" {
		t.Fatalf("the exhausted refund job is %q; want it left failed", status)
	}
}
