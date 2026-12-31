package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/calendar"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/i18n"
	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/metrics"
	"github.com/calnode/calnode/internal/slots"
	"github.com/calnode/calnode/internal/uid"
	"github.com/calnode/calnode/internal/webhook"
	"github.com/calnode/calnode/internal/zoom"
)

// errInvalidBookerEmail is returned by normalizeBookerEmail for an address net/mail
// cannot parse. Callers map it to their own protocol (400 on the REST path, a short
// retry hint for the assistant).
var errInvalidBookerEmail = errors.New("email must be a valid email address")

// normalizeBookerEmail validates a booker-supplied address and returns the bare address
// to store. Every booking path ends with that value in an outbound message's To: header,
// so it must be something a header can hold: an unparsed address is the one raw input the
// mailer used to pass through verbatim, and a CR/LF inside it would end the To: line.
//
// Returning a.Address rather than the input also normalises `"Bob" <bob@example.com>` to
// `bob@example.com`, which is what the rest of the system already assumes it holds — the
// per-invitee cap, the hourly throttle and the manage-link lookups all compare the stored
// value as a plain address.
//
// mail.ParseAddress is the whole rule. No length or domain heuristics: they reject valid
// addresses, and the property that matters here is parseability, not plausibility.
func normalizeBookerEmail(raw string) (string, error) {
	a, err := mail.ParseAddress(strings.TrimSpace(raw))
	if err != nil {
		return "", errInvalidBookerEmail
	}
	return a.Address, nil
}

// maxBookingsPerEmailPerHour caps how many bookings one email address can create
// across the workspace in a rolling hour — a per-identity backstop to the per-IP
// rate limit, for the openly-public booking page.
const maxBookingsPerEmailPerHour = 10

// paymentStatusForWebhook maps the internal payment_status to the webhook value, treating
// the free-booking sentinel "none" as empty so the omitempty field is dropped for free bookings.
func paymentStatusForWebhook(s string) string {
	if s == "none" {
		return ""
	}
	return s
}

// onlineMeetingLocation reports whether an event-type location is a native online
// meeting type (Google Meet or Microsoft Teams) that may be auto-generated.
func onlineMeetingLocation(locType string) bool {
	return locType == "google_meet" || locType == "teams"
}

// providerMintsPlatform reports whether a connected calendar provider can natively
// auto-generate the meeting link for the given online location type: Google Meet
// only from a Google calendar, Microsoft Teams only from a Microsoft calendar. When
// the chosen platform doesn't match the host's connected provider we must NOT
// fabricate a link of the wrong kind — the organizer's manually-entered link is
// used instead. (Personal Microsoft accounts can't mint Teams-for-Business links;
// that surfaces at runtime as an empty link, which falls back the same way.)
func providerMintsPlatform(locType, provider string) bool {
	switch locType {
	case "google_meet":
		return provider == "google"
	case "teams":
		return provider == "microsoft"
	default:
		return false
	}
}

// platformLabel is the human name for an online location type.
func platformLabel(locType string) string {
	switch locType {
	case "teams":
		return "Microsoft Teams"
	case "google_meet":
		return "Google Meet"
	default:
		return locType
	}
}

// validMeetingLink reports whether v is a plausible join link for an online
// platform (host-based): Teams on teams.microsoft.com / *.teams.microsoft.com /
// teams.live.com / *.teams.microsoft.us; Google Meet on meet.google.com. Used to
// allow saving an online-meeting event type when the organizer can't auto-generate
// the link and must supply one. Non-online types are not validated here.
func validMeetingLink(locType, v string) bool {
	u, err := url.Parse(strings.TrimSpace(v))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Host)
	switch locType {
	case "teams":
		return host == "teams.microsoft.com" || strings.HasSuffix(host, ".teams.microsoft.com") ||
			host == "teams.live.com" || host == "teams.microsoft.us" || strings.HasSuffix(host, ".teams.microsoft.us")
	case "google_meet":
		return host == "meet.google.com"
	default:
		return true
	}
}

// validVideoURL validates a manual video-meeting URL: any https URL for the generic
// "link"/"custom_video" types, restricted to the Zoom host family for "zoom" so an
// obviously-wrong link (e.g. a Google Meet URL) pasted into the Zoom field is caught.
func validVideoURL(locType, v string) bool {
	u, err := url.Parse(strings.TrimSpace(v))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return false
	}
	if locType == "zoom" {
		host := strings.ToLower(u.Host)
		return host == "zoom.us" || strings.HasSuffix(host, ".zoom.us") ||
			host == "zoomgov.com" || strings.HasSuffix(host, ".zoomgov.com")
	}
	return true
}

// validPhone is a lenient phone-number check: at least 6 digits, and only
// phone-ish characters (digits, +, spaces, and - ( ) . plus an x/X extension
// marker). Deliberately not strict E.164 so local formats and extensions pass.
func validPhone(v string) bool {
	v = strings.TrimSpace(v)
	digits := 0
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r == '+' || r == '-' || r == ' ' || r == '(' || r == ')' || r == '.' || r == 'x' || r == 'X':
			// allowed separator / extension marker
		default:
			return false
		}
	}
	return digits >= 6
}

// validateLocation enforces that an event type's location carries usable join info:
// Teams/Meet need an auto-capable connected calendar or a valid manual link;
// Zoom/Video link need a valid https URL; Phone needs a phone number. In-person and
// any other type impose no value requirement. Returns a user-facing error (nil = ok).
func (h *Handler) validateLocation(ctx context.Context, ownerID, locType string, locValue *string) error {
	link := ""
	if locValue != nil {
		link = strings.TrimSpace(*locValue)
	}
	switch locType {
	case "teams", "google_meet":
		if link != "" {
			if !validMeetingLink(locType, link) {
				return fmt.Errorf("enter a valid %s link", platformLabel(locType))
			}
			return nil // a valid manual link always satisfies
		}
		// No link — only allowed when the owner's calendar can auto-generate it.
		if cal := h.getCal(); cal != nil {
			ok, err := cal.CanAutoGenerate(ctx, ownerID, locType)
			if err != nil {
				h.logger.ErrorContext(ctx, "validate location: capability lookup", "error", err, "owner", ownerID)
				return nil // don't block on a transient lookup error; booking-time fallback covers it
			}
			if ok {
				return nil
			}
		}
		if locType == "teams" {
			return fmt.Errorf("connect a Microsoft 365 work account to auto-generate Teams links, or enter a Teams link")
		}
		return fmt.Errorf("connect a Google calendar to auto-generate Meet links, or enter a Google Meet link")
	case "zoom":
		if link != "" {
			if !validVideoURL(locType, link) {
				return fmt.Errorf("enter a valid Zoom link (https://…zoom.us/…)")
			}
			return nil // a valid manual link always satisfies
		}
		// No link — only allowed when the owner has connected their Zoom account, so a
		// real meeting can be auto-minted per booking.
		if zc := h.getZoom(); zc != nil {
			if connected, err := zc.Connected(ctx, ownerID); err == nil && connected {
				return nil
			}
		}
		return fmt.Errorf("connect your Zoom account to auto-generate meeting links, or enter a Zoom link")
	case "livekit":
		// Built-in video: the room is always minted server-side per booking, so there's no
		// manual link (that's what the "Video link" type is for). LiveKit must be configured.
		if h.getLiveKit() != nil {
			return nil
		}
		return fmt.Errorf("configure LiveKit in Settings → Video to host built-in video rooms")
	case "link", "custom_video":
		if !validVideoURL(locType, link) {
			return fmt.Errorf("enter a valid meeting URL (https://…)")
		}
		return nil
	case "phone":
		if !validPhone(link) {
			return fmt.Errorf("enter a valid phone number")
		}
		return nil
	default: // in_person and anything else: no value requirement
		return nil
	}
}

// smartDefaultLocation picks the default location type for a new event type created
// without one, based on what the owner has actually connected: Google Meet for Google,
// Teams for a work Microsoft account, Zoom for a connected Zoom account. All three
// auto-generate a link per booking, so the event type is bookable with nothing entered.
//
// ⛔ Every branch here MUST return a type that validateLocation accepts for this owner
// right now, because the create path skips validation when it defaults the location -
// there is no request field to blame an error on. It used to end at an unconditional
// "zoom", so on an instance with no Zoom account every such event type was born unable
// to mint a join link: bookings succeed and the attendee is told "Zoom" with no URL.
//
// in_person is the fallback because it is the one type that requires no value and so is
// always valid. It is a placeholder for the operator to change, not a guess at intent.
func (h *Handler) smartDefaultLocation(ctx context.Context, ownerID string) string {
	if cal := h.getCal(); cal != nil {
		if connected, provider, err := cal.Connected(ctx, ownerID); err == nil && connected {
			switch provider {
			case "google":
				return "google_meet"
			case "microsoft":
				if ok, _ := cal.CanAutoGenerate(ctx, ownerID, "teams"); ok {
					return "teams"
				}
			}
		}
	}
	if zc := h.getZoom(); zc != nil {
		if ok, err := zc.Connected(ctx, ownerID); err == nil && ok {
			return "zoom"
		}
	}
	return "in_person"
}

// resolveBookingHostPool splits an event type's resolved hosts into the candidate,
// required, and optional pools that booking.Create expects, per routing mode. For
// round_robin: rotation hosts are candidates (one is picked), required hosts always
// attend, optional join if free. For fixed/collective: required hosts are the
// candidates (all must be free), optional join if free. Shared by the REST
// CreateBooking handler and the MCP create_booking tool.
func resolveBookingHostPool(hosts []EventHost, routingMode string) (candidates, required, optional []string) {
	for _, hh := range hosts {
		if routingMode == "round_robin" {
			switch hh.Role {
			case "rotation":
				candidates = append(candidates, hh.UserID)
			case "required":
				required = append(required, hh.UserID)
			case "optional":
				optional = append(optional, hh.UserID)
			}
		} else {
			switch hh.Role {
			case "required":
				candidates = append(candidates, hh.UserID)
			case "optional":
				optional = append(optional, hh.UserID)
			}
		}
	}
	return candidates, required, optional
}

// errSlotUnavailable means the requested start_at fails one of the deterministic
// booking-creation checks below (too soon, too far out, or outside every relevant
// host's configured hours) — surfaced the same way as a double-booked slot, since from
// the caller's perspective it's the same "this time doesn't work" outcome.
var errSlotUnavailable = errors.New("this slot is no longer available")

// bookingNow is validateBookingTime's clock, a tiny seam (matching
// internal/handler/livekit_recording.go's timeNow) so tests can pin "now" rather than
// relying on hardcoded fixture dates staying in the future forever.
var bookingNow = func() time.Time { return time.Now() }

// validateBookingTime enforces, at creation time, the deterministic rules the public
// /slots listing already enforces when deciding what to offer (min_notice_minutes,
// max_future_days, and each host's weekly availability/overrides) — computeSlots and
// booking.Service.Create previously diverged here: computeSlots applied all three,
// Create applied none of them, so a raw POST /v1/bookings (or the MCP/assistant
// equivalents, which share this same call) could submit a start_at that was never
// actually offered. Double-booking overlap is a separate, atomic check already inside
// booking.Service.Create; this only covers the parts that don't need a live calendar
// free/busy fetch, so it stays cheap on the hot path (no external API calls).
// routingMode/candidates/required must be exactly what will be passed to
// booking.CreateParams — see resolveBookingHostPool.
func (h *Handler) validateBookingTime(ctx context.Context, et *bookableEventType, routingMode string, candidates, required []string, startAt, endAt time.Time) error {
	now := bookingNow().UTC()
	if startAt.Before(now.Add(time.Duration(et.MinNoticeMinutes) * time.Minute)) {
		return errSlotUnavailable
	}
	maxFuture := now.Add(365 * 24 * time.Hour) // 0 = no configured limit; mirrors internal/slots/generate.go
	if et.MaxFutureDays > 0 {
		maxFuture = now.Add(time.Duration(et.MaxFutureDays) * 24 * time.Hour)
	}
	if startAt.After(maxFuture) {
		return errSlotUnavailable
	}

	// Required hosts (round_robin's fixed attendees, or all of fixed/collective's
	// candidates when routingMode != round_robin — see resolveBookingHostPool) must
	// every one be within their own hours.
	checkAll := required
	if routingMode != "round_robin" {
		checkAll = candidates
	}
	for _, hostID := range checkAll {
		ok, err := h.hostAvailableAt(ctx, hostID, et.ID, startAt, endAt)
		if err != nil {
			return fmt.Errorf("check host availability: %w", err)
		}
		if !ok {
			return errSlotUnavailable
		}
	}
	if routingMode != "round_robin" {
		return nil
	}
	// Round-robin's rotation pool: at least one candidate must be within their hours
	// (mirrors slots.pickHosts' round_robin branch — the assignment itself happens
	// later, inside booking.Service.Create).
	for _, hostID := range candidates {
		ok, err := h.hostAvailableAt(ctx, hostID, et.ID, startAt, endAt)
		if err != nil {
			return fmt.Errorf("check host availability: %w", err)
		}
		if ok {
			return nil
		}
	}
	return errSlotUnavailable
}

