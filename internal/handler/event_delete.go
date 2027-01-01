package handler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
)

// eventDeleteTimeout bounds one attempt of JobDeleteCalendarEvent, for the reason
// zoomDeleteTimeout has: the time to save a renewed token comes on top.
const eventDeleteTimeout = 15 * time.Second

// noRetry is a job error that no further attempt can change.
type noRetry struct{ error }

func (noRetry) Permanent() bool { return true }
func (e noRetry) Unwrap() error { return e.error }

// JobDeleteCalendarEvent (worker job) deletes the calendar event a reassigned booking left on
// its former host's calendar. The job is queued in the transaction that moves the seat
// (booking.QueueEventDeletion). The reassignment also tries once by itself and drops the job when
// that works. An event that could not be saved (keepHostEvent) gets the same job.
//
// Deleting an event a second time is harmless.
func (h *Handler) JobDeleteCalendarEvent(ctx context.Context, workspaceID, payload string) error {
	// Scoped first, before anything reads a row: the worker calls this on the
	// unbound receiver (see JobNotetakerTranscribe).
	h = h.workspaceForJob(workspaceID)
	var e booking.EventRef
	if err := json.Unmarshal([]byte(payload), &e); err != nil || e.UserID == "" || e.EventID == "" {
		return nil // a payload no retry can fix
	}
	ctx, cancel := context.WithTimeout(ctx, eventDeleteTimeout)
	defer cancel()

	// Never an event that a host attends by. The former host gets a new event, with an id of
	// its own, when the booking comes back to them.
	inUse, err := h.eventInUse(ctx, e.BookingID, e.UserID, e.EventID)
	if err != nil {
		return fmt.Errorf("calendar event deletion: read seats: %w", err)
	}
	if inUse {
		return nil
	}
	gc := h.getCal()
	if gc == nil {
		return errors.New("calendar event deletion: no calendar provider is configured")
	}
	provider := gc.EventProvider(ctx, e.UserID, e.EventID, e.Provider)
	connected := func() error {
		can, err := h.canDeleteEvents(ctx, e.UserID, provider)
		if err != nil {
			return fmt.Errorf("calendar event deletion: read connections: %w", err)
		}
		if !can {
			return fmt.Errorf("calendar event deletion: the host's %s calendar is not connected, or is no longer "+
				"the one that new events go to; the event stays on it", cmp.Or(provider, "unknown"))
		}
		return nil
	}
	if err := connected(); err != nil {
		return err
	}
	err = gc.CancelEvent(ctx, e.UserID, e.CalendarID, e.EventID, e.Provider)
	if errors.Is(err, calendar.ErrEventUnreachable) {
		return noRetry{err} // the next attempt would read the same connections
	}
	if err != nil {
		return err
	}
	return connected() // without a connection a provider reports success and deletes nothing
}

// canDeleteEvents reports whether the user has a connection with the provider and, for Google
// and Microsoft, whether it is the destination for new events. Without that, the event does not
// count as deleted. Whether the connected account holds the event is not checked here.
func (h *Handler) canDeleteEvents(ctx context.Context, userID, provider string) (bool, error) {
	var n int
	err := h.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM calendar_connections
		WHERE user_id = ? AND provider = ? AND (provider = 'caldav' OR is_destination = 1)`,
		userID, provider).Scan(&n)
	return n > 0, err
}
