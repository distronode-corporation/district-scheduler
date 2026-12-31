package booking

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtime"
	"github.com/calnode/calnode/internal/uid"
)

// Service handles booking creation and lifecycle.
type Service struct {
	db *db.DB
}

// New returns a Service backed by db.
func New(db *db.DB) *Service {
	return &Service{db: db}
}

// ForDB returns a copy of s backed by handle. It is how a per-request handler
// gets a booking service bound to its workspace: the Service is a struct over a
// pool, so this costs one allocation and pins nothing.
func (s *Service) ForDB(handle *db.DB) *Service {
	copied := *s
	copied.db = handle
	return &copied
}

// Create inserts a new confirmed booking inside a transaction.
// It checks for overlapping bookings, the event type's buffers included, for every
// host in p.HostIDs before inserting, satisfying the double-booking guard described in §6.4.
// The partial unique index on (host_id, start_at) acts as a secondary guard
// for exact-start-time collisions; both paths return ErrDoubleBooked.
func (s *Service) Create(ctx context.Context, p CreateParams) (*Booking, error) {
	if len(p.HostIDs) == 0 {
		return nil, fmt.Errorf("booking: HostIDs must not be empty")
	}

	startStr := p.StartAt.UTC().Format(time.RFC3339Nano)
	endStr := p.EndAt.UTC().Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("booking: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Before the first overlap read: every host whose availability this
	// transaction is about to decide on. See lockHosts — on SQLite it does
	// nothing, on Postgres it is what makes the checks below race-free.
	lockIDs := make([]string, 0, len(p.HostIDs)+len(p.RequiredHosts)+len(p.OptionalHosts))
	lockIDs = append(lockIDs, p.HostIDs...)
	lockIDs = append(lockIDs, p.RequiredHosts...)
	lockIDs = append(lockIDs, p.OptionalHosts...)
	if err := lockHosts(ctx, tx, lockIDs...); err != nil {
		return nil, err
	}

	busyFrom, busyTo, err := conflictWindow(ctx, tx, p.EventTypeID, p.StartAt, p.EndAt)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)

	// Select hosts. Round-robin picks one *free* candidate from the rotation pool
	// per p.RRStrategy (free candidates stay in priority order). Any
	// other mode requires every HostID free and all of them attend (Normal = one
	// host; Group/collective = several). Optional hosts join only if free.
	// `assigned` is everyone who will attend; `chosenHost` is the primary.
	var chosenHost string
	var assigned []string
	if p.RoutingMode == "round_robin" {
		// Fixed hosts always attend — all must be free.
		for _, hostID := range p.RequiredHosts {
			busy, err := hostBusy(ctx, tx, hostID, busyFrom, busyTo, "")
			if err != nil {
				return nil, fmt.Errorf("booking: overlap check: %w", err)
			}
			if busy {
				return nil, ErrDoubleBooked
			}
			assigned = append(assigned, hostID)
		}
		// Rotation pool — pick exactly one free host by strategy.
		var free []string
		for _, hostID := range p.HostIDs {
			busy, err := hostBusy(ctx, tx, hostID, busyFrom, busyTo, "")
			if err != nil {
				return nil, fmt.Errorf("booking: overlap check: %w", err)
			}
			if !busy {
				free = append(free, hostID)
			}
		}
		if len(free) == 0 {
			return nil, ErrDoubleBooked
		}
		chosen, err := pickRotationHost(ctx, tx, p.EventTypeID, p.RRStrategy, free, now)
		if err != nil {
			return nil, err
		}
		chosenHost = chosen
		assigned = append(assigned, chosen)
	} else {
		for _, hostID := range p.HostIDs {
			busy, err := hostBusy(ctx, tx, hostID, busyFrom, busyTo, "")
			if err != nil {
				return nil, fmt.Errorf("booking: overlap check: %w", err)
			}
			if busy {
				return nil, ErrDoubleBooked
			}
		}
		chosenHost = p.HostIDs[0]
		assigned = append(assigned, p.HostIDs...)
	}

	// Optional hosts attend only if free; a busy one is simply left off.
	for _, hostID := range p.OptionalHosts {
		if slices.Contains(assigned, hostID) {
			continue
		}
		busy, err := hostBusy(ctx, tx, hostID, busyFrom, busyTo, "")
		if err != nil {
			return nil, fmt.Errorf("booking: optional overlap check: %w", err)
		}
		if !busy {
			assigned = append(assigned, hostID)
		}
	}

	// Enforce the per-invitee active-booking cap (0 = unlimited). "Active" means a
	// non-cancelled booking for this event type, held by the same email, that has
	// not yet ended — past bookings don't count. Checked inside the transaction so
	// two simultaneous submissions by the same invitee can't both slip past.
	if p.MaxActivePerInvitee > 0 {
		var active int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM bookings b
			JOIN booking_attendees a ON a.booking_id = b.id AND a.is_organizer = 1
			WHERE b.event_type_id = ? AND b.status != 'cancelled'
			  AND b.end_at > ? AND LOWER(a.email) = LOWER(?)`,
			p.EventTypeID, now, p.Organizer.Email).Scan(&active); err != nil {
			return nil, fmt.Errorf("booking: active-limit check: %w", err)
		}
		if active >= p.MaxActivePerInvitee {
			return nil, ErrBookingLimitReached
		}
	}

	// Hourly per-email throttle, inside the transaction for the same reason:
	// two simultaneous submissions must not both read below the cap and both
	// insert. Counts cancelled bookings too, bounding book/cancel/rebook churn.
	if p.MaxBookingsPerHour > 0 {
		var recent int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM bookings b
			JOIN booking_attendees a ON a.booking_id = b.id AND a.is_organizer = 1
			WHERE LOWER(a.email) = LOWER(?) AND b.created_at > ?`,
			p.Organizer.Email, time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)).Scan(&recent); err != nil {
			return nil, fmt.Errorf("booking: hourly throttle check: %w", err)
		}
		if recent >= p.MaxBookingsPerHour {
			return nil, ErrEmailThrottled
		}
	}

	bookingID := uid.New()
	paymentStatus := "none"
	if p.AwaitsPayment {
		paymentStatus = "pending"
	}
	inviteDelivery := p.InviteDelivery
	if inviteDelivery == "" {
		inviteDelivery = InviteByCalendar
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO bookings
		  (id, event_type_id, host_id, start_at, end_at, status, location_value, location_type,
		   invite_delivery, payment_status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'confirmed', ?, ?, ?, ?, ?, ?)`,
		bookingID, p.EventTypeID, chosenHost, startStr, endStr, p.LocationValue, p.LocationType,
		inviteDelivery, paymentStatus, now, now)
	if err != nil {
		if db.IsUniqueViolation(err) {
			return nil, ErrDoubleBooked
		}
		return nil, fmt.Errorf("booking: insert: %w", err)
	}

	// Record every attending host; the primary mirrors bookings.host_id.
	for _, hostID := range assigned {
		isPrimary := 0
		if hostID == chosenHost {
			isPrimary = 1
		}
		if _, err = tx.ExecContext(ctx, `
			INSERT INTO booking_hosts (id, booking_id, user_id, is_primary)
			VALUES (?, ?, ?, ?)`,
			uid.New(), bookingID, hostID, isPrimary); err != nil {
			return nil, fmt.Errorf("booking: insert host: %w", err)
		}
	}

	tz := p.Organizer.IANATimezone
	if tz == "" {
		tz = "UTC"
	}
	locale := p.Organizer.Locale
	if locale == "" {
		locale = "en"
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO booking_attendees (id, booking_id, name, email, iana_timezone, is_organizer, locale)
		VALUES (?, ?, ?, ?, ?, 1, ?)`,
		uid.New(), bookingID, p.Organizer.Name, p.Organizer.Email, tz, locale)
	if err != nil {
		return nil, fmt.Errorf("booking: insert attendee: %w", err)
	}

	for _, ans := range p.Answers {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO booking_answers (id, booking_id, question_id, value)
			VALUES (?, ?, ?, ?)`,
			uid.New(), bookingID, ans.QuestionID, ans.Value)
		if err != nil {
			return nil, fmt.Errorf("booking: insert answer: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("booking: commit: %w", err)
	}

	nowT, _ := time.Parse(time.RFC3339Nano, now)
	return &Booking{
		ID:             bookingID,
		EventTypeID:    p.EventTypeID,
		HostID:         chosenHost,
		StartAt:        p.StartAt.UTC(),
		EndAt:          p.EndAt.UTC(),
		Status:         "confirmed",
		LocationValue:  p.LocationValue,
		LocationType:   p.LocationType,
		InviteDelivery: inviteDelivery,
		PaymentStatus:  paymentStatus,
		CreatedAt:      nowT,
		UpdatedAt:      nowT,
	}, nil
}

// clearNeedsSync drops reschedule-drift flags when a booking is cancelled: the
// reschedule reconciler only sweeps confirmed bookings, so without this a flag
// set before the cancel would sit forever — never cleared, never acted on.
func (s *Service) clearNeedsSync(ctx context.Context, bookingID string) {
	_, _ = s.db.ExecContext(ctx,
		`UPDATE booking_hosts SET needs_sync = 0 WHERE booking_id = ?`, bookingID)
}

// Cancel marks a booking as cancelled. hostID must match the booking's host_id
// so that one user cannot cancel another user's bookings. Returns ErrNotFound
// if the booking does not exist or belongs to a different host, and
// ErrAlreadyCancelled if it is already in that state.
func (s *Service) Cancel(ctx context.Context, hostID, id, reason string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	n, err := s.execCancel(ctx, id, `
		UPDATE bookings
		SET status = 'cancelled', cancellation_reason = ?, updated_at = ?
		WHERE id = ? AND host_id = ? AND status != 'cancelled'`,
		reason, now, id, hostID)
	if err != nil {
		return fmt.Errorf("booking: cancel: %w", err)
	}
	if n == 0 {
		var exists int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM bookings WHERE id = ? AND host_id = ?`, id, hostID).Scan(&exists); err != nil {
			return fmt.Errorf("booking: cancel existence check: %w", err)
		}
		if exists == 0 {
			return ErrNotFound
		}
		return ErrAlreadyCancelled
	}
	s.clearNeedsSync(ctx, id)
	return nil
}

