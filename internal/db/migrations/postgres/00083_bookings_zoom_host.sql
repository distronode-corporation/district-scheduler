-- +goose Up
-- Whose Zoom account a booking's meeting is on. A reassignment changes host_id, not the meeting.
--
-- zoom_host_id is the user it was made for. zoom_connected_at is the created_at of the
-- zoom_connections row it was made with: the same user can connect another Zoom account later.
-- Empty means not known: the meeting is older than this migration, or was made by a version
-- without it. Such a version ignores both columns.
ALTER TABLE bookings ADD COLUMN zoom_host_id TEXT NOT NULL DEFAULT '';
ALTER TABLE bookings ADD COLUMN zoom_connected_at TEXT COLLATE "C" NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE bookings DROP COLUMN zoom_connected_at;
ALTER TABLE bookings DROP COLUMN zoom_host_id;
