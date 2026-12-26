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
//
// A meeting Zoom does not find counts as deleted only when it was certainly made on the account
// that was asked.
func (h *Handler) deleteZoomMeeting(ctx context.Context, bookingID string) error {
	var hostID, connectedAt, meetingID string
	err := h.db.QueryRowContext(ctx, `
		SELECT `+zoomHostSQL+`, zoom_connected_at, zoom_meeting_id FROM bookings
		WHERE id = ? AND status = 'cancelled' AND COALESCE(zoom_meeting_id, '') <> ''`,
		bookingID).Scan(&hostID, &connectedAt, &meetingID)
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
	err = zc.DeleteMeeting(ctx, hostID, meetingID)
	if errors.Is(err, zoom.ErrMeetingNotFound) {
		// Read after the call: a user who connects another account during it does not match.
		since, connected, readErr := zc.Connection(ctx, hostID)
		if readErr != nil {
			return fmt.Errorf("zoom: read connection: %w", readErr)
		}
		if !connected || connectedAt == "" || since != connectedAt {
			return noRetry{fmt.Errorf("%w; it may be on another account, so it does not count as deleted (user %s, meeting %s)",
				err, hostID, meetingID)}
		}
	} else if err != nil {
		return err
	}
	_, err = h.db.ExecContext(ctx,
		`UPDATE bookings SET zoom_meeting_id = '' WHERE id = ? AND zoom_meeting_id = ?`, bookingID, meetingID)
	return err
}

// zoomHostSQL is the user whose Zoom account a booking's meeting is on, as far as that is known.
// It is not always the host: a reassignment leaves the meeting where it is, because its link is
// in the booker's email and calendar already. For a meeting older than the column it is the host
// of the time, or the one the first reassignment since then found (booking.ReassignHost).
const zoomHostSQL = `COALESCE(NULLIF(zoom_host_id, ''), host_id)`

// zoomMeeting is a meeting just made at Zoom for a booking.
type zoomMeeting struct {
	bookingID, id, joinURL string
	hostID, connectedAt    string // the account it is on, see zoom.Client.Connection
	start, end             time.Time
}

// saveZoomMeeting stores the meeting Zoom made for a booking. The booking can have been
// cancelled during that call, and its cancellation then found no meeting to delete: the
// deletion is queued in the same transaction. It can also have been moved, which found no meeting
// to move: then that is queued. A move from then on finds the meeting by itself.
//
// It has its own time, because the meeting exists by now.
func (h *Handler) saveZoomMeeting(m zoomMeeting) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx,
		`UPDATE bookings SET location_value = ?, zoom_meeting_id = ?, zoom_host_id = ?, zoom_connected_at = ? WHERE id = ?`,
		m.joinURL, m.id, m.hostID, m.connectedAt, m.bookingID); err != nil {
		return err
	}
	if err := booking.QueueZoomDeletion(ctx, tx, m.bookingID); err != nil {
		return err
	}
	var startAt, endAt string // read after the UPDATE, which waits for a move under way
	if err := tx.QueryRowContext(ctx,
		`SELECT start_at, end_at FROM bookings WHERE id = ?`, m.bookingID).Scan(&startAt, &endAt); err != nil {
		return err
	}
	if !sameTime(startAt, m.start) || !sameTime(endAt, m.end) {
		start, end, err := parseTimes(startAt, endAt)
		if err != nil {
			return err
		}
		if err := booking.QueueZoomMove(ctx, tx, m.bookingID, start, end, 0); err != nil {
			return err
		}
	}
	return tx.Commit()
}