// CancelByID cancels a booking regardless of host — for admin actions such as
// resolving a departing member's meetings during archiving. Ownership is
// enforced by the caller (admin check in the handler), not here.
func (s *Service) CancelByID(ctx context.Context, id, reason string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	n, err := s.execCancel(ctx, id, `
		UPDATE bookings
		SET status = 'cancelled', cancellation_reason = ?, updated_at = ?
		WHERE id = ? AND status != 'cancelled'`,
		reason, now, id)
	if err != nil {
		return fmt.Errorf("booking: cancel by id: %w", err)
	}
	if n == 0 {
		var exists int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM bookings WHERE id = ?`, id).Scan(&exists); err != nil {
			return fmt.Errorf("booking: cancel by id existence check: %w", err)
		}
		if exists == 0 {
			return ErrNotFound
		}
		return ErrAlreadyCancelled
	}
	s.clearNeedsSync(ctx, id)
	return nil
}

// bookingColumns is the column list scanBooking expects, in order — shared by every
// query that loads a full Booking, so a schema change (a column added/removed) is
// one edit instead of five.
const bookingColumns = `id, event_type_id, host_id, start_at, end_at, status,
	       COALESCE(cancellation_reason, ''), COALESCE(location_value, ''),
	       created_at, updated_at,
	       payment_status, amount_paid_cents, amount_paid_currency, location_type,
	       confirm_failed, invite_delivery`

// conflictWindow is the span another booking must stay out of for a booking of
// eventTypeID to run over [start, end): that interval widened by the event type's
// buffers. The slots page widens each busy interval instead, by buffer_before ahead of
// it and buffer_after behind it (slots.expandBusy), so here buffer_after reaches back
// from start and buffer_before forward from end; calendarFreeHosts does the same for
// external calendars. The buffers are always those of the event type being booked, never
// those of the booking already there. Read inside the transaction, so no caller can
// forget to pass them. A negative buffer counts as none: it would shrink the interval and
// let bookings overlap.
func conflictWindow(ctx context.Context, tx *db.Tx, eventTypeID string, start, end time.Time) (from, to time.Time, err error) {
	var before, after int
	if err := tx.QueryRowContext(ctx,
		`SELECT buffer_before_minutes, buffer_after_minutes FROM event_types WHERE id = ?`,
		eventTypeID).Scan(&before, &after); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("booking: load buffers: %w", err)
	}
	from = start.Add(-time.Duration(max(after, 0)) * time.Minute)
	to = end.Add(time.Duration(max(before, 0)) * time.Minute)
	return from, to, nil
}

// hostBusy reports whether hostID has any non-cancelled booking overlapping
// [start, end) — the double-booking invariant every write path (Create, Reschedule,
// ReassignHost) must check before committing a time change, over the span conflictWindow
// returns. A host is busy if they
// attend ANY overlapping booking, primary or not, so this joins booking_hosts rather
// than matching bookings.host_id (which would miss a Group/fixed-host attendee).
// excludeBookingID excludes the booking being modified from its own overlap check
// (Reschedule/ReassignHost); pass "" when there's no booking yet to exclude (Create).
func hostBusy(ctx context.Context, tx *db.Tx, hostID string, start, end time.Time, excludeBookingID string) (bool, error) {
	// The query narrows by text; the instants decide.
	fromText, toText := dbtime.OverlapBounds(start, end)
	rows, err := tx.QueryContext(ctx, `
		SELECT b.start_at, b.end_at FROM bookings b
		JOIN booking_hosts bh ON bh.booking_id = b.id
		WHERE (bh.user_id = ? OR EXISTS (
            SELECT 1 FROM connection_calendars checked
            JOIN connection_calendars destination
              ON destination.provider = checked.provider
             AND destination.account_email = checked.account_email
             AND destination.calendar_id = checked.calendar_id
            WHERE checked.user_id = ? AND checked.check_conflicts = 1
              AND destination.user_id = bh.user_id AND destination.is_destination = 1
        )) AND b.status != 'cancelled' AND b.id != ?
		  AND b.start_at < ? AND b.end_at > ?`,
		hostID, hostID, excludeBookingID, toText, fromText)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	busy := false
	for rows.Next() {
		var startText, endText string
		if err := rows.Scan(&startText, &endText); err != nil {
			return false, err
		}
		bStart, err := time.Parse(time.RFC3339Nano, startText)
		if err != nil {
			return false, fmt.Errorf("booking: parse start_at: %w", err)
		}
		bEnd, err := time.Parse(time.RFC3339Nano, endText)
		if err != nil {
			return false, fmt.Errorf("booking: parse end_at: %w", err)
		}
		busy = busy || bStart.Before(end) && bEnd.After(start)
	}
	return busy, rows.Err()
}

// Get returns a single booking by ID.
func (s *Service) Get(ctx context.Context, id string) (*Booking, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+bookingColumns+` FROM bookings WHERE id = ?`, id)
	return scanBooking(row)
}

// ListByHost returns all non-cancelled bookings a user is hosting, ordered by
// start time. A user "hosts" a booking if they are the primary host (host_id) OR
// any assigned host in booking_hosts — so Group attendees (required or optional,
// not just the primary) see meetings they're on, not only the ones they lead.
//
// Unbounded: prefer List with a Limit for anything user-facing.
func (s *Service) ListByHost(ctx context.Context, hostID string) ([]Booking, error) {
	return s.List(ctx, ListFilter{ViewerID: hostID})
}

// ListAll returns every non-cancelled booking in the workspace, ordered by start
// time (matching ListByHost). For the admin/owner "All bookings" view — callers
// must gate this on the admin role.
//
// Unbounded: prefer List with a Limit for anything user-facing.
func (s *Service) ListAll(ctx context.Context) ([]Booking, error) {
	return s.List(ctx, ListFilter{})
}

// IssueManageToken generates a cryptographically random manage token for a
// booking, stores its SHA-256 hash in booking_manage_tokens, and returns the
// raw hex token (shown once, embedded in emails). Tokens expire in 60 days.
func (s *Service) IssueManageToken(ctx context.Context, bookingID string) (string, error) {
	rawHex, hash, expiresAt, err := generateManageToken()
	if err != nil {
		return "", err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO booking_manage_tokens (token_hash, booking_id, expires_at)
		VALUES (?, ?, ?)`, hash, bookingID, expiresAt); err != nil {
		return "", fmt.Errorf("booking: insert manage token: %w", err)
	}
	return rawHex, nil
}

