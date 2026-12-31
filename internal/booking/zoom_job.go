package booking

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/calnode/calnode/internal/uid"
)

// ZoomDeleteJob is the worker job that deletes the Zoom meeting of a cancelled booking. Its
// id is ZoomDeleteJob, a colon and the booking id, so a booking gets one.
const ZoomDeleteJob = "zoom.delete"

// ZoomMoveJob is the worker job that moves a booking's Zoom meeting to the booking's time.
const ZoomMoveJob = "zoom.move"

// zoomDeleteMaxAttempts bounds the retries: with the worker's backoff ten attempts cover
// about 45 minutes, as for a refund. A job that runs out is failed, with the last error, and
// is purged after 30 days like any other; the booking keeps its zoom_meeting_id.
const zoomDeleteMaxAttempts = 10

// zoomMoveMaxAttempts is the same for a move.
const zoomMoveMaxAttempts = 10

// execer is the handle or a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// QueueZoomDeletion queues the deletion of a booking's Zoom meeting, if the booking is
// cancelled and has one. It runs a minute out, so that it does not race the attempt made
// with the cancellation.
func QueueZoomDeletion(ctx context.Context, ex execer, bookingID string) error {
	payload, err := json.Marshal(map[string]string{"booking_id": bookingID})
	if err != nil {
		return fmt.Errorf("booking: queue zoom deletion: %w", err)
	}
	_, err = ex.ExecContext(ctx, `
		INSERT INTO jobs (id, workspace_id, type, payload, run_at, status, attempts, max_attempts)
		SELECT '`+ZoomDeleteJob+`:' || id, workspace_id, '`+ZoomDeleteJob+`', ?, ?, 'pending', 0, ?
		FROM bookings
		WHERE id = ? AND status = 'cancelled' AND COALESCE(zoom_meeting_id, '') <> ''
		ON CONFLICT DO NOTHING`,
		string(payload), time.Now().UTC().Add(time.Minute).Format(time.RFC3339), zoomDeleteMaxAttempts, bookingID)
	if err != nil {
		return fmt.Errorf("booking: queue zoom deletion: %w", err)
	}
	return nil
}

// zoomMovePayload names a move by the time the booking was moved to, so that a later move gets a
// job of its own while this one's is running. The job itself uses the booking's time of then.
func zoomMovePayload(bookingID string, start, end time.Time) (string, error) {
	payload, err := json.Marshal(map[string]string{"booking_id": bookingID,
		"start_at": start.UTC().Format(time.RFC3339Nano), "end_at": end.UTC().Format(time.RFC3339Nano)})
	return string(payload), err
}

// QueueZoomMove queues moving a booking's Zoom meeting to start and end, if the booking stands and
// has a meeting. The job runs no earlier than wait from now.
func QueueZoomMove(ctx context.Context, ex execer, bookingID string, start, end time.Time, wait time.Duration) error {
	payload, err := zoomMovePayload(bookingID, start, end)
	if err != nil {
		return fmt.Errorf("booking: queue zoom move: %w", err)
	}
	if _, err := ex.ExecContext(ctx, `
		INSERT INTO jobs (id, workspace_id, type, payload, run_at, status, attempts, max_attempts)
		SELECT ?, workspace_id, '`+ZoomMoveJob+`', ?, ?, 'pending', 0, ?
		FROM bookings
		WHERE id = ? AND status <> 'cancelled' AND COALESCE(zoom_meeting_id, '') <> ''
		ON CONFLICT DO NOTHING`,
		uid.New(), payload, time.Now().UTC().Add(wait).Format(time.RFC3339), zoomMoveMaxAttempts, bookingID); err != nil {
		return fmt.Errorf("booking: queue zoom move: %w", err)
	}
	return nil
}

// ZoomMoved removes the queued move to start and end, which has been made already.
func ZoomMoved(ctx context.Context, ex execer, bookingID string, start, end time.Time) error {
	payload, err := zoomMovePayload(bookingID, start, end)
	if err != nil {
		return fmt.Errorf("booking: drop zoom move: %w", err)
	}
	if _, err := ex.ExecContext(ctx,
		`DELETE FROM jobs WHERE type = ? AND payload = ? AND status = 'pending'`, ZoomMoveJob, payload); err != nil {
		return fmt.Errorf("booking: drop zoom move: %w", err)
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
