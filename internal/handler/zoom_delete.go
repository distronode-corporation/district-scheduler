package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/calnode/calnode/internal/booking"
)

// zoomDeleteTimeout bounds one attempt of JobDeleteZoomMeeting. Saving a renewed token has 10
// seconds of its own (oauthstore), and both have to fit in the worker's 30-second job lock,
// past which the job is taken for crashed.
const zoomDeleteTimeout = 15 * time.Second

// JobDeleteZoomMeeting (worker job) deletes the Zoom meeting of a cancelled booking. The
// job is queued with the cancellation (booking.QueueZoomDeletion), which also tries once by
// itself: this finds the meeting gone, or tries again.
func (h *Handler) JobDeleteZoomMeeting(ctx context.Context, workspaceID, payload string) error {
	// Scoped first, before anything reads a row: the worker calls this on the
	// unbound receiver (see JobNotetakerTranscribe).
	h = h.workspaceForJob(workspaceID)
	var p struct {
		BookingID string `json:"booking_id"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil || p.BookingID == "" {
		return nil // a payload no retry can fix
	}
	ctx, cancel := context.WithTimeout(ctx, zoomDeleteTimeout)
	defer cancel()
	return h.deleteZoomMeeting(ctx, p.BookingID)
}

// deleteZoomMeeting deletes the Zoom meeting of a cancelled booking and then clears its id,
// so that zoom_meeting_id is set only while there is a meeting to delete. A booking that is
// not cancelled, or has no meeting, needs nothing.
func (h *Handler) deleteZoomMeeting(ctx context.Context, bookingID string) error {
	var hostID, meetingID string
	err := h.db.QueryRowContext(ctx, `
		SELECT host_id, zoom_meeting_id FROM bookings
		WHERE id = ? AND status = 'cancelled' AND COALESCE(zoom_meeting_id, '') <> ''`,
		bookingID).Scan(&hostID, &meetingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("zoom: read meeting: %w", err)
	}
	zc, err := h.loadZoom(ctx)
	if err != nil {
		return fmt.Errorf("zoom: read settings: %w", err)
	}
	if zc == nil {
		return errors.New("zoom: not configured")
	}
	if err := zc.DeleteMeeting(ctx, hostID, meetingID); err != nil {
		return err
	}
	_, err = h.db.ExecContext(ctx,
		`UPDATE bookings SET zoom_meeting_id = '' WHERE id = ? AND zoom_meeting_id = ?`, bookingID, meetingID)
	return err
}

// saveZoomMeeting stores the meeting Zoom made for a booking. The booking can have been
// cancelled during that call, and its cancellation then found no meeting to delete: the
// deletion is queued in the same transaction. It has its own time, because the meeting exists
// by now.
func (h *Handler) saveZoomMeeting(bookingID, joinURL, meetingID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx,
		`UPDATE bookings SET location_value = ?, zoom_meeting_id = ? WHERE id = ?`,
		joinURL, meetingID, bookingID); err != nil {
		return err
	}
	if err := booking.QueueZoomDeletion(ctx, tx, bookingID); err != nil {
		return err
	}
	return tx.Commit()
}
