-- +goose NO TRANSACTION
-- +goose Up
-- Deleting a booking looks up its attendees, answers and webhook deliveries, and none of the three
-- tables had an index on booking_id: each deleted booking read each table to its end. Deleting a
-- workspace deletes all its bookings at once. Reading a booking's attendees and answers uses the
-- indexes too.
--
-- CONCURRENTLY, so that bookings can be made while an existing instance builds them; it cannot run
-- in a transaction. A build that is stopped half way leaves an invalid index behind, which
-- IF NOT EXISTS would take for a finished one, so each is dropped first.
DROP INDEX CONCURRENTLY IF EXISTS idx_booking_attendees_booking;
CREATE INDEX CONCURRENTLY idx_booking_attendees_booking ON booking_attendees (booking_id);
DROP INDEX CONCURRENTLY IF EXISTS idx_booking_answers_booking;
CREATE INDEX CONCURRENTLY idx_booking_answers_booking ON booking_answers (booking_id);
DROP INDEX CONCURRENTLY IF EXISTS idx_webhook_deliveries_booking;
CREATE INDEX CONCURRENTLY idx_webhook_deliveries_booking ON webhook_deliveries (booking_id);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS idx_webhook_deliveries_booking;
DROP INDEX CONCURRENTLY IF EXISTS idx_booking_answers_booking;
DROP INDEX CONCURRENTLY IF EXISTS idx_booking_attendees_booking;
