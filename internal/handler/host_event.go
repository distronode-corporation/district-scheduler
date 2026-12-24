package handler

import "context"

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
