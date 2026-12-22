-- +goose Up
-- The worker's refund backstop (worker.Poll) looks for cancelled bookings still
-- paid or refunding on every poll. Only those rows are indexed, so the lookup
-- stays small however many bookings a workspace keeps.
CREATE INDEX IF NOT EXISTS idx_bookings_refund_due ON bookings (payment_status)
    WHERE status = 'cancelled' AND payment_status IN ('paid', 'refunding');

-- +goose Down
DROP INDEX IF EXISTS idx_bookings_refund_due;
