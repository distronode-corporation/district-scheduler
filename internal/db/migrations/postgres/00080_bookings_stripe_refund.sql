-- +goose Up
-- A refund Stripe accepts can stay pending for days and can still fail (#154), so its id is
-- kept until it has ended, and its status is read again.
--
-- stripe_refund_id is the booking's latest refund at Stripe. stripe_refund_retry_of is the
-- failed refund an operator allowed a new one for (POST .../refunds/{bookingId}/retry).
-- A version without these columns ignores them; both are empty on existing bookings.
ALTER TABLE bookings ADD COLUMN stripe_refund_id TEXT NOT NULL DEFAULT '';
ALTER TABLE bookings ADD COLUMN stripe_refund_retry_of TEXT NOT NULL DEFAULT '';
-- Stripe's refund events find their booking by this id.
CREATE INDEX IF NOT EXISTS idx_bookings_stripe_refund ON bookings (stripe_refund_id)
    WHERE stripe_refund_id <> '';

-- +goose Down
DROP INDEX IF EXISTS idx_bookings_stripe_refund;
ALTER TABLE bookings DROP COLUMN stripe_refund_retry_of;
ALTER TABLE bookings DROP COLUMN stripe_refund_id;
