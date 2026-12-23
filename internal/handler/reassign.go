package handler

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/i18n"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/webhook"
)

// ListUserUpcomingBookings handles GET /v1/users/{id}/upcoming-bookings (admin).
// Returns the member's upcoming, non-cancelled bookings as host — the list that
// drives the "resolve meetings" step before archiving.
func (h *Handler) ListUserUpcomingBookings(w http.ResponseWriter, r *http.Request) {
	actor, ok := userFromContext(r.Context())
	if !ok || !actor.IsAdmin {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return
	}
	hostID := r.PathValue("id")
	now := time.Now().UTC().Format(time.RFC3339Nano)

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT b.id, b.start_at, b.end_at, et.name, et.slug,
		       COALESCE(a.name,''), COALESCE(a.email,'')
		FROM bookings b
		JOIN event_types et ON et.id = b.event_type_id
		LEFT JOIN booking_attendees a ON a.booking_id = b.id AND a.is_organizer = 1
		WHERE b.host_id = ? AND b.status != 'cancelled' AND b.end_at > ?
		ORDER BY b.start_at ASC`, hostID, now)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list upcoming bookings: query", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer rows.Close()

	type row struct {
		ID            string `json:"id"`
		StartAt       string `json:"start_at"`
		EndAt         string `json:"end_at"`
		EventTypeName string `json:"event_type_name"`
		EventTypeSlug string `json:"event_type_slug"`
		AttendeeName  string `json:"attendee_name"`
		AttendeeEmail string `json:"attendee_email"`
	}
	out := []row{}
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.ID, &x.StartAt, &x.EndAt, &x.EventTypeName, &x.EventTypeSlug,
			&x.AttendeeName, &x.AttendeeEmail); err != nil {
			continue
		}
		out = append(out, x)
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// ReassignBooking handles POST /v1/bookings/{id}/reassign (admin).
// Body: {"host_id":"<userId>"}. Moves the booking to another active host,
// checking the new host is free at that time, then (async) moves the Google
// Calendar event and notifies the attendee and the new host.
func (h *Handler) ReassignBooking(w http.ResponseWriter, r *http.Request) {
	actor, ok := userFromContext(r.Context())
	if !ok || !actor.IsAdmin {
		h.writeError(w, http.StatusForbidden, "admin access required")
		return
	}
	id := r.PathValue("id")
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	var req struct {
		HostID string `json:"host_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.HostID == "" {
		h.writeError(w, http.StatusBadRequest, "host_id is required")
		return
	}

	// The new host must exist and be active (not archived).
	var dummy int
	err := h.db.QueryRowContext(r.Context(),
		`SELECT 1 FROM users WHERE id = ? AND archived_at IS NULL`, req.HostID).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, http.StatusBadRequest, "new host not found or archived")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "reassign: validate host", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Capture the old host + calendar event + summary fields before the move.
	var oldHostID, extEventID, extCalendarID, extProvider, etName, orgName, orgEmail, orgLocale string
	err = h.db.QueryRowContext(r.Context(), `
		SELECT b.host_id, COALESCE(b.external_event_id,''), COALESCE(bh.external_calendar_id,''),
		       COALESCE(bh.external_provider,''),
		       et.name, COALESCE(a.name,''), COALESCE(a.email,''), COALESCE(a.locale,'')
		FROM bookings b
		JOIN event_types et ON et.id = b.event_type_id
		LEFT JOIN booking_attendees a ON a.booking_id = b.id AND a.is_organizer = 1
		LEFT JOIN booking_hosts bh ON bh.booking_id = b.id AND bh.user_id = b.host_id
		WHERE b.id = ?`, id).
		Scan(&oldHostID, &extEventID, &extCalendarID, &extProvider, &etName, &orgName, &orgEmail, &orgLocale)
	if errors.Is(err, sql.ErrNoRows) {
		h.writeError(w, http.StatusNotFound, "booking not found")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "reassign: load booking", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	updated, err := h.bookingSvc.ReassignHost(r.Context(), id, req.HostID)
	if errors.Is(err, booking.ErrDoubleBooked) {
		h.writeError(w, http.StatusConflict, "the chosen host already has a booking at that time, or one too close to it")
		return
	}
	if errors.Is(err, booking.ErrAlreadyCancelled) {
		h.writeError(w, http.StatusConflict, "this booking has been cancelled")
		return
	}
	if errors.Is(err, booking.ErrHostAlreadyAssigned) {
		h.writeError(w, http.StatusConflict, "the chosen host already attends this booking")
		return
	}
	if errors.Is(err, booking.ErrNotFound) {
		h.writeError(w, http.StatusNotFound, "booking not found")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "reassign: update", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	h.writeJSON(w, http.StatusOK, toBookingJSON(updated))

	if updated.HostID == oldHostID {
		return // it has this host already, whose calendar event stays
	}
	// Side effects: move the calendar event and notify attendee + new host.
	go h.reassignSideEffects(updated, assignedHost{UserID: oldHostID, ExternalEventID: extEventID, // #nosec G118 -- deliberately its own context.Background(); the request context is cancelled the moment this handler returns
		ExternalCalendarID: extCalendarID, ExternalProvider: extProvider}, etName, orgName, orgEmail, orgLocale)
}

// reassignSideEffects moves the calendar event of b, which has its new host already, from the
// old host's calendar, queues the booking.rescheduled webhook and emails the attendee and the
// new host. Intended to run in its own goroutine; every failure is logged, never fatal.
func (h *Handler) reassignSideEffects(b *booking.Booking, old assignedHost, etName, orgName, orgEmail, orgLocale string) {
	// Nobody has paid for this booking yet, so it gets no new event and there is nothing to
	// confirm: the payment does all of it, for the host it finds. Read now, because a payment
	// from here on sees the new host.
	payment := b.PaymentStatus
	readCtx, readDone := localCtx()
	if now, err := h.bookingSvc.Get(readCtx, b.ID); err == nil {
		payment = now.PaymentStatus
	}
	readDone()
	h.cancelOldHostEvent(b, old)
	if payment == "pending" {
		// Only an older version made an event for an unpaid checkout. Forget it: the new
		// host never had it.
		if old.ExternalEventID != "" {
			if err := h.execLocal(`UPDATE bookings SET external_event_id = NULL
				 WHERE id = ? AND external_event_id = ?`, b.ID, old.ExternalEventID); err != nil {
				h.logger.Error("reassign: clear old event id", "error", err, "booking_id", b.ID)
			}
		}
		return
	}
	h.createNewHostEvent(b, etName, orgName, orgEmail, orgLocale)

	// Notify the attendee (their host changed) and the new host, reusing the
	// confirmation templates. The emails name the NEW host: ReassignHost returns
	// the booking with HostID already set to it, and loadCancellationData
	// reads the host from the booking copy it is given.
	ctx, cancel := localCtx()
	defer cancel()
	d, err := h.loadCancellationData(ctx, b)
	if err != nil {
		h.logger.Error("reassign: load email data", "error", err, "booking_id", b.ID)
		return
	}
	// Queued before the emails, so a slow mail server cannot keep it from being queued.
	if h.webhookSvc != nil {
		if err := h.webhookSvc.Enqueue(ctx, "booking.rescheduled", webhook.BookingPayload{
			ID:            b.ID,
			EventTypeSlug: d.EventTypeSlug,
			HostID:        b.HostID,
			StartAt:       b.StartAt.UTC().Format(time.RFC3339),
			EndAt:         b.EndAt.UTC().Format(time.RFC3339),
			Status:        b.Status,
			LocationValue: b.LocationValue,
			CreatedAt:     b.CreatedAt.UTC().Format(time.RFC3339),
		}); err != nil {
			h.logger.Error("reassign: enqueue webhook", "error", err, "booking_id", b.ID)
		}
	}

	d.BaseURL = h.publicURL()
	h.applyBranding(ctx, &d)
	// A Calnode-sent invite is re-issued (same UID, newer SEQUENCE) so the booker's
	// calendar entry follows the change. A calendar-sent one needs nothing here: the
	// new host's calendar invited the booker when the event was recreated above.
	if b.InviteDelivery == booking.InviteByCalnode {
		h.applyInviteDelivery(ctx, &d, b.InviteDelivery, b.HostID)
		d.ICSSequence = int(time.Now().Unix())
	}

	prefs := h.hostPrefsOrDefault(ctx, b.ID, b.HostID)
	hd := d
	h.applyHostInvite(ctx, &hd, b.InviteDelivery, b.HostID)
	hd.ICSSequence = int(time.Now().Unix())
	if prefs.NotifyConfirmation {
		h.sendIfStands(b, "reassign: email attendee", mailer.SendConfirmationToAttendee, d)
	}
	if prefs.NotifyHostBooking {
		h.sendIfStands(b, "reassign: email new host", mailer.SendConfirmationToHost, hd)
	}
}

// cancelOldHostEvent removes the calendar event of b from the host it was reassigned from.
func (h *Handler) cancelOldHostEvent(b *booking.Booking, old assignedHost) {
	gc := h.getCal()
	if gc == nil || old.ExternalEventID == "" {
		return
	}
	// Reassignment cancels on the OLD host's calendar. Their stamped provider
	// routes it ("" falls back to id recognition, then their destination).
	ctx, cancel := networkCtx()
	defer cancel()
	if err := gc.CancelEvent(ctx, old.UserID, old.ExternalCalendarID, old.ExternalEventID, old.ExternalProvider); err != nil {
		h.logger.Error("reassign: delete old calendar event", "error", err, "booking_id", b.ID)
	}
}

// createNewHostEvent creates the calendar event for b's new host, saving its id (or clearing
// it when the new host has no destination calendar).
//
// This and removing the old event can take a while, and the booking may be moved, cancelled or
// reassigned again meanwhile. A reschedule skips a host without an event, so what it changed is
// read before the new event is made, and an event made for an older state is put right
// afterwards.
func (h *Handler) createNewHostEvent(b *booking.Booking, etName, orgName, orgEmail, orgLocale string) {
	gc := h.getCal()
	if gc == nil {
		return
	}
	load := func() (*booking.Booking, error) {
		ctx, cancel := localCtx()
		defer cancel()
		return h.bookingSvc.Get(ctx, b.ID)
	}
	now, err := load()
	if err != nil {
		h.logger.Error("reassign: read the booking for its new event", "error", err, "booking_id", b.ID)
		h.nudgeCalendarReconcile() // creates the missing event
		return
	}
	if now.Status == "cancelled" || now.HostID != b.HostID {
		return // it needs no event, or the next reassignment makes it
	}
	loc := i18n.Get(orgLocale) // nil (→ English) if empty/unrecognized; i18n.Locale.T handles nil safely
	calCtx, calDone := networkCtx()
	newEventID, _, newCalID, newProvider, err := gc.CreateEvent(calCtx, now.HostID, calendar.CreateEventParams{
		Summary:        loc.Tf("calendar_event_summary", etName, orgName),
		Description:    loc.Tf("calendar_event_booking_id", now.ID),
		Location:       now.LocationValue, // keep the existing Meet link (don't mint a new one)
		Start:          now.StartAt,
		End:            now.EndAt,
		OrganizerName:  orgName,
		OrganizerEmail: calendarInvitee(now.InviteDelivery, orgEmail),
	})
	calDone()
	if err != nil {
		h.logger.Error("reassign: create new calendar event", "error", err, "booking_id", now.ID)
		return
	}
	if err := h.execLocal(
		`UPDATE bookings SET external_event_id = ? WHERE id = ? AND host_id = ?`, newEventID, now.ID, now.HostID); err != nil {
		h.logger.Error("reassign: persist new event id", "error", err, "booking_id", now.ID)
	}
	if err := h.execLocal(
		`UPDATE booking_hosts SET external_event_id = ?, external_calendar_id = ?,
		 external_provider = ?
		 WHERE booking_id = ? AND is_primary = 1 AND user_id = ?`,
		newEventID, newCalID, newProvider, now.ID, now.HostID); err != nil {
		h.logger.Error("reassign: persist host event id", "error", err, "booking_id", now.ID)
	}
	// Read after the id is saved: a change from here on finds the event by itself.
	after, err := load()
	if err != nil {
		h.logger.Error("reassign: read the booking after its new event", "error", err, "booking_id", now.ID)
		return
	}
	switch {
	case newEventID == "":
	case after.HostID != now.HostID: // its id was not saved, so nothing else can remove it
		calCtx, calDone := networkCtx()
		defer calDone()
		if err := gc.CancelEvent(calCtx, now.HostID, newCalID, newEventID, newProvider); err != nil {
			h.logger.Error("reassign: delete an obsolete calendar event", "error", err, "booking_id", now.ID)
		}
	case after.Status == "cancelled":
		h.nudgeCalendarReconcile() // removes the events of cancelled bookings
	case !after.StartAt.Equal(now.StartAt) || !after.EndAt.Equal(now.EndAt):
		h.setNeedsSync(now.ID, now.HostID, true)
		h.nudgeCalendarReconcile()
	}
}