// manageTokenTTL is how long an issued/rotated manage-link token stays valid.
const manageTokenTTL = 60 * 24 * time.Hour

// generateManageToken produces a new manage-token: a random 32-byte value (returned
// hex-encoded as rawHex, given to the recipient in their manage link) and its
// SHA-256 hash (hash, the only form stored in the DB) plus its expiry. Pure and
// side-effect-free — callers do their own DB write with the returned values, so
// IssueManageToken and RotateManageToken share exactly one implementation of the
// token format/TTL instead of two.
func generateManageToken() (rawHex, hash, expiresAt string, err error) {
	raw := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", "", "", fmt.Errorf("booking: generate token: %w", err)
	}
	rawHex = hex.EncodeToString(raw)
	sum := sha256.Sum256([]byte(rawHex))
	hash = hex.EncodeToString(sum[:])
	expiresAt = time.Now().UTC().Add(manageTokenTTL).Format(time.RFC3339)
	return rawHex, hash, expiresAt, nil
}

// ValidateManageToken looks up a manage token by its hash and returns the
// associated booking. Returns ErrTokenNotFound if the token is missing or
// expired.
func (s *Service) ValidateManageToken(ctx context.Context, rawToken string) (*Booking, error) {
	sum := sha256.Sum256([]byte(rawToken))
	hash := hex.EncodeToString(sum[:])
	now := time.Now().UTC().Format(time.RFC3339)

	var bookingID string
	err := s.db.QueryRowContext(ctx, `
		SELECT booking_id FROM booking_manage_tokens
		WHERE token_hash = ? AND expires_at > ?`, hash, now).Scan(&bookingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("booking: validate token: %w", err)
	}
	return s.Get(ctx, bookingID)
}

