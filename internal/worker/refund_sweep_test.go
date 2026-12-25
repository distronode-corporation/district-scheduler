package worker_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/dbtest"
	"github.com/calnode/calnode/internal/worker"
)

// TestWorker_queuesARefundForACancelledPaidBookingWithNone: with the sweep switched on
// (REFUND_SWEEP_ENABLED), a cancelled booking still marked paid (or refunding) with no
// stripe.refund job gets one, under the id the handler uses; other bookings, old ones,
// one whose job already ran out and one whose payment is recorded as returned outside Stripe
// are left.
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
		{"bk-recorded-as-returned", "cancelled", "paid", "pi_7", recent},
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

	if _, err := database.ExecContext(ctx, `
		INSERT INTO refunds_returned_outside (id, workspace_id, booking_id, stripe_payment_intent_id, amount_cents, currency, actor, reason, created_at)
		VALUES ('rec', 'default', 'bk-recorded-as-returned', 'pi_7', 5000, 'usd', 'finance', 'cash', ?)`, recent); err != nil {
		t.Fatal(err)
	}

	w := worker.New(database, svc, slog.Default(), worker.WithRefundSweep(true))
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
	if err := rows.Err(); err != nil {
		t.Fatal(err)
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
		  AND (b.updated_at > ? OR b.created_at > ?)
		  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.id = 'stripe.refund:' || b.id)
		  AND NOT EXISTS (SELECT 1 FROM refunds_returned_outside r
		                  WHERE r.stripe_payment_intent_id = b.stripe_payment_intent_id)`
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
		if err := rows.Err(); err != nil {
			t.Fatal(err)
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
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(plan, "idx_bookings_refund_due") {
		t.Fatalf("the refund sweep does not use idx_bookings_refund_due:\n%s", plan)
	}
}

// lockedBuffer is a log sink safe for the worker's logger.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestWorker_refundSweepReportsOnlyByDefault: without WithRefundSweep the backstop
// queues no refund. It logs each due booking once, with its id, amount, currency and
// change time and nothing about the booker, and leaves a refund the cancel path
// already queued alone (that booking is not reported).
func TestWorker_refundSweepReportsOnlyByDefault(t *testing.T) {
	database, svc := setup(t)
	ctx := context.Background()
	recent := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := database.ExecContext(ctx,
		`INSERT INTO event_types (id, user_id, slug, name, duration_minutes) VALUES ('et-p','host-01','paid','Paid',30)`); err != nil {
		t.Fatal(err)
	}
	for i, b := range []struct{ id, payment string }{
		{"bk-due", "paid"},
		{"bk-stuck", "refunding"},
		{"bk-queued", "paid"},
		{"bk-done", "refunded"},
	} {
		start := time.Now().UTC().Add(time.Duration(48+i) * time.Hour).Format(time.RFC3339)
		if _, err := database.ExecContext(ctx, `
			INSERT INTO bookings (id, event_type_id, host_id, start_at, end_at, status, payment_status,
			                      stripe_payment_intent_id, amount_paid_cents, amount_paid_currency, created_at, updated_at)
			VALUES (?, 'et-p', 'host-01', ?, ?, 'cancelled', ?, 'pi_x', 4200, 'cad', ?, ?)`,
			b.id, start, start, b.payment, recent, recent); err != nil {
			t.Fatalf("booking %s: %v", b.id, err)
		}
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO booking_attendees (id, booking_id, name, email, iana_timezone, is_organizer)
		VALUES ('att-due', 'bk-due', 'Booker Person', 'booker@example.com', 'UTC', 1)`); err != nil {
		t.Fatal(err)
	}
	// The cancel path's own job for bk-queued, a minute out as the handler queues it.
	later := time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	if _, err := database.ExecContext(ctx, `
		INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
		VALUES ('stripe.refund:bk-queued', 'stripe.refund', '{"booking_id":"bk-queued"}', ?, 'pending', 0, 10)`, later); err != nil {
		t.Fatal(err)
	}

	var logs lockedBuffer
	w := worker.New(database, svc, slog.New(slog.NewTextHandler(&logs, nil)))
	if w.RefundSweep() {
		t.Fatal("the refund sweep is on by default; want report-only")
	}
	w.Poll(ctx)
	w.Poll(ctx) // each booking is reported once, not on every poll

	var jobs int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE type = 'stripe.refund'`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 1 {
		t.Fatalf("stripe.refund jobs = %d in report-only mode; want only the cancel path's 1", jobs)
	}
	var status string
	if err := database.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = 'stripe.refund:bk-queued'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "pending" {
		t.Fatalf("the cancel path's refund job is %q; want it left pending", status)
	}

	out := logs.String()
	var reports []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "refund due (report only)") {
			reports = append(reports, line)
		}
	}
	if len(reports) != 2 {
		t.Fatalf("report lines = %d; want 2 (bk-due and bk-stuck, once each):\n%s", len(reports), strings.Join(reports, "\n"))
	}
	for _, want := range []string{"booking_id=bk-due", "booking_id=bk-stuck"} {
		if !strings.Contains(strings.Join(reports, "\n"), want) {
			t.Errorf("no report for %s", want)
		}
	}
	for _, line := range reports {
		for _, field := range []string{"workspace=default", "amount_paid_cents=4200", "currency=cad", "updated_at=" + recent} {
			if !strings.Contains(line, field) {
				t.Errorf("report %q lacks %s", line, field)
			}
		}
	}
	for _, leak := range []string{"bk-queued", "bk-done", "booker@example.com", "Booker Person", "pi_x"} {
		if strings.Contains(strings.Join(reports, "\n"), leak) {
			t.Errorf("a report line carries %q", leak)
		}
	}

	// A booking that leaves the due set is forgotten, so what the worker remembers stays
	// bounded by the window: bk-due gets a job (no longer due), loses it (due again),
	// and is reported a second time.
	if _, err := database.ExecContext(ctx, `
		INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
		VALUES ('stripe.refund:bk-due', 'stripe.refund', '{"booking_id":"bk-due"}', ?, 'pending', 0, 10)`, later); err != nil {
		t.Fatal(err)
	}
	w.Poll(ctx)
	if _, err := database.ExecContext(ctx, `DELETE FROM jobs WHERE id = 'stripe.refund:bk-due'`); err != nil {
		t.Fatal(err)
	}
	w.Poll(ctx)
	if n := strings.Count(logs.String(), "booking_id=bk-due "); n != 2 {
		t.Fatalf("bk-due reported %d times; want 2 (once, then again after it left the due set and came back)", n)
	}
	if n := strings.Count(logs.String(), "booking_id=bk-stuck "); n != 1 {
		t.Fatalf("bk-stuck reported %d times; want 1 (it stayed due)", n)
	}
}

// TestWorker_keepsAFailedRefundJob: the 30-day purge drops finished jobs, but not a
// refund that ran out of attempts, which an operator still has to settle.
func TestWorker_keepsAFailedRefundJob(t *testing.T) {
	database, svc := setup(t)
	ctx := context.Background()
	old := time.Now().UTC().Add(-60 * 24 * time.Hour).Format(time.RFC3339Nano)
	for _, j := range []struct{ id, typ, status string }{
		{"stripe.refund:bk-failed", "stripe.refund", "failed"},
		{"stripe.refund:bk-done", "stripe.refund", "done"},
		{"other-failed", "webhook.deliver", "failed"},
	} {
		if _, err := database.ExecContext(ctx, `
			INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts, finished_at)
			VALUES (?, ?, '{}', ?, ?, 10, 10, ?)`, j.id, j.typ, old, j.status, old); err != nil {
			t.Fatal(err)
		}
	}
	worker.New(database, svc, slog.Default()).Poll(ctx)
	rows, err := database.QueryContext(ctx, `SELECT id FROM jobs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var left []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		left = append(left, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0] != "stripe.refund:bk-failed" {
		t.Fatalf("jobs left = %v; want only stripe.refund:bk-failed", left)
	}
}
