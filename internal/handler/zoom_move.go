package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/zoom"
)

// maxZoomMoves bounds how often one attempt moves a meeting whose booking keeps moving.
const maxZoomMoves = 3

// JobMoveZoomMeeting (worker job) moves the Zoom meeting of a booking to the booking's time. The
// job is queued in the transaction that moves the booking (booking.QueueZoomMove), whose side
// effects also try once by themselves and drop the job when that works. A meeting that was being
// made while its booking moved gets the same job.
func (h *Handler) JobMoveZoomMeeting(ctx context.Context, workspaceID, payload string) error {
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
	return h.moveZoomMeeting(ctx, p.BookingID)
}

// rescheduleZoomMeeting moves the Zoom meeting of b, which was moved to the time it has, and drops
// the job for that move. The join URL is unchanged. A failure is only logged here: the job queued
// with the move tries again (JobMoveZoomMeeting).
func (h *Handler) rescheduleZoomMeeting(b *booking.Booking) {
	ctx, cancel := networkCtx()
	defer cancel()
	if err := h.moveZoomMeeting(ctx, b.ID); err != nil {
		h.logger.Error("zoom: move meeting on reschedule; the worker will try again", "error", err, "booking_id", b.ID)
		return
	}
	dbCtx, done := localCtx()
	defer done()
	if err := booking.ZoomMoved(dbCtx, h.db, b.ID, b.StartAt, b.EndAt); err != nil {
		h.logger.Error("zoom: drop the queued move", "error", err, "booking_id", b.ID)
	}
}

// moveZoomMeeting gives a booking's Zoom meeting the booking's time. A booking that is cancelled,
// or has no meeting, needs nothing.
//
// The booking is read again after each move, because it can have moved meanwhile. Two moves at
// once therefore end with the booking's time, whichever Zoom applied last: the one that applied an
// older time sees the newer one here.
func (h *Handler) moveZoomMeeting(ctx context.Context, bookingID string) error {
	var used [2]time.Time
	for moves := 0; ; moves++ {
		var hostID, meetingID, startAt, endAt string
		err := h.db.QueryRowContext(ctx, `
			SELECT `+zoomHostSQL+`, zoom_meeting_id, start_at, end_at FROM bookings
			WHERE id = ? AND status <> 'cancelled' AND COALESCE(zoom_meeting_id, '') <> ''`,
			bookingID).Scan(&hostID, &meetingID, &startAt, &endAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("zoom: read meeting: %w", err)
		}
		start, end, err := parseTimes(startAt, endAt)
		if err != nil {
			return noRetry{fmt.Errorf("zoom: read meeting: %w", err)}
		}
		if moves > 0 && start.Equal(used[0]) && end.Equal(used[1]) {
			return nil
		}
		if moves == maxZoomMoves {
			return errors.New("zoom: the booking moved each time its meeting was moved")
		}
		zc, err := h.loadZoom(ctx)
		if err != nil {
			return fmt.Errorf("zoom: read settings: %w", err)
		}
		if zc == nil {
			return errors.New("zoom: not configured")
		}
		// timezone is cosmetic for Zoom (start_time is sent as unambiguous UTC); leave blank.
		err = zc.UpdateMeeting(ctx, hostID, meetingID, start, int(end.Sub(start).Minutes()), "")
		if errors.Is(err, zoom.ErrMeetingNotFound) {
			var status string
			if readErr := h.db.QueryRowContext(ctx,
				`SELECT status FROM bookings WHERE id = ?`, bookingID).Scan(&status); readErr == nil && status == "cancelled" {
				return nil // its cancellation deleted the meeting meanwhile
			}
			return noRetry{fmt.Errorf("%w; it keeps its old time if it is on another account (user %s, meeting %s)", err, hostID, meetingID)}
		}
		if err != nil {
			return err
		}
		used = [2]time.Time{start, end}
	}
}

// parseTimes reads a booking's start and end as they are stored.
func parseTimes(startAt, endAt string) (start, end time.Time, err error) {
	if start, err = time.Parse(time.RFC3339Nano, startAt); err != nil {
		return start, end, err
	}
	end, err = time.Parse(time.RFC3339Nano, endAt)
	return start, end, err
}
