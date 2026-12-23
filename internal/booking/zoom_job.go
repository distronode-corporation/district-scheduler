package booking

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// ZoomDeleteJob is the worker job that deletes the Zoom meeting of a cancelled booking. Its
// id is ZoomDeleteJob, a colon and the booking id, so a booking gets one.
const ZoomDeleteJob = "zoom.delete"

// zoomDeleteMaxAttempts bounds the retries: with the worker's backoff ten attempts cover
// about 45 minutes, as for a refund. A job that runs out stays in jobs as failed, with the
// last error.
const zoomDeleteMaxAttempts = 10

// execer is the handle or a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// QueueZoomDeletion queues the deletion of a booking's Zoom meeting, if the booking is
// cancelled and has one. It runs a minute out, so that it does not race the attempt made
// with the cancellation.
func QueueZoomDeletion(ctx context.Context, ex execer, bookingID string) error {
	_, err := ex.ExecContext(ctx, `
		INSERT INTO jobs (id, workspace_id, type, payload, run_at, status, attempts, max_attempts)
		SELECT '`+ZoomDeleteJob+`:' || id, workspace_id, '`+ZoomDeleteJob+`',
		       '{"booking_id":"' || id || '"}', ?, 'pending', 0, ?
		FROM bookings
		WHERE id = ? AND status = 'cancelled' AND COALESCE(zoom_meeting_id, '') <> ''
		ON CONFLICT DO NOTHING`,
		time.Now().UTC().Add(time.Minute).Format(time.RFC3339), zoomDeleteMaxAttempts, bookingID)
	if err != nil {
		return fmt.Errorf("booking: queue zoom deletion: %w", err)
	}
	return nil
}

// execCancel runs the UPDATE that cancels bookingID and, in the same transaction, queues the
// deletion of its Zoom meeting: a process that stops right after the cancellation still
// deletes the meeting later. It returns how many rows the UPDATE changed.
func (s *Service) execCancel(ctx context.Context, bookingID, update string, args ...any) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.ExecContext(ctx, update, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	if err := QueueZoomDeletion(ctx, tx, bookingID); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}