// validateRescheduleTime enforces the same min-notice/max-future/availability-window
// rules on a reschedule's NEW time as validateBookingTime enforces on creation. Reschedule
// entry points (admin REST, the public manage-token flow, and the MCP tool) previously
// called straight into booking.Service.Reschedule, which only guards against a double-
// booking overlap — nothing stopped a manage-token holder from moving their own booking
// to a time in the next minute, years out, or outside the host's configured hours, even
// though none of that is reachable through the fixed creation path.
//
// Deliberately does NOT go through loadBookableEventType (its is_active/is_public gate is
// about NEW bookability, not about whether an EXISTING booking may still be moved — an
// operator unpublishing an event type shouldn't strand already-booked attendees). Checks
// every host currently assigned to the booking (booking_hosts), matching
// booking.Service.Reschedule's own "every host keeps their seat, so every host must be
// free" semantics — falls back to the booking's primary host_id for a legacy booking with
// no booking_hosts rows, the same fallback Reschedule itself uses.
func (h *Handler) validateRescheduleTime(ctx context.Context, bookingID, eventTypeID, fallbackHostID string, newStart, newEnd time.Time) error {
	var et bookableEventType
	et.ID = eventTypeID
	if err := h.db.QueryRowContext(ctx,
		`SELECT min_notice_minutes, max_future_days FROM event_types WHERE id = ?`, eventTypeID).
		Scan(&et.MinNoticeMinutes, &et.MaxFutureDays); err != nil {
		return fmt.Errorf("load event type constraints: %w", err)
	}

	hostRows, err := h.db.QueryContext(ctx, `SELECT user_id FROM booking_hosts WHERE booking_id = ?`, bookingID)
	if err != nil {
		return fmt.Errorf("load booking hosts: %w", err)
	}
	var hostIDs []string
	for hostRows.Next() {
		var u string
		if err := hostRows.Scan(&u); err != nil {
			hostRows.Close() // #nosec G104 -- already returning the scan error; nothing more actionable
			return fmt.Errorf("scan booking host: %w", err)
		}
		hostIDs = append(hostIDs, u)
	}
	hostRows.Close() // #nosec G104 -- rows already fully consumed above; nothing actionable on close error
	if err := hostRows.Err(); err != nil {
		return err
	}
	if len(hostIDs) == 0 { // legacy booking with no booking_hosts rows
		hostIDs = []string{fallbackHostID}
	}
	// routingMode "fixed" (i.e. not "round_robin") makes validateBookingTime require EVERY
	// one of hostIDs to be available — there's no pool to pick from on a reschedule, every
	// assigned host keeps their seat.
	return h.validateBookingTime(ctx, &et, "fixed", hostIDs, nil, newStart, newEnd)
}

// filterAvailableHosts narrows a candidate pool to the hosts actually free
// within their own configured availability for [startAt, endAt).
//
// Why this exists separately from validateBookingTime (#146): that function
// answers "does this slot exist at all?", which for round-robin means only that
// AT LEAST ONE candidate is within hours — deliberately, because it mirrors
// slots.pickHosts, and the public /slots listing must still offer a day where
// some host is free. It does NOT answer "who gets assigned?", and the
// assignment happens later inside booking.Service.Create by rotation strategy.
// Handing Create the unfiltered pool therefore let it pick a host who had
// declared themselves unavailable, booking them on the available host's slots.
//
// calendarFreeHosts does not close this gap: it filters on external calendar
// BUSY, and returns the pool untouched when no calendar provider is connected —
// the common self-hosted case, where overrides are the only availability signal.
//
// Pure DB reads (no external calls), so this is cheap on the hot path. For
// non-round-robin modes validateBookingTime has already required every
// candidate to be available, making this a no-op that preserves behaviour.
func (h *Handler) filterAvailableHosts(ctx context.Context, et *bookableEventType, candidates []string, startAt, endAt time.Time) ([]string, error) {
	available := make([]string, 0, len(candidates))
	for _, hostID := range candidates {
		ok, err := h.hostAvailableAt(ctx, hostID, et.ID, startAt, endAt)
		if err != nil {
			return nil, fmt.Errorf("check host availability: %w", err)
		}
		if ok {
			available = append(available, hostID)
		}
	}
	if len(available) == 0 {
		return nil, errSlotUnavailable
	}
	return available, nil
}

// hostAvailableAt reports whether [startAt, endAt) falls entirely within one of
// userID's configured availability windows (weekly rules, or a date override) for
// eventTypeID, per internal/slots' own per-date resolution (slots.ResolveDayWindows).
// Checks the UTC calendar date on each side of startAt too, since a host's local day
// can straddle a UTC date boundary (the same reasoning as slots_handler.go's busy-
// window widening).
func (h *Handler) hostAvailableAt(ctx context.Context, userID, eventTypeID string, startAt, endAt time.Time) (bool, error) {
	hostLoc, rules, overrides, err := h.loadHostSchedule(ctx, userID, eventTypeID)
	if err != nil {
		return false, err
	}

	startUTCDay := startAt.UTC().Truncate(24 * time.Hour)
	for _, d := range []time.Time{startUTCDay.AddDate(0, 0, -1), startUTCDay, startUTCDay.AddDate(0, 0, 1)} {
		windows, err := slots.ResolveDayWindows(hostLoc, d, rules, overrides)
		if err != nil {
			return false, err
		}
		for _, w := range windows {
			if !startAt.Before(w.Start) && !endAt.After(w.End) {
				return true, nil
			}
		}
	}
	return false, nil
}

// errNoHostAvailable means no active host can take a booking (e.g. the configured host
// was archived) — surfaced to callers as "this slot is no longer available".
var errNoHostAvailable = errors.New("no active host can take this booking")

// errPaymentRequired is returned by the shared booking core for paid event types, which can
// only be booked through the Stripe Checkout flow on the booking page (agents can't pay).
var errPaymentRequired = errors.New("this event requires payment; please book on the booking page")

// bookableEventType is the event_types fields the booking-creation and slot-computation
// paths need. loadBookableEventType is their one shared query — createBookingForSlug,
// CreateBooking, and computeSlots each used to hand-write their own column subset, which
// is exactly how the API/MCP/assistant booking path ended up missing the is_public check
// the direct booking page (book.go) always had. A future caller now gets both is_active
// and is_public enforced by construction, not by remembering to add the check.
type bookableEventType struct {
	AllowPhoneCall      bool
	ID                  string
	UserID              string
	Name                string
	DurationMinutes     int
	SlotIntervalMinutes int
	LocationType        string
	LocationValue       *string
	RoutingMode         string
	RRStrategy          string
	BufferBeforeMinutes int
	BufferAfterMinutes  int
	MinNoticeMinutes    int
	MaxFutureDays       int
	MaxActiveBookings   int
	PriceCents          int
	Currency            string
	// ShowTakenSlots opts this event type into returning the starts a booking removed,
	// so the page can grey them out. Read by the public slots endpoint only: the MCP
	// tool and the booking assistant must keep seeing bookable times and nothing else.
	ShowTakenSlots bool
	// InviteDelivery is who sends the booker's invite (booking.InviteByCalendar/ByCalnode),
	// copied onto each booking at creation.
	InviteDelivery string
}

// loadBookableEventType loads an event type by slug for the booking-creation/slot paths.
// Returns errEventTypeNotFound if the slug doesn't exist, is inactive, or isn't public —
// bookability is gated identically to the direct booking page (book.go's PublicEventType/
// BookPage), so an operator who unpublishes an event type stops it from being bookable
// everywhere, not just hidden from its own page.
func (h *Handler) loadBookableEventType(ctx context.Context, slug string) (*bookableEventType, error) {
	var et bookableEventType
	var isActive, isPublic, showTaken int
	err := h.db.QueryRowContext(ctx, `
		SELECT id, user_id, name, duration_minutes, slot_interval_minutes,
		       location_type, location_value, allow_phone_call, routing_mode, rr_strategy,
		       buffer_before_minutes, buffer_after_minutes, min_notice_minutes, max_future_days,
		       is_active, is_public, show_taken_slots, max_active_bookings, price_cents, currency,
		       invite_delivery
		FROM event_types WHERE slug = ?`, slug).
		Scan(&et.ID, &et.UserID, &et.Name, &et.DurationMinutes, &et.SlotIntervalMinutes,
			&et.LocationType, &et.LocationValue, &et.AllowPhoneCall, &et.RoutingMode, &et.RRStrategy,
			&et.BufferBeforeMinutes, &et.BufferAfterMinutes, &et.MinNoticeMinutes, &et.MaxFutureDays,
			&isActive, &isPublic, &showTaken, &et.MaxActiveBookings, &et.PriceCents, &et.Currency,
			&et.InviteDelivery)
	if err != nil || isActive == 0 || isPublic == 0 {
		return nil, errEventTypeNotFound
	}
	et.ShowTakenSlots = showTaken != 0
	// A negative buffer counts as none, as it does when the booking is written.
	et.BufferBeforeMinutes, et.BufferAfterMinutes = max(et.BufferBeforeMinutes, 0), max(et.BufferAfterMinutes, 0)
	return &et, nil
}

// createBookingForSlug is the shared public booking-creation path for one event-type slug:
// look up the (active) event type, validate intake answers, resolve the host pool, persist,
// and fire the side effects (calendar/email/webhook/reminders) in the background. Returns the
// booking. Shared by the MCP create_booking tool and the conversational booking assistant —
// no parallel code path. Errors are raw (errEventTypeNotFound, *answerError,
// booking.ErrDoubleBooked, booking.ErrBookingLimitReached, errNoHostAvailable) for callers to
// map to their own protocol.
func (h *Handler) createBookingForSlug(ctx context.Context, slug string, startAt time.Time, organizer booking.Attendee, rawAnswers []booking.Answer) (*booking.Booking, error) {
	startAt = startAt.Truncate(time.Second) // checked as it is saved (booking.Service.Create)
	// Both callers take the address from something they do not control — an LLM's
	// extraction from booker chat, or an MCP client's tool arguments — so it is checked
	// here, once, rather than in each of them. (The REST handler does not come through
	// this core; it normalises at its own intake, before its throttle reads the value.)
	email, err := normalizeBookerEmail(organizer.Email)
	if err != nil {
		return nil, err
	}
	organizer.Email = email

	et, err := h.loadBookableEventType(ctx, slug)
	if err != nil {
		return nil, err
	}
	// Paid events require the Stripe Checkout flow (booking page only) — agents/assistant
	// can't pay, so they can't book a paid event.
	if et.PriceCents > 0 {
		return nil, errPaymentRequired
	}
	// The attendee's own locale (set by the assistant from the page's resolved language;
	// empty for MCP callers, which i18n.Get turns into nil → English).
	answers, err := h.validateAnswersCore(ctx, et.ID, rawAnswers, i18n.Get(organizer.Locale))
	if err != nil {
		return nil, err
	}
	endAt := startAt.UTC().Add(time.Duration(et.DurationMinutes) * time.Minute)
	locValue := ""
	if et.LocationValue != nil {
		locValue = *et.LocationValue
	}
	hosts, err := h.resolveEventTypeHosts(ctx, et.ID)
	if err != nil {
		return nil, fmt.Errorf("resolve event-type hosts: %w", err)
	}
	candidates, required, optional := resolveBookingHostPool(hosts, et.RoutingMode)
	if len(candidates) == 0 {
		return nil, errNoHostAvailable
	}
	if err := h.validateBookingTime(ctx, et, et.RoutingMode, candidates, required, startAt.UTC(), endAt); err != nil {
		return nil, err
	}
	if candidates, err = h.filterAvailableHosts(ctx, et, candidates, startAt.UTC(), endAt); err != nil {
		return nil, err
	}
	candidates, optional, err = h.calendarFreeHosts(ctx, et, candidates, required, optional, startAt.UTC(), endAt)
	if err != nil {
		if !errors.Is(err, errSlotUnavailable) {
			h.logger.ErrorContext(ctx, "booking calendar check failed", "error", err)
		}
		return nil, err
	}
	b, err := h.bookingSvc.Create(ctx, booking.CreateParams{
		EventTypeID:         et.ID,
		HostIDs:             candidates,
		RoutingMode:         et.RoutingMode,
		RRStrategy:          et.RRStrategy,
		RequiredHosts:       required,
		OptionalHosts:       optional,
		StartAt:             startAt.UTC(),
		EndAt:               endAt,
		LocationValue:       locValue,
		LocationType:        et.LocationType,
		Organizer:           organizer,
		Answers:             answers,
		MaxActivePerInvitee: et.MaxActiveBookings,
		MaxBookingsPerHour:  maxBookingsPerEmailPerHour,
		InviteDelivery:      et.InviteDelivery,
	})
	if err != nil {
		return nil, err
	}
	go h.dispatchBookingConfirmation(b, bookingConfirmationInput{ // #nosec G118 -- deliberately its own context.Background(); the request context is cancelled the moment this handler returns, which would abort these side effects immediately
		EventTypeName:     et.Name,
		EventTypeSlug:     slug,
		LocationType:      et.LocationType,
		OrganizerName:     organizer.Name,
		OrganizerEmail:    organizer.Email,
		OrganizerTimezone: organizer.IANATimezone,
		OrganizerLocale:   organizer.Locale,
	})
	return b, nil
}

