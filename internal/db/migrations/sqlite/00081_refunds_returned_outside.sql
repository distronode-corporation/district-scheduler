-- +goose Up
-- A cancelled booking's payment that went back to the booker without Stripe (#150): who said
-- so, why, when, and how much. The platform route .../refunds/{bookingId}/returned writes it.
--
-- The record has to be there when the booking and its workspace are gone, so neither id is a
-- foreign key. A payment has one record: a workspace restored from an older export can owe the
-- same booking again, and is then marked with the record that is there.
--
-- actor is a work role and reason the way the money went back. The CHECKs keep free text out:
-- a row that outlives the workspace must not be able to hold a name.
CREATE TABLE IF NOT EXISTS refunds_returned_outside (
    id                       TEXT PRIMARY KEY,
    workspace_id             TEXT NOT NULL,
    booking_id               TEXT NOT NULL,
    stripe_payment_intent_id TEXT NOT NULL UNIQUE,
    amount_cents             INTEGER NOT NULL,
    currency                 TEXT NOT NULL,
    actor                    TEXT NOT NULL CHECK (actor IN ('finance', 'support', 'other')),
    reason                   TEXT NOT NULL CHECK (reason IN ('bank_transfer', 'cash', 'other')),
    created_at               TEXT NOT NULL
);

-- +goose Down
-- The table stays: it is the only record of where that money went, and a version without
-- this migration does not read it.
SELECT 1;
