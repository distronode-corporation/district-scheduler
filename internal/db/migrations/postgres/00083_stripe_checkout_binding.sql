-- +goose Up
-- Persist the price authorized when a Checkout Session is created. Event-type prices are
-- mutable, so they cannot safely authorize a later completion event.
ALTER TABLE bookings ADD COLUMN stripe_expected_amount_cents INTEGER NOT NULL DEFAULT 0;
ALTER TABLE bookings ADD COLUMN stripe_expected_currency TEXT NOT NULL DEFAULT '';

-- Preserve in-flight checkouts created before these columns existed. This is the best
-- available expected value for those sessions; all new sessions write the exact value.
UPDATE bookings
SET stripe_expected_amount_cents = COALESCE((
        SELECT price_cents FROM event_types WHERE event_types.id = bookings.event_type_id
    ), 0),
    stripe_expected_currency = COALESCE((
        SELECT currency FROM event_types WHERE event_types.id = bookings.event_type_id
    ), '')
WHERE payment_status = 'pending' AND stripe_session_id <> '';

-- +goose Down
-- Deliberately a no-op, mirroring SQLite so both dialects retain the same schema.