type attendeeJSON struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type bookingJSON struct {
	ID                 string `json:"id"`
	EventTypeID        string `json:"event_type_id"`
	EventTypeSlug      string `json:"event_type_slug,omitempty"`
	HostID             string `json:"host_id"`
	HostName           string `json:"host_name,omitempty"` // set in the admin "All bookings" view
	StartAt            string `json:"start_at"`
	EndAt              string `json:"end_at"`
	Status             string `json:"status"`
	CancellationReason string `json:"cancellation_reason,omitempty"`
	LocationValue      string `json:"location_value,omitempty"`
	LocationType       string `json:"location_type,omitempty"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
	PaymentStatus      string `json:"payment_status,omitempty" jsonschema:"payment state for paid event types: paid, refunded, returned_outside_stripe, or pending; absent for free bookings"`
	AmountPaidCents    int    `json:"amount_paid_cents,omitempty" jsonschema:"amount charged in minor units (e.g. cents); absent for free bookings"`
	AmountPaidCurrency string `json:"amount_paid_currency,omitempty" jsonschema:"ISO 4217 currency of the charge (lowercase)"`
	// ConfirmFailed flags a booking whose initial confirmation email failed after
	// retry — operator-visible so a lost confirmation can be followed up manually.
	ConfirmFailed bool `json:"confirm_failed,omitempty"`
	// RSVPStatus is the booker's answer to a Calnode-sent invite ("accepted", "declined",
	// "tentative"), absent until one arrives. Admin list views only.
	RSVPStatus string `json:"rsvp_status,omitempty"`
	// WillEmailAttendee is set on the answers to booking, moving and cancelling only.
	WillEmailAttendee *bool          `json:"will_email_attendee,omitempty" jsonschema:"whether the attendee gets an email about this change"`
	Attendees         []attendeeJSON `json:"attendees,omitempty"`
	Hosts             []hostBrief    `json:"hosts,omitempty"` // assigned host(s) for display; set on the public create response
}

// hostBrief is an assigned host's identity for the booking-confirmation screen.
type hostBrief struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatar_url,omitempty"`
}

func toBookingJSON(b *booking.Booking) bookingJSON {
	j := bookingJSON{
		ID:                 b.ID,
		EventTypeID:        b.EventTypeID,
		HostID:             b.HostID,
		StartAt:            b.StartAt.UTC().Format(time.RFC3339),
		EndAt:              b.EndAt.UTC().Format(time.RFC3339),
		Status:             b.Status,
		CancellationReason: b.CancellationReason,
		LocationValue:      b.LocationValue,
		LocationType:       b.LocationType,
		CreatedAt:          b.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:          b.UpdatedAt.UTC().Format(time.RFC3339),
	}
	// Payment fields are omitted for free bookings (payment_status defaults to 'none').
	if b.PaymentStatus != "" && b.PaymentStatus != "none" {
		j.PaymentStatus = b.PaymentStatus
		j.AmountPaidCents = b.AmountPaidCents
		j.AmountPaidCurrency = b.AmountPaidCurrency
	}
	j.ConfirmFailed = b.ConfirmFailed
	return j
}

// noConnectedDestination reports whether the given host has no connected destination
// calendar — the gate for attaching Calnode's own iCalendar invite to an email.
// When the host *has* a destination on a provider that auto-invites attendees
// (Google, Microsoft Graph), that provider already delivers a native invite, so our
// .ics would duplicate it. gc==nil (calendar feature off) ⇒ no destination ⇒ attach.
// On a lookup error we report false (don't attach): a missing .ics — recipients
// still have the add-to-calendar links — beats risking a duplicate invite.
//
// This is the single gate for the whole .ics feature. It keys on whether the host's
// destination provider auto-delivers invites: Google and Microsoft Graph do (so our
// .ics would duplicate), but CalDAV (no iTIP scheduling) does NOT — so a CalDAV
// destination still needs our .ics, exactly as a host with no destination does.
func (h *Handler) noConnectedDestination(ctx context.Context, hostID string) bool {
	gc := h.getCal()
	if gc == nil {
		return true
	}
	has, err := gc.HasDestination(ctx, hostID)
	if err != nil {
		return false
	}
	if !has {
		return true // no destination → attach our .ics
	}
	// Has a destination, but if that provider doesn't email guests itself (CalDAV),
	// we must still attach the .ics so the guest gets an invite.
	return !gc.InvitesGuests(ctx, hostID)
}