// pickRotationHost chooses one free rotation host per strategy. free must already
// be in priority order (lowest priority number first). "priority" takes the first
// free host; "even" (and "soonest", which has no meaning once the slot is fixed)
// take the least-loaded one.
func pickRotationHost(ctx context.Context, tx *db.Tx, eventTypeID, strategy string, free []string, now string) (string, error) {
	if strategy == "priority" {
		return free[0], nil
	}
	return leastLoadedHost(ctx, tx, eventTypeID, free, now)
}

// leastLoadedHost returns the candidate with the fewest upcoming (non-cancelled,
// not-yet-ended) bookings for this event type — even-distribution round-robin.
// Ties are broken by the order of candidates (caller passes them in priority order).
func leastLoadedHost(ctx context.Context, tx *db.Tx, eventTypeID string, candidates []string, now string) (string, error) {
	ph := make([]string, len(candidates))
	args := make([]any, 0, len(candidates)+2)
	args = append(args, eventTypeID, now)
	for i, c := range candidates {
		ph[i] = "?"
		args = append(args, c)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT bh.user_id, COUNT(DISTINCT b.id) FROM bookings b
		JOIN booking_hosts bh ON bh.booking_id = b.id
		WHERE b.event_type_id = ? AND b.status != 'cancelled' AND b.end_at > ?
		  AND bh.user_id IN (`+strings.Join(ph, ",")+`)
		GROUP BY bh.user_id`, args...) // #nosec G202 -- ph is a fixed slice of literal "?" placeholders (one per candidate above); every value is bound via args..., never concatenated into the SQL text
	if err != nil {
		return "", fmt.Errorf("booking: load host loads: %w", err)
	}
	defer rows.Close()
	counts := make(map[string]int)
	for rows.Next() {
		var hid string
		var n int
		if err := rows.Scan(&hid, &n); err != nil {
			return "", err
		}
		counts[hid] = n
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	best := candidates[0]
	bestN := counts[best]
	for _, c := range candidates[1:] {
		if counts[c] < bestN {
			bestN = counts[c]
			best = c
		}
	}
	return best, nil
}

// Reschedule moves a booking to a new start/end time inside a transaction.
// Returns ErrNotFound if the booking doesn't exist, ErrAlreadyCancelled if
// it is cancelled, and ErrDoubleBooked if the new slot overlaps another
// confirmed booking for the same host or falls inside the event type's buffers around it.
func (s *Service) Reschedule(ctx context.Context, bookingID string, newStart, newEnd time.Time) (*Booking, error) {
	startStr := newStart.UTC().Format(time.RFC3339Nano)
	endStr := newEnd.UTC().Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("booking: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	b, err := scanBooking(tx.QueryRowContext(ctx, `SELECT `+bookingColumns+` FROM bookings WHERE id = ?`, bookingID))
	if err != nil {
		return nil, err
	}
	if b.Status == "cancelled" {
		return nil, ErrAlreadyCancelled
	}

	// The primary host is locked before the host list is read, not after. A
	// concurrent ReassignHost locks the booking's current primary too, so holding it
	// here is what stops that reassignment committing between this read of
	// booking_hosts and the UPDATE below — which would move the booking to a host
	// whose availability was never checked.
	if err := lockHosts(ctx, tx, b.HostID); err != nil {
		return nil, err
	}

	// Every host on this booking keeps their seat through a reschedule, so each
	// must be free at the new time — not just the primary. Read the host list
	// fully before the per-host overlap queries (single-connection pool).
	hostRows, err := tx.QueryContext(ctx, `SELECT user_id FROM booking_hosts WHERE booking_id = ?`, bookingID)
	if err != nil {
		return nil, fmt.Errorf("booking: reschedule hosts: %w", err)
	}
	var hostIDs []string
	for hostRows.Next() {
		var u string
		if err := hostRows.Scan(&u); err != nil {
			hostRows.Close() // #nosec G104 -- already returning the scan error; nothing more actionable
			return nil, fmt.Errorf("booking: reschedule hosts scan: %w", err)
		}
		hostIDs = append(hostIDs, u)
	}
	hostRows.Close()       // #nosec G104 -- rows already fully consumed above; nothing actionable on close error
	if len(hostIDs) == 0 { // legacy booking with no booking_hosts rows
		hostIDs = []string{b.HostID}
	}
	// Now the rest of the seat holders, still before any overlap check. Re-locking
	// the primary is free: an advisory lock already held by this transaction is
	// re-entrant and is released once, at commit.
	if err := lockHosts(ctx, tx, hostIDs...); err != nil {
		return nil, err
	}
	busyFrom, busyTo, err := conflictWindow(ctx, tx, b.EventTypeID, newStart, newEnd)
	if err != nil {
		return nil, err
	}
	for _, hid := range hostIDs {
		busy, err := hostBusy(ctx, tx, hid, busyFrom, busyTo, bookingID)
		if err != nil {
			return nil, fmt.Errorf("booking: reschedule overlap: %w", err)
		}
		if busy {
			return nil, ErrDoubleBooked
		}
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	// The payment is read with the move: one recorded before it was for the old time, and one
	// after it finds the new time.
	if err := tx.QueryRowContext(ctx, `
		UPDATE bookings SET start_at = ?, end_at = ?, updated_at = ? WHERE id = ?
		RETURNING payment_status, amount_paid_cents, amount_paid_currency`,
		startStr, endStr, now, bookingID).Scan(&b.PaymentStatus, &b.AmountPaidCents, &b.AmountPaidCurrency); err != nil {
		if db.IsUniqueViolation(err) {
			return nil, ErrDoubleBooked
		}
		return nil, fmt.Errorf("booking: reschedule update: %w", err)
	}
	// Covers a caller that fails to move the Zoom meeting, or stops before that. A meeting that is
	// still being made is not on the booking yet: whoever saves it compares the times.
	if err := QueueZoomMove(ctx, tx, bookingID, newStart, newEnd, time.Minute); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("booking: reschedule commit: %w", err)
	}

	b.StartAt = newStart.UTC()
	b.EndAt = newEnd.UTC()
	if t, err := time.Parse(time.RFC3339Nano, now); err == nil {
		b.UpdatedAt = t
	}
	return b, nil
}

// ReassignHost moves a booking to a different host inside a transaction,
// checking the new host is free at the booking's time. Returns ErrNotFound if
// the booking doesn't exist, ErrAlreadyCancelled if it is cancelled, and
// ErrDoubleBooked if the new host already has a confirmed booking that overlaps it or is
// closer than the event type's buffers allow, and ErrChanged if another reassignment of the
// booking came first.
//
// It also returns the calendar event the old host had, for the caller to delete, empty when
// there is none. Reassigning to the current host is a no-op that returns the booking unchanged
// and nil: no event may be deleted then.
func (s *Service) ReassignHost(ctx context.Context, bookingID, newHostID string) (*Booking, *EventRef, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("booking: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	b, err := scanBooking(tx.QueryRowContext(ctx, `SELECT `+bookingColumns+` FROM bookings WHERE id = ?`, bookingID))
	if err != nil {
		return nil, nil, err
	}
	if b.Status == "cancelled" {
		return nil, nil, ErrAlreadyCancelled
	}
	if b.HostID == newHostID {
		return b, nil, nil // already this host — nothing to do
	}

	// Both hosts: the new one because its availability is being decided, the old
	// one because a concurrent Reschedule of this booking holds that same key and
	// must not interleave with the host change.
	if err := lockHosts(ctx, tx, b.HostID, newHostID); err != nil {
		return nil, nil, err
	}
	// Read again: the wait may have been for a change of this very booking.
	hostBefore := b.HostID
	if b, err = scanBooking(tx.QueryRowContext(ctx, `SELECT `+bookingColumns+` FROM bookings WHERE id = ?`, bookingID)); err != nil {
		return nil, nil, err
	}
	if b.Status == "cancelled" {
		return nil, nil, ErrAlreadyCancelled
	}
	if b.HostID == newHostID {
		return b, nil, nil
	}
	if b.HostID != hostBefore {
		return nil, nil, ErrChanged
	}

	// The new host must be free at this time, buffers included, across everything they
	// attend.
	busyFrom, busyTo, err := conflictWindow(ctx, tx, b.EventTypeID, b.StartAt, b.EndAt)
	if err != nil {
		return nil, nil, err
	}
	busy, err := hostBusy(ctx, tx, newHostID, busyFrom, busyTo, bookingID)
	if err != nil {
		return nil, nil, fmt.Errorf("booking: reassign overlap: %w", err)
	}
	if busy {
		return nil, nil, ErrDoubleBooked
	}

	var seated int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM booking_hosts WHERE booking_id = ? AND user_id = ? AND is_primary = 0`,
		bookingID, newHostID).Scan(&seated); err != nil {
		return nil, nil, fmt.Errorf("booking: reassign seat check: %w", err)
	}
	if seated > 0 {
		return nil, nil, ErrHostAlreadyAssigned
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
		UPDATE bookings SET host_id = ?, updated_at = ? WHERE id = ?`,
		newHostID, now, bookingID); err != nil {
		if db.IsUniqueViolation(err) {
			return nil, nil, ErrDoubleBooked
		}
		return nil, nil, fmt.Errorf("booking: reassign update: %w", err)
	}

	// The old host's event, read before it is forgotten, and after the UPDATE above has locked the
	// booking. A booking from before seats existed has its event on its own row only.
	old := EventRef{BookingID: bookingID}
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(bh.user_id, ?), COALESCE(NULLIF(bh.external_event_id, ''), b.external_event_id, ''),
		       COALESCE(bh.external_calendar_id, ''), COALESCE(bh.external_provider, '')
		FROM bookings b LEFT JOIN booking_hosts bh ON bh.booking_id = b.id AND bh.is_primary = 1
		WHERE b.id = ?`, b.HostID, bookingID).Scan(&old.UserID, &old.EventID, &old.CalendarID, &old.Provider); err != nil {
		return nil, nil, fmt.Errorf("booking: reassign read event: %w", err)
	}
	if old.EventID != "" {
		// Covers a caller that fails to delete it, or stops before that.
		if err := QueueEventDeletion(ctx, tx, old); err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE bookings SET external_event_id = NULL WHERE id = ?`, bookingID); err != nil {
			return nil, nil, fmt.Errorf("booking: reassign forget event: %w", err)
		}
	}

	// The Zoom meeting stays on the old host's account, and its link with the booker. A meeting
	// from before that account was kept is most likely on it too; that zoom_connected_at stays
	// empty says that this is not certain.
	if _, err := tx.ExecContext(ctx, `
		UPDATE bookings SET zoom_host_id = ?
		WHERE id = ? AND zoom_host_id = '' AND COALESCE(zoom_meeting_id, '') <> ''`,
		b.HostID, bookingID); err != nil {
		return nil, nil, fmt.Errorf("booking: reassign keep zoom account: %w", err)
	}

	// Move the primary seat in the same transaction. hostBusy reads booking_hosts, so a
	// booking whose host_id moved while its seat did not left the new host looking free
	// (bookable twice at this time) and the old host blocked; this used to run after the
	// commit, with a failure only logged. The calendar event belonged to the old host, so
	// its ids go too - the caller cancels it and writes the new host's.
	res, err := tx.ExecContext(ctx, `
		UPDATE booking_hosts SET user_id = ?, external_event_id = NULL,
		       external_calendar_id = NULL, external_provider = '', needs_sync = 0
		WHERE booking_id = ? AND is_primary = 1`, newHostID, bookingID)
	if err != nil {
		return nil, nil, fmt.Errorf("booking: reassign seat: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 { // legacy booking with no booking_hosts rows
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO booking_hosts (id, booking_id, user_id, is_primary) VALUES (?, ?, ?, 1)`,
			uid.New(), bookingID, newHostID); err != nil {
			return nil, nil, fmt.Errorf("booking: reassign seat insert: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("booking: reassign commit: %w", err)
	}

	b.HostID = newHostID
	if t, err := time.Parse(time.RFC3339Nano, now); err == nil {
		b.UpdatedAt = t
	}
	return b, &old, nil
}

// CancelByToken cancels a booking authenticated by a manage token.
// Unlike Cancel, it does not require host authentication.
func (s *Service) CancelByToken(ctx context.Context, rawToken, reason string) (*Booking, error) {
	b, err := s.ValidateManageToken(ctx, rawToken)
	if err != nil {
		return nil, err
	}
	if b.Status == "cancelled" {
		return nil, ErrAlreadyCancelled
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	n, err := s.execCancel(ctx, b.ID, `
		UPDATE bookings SET status = 'cancelled', cancellation_reason = ?, updated_at = ?
		WHERE id = ? AND status != 'cancelled'`,
		reason, now, b.ID)
	if err != nil {
		return nil, fmt.Errorf("booking: cancel by token: %w", err)
	}
	if n == 0 {
		// A concurrent cancel won the race between our status check and this UPDATE.
		return nil, ErrAlreadyCancelled
	}
	b.Status = "cancelled"
	b.CancellationReason = reason
	if t, err := time.Parse(time.RFC3339Nano, now); err == nil {
		b.UpdatedAt = t
	}
	s.clearNeedsSync(ctx, b.ID)
	return b, nil
}

// RotateManageToken invalidates all existing manage tokens for a booking and
// issues a fresh one atomically. Called after a reschedule so that the original
// confirmation-email link cannot be reused or undo the new time. It returns ErrChanged, and
// changes nothing, when b is not the current booking any more: the link the booker has may be
// the one a newer change sent.
func (s *Service) RotateManageToken(ctx context.Context, b *Booking) (string, error) {
	rawHex, hash, expiresAt, err := generateManageToken()
	if err != nil {
		return "", err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("booking: rotate token begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// The no-op UPDATE locks the booking, so it cannot change before the tokens have.
	if _, err := tx.ExecContext(ctx, `UPDATE bookings SET status = status WHERE id = ?`, b.ID); err != nil {
		return "", fmt.Errorf("booking: rotate token: lock booking: %w", err)
	}
	now, err := scanBooking(tx.QueryRowContext(ctx, `SELECT `+bookingColumns+` FROM bookings WHERE id = ?`, b.ID))
	if err != nil {
		return "", err
	}
	if !now.SameMeeting(b) {
		return "", ErrChanged
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM booking_manage_tokens WHERE booking_id = ?`, b.ID); err != nil {
		return "", fmt.Errorf("booking: delete old tokens: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO booking_manage_tokens (token_hash, booking_id, expires_at)
		VALUES (?, ?, ?)`, hash, b.ID, expiresAt); err != nil {
		return "", fmt.Errorf("booking: insert rotated token: %w", err)
	}
	return rawHex, tx.Commit()
}

// SameMeeting reports whether b and o have the same status, time and host.
func (b *Booking) SameMeeting(o *Booking) bool {
	return b.Status == o.Status && b.HostID == o.HostID && b.StartAt.Equal(o.StartAt) && b.EndAt.Equal(o.EndAt)
}

type scanner interface {
	Scan(dest ...any) error
}

func scanBooking(s scanner) (*Booking, error) {
	var b Booking
	var startStr, endStr, createdStr, updatedStr string
	var confirmFailed int

	err := s.Scan(
		&b.ID, &b.EventTypeID, &b.HostID,
		&startStr, &endStr, &b.Status,
		&b.CancellationReason, &b.LocationValue,
		&createdStr, &updatedStr,
		&b.PaymentStatus, &b.AmountPaidCents, &b.AmountPaidCurrency, &b.LocationType,
		&confirmFailed, &b.InviteDelivery,
	)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("booking: scan: %w", err)
	}

	var parseErr error
	if b.StartAt, parseErr = time.Parse(time.RFC3339Nano, startStr); parseErr != nil {
		return nil, fmt.Errorf("booking: parse start_at %q: %w", startStr, parseErr)
	}
	if b.EndAt, parseErr = time.Parse(time.RFC3339Nano, endStr); parseErr != nil {
		return nil, fmt.Errorf("booking: parse end_at %q: %w", endStr, parseErr)
	}
	if b.CreatedAt, parseErr = time.Parse(time.RFC3339Nano, createdStr); parseErr != nil {
		return nil, fmt.Errorf("booking: parse created_at %q: %w", createdStr, parseErr)
	}
	if b.UpdatedAt, parseErr = time.Parse(time.RFC3339Nano, updatedStr); parseErr != nil {
		return nil, fmt.Errorf("booking: parse updated_at %q: %w", updatedStr, parseErr)
	}
	b.ConfirmFailed = confirmFailed != 0
	return &b, nil
}
