package handler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/db"
)

// hostEvent is a calendar event just made for one host of a booking.
type hostEvent struct {
	bookingID, hostID             string
	isPrimary                     bool
	eventID, calendarID, provider string
	link                          string // the meeting link made with the event, if any
	start, end                    time.Time
}

// errSeatTaken means that there is no free seat for the event, usually because the host's has
// another one already.
var errSeatTaken = errors.New("there is no free seat for the event")

// errSaveUnknown means that the commit reported an error. It may have worked all the same, or
// do so a moment later.
var errSaveUnknown = errors.New("it is not known whether the event was saved")

// commitHostEvent is a variable so that a test can lose the answer.
var commitHostEvent = func(tx *db.Tx) error { return tx.Commit() }

// keepHostEvent saves the event, and removes it from the calendar again when that fails:
// nothing would point at it, and the reconciler, which sees a host without an event, would
// make a second one. It reports whether the event was kept.
//
// The event is deleted at once only when it is certain that the booking does not have it.
// Otherwise the worker does it a minute later, unless the booking has the event by then. When
// that cannot be queued, the event stays: one too many does less harm than a booking whose event
// is gone.
func (h *Handler) keepHostEvent(gc *calendar.Service, e hostEvent) bool {
	err := h.saveHostEvent(e)
	if err == nil {
		return true
	}
	// The answer to the commit can be lost after it worked.
	ctx, cancel := localCtx()
	inUse, readErr := h.eventInUse(ctx, e.bookingID, e.hostID, e.eventID)
	cancel()
	if readErr == nil && inUse {
		return true
	}
	seatTaken := errors.Is(err, errSeatTaken)
	if seatTaken {
		h.logger.Warn("calendar event not needed any more", "reason", err, "booking_id", e.bookingID, "host", e.hostID)
	} else {
		h.logger.Error("save host event id", "error", err, "booking_id", e.bookingID, "host", e.hostID)
	}
	if e.eventID == "" {
		return false
	}
	certain := seatTaken || (readErr == nil && !errors.Is(err, errSaveUnknown))
	if !certain {
		h.queueEventDeletion(e)
		return false
	}
	ctx, cancel = networkCtx()
	defer cancel()
	if err := gc.CancelEvent(ctx, e.hostID, e.calendarID, e.eventID, e.provider); err != nil {
		h.logger.Error("delete an unsaved calendar event", "error", err, "booking_id", e.bookingID, "host", e.hostID)
		h.queueEventDeletion(e)
	}
	return false
}

// queueEventDeletion has the worker delete the event.
func (h *Handler) queueEventDeletion(e hostEvent) {
	ctx, cancel := localCtx()
	defer cancel()
	if err := booking.QueueEventDeletion(ctx, h.db, booking.EventRef{BookingID: e.bookingID, UserID: e.hostID,
		EventID: e.eventID, CalendarID: e.calendarID, Provider: e.provider}); err != nil {
		h.logger.Error("queue the deletion of an unsaved calendar event", "error", err, "booking_id", e.bookingID)
	}
}

// saveHostEvent stores the event's id on the host's seat and, for the primary host, on the
// booking (kept there for back-compat) together with the meeting link: all of it or nothing.
// The seat also records WHICH calendar the event is in. Reschedule and cancel use it instead
// of re-resolving the host's destination, so changing that later cannot orphan the event (see
// migration 00055).
//
// The booking may have moved while the event was made. The event is marked late then, in the
// same transaction, so that a stop right after it loses nothing. A move from then on finds the
// event by itself.
func (h *Handler) saveHostEvent(e hostEvent) error {
	ctx, cancel := localCtx()
	defer cancel()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if e.isPrimary {
		res, err := tx.ExecContext(ctx,
			`UPDATE bookings SET external_event_id = ?, location_value = COALESCE(NULLIF(?, ''), location_value)
			 WHERE id = ? AND host_id = ?`, e.eventID, e.link, e.bookingID, e.hostID)
		if err != nil {
			return fmt.Errorf("booking: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("booking: %w", err)
		} else if n == 0 {
			return errSeatTaken
		}
	} else if _, err := tx.ExecContext(ctx, // so that a move from now on sees the event
		`UPDATE bookings SET status = status WHERE id = ?`, e.bookingID); err != nil {
		return fmt.Errorf("booking: %w", err)
	}
	var status, startAt, endAt string
	if err := tx.QueryRowContext(ctx,
		`SELECT status, start_at, end_at FROM bookings WHERE id = ?`, e.bookingID).Scan(&status, &startAt, &endAt); err != nil {
		return fmt.Errorf("booking: %w", err)
	}
	late := 0
	if e.eventID != "" && (!sameTime(startAt, e.start) || !sameTime(endAt, e.end)) {
		late = 1
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE booking_hosts SET external_event_id = ?, external_calendar_id = ?, external_provider = ?, needs_sync = ?
		 WHERE booking_id = ? AND user_id = ? AND COALESCE(external_event_id, '') = ''`,
		e.eventID, e.calendarID, e.provider, late, e.bookingID, e.hostID)
	if err != nil {
		return fmt.Errorf("seat: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("seat: %w", err)
	} else if n == 0 {
		// A booking from before seats existed has none, and its event is on the booking alone.
		var seats int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM booking_hosts WHERE booking_id = ?`, e.bookingID).Scan(&seats); err != nil {
			return fmt.Errorf("seats: %w", err)
		}
		if seats > 0 || !e.isPrimary {
			return errSeatTaken
		}
	}
	if err := commitHostEvent(tx); err != nil {
		return errors.Join(errSaveUnknown, err)
	}
	if late != 0 || status == "cancelled" {
		h.nudgeCalendarReconcile() // the reconciler puts it right
	}
	return nil
}