// CreateBooking handles POST /v1/bookings (public — no auth required).
// The caller provides the event type slug and a start time selected from /slots.
// end_at is computed from event_type.duration_minutes.
//
// Phase 1: host is always event_type.user_id. Team routing (round_robin,
// collective with multiple hosts) will be added when team CRUD lands.
func (h *Handler) CreateBooking(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)

	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "could not read request body")
		return
	}

	var req struct {
		EventTypeSlug string `json:"event_type_slug"`
		StartAt       string `json:"start_at"`
		Name          string `json:"name"`
		Email         string `json:"email"`
		Phone         string `json:"phone"`
		Timezone      string `json:"timezone"`
		// Language is the resolved page locale code (e.g. "es") the client already knows —
		// sent explicitly rather than re-derived from Accept-Language/cookie server-side,
		// since the embed widget's cross-origin fetch can't rely on the same-origin
		// calnode_lang cookie, and a site owner's forced lang= override wouldn't be visible
		// from headers alone. See internal-docs/i18n-plan.md.
		Language string `json:"language"`
		// Deliberately NOT named "company": browsers map that to the organization
		// autofill entry (ignoring autocomplete="off") and fill this invisible field
		// for real humans, who are then rejected as bots (#33).
		Honeypot string `json:"hp_extra"`
		Answers  []struct {
			QuestionID string `json:"question_id"`
			Value      string `json:"value"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(rawBody, &req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	// Honeypot: a field hidden from humans on the booking form. A non-empty value
	// means an automated submission — reject with a generic error.
	if strings.TrimSpace(req.Honeypot) != "" {
		h.logger.InfoContext(r.Context(), "booking rejected: honeypot filled")
		h.writeError(w, http.StatusBadRequest, "invalid submission")
		return
	}

	// Idempotency-Key (optional): a client — e.g. an automation agent retrying a
	// timed-out request — may resend a booking POST with the same key. We reserve
	// the key now; the original response is replayed on a repeat, and the key is
	// released on any failure path (via the deferred cleanup below) so a retry
	// after an error can still proceed. The public booking page does not send a
	// key, so this path is inert for normal bookings.
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	idemDone := false
	if idemKey != "" {
		if len(idemKey) > 255 {
			h.writeError(w, http.StatusBadRequest, "Idempotency-Key must be at most 255 characters")
			return
		}
		reqHash := idemHash(rawBody)
		rec, replay, err := h.claimIdempotencyKey(r.Context(), idemKey, reqHash)
		if err != nil {
			h.logger.ErrorContext(r.Context(), "create booking: claim idempotency key", "error", err)
			h.writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		if replay {
			if rec.StatusCode == 0 {
				h.writeError(w, http.StatusConflict, "a request with this Idempotency-Key is still being processed")
				return
			}
			if rec.RequestHash != reqHash {
				h.writeError(w, http.StatusUnprocessableEntity, "Idempotency-Key was already used with a different request body")
				return
			}
			w.Header().Set("Idempotency-Replayed", "true")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rec.StatusCode)
			_, _ = w.Write([]byte(rec.ResponseBody))
			return
		}
		// We own the key now. Release it on any non-success exit so the caller can
		// retry; the success path sets idemDone after storing the response.
		defer func() {
			if !idemDone {
				h.releaseIdempotencyKey(context.Background(), idemKey)
			}
		}()
	}

	// Locale for the booker-facing error messages below. Only errors a real booker can
	// hit through the UI are translated (limit reached, throttled, intake validation);
	// malformed-request messages ("start_at must be RFC3339") stay English, since those
	// are reachable only by a broken client and read as API diagnostics, not UI copy.
	loc := i18n.Resolve("", req.Language)

	if req.EventTypeSlug == "" || req.StartAt == "" || req.Name == "" || req.Email == "" {
		h.writeError(w, http.StatusBadRequest, "event_type_slug, start_at, name, and email are required")
		return
	}
	// Normalise before anything reads req.Email — the hourly throttle, the Stripe
	// Checkout session, the attendee row and the confirmation email all take it from
	// here, and they must all see the same bare address.
	email, err := normalizeBookerEmail(req.Email)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Email = email
	if req.Timezone == "" {
		req.Timezone = "UTC"
	}

	startAt, err := time.Parse(time.RFC3339, req.StartAt)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "start_at must be RFC3339 (e.g. 2026-06-15T09:00:00Z)")
		return
	}
	startAt = startAt.Truncate(time.Second) // checked as it is saved (booking.Service.Create)

	et, err := h.loadBookableEventType(r.Context(), req.EventTypeSlug)
	if err != nil {
		h.writeError(w, http.StatusNotFound, "event type not found")
		return
	}

	// Per-email throttle: cap how many bookings one email can create across the
	// workspace in a rolling hour, independent of IP — backstops the per-IP rate
	// limit against a single identity spamming via rotating IPs. Enforced inside
	// the creation transaction (see MaxBookingsPerHour), so concurrent requests
	// can't both slip past; the pre-check here is only a fast path. Counts
	// cancelled bookings too, so book/cancel/rebook churn is bounded.
	{
		windowStart := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
		var recent int
		if err := h.db.QueryRowContext(r.Context(), `
			SELECT COUNT(*) FROM bookings b
			JOIN booking_attendees a ON a.booking_id = b.id AND a.is_organizer = 1
			WHERE LOWER(a.email) = LOWER(?) AND b.created_at > ?`,
			req.Email, windowStart).Scan(&recent); err != nil {
			h.logger.ErrorContext(r.Context(), "create booking: per-email throttle", "error", err)
		} else if recent >= maxBookingsPerEmailPerHour {
			h.writeError(w, http.StatusTooManyRequests, loc.T("err_email_throttled"))
			return
		}
	}

	// Validate intake question answers.
	answers, err := h.validateAnswers(w, r, et.ID, loc, req.Answers)
	if err != nil {
		return // validateAnswers already wrote the error response
	}

	endAt := startAt.UTC().Add(time.Duration(et.DurationMinutes) * time.Minute)

	locValue := ""
	if et.LocationValue != nil {
		locValue = *et.LocationValue
	}

	// Resolve candidate hosts by routing mode: rotation hosts for round-robin,
	// required hosts otherwise. Archived hosts are excluded by resolveEventTypeHosts.
	req.Phone = strings.TrimSpace(req.Phone)
	if req.Phone != "" {
		if !et.AllowPhoneCall || !onlineMeetingLocation(et.LocationType) || len(req.Phone) > 40 || !validPhone(req.Phone) {
			h.writeError(w, http.StatusBadRequest, "invalid telephone number")
			return
		}
		et.LocationType = "phone"
		locValue = "tel:" + req.Phone
	}
	hosts, err := h.resolveEventTypeHosts(r.Context(), et.ID)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "create booking: resolve hosts", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	candidates, required, optional := resolveBookingHostPool(hosts, et.RoutingMode)
	if len(candidates) == 0 {
		// No active host can take this booking (e.g. the configured host was archived).
		h.writeError(w, http.StatusConflict, "this slot is no longer available")
		return
	}
	if err := h.validateBookingTime(r.Context(), et, et.RoutingMode, candidates, required, startAt.UTC(), endAt); err != nil {
		h.writeError(w, http.StatusConflict, "this slot is no longer available")
		return
	}
	if candidates, err = h.filterAvailableHosts(r.Context(), et, candidates, startAt.UTC(), endAt); err != nil {
		h.writeError(w, http.StatusConflict, "this slot is no longer available")
		return
	}

	candidates, optional, err = h.calendarFreeHosts(r.Context(), et, candidates, required, optional, startAt.UTC(), endAt)
	if err != nil {
		switch {
		case errors.Is(err, errSlotUnavailable):
			h.writeError(w, http.StatusConflict, "this slot is no longer available; please select another time")
		case errors.Is(err, errCalendarUnavailable):
			h.logger.ErrorContext(r.Context(), "booking calendar check failed", "error", err)
			h.writeError(w, http.StatusServiceUnavailable, errCalendarUnavailable.Error())
		default:
			h.logger.ErrorContext(r.Context(), "booking calendar check failed", "error", err)
			h.writeError(w, http.StatusInternalServerError, "could not complete the booking")
		}
		return
	}
	b, err := h.bookingSvc.Create(r.Context(), booking.CreateParams{
		EventTypeID:   et.ID,
		HostIDs:       candidates,
		RoutingMode:   et.RoutingMode,
		RRStrategy:    et.RRStrategy,
		RequiredHosts: required,
		OptionalHosts: optional,
		StartAt:       startAt.UTC(),
		EndAt:         endAt,
		LocationValue: locValue,
		LocationType:  et.LocationType,
		Organizer: booking.Attendee{
			Name:         req.Name,
			Email:        req.Email,
			IANATimezone: req.Timezone,
			Locale:       i18n.Resolve("", req.Language).Code,
		},
		Answers:             answers,
		MaxActivePerInvitee: et.MaxActiveBookings,
		MaxBookingsPerHour:  maxBookingsPerEmailPerHour,
		InviteDelivery:      et.InviteDelivery,
		AwaitsPayment:       et.PriceCents > 0,
	})
	if err != nil {
		if errors.Is(err, booking.ErrDoubleBooked) {
			h.writeError(w, http.StatusConflict, "this slot is no longer available")
			return
		}
		if errors.Is(err, booking.ErrEmailThrottled) {
			h.writeError(w, http.StatusTooManyRequests, loc.T("err_email_throttled"))
			return
		}
		// Not 409 — the booking page treats 409 as "slot taken". Use 422 so its
		// generic error branch surfaces this message verbatim to the invitee.
		if errors.Is(err, booking.ErrBookingLimitReached) {
			h.writeError(w, http.StatusUnprocessableEntity, loc.T("err_booking_limit"))
			return
		}
		// A question was deleted between validateAnswers and the INSERT — return a
		// clean 422 rather than leaking a generic 500 for an FK constraint failure.
		if db.IsForeignKeyViolation(err) {
			h.writeError(w, http.StatusUnprocessableEntity, "one or more questions are no longer available")
			return
		}
		h.logger.ErrorContext(r.Context(), "create booking", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// PAID event types: the booking row already holds the slot (status='confirmed'); now
	// send the booker to Stripe Checkout and DEFER all confirmation side-effects until the
	// webhook marks the payment paid. Free event types fall through to the normal path.
	if et.PriceCents > 0 {
		sc := h.getStripe()
		if sc == nil {
			// The price gate requires Stripe at save time, but never strand a charge:
			// release the hold and tell the booker payments are unavailable.
			_ = h.bookingSvc.CancelByID(r.Context(), b.ID, "payments unavailable")
			h.writeError(w, http.StatusServiceUnavailable, "payments are temporarily unavailable")
			return
		}
		checkoutURL, err := h.startBookingCheckout(r.Context(), sc, b, et.PriceCents, et.Currency, et.Name, req.EventTypeSlug, req.Email)
		if err != nil {
			h.logger.ErrorContext(r.Context(), "create booking: start checkout", "error", err, "booking_id", b.ID)
			_ = h.bookingSvc.CancelByID(r.Context(), b.ID, "checkout failed")
			h.writeError(w, http.StatusBadGateway, "could not start payment")
			return
		}
		respBody, _ := json.Marshal(map[string]any{
			"payment_required": true,
			"booking_id":       b.ID,
			"checkout_url":     checkoutURL,
		})
		if idemKey != "" {
			if err := h.finishIdempotencyKey(r.Context(), idemKey, http.StatusOK, respBody, b.ID); err != nil {
				h.logger.ErrorContext(r.Context(), "create booking: store idempotency response", "error", err)
			}
			idemDone = true
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBody)
		return
	}

	bj := toBookingJSON(b)
	bj.WillEmailAttendee = h.willEmailAttendee(r.Context(), b.ID, b.HostID, confirmationPref)
	for _, hd := range h.displayHostsForBooking(r.Context(), b.ID) {
		bj.Hosts = append(bj.Hosts, hostBrief{ID: hd.ID, Name: hd.Name, AvatarURL: hd.AvatarURL})
	}
	respBody, err := json.Marshal(bj)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "create booking: marshal response", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if idemKey != "" {
		// Persist the response so a retry with this key replays it verbatim. The
		// booking is already committed; a failure storing the key must not change
		// the outcome, so we mark it done either way (a stale pending row, if the
		// UPDATE failed, is purged by the worker's TTL sweep).
		if err := h.finishIdempotencyKey(r.Context(), idemKey, http.StatusCreated, respBody, b.ID); err != nil {
			h.logger.ErrorContext(r.Context(), "create booking: store idempotency response", "error", err)
		}
		idemDone = true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(respBody)

	// Run calendar/email/webhook side effects in the background — the booking is
	// committed; a side-effect failure must not roll it back or change the response.
	go h.dispatchBookingConfirmation(b, bookingConfirmationInput{ // #nosec G118 -- deliberately its own context.Background(); see dispatchBookingConfirmation's doc comment
		EventTypeName:     et.Name,
		EventTypeSlug:     req.EventTypeSlug,
		LocationType:      et.LocationType,
		OrganizerName:     req.Name,
		OrganizerEmail:    req.Email,
		OrganizerTimezone: req.Timezone,
		OrganizerLocale:   i18n.Resolve("", req.Language).Code,
	})
}

// bookingConfirmationInput carries the event-type and organizer details that the
// post-create side effects need but that aren't stored on the booking row.
type bookingConfirmationInput struct {
	EventTypeName     string
	EventTypeSlug     string
	LocationType      string
	OrganizerName     string
	OrganizerEmail    string
	OrganizerTimezone string
	// OrganizerLocale is the attendee's resolved locale code (e.g. "es") — same value
	// stored on booking_attendees.locale, threaded into the confirmation email.
	OrganizerLocale string
}

// hostPrefsOrDefault loads a host's notification prefs, defaulting to allOnPrefs and
// logging on error — the load-or-default-and-log shape every per-host notify loop
// (confirmation, cancellation, reschedule) needs before deciding whether to email that
// host.
func (h *Handler) hostPrefsOrDefault(ctx context.Context, bookingID, userID string) hostPrefs {
	prefs := allOnPrefs
	if p, err := h.loadHostPrefs(ctx, userID); err != nil {
		h.logger.Error("notify hosts: load host prefs", "error", err, "booking_id", bookingID, "host", userID)
	} else {
		prefs = p
	}
	return prefs
}

// hostBookingData returns a per-host copy of base with the fields every host
// notification email needs filled in: the host's own name/email (so "with <name>"
// reads correctly), the host's own invite (applyHostInvite), and the ICS sequence number.
func (h *Handler) hostBookingData(ctx context.Context, base mailer.BookingData, host assignedHost, inviteMode string, updatedAt time.Time) mailer.BookingData {
	hd := base
	hd.HostName, hd.HostEmail = host.Name, host.Email
	h.applyHostInvite(ctx, &hd, inviteMode, host.UserID)
	hd.ICSSequence = int(updatedAt.Unix())
	return hd
}

// mintMeetingLink resolves the join link for this booking's location type, minting one
// where the platform requires it. Google Meet / Microsoft Teams links are only auto-generated
// (autoGenMeet) when the primary host's connected calendar natively matches the chosen
// platform — never a link of the wrong kind; the organizer's manual link is used otherwise.
// Zoom mints under the primary host's own connected account if any, else falls back to the
// manual link. LiveKit always mints an instance-hosted room (no per-host connection). Zoom and
// LiveKit resolve here and mutate b/bData in place; a Meet/Teams link is instead captured
// later from the calendar event Google/Microsoft actually creates (see
// createHostEventsAndNotify), since only the calendar API call itself produces it.
func (h *Handler) mintMeetingLink(b *booking.Booking, in bookingConfirmationInput, bData *mailer.BookingData, hosts []assignedHost) (meetURL string, autoGenMeet bool, livekitHostURL string) {
	ctx, cancel := localCtx() // both provider lookups are database reads
	defer cancel()
	gc := h.getCal()
	if in.LocationType == "phone" {
		meetURL = b.LocationValue
	}
	if gc != nil && onlineMeetingLocation(in.LocationType) {
		if _, primaryProvider, perr := gc.Connected(ctx, primaryHost(hosts).UserID); perr == nil {
			autoGenMeet = providerMintsPlatform(in.LocationType, primaryProvider)
		} else {
			h.logger.Error("booking confirmation: primary host provider lookup", "error", perr, "booking_id", b.ID)
		}
	}
	// Seed the propagated location with the organizer's manual link when we won't
	// auto-generate, so the calendar events and emails still carry a join link.
	if onlineMeetingLocation(in.LocationType) && !autoGenMeet {
		meetURL = b.LocationValue
	}
	// Zoom is an independent meeting-link provider (not tied to the host's calendar): for a
	// Zoom-located event, default to the organizer's manual link, but if the primary host has
	// connected their own Zoom account, mint a real meeting under it and use that join URL on
	// the calendar events, the booking record, the webhook, and the emails.
	if in.LocationType == "zoom" {
		meetURL = b.LocationValue
		if zc := h.getZoom(); zc != nil {
			primaryHostID := primaryHost(hosts).UserID
			if connected, cerr := zc.Connected(ctx, primaryHostID); cerr != nil {
				h.logger.Error("zoom: connection lookup", "error", cerr, "booking_id", b.ID)
			} else if connected {
				callCtx, callDone := networkCtx()
				join, mid, zerr := zc.CreateMeeting(callCtx, primaryHostID, zoom.MeetingParams{
					Topic:           in.EventTypeName + " with " + in.OrganizerName,
					Start:           b.StartAt,
					DurationMinutes: int(b.EndAt.Sub(b.StartAt).Minutes()),
					Timezone:        in.OrganizerTimezone,
				})
				callDone()
				if zerr != nil {
					h.logger.Error("zoom: create meeting", "error", zerr, "booking_id", b.ID)
				} else {
					meetURL = join
					b.LocationValue = join
					bData.LocationValue = join
					if err := h.saveZoomMeeting(b.ID, join, mid); err != nil {
						h.logger.Error("zoom: save meeting", "error", err, "booking_id", b.ID, "zoom_meeting_id", mid)
					}
				}
			}
		}
	}
	// LiveKit: instance-level built-in video. Mint a room + an expiring, signed join URL
	// (no per-host connection, no manual link — the room is always generated). If LiveKit was
	// disabled after the event type was created, meetURL stays empty (booking still succeeds).
	if in.LocationType == "livekit" {
		if lk := h.getLiveKit(); lk != nil {
			room := "booking-" + b.ID
			// Valid from now until a bit past the meeting end (late joins / overruns). Two links:
			// the host's (controls-enabled) goes on the host calendar events + host emails; the
			// attendee's plain link goes in the attendee email + manage page + location_value.
			exp := b.EndAt.Add(2 * time.Hour)
			attendeeURL := lk.BookingJoinURL(h.workspaceURL(), room, "", exp)
			meetURL = lk.BookingJoinURL(h.workspaceURL(), room, "host", exp) // host calendar events
			livekitHostURL = meetURL
			b.LocationValue = attendeeURL
			bData.LocationValue = attendeeURL
			if err := h.execLocal(
				`UPDATE bookings SET location_value = ?, livekit_room = ? WHERE id = ?`,
				attendeeURL, room, b.ID); err != nil {
				h.logger.Error("livekit: save room", "error", err, "booking_id", b.ID)
			}
		}
	}
	return meetURL, autoGenMeet, livekitHostURL
}

// remintLiveKitLinks re-mints a LiveKit booking's join URLs after a reschedule. The
// room itself is stable ("booking-<id>"), but the signed URLs expire shortly after
// the meeting end — without this, the reschedule email, the manage page, and the
// stored record keep pointing at tokens that die with the original date (#98).
// Updates bookings.location_value (attendee link) and b in place; the room column
// is unchanged. No-op when LiveKit is disabled or the booking never minted a room.
func (h *Handler) remintLiveKitLinks(ctx context.Context, b *booking.Booking) {
	lk := h.getLiveKit()
	if lk == nil {
		return
	}
	var room string
	if err := h.db.QueryRowContext(ctx,
		`SELECT COALESCE(livekit_room,'') FROM bookings WHERE id = ?`, b.ID).Scan(&room); err != nil || room == "" {
		return
	}
	exp := b.EndAt.Add(2 * time.Hour)
	attendeeURL := lk.BookingJoinURL(h.workspaceURL(), room, "", exp)
	if _, err := h.db.ExecContext(ctx,
		`UPDATE bookings SET location_value = ? WHERE id = ?`, attendeeURL, b.ID); err != nil {
		h.logger.Error("livekit: refresh location on reschedule", "error", err, "booking_id", b.ID)
		return
	}
	b.LocationValue = attendeeURL
}

// hostEventLocation picks the Location for a host's calendar event. That event adds the
// attendee as a guest (see gcal's CreateEvent), so the calendar provider (Google/Microsoft/
// CalDAV) emails this value straight to the attendee via its own native invite — bypassing
// Calnode's host/attendee link split entirely if it were ever a privileged link. For a LiveKit
// booking (livekitHostURL != ""), meetURL IS the host-role join link, so it must never land
// here; use the plain attendee-safe link instead (the host still gets their privileged link
// separately, via their own confirmation email, which never reaches the attendee's inbox). For
// every other location type, meetURL is already attendee-safe (or "" until the primary host's
// event auto-generates one — see the auto-gen-Meet branch below, which updates meetURL for
// later/secondary-host iterations).
func hostEventLocation(meetURL, livekitHostURL, attendeeLocationValue string) string {
	if livekitHostURL != "" {
		return attendeeLocationValue
	}
	return meetURL
}

// createHostEvents creates a calendar event on each assigned host's connected
// calendar (Group bookings put several hosts on the meeting; round-robin/Normal has one).
// For the primary host, a successfully-created Google Meet/Teams link is captured into
// bData.LocationValue — the only place such a link becomes available, since minting it is a
// side effect of the calendar API call itself (see mintMeetingLink's doc comment).
//
// Each host's call has its own time, inside a total that ends well before the reconciler's
// 5-minute grace: a host still missing its event then gets it from the reconciler, once.
func (h *Handler) createHostEvents(b *booking.Booking, in bookingConfirmationInput, bData *mailer.BookingData, hosts []assignedHost, meetURL string, autoGenMeet bool, livekitHostURL string) {
	gc := h.getCal()
	if gc == nil {
		return
	}
	allCtx, allDone := context.WithTimeout(context.Background(), hostEventsTimeout)
	defer allDone()
	for _, host := range hosts {
		// The host has this meeting already: creating it again would leave the first event
		// on the calendar with nothing pointing at it, and invite the booker twice.
		if host.ExternalEventID != "" {
			if host.IsPrimary && meetURL == "" {
				meetURL = b.LocationValue // the link that event made, for the other hosts
			}
			continue
		}
		// The time as it is now: a reschedule skips a host who has no event yet.
		now, err := h.currentBooking(b.ID)
		if err != nil {
			h.logger.Error("read the booking for its calendar event", "error", err, "booking_id", b.ID)
			h.nudgeCalendarReconcile() // creates the missing events
			return
		}
		if now.Status == "cancelled" {
			return
		}
		if autoGenMeet && !host.IsPrimary && meetURL == "" {
			meetURL = now.LocationValue // another part of the server may have made the first host's event
		}
		ctx, cancel := context.WithTimeout(allCtx, networkCallTimeout)
		eventID, link, calID, provider, err := gc.CreateEvent(ctx, host.UserID, calendar.CreateEventParams{
			// The attendee is added as a calendar invitee below, so this text reaches
			// them via the provider's own native invite (Google/Outlook/CalDAV) —
			// follows their locale like the confirmation email, not English/host-fixed.
			Summary:        bData.Tf("calendar_event_summary", in.EventTypeName, in.OrganizerName),
			Description:    bData.Tf("calendar_event_booking_id", b.ID),
			Location:       hostEventLocation(meetURL, livekitHostURL, bData.LocationValue), // empty until the primary creates it; secondary hosts get the link
			Start:          now.StartAt,
			End:            now.EndAt,
			OrganizerName:  in.OrganizerName,
			OrganizerEmail: calendarInvitee(b.InviteDelivery, in.OrganizerEmail),
			AddMeet:        autoGenMeet && host.IsPrimary,
		})
		cancel()
		if err != nil {
			h.logger.Error("create gcal event", "error", err, "booking_id", b.ID, "host", host.UserID)
			h.nudgeCalendarReconcile() // heal this missing event on a later sweep
			continue
		}
		if eventID == "" {
			continue
		}
		if !h.keepHostEvent(gc, hostEvent{bookingID: b.ID, hostID: host.UserID, isPrimary: host.IsPrimary,
			eventID: eventID, calendarID: calID, provider: provider, link: link, start: now.StartAt, end: now.EndAt}) {
			h.nudgeCalendarReconcile() // the host is without an event again
			continue
		}
		// The generated Meet link is on the booking now, for the manage page. bData feeds
		// the confirmation emails (sent afterwards); updating it here reaches every send
		// that follows.
		if host.IsPrimary && link != "" {
			meetURL = link
			bData.LocationValue = link
		}
	}
}

// Time limits for the side effects of a booking. They are separate on purpose: one slow
// calendar or mail server uses up its own time and nobody else's. Variables so that a test
// can shorten them.
var (
	// localWriteTimeout is for one group of database statements.
	localWriteTimeout = 10 * time.Second
	// networkCallTimeout is for one call to a calendar, meeting or mail provider.
	networkCallTimeout = 30 * time.Second
	// hostEventsTimeout is for all hosts' calendar events together. It has to stay below
	// the reconciler's 5-minute grace (reconcileCreations), or both could create one.
	hostEventsTimeout = 2 * time.Minute
	// confirmationRetryDelay is the wait before a confirmation email is sent again.
	confirmationRetryDelay = 5 * time.Second
)

// localCtx returns a fresh context for a group of database statements, whatever the
// network calls before it used up.
func localCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), localWriteTimeout)
}

// networkCtx returns a fresh context for one provider call.
func networkCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), networkCallTimeout)
}

// execLocal runs one statement on a context of its own (localCtx).
func (h *Handler) execLocal(query string, args ...any) error {
	ctx, cancel := localCtx()
	defer cancel()
	_, err := h.db.ExecContext(ctx, query, args...)
	return err
}

// sendMail sends one email within its own networkCallTimeout.
func (h *Handler) sendMail(send func(context.Context, mailer.Mailer, mailer.BookingData) error, d mailer.BookingData) error {
	ctx, cancel := networkCtx()
	defer cancel()
	return send(ctx, h.getMailer(), d)
}

// sendConfirmation delivers one confirmation email with a single retry: transient
// SMTP stalls and 5xx blips are the common loss mode, and dispatch runs in the
// background where waiting a few seconds costs nothing. Each attempt has its own time. A
// final failure is recorded on the booking at once (confirm_failed, shown on the booking
// JSON), so a lost confirmation stays visible to the operator.
//
// A booking that was cancelled or moved while an earlier email was waiting is not
// confirmed any more: its own emails say what is true now. When that cannot be read, the
// attempt has failed like one the mail server refused.
func (h *Handler) sendConfirmation(b *booking.Booking, who string, send func(context.Context, mailer.Mailer, mailer.BookingData) error, d mailer.BookingData) {
	for attempt := 1; ; attempt++ {
		err := h.bookingStands(b)
		if errors.Is(err, booking.ErrChanged) {
			h.logger.Info("booking confirmation email not sent: the booking changed", "who", who, "booking_id", b.ID)
			return
		}
		if err == nil {
			err = h.sendMail(send, d)
		}
		if err == nil {
			return
		}
		if attempt == 1 {
			h.logger.Error("booking confirmation email, retrying", "who", who, "error", err, "booking_id", b.ID)
			time.Sleep(confirmationRetryDelay)
			continue
		}
		h.logger.Error("booking confirmation email (failed)", "who", who, "error", err, "booking_id", b.ID)
		if err := h.execLocal(`UPDATE bookings SET confirm_failed = 1 WHERE id = ?`, b.ID); err != nil {
			h.logger.Error("booking confirmation: flag failure", "error", err, "booking_id", b.ID)
		}
		return
	}
}

// bookingStands returns nil when b still has the status, time and host it was loaded with,
// booking.ErrChanged when it does not, and any other error when that could not be read.
func (h *Handler) bookingStands(b *booking.Booking) error {
	ctx, cancel := localCtx()
	defer cancel()
	now, err := h.bookingSvc.Get(ctx, b.ID)
	if err != nil {
		return err
	}
	if !now.SameMeeting(b) {
		return booking.ErrChanged
	}
	return nil
}

// sendIfStands sends one email about b as it was loaded, unless an email before it took so
// long that b is something else by now. what names the email in the log.
func (h *Handler) sendIfStands(b *booking.Booking, what string, send func(context.Context, mailer.Mailer, mailer.BookingData) error, d mailer.BookingData) {
	err := h.bookingStands(b)
	if err == nil {
		err = h.sendMail(send, d)
	}
	if err != nil {
		h.logger.Error(what, "error", err, "booking_id", b.ID)
	}
}

// dispatchBookingConfirmation runs the post-create side effects for a booking:
// reminder scheduling, calendar events on each assigned host's connected calendar
// (auto-generating a Meet/Teams link only when the host's provider natively matches the
// platform), the booking.created webhook, and confirmation emails to hosts and attendee.
// Intended to run in its own goroutine; every failure is logged,
// never fatal. Shared by the REST CreateBooking handler and the MCP create_booking tool.
//
// ⛔ The order is what keeps a slow provider from losing work. Reminders need nothing from
// the network and are queued first. The webhook carries the meeting link, so it is queued
// once the calendar and the meeting provider have answered or run out of time. Email, which
// can take longest, is last, and every step has its own time.
func (h *Handler) dispatchBookingConfirmation(b *booking.Booking, in bookingConfirmationInput) {
	remindCtx, remindDone := localCtx()
	if err := h.enqueueBookingReminders(remindCtx, b.EventTypeID, b.ID, b.StartAt); err != nil {
		h.logger.Error("enqueue reminders", "error", err, "booking_id", b.ID)
	}
	remindDone()
	ctx, cancel := localCtx()
	defer cancel()
	bData := mailer.BookingData{
		BookingID:         b.ID,
		EventTypeName:     in.EventTypeName,
		EventTypeSlug:     in.EventTypeSlug,
		OrganizerName:     in.OrganizerName,
		OrganizerEmail:    in.OrganizerEmail,
		OrganizerTimezone: in.OrganizerTimezone,
		StartAt:           b.StartAt,
		EndAt:             b.EndAt,
		LocationValue:     b.LocationValue,
		BaseURL:           h.publicURL(),
		Locale:            i18n.Get(in.OrganizerLocale),
	}
	h.applyBranding(ctx, &bData)
	// Every assigned host attends (Group books several; round-robin/Normal one).
	hosts, err := h.assignedHosts(ctx, b.ID)
	if err != nil || len(hosts) == 0 {
		h.logger.Error("booking confirmation: load assigned hosts", "error", err, "booking_id", b.ID)
		// Fall back to the primary host so notifications still go out.
		fb := assignedHost{UserID: b.HostID, IsPrimary: true}
		_ = h.db.QueryRowContext(ctx, `SELECT name, email FROM users WHERE id = ?`, b.HostID).
			Scan(&fb.Name, &fb.Email)
		hosts = []assignedHost{fb}
	}
	if tok, err := h.bookingSvc.IssueManageToken(ctx, b.ID); err != nil {
		h.logger.Error("issue manage token", "error", err, "booking_id", b.ID)
	} else {
		bData.ManageURL = h.publicURL() + "/manage/" + tok
	}
	var msgNote, subjNote sql.NullString
	_ = h.db.QueryRowContext(ctx, `SELECT msg_confirmation, subj_confirmation FROM event_types WHERE id = ?`, b.EventTypeID).
		Scan(&msgNote, &subjNote)
	if msgNote.Valid {
		bData.CustomNote = msgNote.String
	}
	if subjNote.Valid {
		bData.SubjectOverride = subjNote.String
	}

	meetURL, autoGenMeet, livekitHostURL := h.mintMeetingLink(b, in, &bData, hosts)
	h.createHostEvents(b, in, &bData, hosts, meetURL, autoGenMeet, livekitHostURL)
	if autoGenMeet {
		// The link may be that of an event another part of the server made first.
		if now, err := h.currentBooking(b.ID); err != nil {
			h.logger.Error("booking confirmation: read the meeting link", "error", err, "booking_id", b.ID)
		} else if now.LocationValue != "" {
			bData.LocationValue = now.LocationValue
		}
	}

	// Counted where the lifecycle event is dispatched, not where the webhook is enqueued:
	// an instance with no webhooks configured still has bookings worth counting. This runs
	// on every create path (REST + MCP) because dispatchBookingConfirmation is shared.
	metrics.BookingEvent(metrics.BookingCreated)
	queueCtx, queueDone := localCtx()
	defer queueDone()
	if h.webhookSvc != nil {
		if err := h.webhookSvc.Enqueue(queueCtx, "booking.created", webhook.BookingPayload{
			ID:                 b.ID,
			EventTypeSlug:      in.EventTypeSlug,
			HostID:             b.HostID,
			StartAt:            b.StartAt.UTC().Format(time.RFC3339),
			EndAt:              b.EndAt.UTC().Format(time.RFC3339),
			Status:             b.Status,
			LocationValue:      bData.LocationValue, // the calendar may have made the link
			CreatedAt:          b.CreatedAt.UTC().Format(time.RFC3339),
			PaymentStatus:      paymentStatusForWebhook(b.PaymentStatus),
			AmountPaidCents:    b.AmountPaidCents,
			AmountPaidCurrency: b.AmountPaidCurrency,
		}); err != nil {
			h.logger.Error("enqueue booking.created webhook", "error", err, "booking_id", b.ID)
		}
	}

	mailCtx, mailDataDone := localCtx()
	defer mailDataDone()
	type outgoing struct {
		who  string
		send func(context.Context, mailer.Mailer, mailer.BookingData) error
		data mailer.BookingData
	}
	var mails []outgoing // built before the first send, which may take its whole time
	primaryPrefs := allOnPrefs
	for _, host := range hosts {
		prefs := h.hostPrefsOrDefault(mailCtx, b.ID, host.UserID)
		if host.IsPrimary {
			primaryPrefs = prefs
		}
		if prefs.NotifyHostBooking {
			hd := h.hostBookingData(mailCtx, bData, host, b.InviteDelivery, b.UpdatedAt)
			if livekitHostURL != "" {
				hd.LocationValue = livekitHostURL // host email gets the controls-enabled link
			}
			mails = append(mails, outgoing{"host/" + host.UserID, mailer.SendConfirmationToHost, hd})
		}
	}
	// Attendee confirmation, once. "With:" names the primary host; gated on the
	// primary host's notification preference (matches prior behaviour).
	if primaryPrefs.NotifyConfirmation {
		bData.HostName, bData.HostEmail = primaryHost(hosts).Name, primaryHost(hosts).Email
		h.applyInviteDelivery(mailCtx, &bData, b.InviteDelivery, b.HostID)
		bData.ICSSequence = int(b.UpdatedAt.Unix())
		mails = append(mails, outgoing{"attendee", mailer.SendConfirmationToAttendee, bData})
	}
	for _, m := range mails {
		h.sendConfirmation(b, m.who, m.send, m.data)
	}
}

// GetBooking handles GET /v1/bookings/{id} (admin — RequireAuth + CredentialWorkspace).
//
// ⛔ It was public until F4, with the booking id as the entire capability. The scoping
// is what produces the cross-workspace 404: the handle is bound to the caller's
// credential's workspace, so another workspace's id is a row that does not exist rather
// than a predicate this handler has to remember to write.
//
// ⚠️ Residual, stated rather than fixed here: it carries no per-user check, so any
// authenticated member of the workspace can read any of its bookings by id. Its
// siblings are not uniform on that point — GetBookingAnswers and RescheduleBooking
// are host-only, CancelBooking is admin-or-host, GetBookingNotes is deliberately
// admin-wide (see its comment and audit/claims.yaml) — so narrowing this one is an
// access-model decision that would want the MCP get_booking tool moved with it. F4
// closes the unauthenticated hole and changes nothing else.
func (h *Handler) GetBooking(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, err := h.bookingSvc.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, booking.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "booking not found")
			return
		}
		h.logger.ErrorContext(r.Context(), "get booking", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	// The list's visibility rule (parseBookingListFilter): a member sees only bookings
	// they host, as primary or assigned host. Anything else reads as not found.
	if user, _ := userFromContext(r.Context()); !user.IsAdmin && !h.userHostsBooking(r.Context(), user.ID, id) {
		h.writeError(w, http.StatusNotFound, "booking not found")
		return
	}
	h.writeJSON(w, http.StatusOK, toBookingJSON(b))
}

// Bookings are paginated. The list used to be unbounded: it loaded every booking the
// caller could see and then ran enrichment queries whose IN clause held every id
// returned, against a single-connection pool (ARCHITECTURE §17). A page bounds both.
const (
	bookingsPageDefault = 50
	bookingsPageMax     = 200
)

// bookingStatuses are the values bookings.status is allowed to hold. Filtering on
// anything else is rejected rather than silently returning nothing.
var bookingStatuses = map[string]bool{"confirmed": true, "cancelled": true, "rescheduled": true}

// errNoMatches means the request was valid but names something that cannot exist, so
// the answer is an empty page rather than an error: a stale event-type slug in a
// bookmarked URL should render an empty list, not a failure nobody can act on. The
// caller short-circuits on it, which also skips two queries that could only return
// nothing.
var errNoMatches = errors.New("filter matches nothing")

// parseBookingListFilter turns the query string into a booking.ListFilter, applying
// the visibility rule: members are pinned to bookings they host, and only an admin
// may widen to the workspace with ?scope=all. Every other filter narrows further, so
// a member passing host= or team= can never see more than their own bookings.
func (h *Handler) parseBookingListFilter(ctx context.Context, q url.Values, user AuthUser) (booking.ListFilter, error) {
	f := booking.ListFilter{
		Now:    time.Now().UTC(),
		Limit:  bookingsPageDefault,
		HostID: q.Get("host"),
		TeamID: q.Get("team"),
		Order:  q.Get("order"),
	}
	if !(q.Get("scope") == "all" && user.IsAdmin) {
		f.ViewerID = user.ID
	}

	if s := q.Get("status"); s != "" {
		if !bookingStatuses[s] {
			return f, fmt.Errorf("status must be one of confirmed, cancelled, rescheduled")
		}
		f.Status = s
	}
	if w := q.Get("when"); w != "" {
		if w != "upcoming" && w != "past" {
			return f, fmt.Errorf("when must be upcoming or past")
		}
		f.When = w
	}
	var err error
	if f.From, err = parseDayStart(q.Get("from")); err != nil {
		return f, fmt.Errorf("from must be YYYY-MM-DD")
	}
	if f.To, err = parseDayStart(q.Get("to")); err != nil {
		return f, fmt.Errorf("to must be YYYY-MM-DD")
	}
	if !f.To.IsZero() {
		f.To = f.To.AddDate(0, 0, 1) // "to" names a day, and the whole of it is included
	}

	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return f, fmt.Errorf("limit must be a positive integer")
		}
		f.Limit = min(n, bookingsPageMax)
	}
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return f, fmt.Errorf("offset must be a non-negative integer")
		}
		f.Offset = n
	}

	// Resolved last, and deliberately: it is the only branch that returns
	// errNoMatches, and the caller echoes f.Limit/f.Offset back in that empty
	// response. Resolving it earlier would echo the defaults instead of what was asked
	// for, so a client paging through results would see its own page size change.
	if slug := q.Get("event_type"); slug != "" {
		var id string
		if err := h.db.QueryRowContext(ctx, `SELECT id FROM event_types WHERE slug = ?`, slug).Scan(&id); err != nil {
			return f, errNoMatches
		}
		f.EventTypeID = id
	}
	return f, nil
}

// parseDayStart parses a YYYY-MM-DD day into midnight UTC. Empty is the zero time,
// meaning unbounded, not an error.
func parseDayStart(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse("2006-01-02", s)
}

// ListBookings handles GET /v1/bookings (admin — lists bookings for the current user).
// Returns bookings enriched with event_type_slug and the organizer attendee.
//
// Filters (event_type, host, team, status, when, from, to) and pagination are applied
// in SQL by booking.List; see parseBookingListFilter for the visibility rule.
func (h *Handler) ListBookings(w http.ResponseWriter, r *http.Request) {
	user, _ := userFromContext(r.Context())

	f, err := h.parseBookingListFilter(r.Context(), r.URL.Query(), user)
	switch {
	case errors.Is(err, errNoMatches):
		h.writeJSON(w, http.StatusOK, map[string]any{
			"items": []bookingJSON{}, "total": 0,
			"counts": map[string]int{"upcoming": 0, "past": 0},
			"limit":  f.Limit, "offset": f.Offset,
		})
		return
	case err != nil:
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	bookings, err := h.bookingSvc.List(r.Context(), f)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list bookings", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	// Counts must be their own query, not len(bookings): the page is a slice of the
	// match set and the tab labels describe the whole of it. Runs after List has
	// drained its rows - querying inside an open cursor deadlocks the single
	// connection pool.
	counts, err := h.bookingSvc.Counts(r.Context(), f)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list bookings: counts", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	items, err := h.enrichBookings(r.Context(), bookings, f.ViewerID == "")
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list bookings: enrich", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	h.writeJSON(w, http.StatusOK, map[string]any{
		"items":  items,
		"total":  counts.Total(),
		"counts": map[string]int{"upcoming": counts.Upcoming, "past": counts.Past},
		"limit":  f.Limit,
		"offset": f.Offset,
	})
}

// enrichBookings decorates one page of bookings with their event-type slug, the
// organizer attendee, and (for the workspace view) the host's name. Bounded by the
// page size, so the IN clauses stay small.
func (h *Handler) enrichBookings(ctx context.Context, bookings []booking.Booking, withHostName bool) ([]bookingJSON, error) {
	items := make([]bookingJSON, len(bookings))
	idxByID := make(map[string]int, len(bookings))
	for i := range bookings {
		items[i] = toBookingJSON(&bookings[i])
		items[i].Attendees = []attendeeJSON{} // ensure non-null in JSON
		idxByID[bookings[i].ID] = i
	}
	if len(items) == 0 {
		return items, nil
	}

	ids := make([]any, len(bookings))
	for i, b := range bookings {
		ids[i] = b.ID
	}
	ph := placeholders(len(ids))

	// Event type slugs.
	if err := h.scanPairs(ctx, bookingSlugsQuery, ids, func(bid, val string) {
		if i, ok := idxByID[bid]; ok {
			items[i].EventTypeSlug = val
		}
	}); err != nil {
		return nil, err
	}

	// In the admin "All bookings" view, label each row with its host's name.
	if withHostName {
		if err := h.scanPairs(ctx, bookingHostNamesQuery, ids, func(bid, val string) {
			if i, ok := idxByID[bid]; ok {
				items[i].HostName = val
			}
		}); err != nil {
			return nil, err
		}
	}

	// The booker's RSVP to a Calnode-sent invite, once one has arrived.
	if err := h.scanPairs(ctx, bookingRSVPQuery, ids, func(bid, val string) {
		if i, ok := idxByID[bid]; ok {
			items[i].RSVPStatus = val
		}
	}); err != nil {
		return nil, err
	}

	// Organizer attendee. Three columns, so it doesn't fit scanPairs; ph is a generated
	// run of "?" and every id is bound.
	rows, err := h.db.QueryContext(ctx, // #nosec G701 -- ph is placeholders(), a generated run of "?"; every value is bound via ids..., never concatenated into the SQL text
		`SELECT booking_id, name, email FROM booking_attendees
		 WHERE booking_id IN (`+ph+`) AND is_organizer = 1`, ids...) // #nosec G202 -- ph is a generated run of "?" placeholders; every value is bound via ids...
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var bid, name, email string
		if err := rows.Scan(&bid, &name, &email); err != nil {
			continue
		}
		if i, ok := idxByID[bid]; ok {
			items[i].Attendees = append(items[i].Attendees, attendeeJSON{Name: name, Email: email})
		}
	}
	return items, rows.Err()
}

// pairQuery is a two-column (id, value) lookup whose single %s is filled with a
// generated run of "?" placeholders and nothing else.
//
// It is a distinct type, and its only values are the constants below, so runtime-built
// SQL cannot reach scanPairs without an explicit and obvious conversion. An earlier
// version took a plain string, which gosec flagged as a taint sink (G701) and was
// right to: nothing about the signature stopped a later caller concatenating user
// input into it. Same reasoning as the closed emailSecret type in email_settings.go.
type pairQuery string

const (
	bookingSlugsQuery pairQuery = `SELECT b.id, COALESCE(et.slug, '') FROM bookings b
		 LEFT JOIN event_types et ON et.id = b.event_type_id
		 WHERE b.id IN (%s)`

	bookingHostNamesQuery pairQuery = `SELECT b.id, COALESCE(u.name, '') FROM bookings b
		 LEFT JOIN users u ON u.id = b.host_id
		 WHERE b.id IN (%s)`

	bookingRSVPQuery pairQuery = `SELECT a.booking_id, a.rsvp_status FROM booking_attendees a
		 WHERE a.is_organizer = 1 AND a.rsvp_status != 'needs-action' AND a.booking_id IN (%s)`
)

// placeholders returns "?,?,?" for n, for an IN clause. n must be positive.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// scanPairs runs one of the pairQuery lookups over ids and hands each row to apply.
// The rows are drained before returning, so callers never hold a cursor open across
// another query - the single-connection pool deadlocks if they do.
func (h *Handler) scanPairs(ctx context.Context, q pairQuery, ids []any, apply func(id, value string)) error {
	stmt := fmt.Sprintf(string(q), placeholders(len(ids)))
	rows, err := h.db.QueryContext(ctx, stmt, ids...) // #nosec G701 G201 -- q is one of the pairQuery constants above; the only interpolated value is placeholders(), a generated run of "?"; every id is bound via ids... and never concatenated into the SQL text
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, val string
		if err := rows.Scan(&id, &val); err != nil {
			continue
		}
		apply(id, val)
	}
	return rows.Err()
}

// CancelBooking handles POST /v1/bookings/{id}/cancel (admin).
func (h *Handler) CancelBooking(w http.ResponseWriter, r *http.Request) {
	user, _ := userFromContext(r.Context())
	id := r.PathValue("id")
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)

	var req struct {
		Reason string `json:"reason"`
	}
	// The reason is optional, so a body that does not decode is a cancel without one.
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		req.Reason = "" // it may have been read before the error
	}

	// Booker manage-link cancels (CancelByToken) and system cancels keep their own reasons;
	// this path always names the caller first.
	reason := hostCancelReason(user, req.Reason)

	// Admins (and the owner) may cancel any booking — needed to resolve a
	// departing member's meetings. Non-admin hosts can cancel only their own.
	var cancelErr error
	if user.IsAdmin {
		cancelErr = h.bookingSvc.CancelByID(r.Context(), id, reason)
	} else {
		cancelErr = h.bookingSvc.Cancel(r.Context(), user.ID, id, reason)
	}
	if err := cancelErr; err != nil {
		switch {
		case errors.Is(err, booking.ErrNotFound):
			h.writeError(w, http.StatusNotFound, "booking not found")
		case errors.Is(err, booking.ErrAlreadyCancelled):
			h.writeError(w, http.StatusConflict, "booking already cancelled")
		default:
			h.logger.ErrorContext(r.Context(), "cancel booking", "error", err)
			h.writeError(w, http.StatusInternalServerError, "internal error")
		}
		return
	}

	b, err := h.bookingSvc.Get(r.Context(), id)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "fetch cancelled booking", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := toBookingJSON(b)
	out.WillEmailAttendee = h.willEmailAttendee(r.Context(), b.ID, b.HostID, cancellationPref)
	h.writeJSON(w, http.StatusOK, out)

	// Cancel calendar events and send cancellation emails in the background.
	go h.cancelSideEffects(*b) // #nosec G118 -- deliberately its own context.Background(); see cancelSideEffects' doc comment
}

// cancelRefundTimeout bounds reading the payment settings and calling Stripe for the refund
// of a cancelled booking. A variable so that a test can shorten it.
var cancelRefundTimeout = 30 * time.Second

// cancelSideEffects removes every assigned host's calendar event, notifies each
// host, emails the attendee, and fires the webhook for a cancelled booking. Runs
// in its own context so it can be launched in a goroutine after the response is
// written. Shared by the admin (CancelBooking) and manage-link (CancelByToken)
// cancel paths so both fan out across all hosts (Group bookings).
func (h *Handler) cancelSideEffects(b booking.Booking) {
	// Refund the Stripe payment if this was a paid booking. First, so that nothing below
	// that fails or runs slow can keep the refund from being queued; and on time of its own,
	// so that a slow Stripe cannot keep the rest from running.
	refundCtx, refundDone := context.WithTimeout(context.Background(), cancelRefundTimeout)
	h.refundBookingPayment(refundCtx, b.ID)
	refundDone()

	ctx, cancel := localCtx()
	defer cancel()
	d, err := h.loadCancellationData(ctx, &b)
	if err != nil {
		h.logger.Error("booking cancellation: load data", "error", err, "booking_id", b.ID)
		return
	}
	d.BaseURL = h.publicURL()
	h.applyBranding(ctx, &d)
	var msgNote, subjNote sql.NullString
	_ = h.db.QueryRowContext(ctx, `SELECT msg_cancellation, subj_cancellation FROM event_types WHERE id = ?`, b.EventTypeID).
		Scan(&msgNote, &subjNote)
	if msgNote.Valid {
		d.CustomNote = msgNote.String
	}
	if subjNote.Valid {
		d.SubjectOverride = subjNote.String
	}

	// The webhook is queued before the calendar and mail servers are called, so that a slow
	// one cannot keep it from being queued.
	//
	// Re-read payment state — refundBookingPayment above may have flipped it to 'refunded'.
	var payStatus, payCur string
	var payAmt int
	_ = h.db.QueryRowContext(ctx,
		`SELECT payment_status, amount_paid_cents, amount_paid_currency FROM bookings WHERE id = ?`, b.ID).
		Scan(&payStatus, &payAmt, &payCur)
	metrics.BookingEvent(metrics.BookingCancelled)
	if h.webhookSvc != nil {
		if err := h.webhookSvc.Enqueue(ctx, "booking.cancelled", webhook.BookingPayload{
			ID:                 b.ID,
			EventTypeSlug:      d.EventTypeSlug,
			HostID:             b.HostID,
			StartAt:            b.StartAt.UTC().Format(time.RFC3339),
			EndAt:              b.EndAt.UTC().Format(time.RFC3339),
			Status:             b.Status,
			CancellationReason: b.CancellationReason,
			LocationValue:      b.LocationValue,
			CreatedAt:          b.CreatedAt.UTC().Format(time.RFC3339),
			PaymentStatus:      paymentStatusForWebhook(payStatus),
			AmountPaidCents:    payAmt,
			AmountPaidCurrency: payCur,
		}); err != nil {
			h.logger.Error("enqueue booking.cancelled webhook", "error", err, "booking_id", b.ID)
		}
	}

	// Cancel each assigned host's calendar event and notify each host. Group
	// bookings put the meeting on several calendars; remove them all. Read the
	// host list fully first — the inner CancelEvent/loadHostPrefs queries can't run
	// while a cursor holds the single DB connection (would deadlock).
	gc := h.getCal()
	// Delete the Zoom meeting this booking minted (if any) — independent of the calendar.
	zoomCtx, zoomDone := networkCtx()
	h.cancelZoomMeeting(zoomCtx, &b)
	zoomDone()
	var primaryPrefs = allOnPrefs
	hostsCtx, hostsDone := localCtx()
	hosts, hErr := h.assignedHosts(hostsCtx, b.ID)
	hostsDone()
	if hErr != nil {
		h.logger.Error("booking cancellation: load hosts", "error", hErr, "booking_id", b.ID)
	}
	for _, host := range hosts {
		if gc != nil && host.ExternalEventID != "" {
			calCtx, calDone := networkCtx()
			err := gc.CancelEvent(calCtx, host.UserID, host.ExternalCalendarID, host.ExternalEventID, host.ExternalProvider)
			calDone()
			if err != nil {
				h.logger.Error("cancel gcal event", "error", err, "booking_id", b.ID, "host", host.UserID)
				h.nudgeCalendarReconcile() // event still on the calendar — heal on a later sweep
			} else {
				// Event removed — clear the id (matching the reconciler) so it isn't
				// re-processed and so own-event exclusion, which keys on a non-empty
				// external_event_id, stops treating this slot as ours.
				if err := h.execLocal(
					`UPDATE booking_hosts SET external_event_id = NULL WHERE booking_id = ? AND user_id = ?`,
					b.ID, host.UserID); err != nil {
					h.logger.Error("clear cancelled event id", "error", err, "booking_id", b.ID, "host", host.UserID)
				}
				if host.IsPrimary {
					if err := h.execLocal(
						`UPDATE bookings SET external_event_id = NULL WHERE id = ?`, b.ID); err != nil {
						h.logger.Error("clear cancelled booking event id", "error", err, "booking_id", b.ID)
					}
				}
			}
		}
		hostCtx, hostDone := localCtx()
		prefs := h.hostPrefsOrDefault(hostCtx, b.ID, host.UserID)
		if host.IsPrimary {
			primaryPrefs = prefs
			d.HostName, d.HostEmail = host.Name, host.Email // attendee "With:" = primary host, not owner
		}
		if prefs.NotifyHostCancel {
			hd := h.hostBookingData(hostCtx, d, host, b.InviteDelivery, b.UpdatedAt)
			if err := h.sendMail(mailer.SendCancellationToHost, hd); err != nil {
				h.logger.Error("booking cancellation email (host)", "error", err, "booking_id", b.ID, "host", host.UserID)
			}
		}
		hostDone()
	}
	mailCtx, mailDataDone := localCtx()
	defer mailDataDone()
	h.applyInviteDelivery(mailCtx, &d, b.InviteDelivery, b.HostID)
	d.ICSSequence = int(b.UpdatedAt.Unix())
	if primaryPrefs.NotifyCancellation {
		if err := h.sendMail(mailer.SendCancellationToAttendee, d); err != nil {
			h.logger.Error("booking cancellation email (attendee)", "error", err, "booking_id", b.ID)
		}
	}
}

// rescheduleZoomMeeting updates the booking's Zoom meeting time after a reschedule (the
// join URL is unchanged). No-op when Zoom isn't configured or the booking minted no meeting.
// The meeting lives under the primary host's account (b.HostID).
func (h *Handler) rescheduleZoomMeeting(ctx context.Context, b *booking.Booking) {
	zc := h.getZoom()
	if zc == nil {
		return
	}
	var meetingID string
	if err := h.db.QueryRowContext(ctx,
		`SELECT COALESCE(zoom_meeting_id,'') FROM bookings WHERE id = ?`, b.ID).Scan(&meetingID); err != nil || meetingID == "" {
		return
	}
	dur := int(b.EndAt.Sub(b.StartAt).Minutes())
	// timezone is cosmetic for Zoom (start_time is sent as unambiguous UTC); leave blank.
	if err := zc.UpdateMeeting(ctx, b.HostID, meetingID, b.StartAt, dur, ""); err != nil {
		h.logger.Error("zoom: update meeting on reschedule", "error", err, "booking_id", b.ID)
	}
}

// cancelZoomMeeting deletes the booking's Zoom meeting (if it minted one). A failure is only
// logged here: the job queued with the cancellation tries again (JobDeleteZoomMeeting).
func (h *Handler) cancelZoomMeeting(ctx context.Context, b *booking.Booking) {
	if err := h.deleteZoomMeeting(ctx, b.ID); err != nil {
		h.logger.Error("zoom: delete meeting on cancel; the worker will try again", "error", err, "booking_id", b.ID)
	}
}

// moveCalendarEvents moves every assigned host's calendar event to the booking's time
// after a reschedule. Best-effort; a failure leaves that host's event at the old time
// (logged). Group bookings move all hosts' events.
func (h *Handler) moveCalendarEvents(bookingID string) {
	gc := h.getCal()
	if gc == nil {
		return
	}
	ctx, cancel := localCtx()
	defer cancel()
	hosts, err := h.assignedHosts(ctx, bookingID)
	if err != nil {
		h.logger.Error("reschedule: load hosts for calendar move", "error", err, "booking_id", bookingID)
		return
	}
	for _, host := range hosts {
		if host.ExternalEventID == "" {
			continue
		}
		// The calls before this one take time, and the booking may have moved again.
		now, err := h.currentBooking(bookingID)
		if err != nil {
			h.logger.Error("reschedule: read the booking for a calendar move", "error", err, "booking_id", bookingID)
			h.setNeedsSync(bookingID, host.UserID, 1)
			h.nudgeCalendarReconcile()
			continue
		}
		if now.Status == "cancelled" {
			return // nothing to move
		}
		// Marked until the move is done, so that a stop during the call loses nothing: the
		// reconciler applies the time of the booking then.
		mark := moveMark(moveNow())
		h.setNeedsSync(bookingID, host.UserID, mark)
		callCtx, callDone := networkCtx()
		err = gc.UpdateEvent(callCtx, host.UserID, host.ExternalCalendarID, host.ExternalEventID, host.ExternalProvider, now.StartAt, now.EndAt)
		callDone()
		if err != nil {
			// The event is now at the wrong time — flag it so the reconciler re-applies
			// the move on a later sweep (drift can't be inferred from booking state).
			h.logger.Error("reschedule: move gcal event", "error", err, "booking_id", bookingID, "host", host.UserID)
			h.setNeedsSync(bookingID, host.UserID, 1)
			h.nudgeCalendarReconcile()
			continue
		}
		if h.endMove(now, host.UserID, mark) {
			h.nudgeCalendarReconcile()
		}
	}
}

// assignedHost is one host attending a booking (from booking_hosts).
type assignedHost struct {
	UserID          string
	Name            string
	Email           string
	IsPrimary       bool
	ExternalEventID string // per-host calendar event id, if one was created
	// Which calendar that event lives in. Empty for bookings made before this was
	// recorded, which means "resolve the host's current destination" - see migration 00055.
	ExternalCalendarID string
	// Which provider wrote the event. Empty for bookings made before this was
	// stamped (migration 00062): fall back to id recognition, then the destination.
	ExternalProvider string
}

// assignedHosts returns every host attending a booking, primary first. Group
// bookings have several; round-robin/Normal have one. The full result is read
// into a slice before returning so callers can run further queries per host —
// the DB pool is capped at one connection, so holding an open cursor while
// querying inside the loop would deadlock.
func (h *Handler) assignedHosts(ctx context.Context, bookingID string) ([]assignedHost, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT bh.user_id, u.name, u.email, bh.is_primary, COALESCE(bh.external_event_id, ''),
		       COALESCE(bh.external_calendar_id, ''), COALESCE(bh.external_provider, '')
		FROM booking_hosts bh JOIN users u ON u.id = bh.user_id
		WHERE bh.booking_id = ?
		ORDER BY bh.is_primary DESC, u.name ASC`, bookingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []assignedHost
	for rows.Next() {
		var a assignedHost
		var primary int
		if err := rows.Scan(&a.UserID, &a.Name, &a.Email, &primary, &a.ExternalEventID, &a.ExternalCalendarID, &a.ExternalProvider); err != nil {
			return nil, err
		}
		a.IsPrimary = primary != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// displayHostsForBooking returns the assigned host(s) of a booking for display
// (primary first), with name + avatar — used by the manage page and the create
// confirmation response so they show who's actually attending, not the owner.
func (h *Handler) displayHostsForBooking(ctx context.Context, bookingID string) []hostDisplay {
	rows, err := h.db.QueryContext(ctx, `
		SELECT bh.user_id, u.name, `+db.AvatarURLSQL+`
		FROM booking_hosts bh JOIN users u ON u.id = bh.user_id
		WHERE bh.booking_id = ?
		ORDER BY bh.is_primary DESC, u.name ASC`, bookingID)
	if err != nil {
		h.logger.ErrorContext(ctx, "display hosts for booking", "error", err, "booking_id", bookingID)
		return nil
	}
	defer rows.Close()
	var out []hostDisplay
	for rows.Next() {
		var hd hostDisplay
		if err := rows.Scan(&hd.ID, &hd.Name, &hd.AvatarURL); err != nil {
			continue
		}
		hd.Initial = firstRune(hd.Name)
		out = append(out, hd)
	}
	return out
}

// primaryHost returns the primary host (the one flagged is_primary, else the
// first). hosts must be non-empty.
func primaryHost(hosts []assignedHost) assignedHost {
	for _, a := range hosts {
		if a.IsPrimary {
			return a
		}
	}
	return hosts[0]
}

// loadCancellationData assembles the fields the cancellation, reschedule and
// reassign emails share. HostName and HostEmail are those of b.HostID, the
// booking's primary host, so the caller decides which host they describe by the
// booking copy it passes. Paths that notify several hosts still override them
// per host (hostBookingData).
func (h *Handler) loadCancellationData(ctx context.Context, b *booking.Booking) (mailer.BookingData, error) {
	var d mailer.BookingData
	d.BookingID = b.ID
	d.StartAt = b.StartAt
	d.EndAt = b.EndAt
	d.LocationValue = b.LocationValue
	d.CancellationReason = b.CancellationReason

	// Event type name + slug, and the booking's host. Not event_types.user_id: the
	// owner of a round-robin or multi-host event type is often not the person the
	// booking was assigned to, and may not be attending at all.
	err := h.db.QueryRowContext(ctx, `
		SELECT et.name, et.slug, u.name, u.email
		FROM event_types et JOIN users u ON u.id = ?
		WHERE et.id = ?`, b.HostID, b.EventTypeID).
		Scan(&d.EventTypeName, &d.EventTypeSlug, &d.HostName, &d.HostEmail)
	if err != nil {
		return d, fmt.Errorf("load event/host: %w", err)
	}

	// Organizer attendee.
	var locale string
	_ = h.db.QueryRowContext(ctx, `
		SELECT name, email, iana_timezone, locale
		FROM booking_attendees WHERE booking_id = ? AND is_organizer = 1`, b.ID).
		Scan(&d.OrganizerName, &d.OrganizerEmail, &d.OrganizerTimezone, &locale)
	d.Locale = i18n.Get(locale)

	return d, nil
}

// hostPrefs holds the notification preference booleans for a host user.
type hostPrefs struct {
	NotifyConfirmation   bool
	NotifyCancellation   bool
	NotifyReschedule     bool
	NotifyReminder       bool
	NotifyHostBooking    bool
	NotifyHostCancel     bool
	NotifyHostReschedule bool
}

// allOnPrefs is a safe default used when loadHostPrefs fails.
var allOnPrefs = hostPrefs{true, true, true, true, true, true, true}

// loadHostPrefs fetches notification prefs for a user. On error, callers should
// fall back to allOnPrefs so a DB hiccup does not silently suppress emails.
func (h *Handler) loadHostPrefs(ctx context.Context, hostID string) (hostPrefs, error) {
	var p hostPrefs
	var nc, nca, nr, nrm, nhb, nhc, nhr int
	err := h.db.QueryRowContext(ctx, `
		SELECT COALESCE(notify_confirmation,1), COALESCE(notify_cancellation,1),
		       COALESCE(notify_reschedule,1), COALESCE(notify_reminder,1),
		       COALESCE(notify_host_booking,1), COALESCE(notify_host_cancel,1),
		       COALESCE(notify_host_reschedule,1)
		FROM users WHERE id = ?`, hostID).
		Scan(&nc, &nca, &nr, &nrm, &nhb, &nhc, &nhr)
	if err != nil {
		return p, err
	}
	p.NotifyConfirmation, p.NotifyCancellation = nc != 0, nca != 0
	p.NotifyReschedule, p.NotifyReminder = nr != 0, nrm != 0
	p.NotifyHostBooking, p.NotifyHostCancel, p.NotifyHostReschedule = nhb != 0, nhc != 0, nhr != 0
	return p, nil
}

// enqueueReminder inserts a reminder.send job scheduled hoursBefore hours before startAt.
// If the computed run_at has already passed, the job fires on the next poll cycle.
func (h *Handler) enqueueReminder(ctx context.Context, bookingID string, startAt time.Time, hoursBefore int) error {
	runAt := startAt.UTC().Add(-time.Duration(hoursBefore) * time.Hour)
	// A reminder due already waits until the meeting link is saved, which takes the provider
	// calls after this one, but at most half of what is left before the start.
	now := time.Now().UTC()
	soonest := now.Add(min(hostEventsTimeout+2*networkCallTimeout, startAt.Sub(now)/2))
	if runAt.Before(soonest) {
		runAt = soonest
	}
	if runAt.Before(now) {
		runAt = now
	}

	payload, err := json.Marshal(map[string]any{"booking_id": bookingID, "hours_before": hoursBefore})
	if err != nil {
		return fmt.Errorf("enqueue reminder: marshal payload: %w", err)
	}

	// ON CONFLICT DO NOTHING is the portable spelling of SQLite's INSERT OR
	// IGNORE, and drops the duplicate that jobs' UNIQUE(type, payload) rejects
	// when the same reminder is enqueued twice.
	_, err = h.db.ExecContext(ctx, `
		INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
		VALUES (?, 'reminder.send', ?, ?, 'pending', 0, 3)
		ON CONFLICT DO NOTHING`,
		uid.New(), string(payload), runAt.Format(time.RFC3339))
	return err
}

// enqueueBookingReminders loads the event type's reminder list and enqueues one job per
// entry. Falls back to a single 24-hour reminder when no explicit list is configured.
func (h *Handler) enqueueBookingReminders(ctx context.Context, etID, bookingID string, startAt time.Time) error {
	rows, err := h.db.QueryContext(ctx,
		`SELECT hours_before FROM event_type_reminders WHERE event_type_id = ? ORDER BY hours_before DESC`, etID)
	if err != nil {
		return fmt.Errorf("enqueue booking reminders: %w", err)
	}
	defer rows.Close()

	var hours []int
	for rows.Next() {
		var hb int
		if err := rows.Scan(&hb); err != nil {
			return fmt.Errorf("enqueue booking reminders: scan: %w", err)
		}
		hours = append(hours, hb)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if len(hours) == 0 {
		return h.enqueueReminder(ctx, bookingID, startAt, 24)
	}
	for _, hb := range hours {
		if err := h.enqueueReminder(ctx, bookingID, startAt, hb); err != nil {
			return err
		}
	}
	return nil
}

// replaceReminderJobs atomically deletes all non-running reminder jobs for a
// booking and inserts fresh ones based on the event type's configured reminder
// list. Falls back to a single 24-hour reminder when no explicit list is set.
func (h *Handler) replaceReminderJobs(ctx context.Context, bookingID, etID string, newStart time.Time) error {
	// Load the hours list first (read-only, outside the write transaction).
	rows, err := h.db.QueryContext(ctx,
		`SELECT hours_before FROM event_type_reminders WHERE event_type_id = ? ORDER BY hours_before DESC`, etID)
	if err != nil {
		return fmt.Errorf("replace reminder jobs: load reminders: %w", err)
	}
	defer rows.Close()
	var hours []int
	for rows.Next() {
		var hb int
		if err := rows.Scan(&hb); err != nil {
			return fmt.Errorf("replace reminder jobs: scan: %w", err)
		}
		hours = append(hours, hb)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(hours) == 0 {
		hours = []int{24}
	}

	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("replace reminder jobs: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// jobs.payload is TEXT holding JSON, and extracting a field out of it is the one
	// operation here with no spelling both engines accept: json_extract is SQLite's
	// JSON1 function, ->> needs an explicit cast because the column is TEXT rather
	// than json. Hence a dialect pair rather than one statement.
	if _, err := tx.ExecContext(ctx, tx.Dialect().SQL(
		`DELETE FROM jobs
		 WHERE type = 'reminder.send'
		   AND json_extract(payload, '$.booking_id') = ?
		   AND status != 'running'`,
		`DELETE FROM jobs
		 WHERE type = 'reminder.send'
		   AND payload::json ->> 'booking_id' = ?
		   AND status != 'running'`), bookingID); err != nil {
		return fmt.Errorf("replace reminder jobs: delete: %w", err)
	}

	now := time.Now().UTC()
	for _, hb := range hours {
		runAt := newStart.UTC().Add(-time.Duration(hb) * time.Hour)
		if runAt.Before(now) {
			runAt = now
		}
		payload, err := json.Marshal(map[string]any{"booking_id": bookingID, "hours_before": hb})
		if err != nil {
			return fmt.Errorf("replace reminder jobs: marshal payload: %w", err)
		}
		// ⛔ UPSERT, not DO NOTHING, and the difference is a silently wrong reminder.
		//
		// This runs in the detached rescheduleSideEffects goroutine, and the booking's
		// CREATE path enqueues its reminders from a detached goroutine too. Both write
		// the identical payload {booking_id, hours_before}, and jobs carries a unique on
		// (workspace_id, type, payload) — so if the create-side INSERT lands after the
		// DELETE above and before this statement, DO NOTHING would drop the rescheduled
		// row and leave the reminder pinned to the ORIGINAL time, permanently and with
		// no error anywhere. Measured at 2 failures in 60 runs on PostgreSQL; the window
		// is one booking created and rescheduled inside the same second.
		//
		// DO UPDATE makes all three interleavings agree on the same answer: the
		// reschedule's run_at. The create side deliberately keeps DO NOTHING — a create
		// must never overwrite a reschedule, and by the time the two can collide the
		// reschedule is the later fact.
		//
		// The arbiter is the index's exact column set, read from migration 00060 rather
		// than assumed: both engines declare (workspace_id, type, payload) after it, and
		// on PostgreSQL a target that does not match an index is a runtime error rather
		// than a compile one.
		//
		// A `done` row for this payload never reaches this statement: the DELETE above
		// spares only 'running', so an already-fired reminder is removed and re-inserted
		// fresh. That is the intended semantics — the attendee was reminded about a time
		// that has since moved, so they are owed another reminder at the new one.
		//
		// ⚠️ WHERE jobs.status <> 'running' preserves the invariant the DELETE already
		// encodes: a job the worker has claimed is being executed right now, and
		// resetting it to pending underneath would either double-send or be clobbered by
		// the worker's own completion write. A running conflict therefore leaves the row
		// alone, which is exactly what happens today.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
			VALUES (?, 'reminder.send', ?, ?, 'pending', 0, 3)
			ON CONFLICT (workspace_id, type, payload) WHERE status IN ('pending', 'running') DO UPDATE
			   SET run_at = excluded.run_at, status = 'pending', attempts = 0
			 WHERE jobs.status <> 'running'`,
			uid.New(), string(payload), runAt.Format(time.RFC3339)); err != nil {
			return fmt.Errorf("replace reminder jobs: insert: %w", err)
		}
	}
	return tx.Commit()
}
