package handler

import (
	"context"
	"errors"
	"fmt"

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
// Otherwise the worker does it a minute later, unless the booking has the event by then.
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
	if !certain && h.queueEventDeletion(e) {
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

// queueEventDeletion has the worker delete the event, and reports whether that was queued.
func (h *Handler) queueEventDeletion(e hostEvent) bool {
	ctx, cancel := localCtx()
	defer cancel()
	if err := booking.QueueEventDeletion(ctx, h.db, booking.EventRef{BookingID: e.bookingID, UserID: e.hostID,
		EventID: e.eventID, CalendarID: e.calendarID, Provider: e.provider}); err != nil {
		h.logger.Error("queue the deletion of an unsaved calendar event", "error", err, "booking_id", e.bookingID)
		return false
	}
	return true
}

// saveHostEvent stores the event's id on the host's seat and, for the primary host, on the
// booking (kept there for back-compat) together with the meeting link: all of it or nothing.
// The seat also records WHICH calendar the event is in. Reschedule and cancel use it instead
// of re-resolving the host's destination, so changing that later cannot orphan the event (see
// migration 00055).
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
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE booking_hosts SET external_event_id = ?, external_calendar_id = ?, external_provider = ?
		 WHERE booking_id = ? AND user_id = ? AND COALESCE(external_event_id, '') = ''`,
		e.eventID, e.calendarID, e.provider, e.bookingID, e.hostID)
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
	return nil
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