// sameTime reports whether the stored time is t.
func sameTime(stored string, t time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, stored)
	return err == nil && at.Equal(t)
}

// eventInUse reports whether the user attends the booking by this calendar event. It must not be
// deleted then. A booking from before seats existed has its event on its own row only.
func (h *Handler) eventInUse(ctx context.Context, bookingID, userID, eventID string) (bool, error) {
	var n int
	err := h.db.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM booking_hosts WHERE booking_id = ? AND user_id = ? AND external_event_id = ?)
		     + (SELECT COUNT(*) FROM bookings WHERE id = ? AND host_id = ? AND external_event_id = ?)`,
		bookingID, userID, eventID, bookingID, userID, eventID).Scan(&n)
	return n > 0, err
}

// currentBooking reads the booking as it is at this moment. Side effects run long after the change
// that started them, and the booking may have changed again.
func (h *Handler) currentBooking(id string) (*booking.Booking, error) {
	ctx, cancel := localCtx()
	defer cancel()
	return h.bookingSvc.Get(ctx, id)
}

// booking_hosts.needs_sync says whether a host's event is at the booking's time: 0 when it is, 1
// when it is known not to be, and the mark of a move (moveMark) while one is under way.
// Whoever moves an event sets its own mark first and clears only its own. Two moves at
// once therefore end with a 1, whichever the calendar applied last, and the reconciler applies
// the booking's time again.
const (
	moveMarkBase   = 2
	moveMarkPeriod = 30000 // seconds; the column is a SMALLINT on PostgreSQL
	// moveAbandoned is the age at which a mark counts as one of a process that stopped. That is
	// twice networkCallTimeout. A move that takes longer still is made again, which does no harm.
	moveAbandoned = time.Minute
)

// moveNow is a variable so that a test can set the time a move begins.
var moveNow = time.Now

// moveMark is the mark of a move that begins at t. Two that begin in the same second share it,
// which is harmless: the first to end replaces it, and the other finds it gone.
func moveMark(t time.Time) int {
	return moveMarkBase + int(t.Unix()%moveMarkPeriod)
}

// moveUnderWay reports whether needsSync is the mark of a move that can still be running. The
// clock it was made by can be ahead of this one, so a mark counts up to moveAbandoned ahead as
// well. That is far more than clocks that are kept in step differ, and short enough that such
// a mark holds the event back for two minutes at most. One further ahead is an old one.
func moveUnderWay(needsSync int, now time.Time) bool {
	if needsSync < moveMarkBase {
		return false
	}
	const limit = int(moveAbandoned / time.Second)
	age := (moveMark(now) - needsSync + moveMarkPeriod) % moveMarkPeriod
	return age <= limit || age >= moveMarkPeriod-limit
}

// setNeedsSync writes a host's needs_sync. Best-effort; a failure only delays self-healing.
func (h *Handler) setNeedsSync(bookingID, userID string, value int) {
	if err := h.execLocal(
		`UPDATE booking_hosts SET needs_sync = ? WHERE booking_id = ? AND user_id = ?`,
		value, bookingID, userID); err != nil {
		h.logger.Error("set needs_sync", "error", err, "booking_id", bookingID, "host", userID)
	}
}

// endMove takes away the mark of a move that succeeded, if the booking still has the time the
// event was moved to and nobody else moved the event meanwhile. Otherwise, and when the
// booking cannot be read, the event stays marked late.
//
// It reports whether a sweep is worth asking for at once. The reconciler must not do that after
// its own moves: with two instances, each could replace the other's mark and wake itself, again
// and again. What it leaves waits for the next regular sweep.
func (h *Handler) endMove(used *booking.Booking, hostID string, mark int) (sweep bool) {
	now, readErr := h.currentBooking(used.ID)
	if readErr != nil {
		h.logger.Error("read the booking after a calendar change", "error", readErr, "booking_id", used.ID)
	}
	if readErr != nil || !now.StartAt.Equal(used.StartAt) || !now.EndAt.Equal(used.EndAt) {
		mark = -1 // nobody's
	}
	ctx, cancel := localCtx()
	defer cancel()
	var left int
	err := h.db.QueryRowContext(ctx, `
		UPDATE booking_hosts SET needs_sync = CASE WHEN needs_sync = ? THEN 0 ELSE 1 END
		WHERE booking_id = ? AND user_id = ? RETURNING needs_sync`, mark, used.ID, hostID).Scan(&left)
	switch {
	case errors.Is(err, sql.ErrNoRows): // no seat to mark
	case err != nil:
		h.logger.Error("end a calendar move", "error", err, "booking_id", used.ID, "host", hostID)
	}
	// An unreadable booking may be readable by the next regular sweep. A sweep
	// puts the rest right.
	return readErr == nil && (left != 0 || now.Status == "cancelled")
}
