package handler

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/i18n"
)

// calReconcileInterval is how often the reconciler sweeps for divergence between
// booking state and Google Calendar. Failed inline ops also nudge it to run sooner.
const calReconcileInterval = 2 * time.Minute

// maxSkipsLogged bounds shared.skipsLogged.
const maxSkipsLogged = 1000

// StartCalendarReconciler launches the calendar reconciler: a pass at startup,
// then on a ticker, plus whenever an inline calendar op fails (nudge). It heals
// divergence between booking state and the calendar — deleting events left behind
// by cancelled bookings, and creating events missing from upcoming confirmed
// bookings (e.g. when the original attempt failed due to a network blip). It
// stops when ctx is cancelled. Safe to call when calendar is unconfigured — each
// pass no-ops until a client is set.
func (h *Handler) StartCalendarReconciler(ctx context.Context) {
	go func() {
		h.reconcileCalendar()
		ticker := time.NewTicker(calReconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.reconcileCalendar()
			case <-h.calNudge:
				h.reconcileCalendar()
			}
		}
	}()
}

// nudgeCalendarReconcile asks the reconciler to run soon. Non-blocking and
// coalesced (a pending nudge is enough); safe to call from inline op goroutines.
func (h *Handler) nudgeCalendarReconcile() {
	select {
	case h.calNudge <- struct{}{}:
	default:
	}
}

// reconcileCalendar runs one pass per workspace.
//
// ⛔ The enumeration is on the PLATFORM handle and the passes are on bound ones.
// Every query in a pass reads bookings, booking_hosts and calendar_connections,
// which are tenant tables: one pass on the platform handle would reconcile every
// workspace's bookings against whichever workspace's calendar connections it
// happened to resolve, and one pass on the unbound application handle would read
// nothing at all and heal nothing, silently. Before this, on a multi-tenant
// instance, it was the second of those.
func (h *Handler) reconcileCalendar() {
	for _, scoped := range h.reconcileTargets() {
		scoped.reconcileCalendarPass()
	}
}

// reconcileTargets returns one handler per workspace a pass should run for.
//
// Suspended workspaces are skipped: a suspended tenant answers 503 on its public
// and admin surfaces (D12), and healing its calendar in the background would be
// doing work on its behalf that it cannot see or stop.
func (h *Handler) reconcileTargets() []*Handler {
	if !h.multiTenant {
		return []*Handler{h}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ids, err := h.activeWorkspaceIDs(ctx)
	if err != nil {
		h.logger.Error("reconcile: enumerate workspaces", "error", err)
		return nil
	}
	targets := make([]*Handler, 0, len(ids))
	for _, id := range ids {
		targets = append(targets, h.forWorkspace(&Workspace{ID: id, Status: "active"}))
	}
	return targets
}

// reconcileCalendarPass is one workspace's sweep. The receiver must already be
// bound; reconcileCalendar is the only caller.
func (h *Handler) reconcileCalendarPass() {
	gc := h.getCal()
	if gc == nil {
		return // calendar not configured — nothing to reconcile
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	h.reconcileCancellations(ctx, gc)
	h.reconcileCreations(ctx, gc)
	h.reconcileReschedules(ctx, gc)
}

// reconcileReschedules re-applies the calendar time for booking_hosts rows flagged
// needs_sync — i.e. an inline reschedule move (UpdateEvent) failed and the event is
// stranded at the old time. This is the time-drift counterpart to the presence/
// absence passes: drift can't be inferred from booking state, so it's signalled by
// the flag. Idempotent — re-applying the same time is a no-op on Google.
func (h *Handler) reconcileReschedules(ctx context.Context, gc *calendar.Service) {
	now := time.Now().UTC().Format(time.RFC3339)
	type drift struct {
		bookingID, userID, eventID, calendarID, provider, startStr, endStr string
		needsSync                                                          int
	}
	// Read fully before acting — the single DB connection can't serve the inner
	// UpdateEvent/UPDATE while a cursor is open (would deadlock). Only upcoming
	// confirmed bookings matter; past ones need no calendar correction.
	var items []drift
	rows, err := h.db.QueryContext(ctx, `
		SELECT bh.booking_id, bh.user_id, bh.external_event_id, COALESCE(bh.external_calendar_id, ''), COALESCE(bh.external_provider, ''), b.start_at, b.end_at, bh.needs_sync
		FROM booking_hosts bh JOIN bookings b ON b.id = bh.booking_id
		WHERE bh.needs_sync != 0 AND b.status = 'confirmed'
		  AND COALESCE(bh.external_event_id, '') != '' AND b.end_at > ?`, now)
	if err != nil {
		h.logger.Error("reconcile: query drifted events", "error", err)
		return
	}
	for rows.Next() {
		var d drift
		if err := rows.Scan(&d.bookingID, &d.userID, &d.eventID, &d.calendarID, &d.provider, &d.startStr, &d.endStr, &d.needsSync); err == nil {
			items = append(items, d)
		}
	}
	rows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error

	for _, d := range items {
		if ctx.Err() != nil {
			return // the pass ran out of time; the rest stays marked for the next sweep
		}
		if moveUnderWay(d.needsSync, moveNow()) {
			continue // the next sweep sees whether it ended
		}
		start, err1 := time.Parse(time.RFC3339Nano, d.startStr)
		end, err2 := time.Parse(time.RFC3339Nano, d.endStr)
		if err1 != nil || err2 != nil {
			// Corrupt row: the stored times will never parse, so retrying every
			// sweep forever helps nothing. Quarantine it (clear the flag) with a
			// warning rather than spinning on it until the booking ends.
			h.logger.Warn("reconcile: unparseable booking times; clearing needs_sync",
				"booking_id", d.bookingID, "host", d.userID,
				"start", d.startStr, "end", d.endStr)
			if _, err := h.db.ExecContext(ctx,
				`UPDATE booking_hosts SET needs_sync = 0 WHERE booking_id = ? AND user_id = ?`,
				d.bookingID, d.userID); err != nil {
				h.logger.Error("reconcile: clear needs_sync", "error", err, "booking_id", d.bookingID)
			}
			continue
		}
		mark := moveMark(moveNow())
		claimed, err := h.claimDrift(d.bookingID, d.userID, d.needsSync, mark)
		if err != nil {
			h.logger.Error("reconcile: mark event move", "error", err, "booking_id", d.bookingID, "host", d.userID)
			continue
		}
		if !claimed {
			continue // moved, or being moved, since it was read
		}
		callCtx, callDone := context.WithTimeout(ctx, networkCallTimeout)
		err = gc.UpdateEvent(callCtx, d.userID, d.calendarID, d.eventID, d.provider, start, end)
		callDone()
		if err != nil {
			if !errors.Is(err, calendar.ErrEventUnreachable) {
				h.logger.Error("reconcile: re-apply event time", "error", err, "booking_id", d.bookingID, "host", d.userID)
				h.setNeedsSync(d.bookingID, d.userID, 1) // retry next sweep
				continue
			}
			// Nothing was sent, and the next sweep would re-read the same connections and
			// refuse the same way, so clear the flag rather than log this every sweep until
			// the booking ends. The event keeps its old time.
			h.logger.Warn("reconcile: not retrying an event no single account holds; it keeps its old time",
				"error", err, "booking_id", d.bookingID, "host", d.userID)
		}
		_ = h.endMove(&booking.Booking{ID: d.bookingID, StartAt: start, EndAt: end}, d.userID, mark) // no sweep at once, see there
	}
}

// claimDrift puts mark in the place of the needs_sync value the sweep read, and reports whether
// that was still there. Another instance's sweep can have read the same row.
func (h *Handler) claimDrift(bookingID, userID string, read, mark int) (bool, error) {
	ctx, cancel := localCtx()
	defer cancel()
	res, err := h.db.ExecContext(ctx,
		`UPDATE booking_hosts SET needs_sync = ? WHERE booking_id = ? AND user_id = ? AND needs_sync = ?`,
		mark, bookingID, userID, read)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// reconcileCancellations deletes calendar events still attached to cancelled
// bookings (the inline cancel never reached Google). On success the per-host
// event id is cleared so the row drops out of the next sweep.
func (h *Handler) reconcileCancellations(ctx context.Context, gc *calendar.Service) {
	type orphan struct{ bookingID, userID, eventID, calendarID, provider string }
	// Read fully before acting — the single DB connection can't serve the inner
	// CancelEvent/UPDATE queries while a cursor is open (would deadlock).
	var orphans []orphan
	rows, err := h.db.QueryContext(ctx, `
		SELECT bh.booking_id, bh.user_id, bh.external_event_id, COALESCE(bh.external_calendar_id, ''), COALESCE(bh.external_provider, '')
		FROM booking_hosts bh JOIN bookings b ON b.id = bh.booking_id
		WHERE b.status = 'cancelled' AND COALESCE(bh.external_event_id, '') != ''`)
	if err != nil {
		h.logger.Error("reconcile: query orphaned events", "error", err)
		return
	}
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.bookingID, &o.userID, &o.eventID, &o.calendarID, &o.provider); err == nil {
			orphans = append(orphans, o)
		}
	}
	rows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error

	for _, o := range orphans {
		if err := gc.CancelEvent(ctx, o.userID, o.calendarID, o.eventID, o.provider); err != nil {
			if !errors.Is(err, calendar.ErrEventUnreachable) {
				h.logger.Error("reconcile: cancel orphaned event", "error", err, "booking_id", o.bookingID, "host", o.userID)
				continue // leave the id in place; retry next sweep
			}
			// As for reschedules: no retry can succeed, and this query has no date bound, so
			// leaving the id would repeat the refusal every sweep forever. The event stays on
			// its calendar; its id is logged because clearing it drops the only copy. A CalDAV
			// id is a URL and could carry userinfo, so it is logged redacted, or not at all.
			eventForLog := ""
			if u, perr := url.Parse(o.eventID); perr == nil {
				eventForLog = u.Redacted()
			}
			h.logger.Warn("reconcile: not retrying the delete of an event no single account holds; it stays on its calendar",
				"error", err, "booking_id", o.bookingID, "host", o.userID, "event_id", eventForLog)
		}
		if _, err := h.db.ExecContext(ctx,
			`UPDATE booking_hosts SET external_event_id = NULL WHERE booking_id = ? AND user_id = ?`,
			o.bookingID, o.userID); err != nil {
			h.logger.Error("reconcile: clear orphaned event id", "error", err, "booking_id", o.bookingID)
		}
	}
}

// reconcileCreations creates calendar events missing from upcoming confirmed
// bookings — hosts who should have an event but don't (the inline create failed).
// Hosts without a destination calendar are skipped so we don't retry forever.
//
// A checkout nobody has paid for yet is confirmed only in name (payment_status 'pending'):
// it gets no event, because the event invites the booker. Once it is paid, its grace period
// starts at the payment, which moves updated_at (confirmPaidBooking), because that is when
// its inline CreateEvent runs.
//
// An event that could not be saved (saveHostEvent) is not made, or it would be made again every
// time. That is logged once per booking for each run of the server, for up to maxSkipsLogged
// bookings.
func (h *Handler) reconcileCreations(ctx context.Context, gc *calendar.Service) {
	nowT := time.Now().UTC()
	now := nowT.Format(time.RFC3339)
	// Grace period: skip very recent bookings so we don't race (and duplicate) an
	// inline CreateEvent that simply hasn't stored its id yet.
	cutoff := nowT.Add(-5 * time.Minute).Format(time.RFC3339)
	type missing struct {
		bookingID, userID, etName, orgName, orgEmail, orgLocale, startStr, endStr string
		bookingHost, locationType, bookingLoc, inviteMode                         string
		isPrimary                                                                 bool
	}
	var items []missing
	rows, err := h.db.QueryContext(ctx, `
		SELECT bh.booking_id, bh.user_id, bh.is_primary, b.host_id, et.name, COALESCE(NULLIF(b.location_type, ''), et.location_type),
		       COALESCE(b.location_value, ''), b.invite_delivery,
		       COALESCE(o.name, ''), COALESCE(o.email, ''), COALESCE(o.locale, ''), b.start_at, b.end_at
		FROM booking_hosts bh
		JOIN bookings b ON b.id = bh.booking_id
		JOIN event_types et ON et.id = b.event_type_id
		LEFT JOIN booking_attendees o ON o.booking_id = b.id AND o.is_organizer = 1
		WHERE b.status = 'confirmed' AND b.end_at > ? AND b.created_at < ?
		  AND (b.payment_status = 'none' OR (b.payment_status <> 'pending' AND b.updated_at < ?))
		  AND COALESCE(bh.external_event_id, '') = ''`, now, cutoff, cutoff)
	if err != nil {
		h.logger.Error("reconcile: query missing events", "error", err)
		return
	}
	for rows.Next() {
		var m missing
		var primary int
		if err := rows.Scan(&m.bookingID, &m.userID, &primary, &m.bookingHost, &m.etName, &m.locationType,
			&m.bookingLoc, &m.inviteMode, &m.orgName, &m.orgEmail, &m.orgLocale, &m.startStr, &m.endStr); err == nil {
			m.isPrimary = primary != 0
			items = append(items, m)
		}
	}
	rows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error

	for _, m := range items {
		has, err := gc.HasDestination(ctx, m.userID)
		if err != nil {
			h.logger.Error("reconcile: check destination", "error", err, "host", m.userID)
			continue
		}
		if !has {
			continue // host has no calendar to write to — nothing to heal
		}
		if m.isPrimary && m.userID != m.bookingHost {
			if _, logged := h.skipsLogged[m.bookingID]; !logged && len(h.skipsLogged) < maxSkipsLogged {
				h.skipsLogged[m.bookingID] = struct{}{}
				h.logger.Warn("calendar event skipped: it could not be saved for this booking",
					"booking_id", m.bookingID)
			}
			continue
		}
		start, err1 := time.Parse(time.RFC3339, m.startStr)
		end, err2 := time.Parse(time.RFC3339, m.endStr)
		if err1 != nil || err2 != nil {
			continue
		}
		// Online meeting (Meet/Teams): the primary's healed event mints the link only
		// when its connected provider natively matches the platform (Meet↔Google,
		// Teams↔Microsoft) and the booking has no link yet; otherwise keep the
		// existing/manual link via Location and never fabricate the wrong kind.
		autoGenMeet := false
		if m.isPrimary && m.bookingLoc == "" && onlineMeetingLocation(m.locationType) {
			if _, provider, perr := gc.Connected(ctx, m.userID); perr == nil {
				autoGenMeet = providerMintsPlatform(m.locationType, provider)
			}
		}
		loc := i18n.Get(m.orgLocale) // nil (→ English) if empty/unrecognized; i18n.Locale.T handles nil safely
		eventID, link, calID, provider, err := gc.CreateEvent(ctx, m.userID, calendar.CreateEventParams{
			Summary:        loc.Tf("calendar_event_summary", m.etName, m.orgName),
			Description:    loc.Tf("calendar_event_booking_id", m.bookingID),
			Location:       m.bookingLoc,
			Start:          start,
			End:            end,
			OrganizerName:  m.orgName,
			OrganizerEmail: calendarInvitee(m.inviteMode, m.orgEmail),
			AddMeet:        autoGenMeet,
		})
		if err != nil {
			h.logger.Error("reconcile: create missing event", "error", err, "booking_id", m.bookingID, "host", m.userID)
			continue
		}
		if eventID == "" {
			continue
		}
		h.keepHostEvent(gc, hostEvent{bookingID: m.bookingID, hostID: m.userID, isPrimary: m.isPrimary,
			eventID: eventID, calendarID: calID, provider: provider, link: link, start: start, end: end})
	}
}
