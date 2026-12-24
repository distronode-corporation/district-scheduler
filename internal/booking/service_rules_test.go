package booking_test

import (
	"context"
	"errors"
	"testing"

	"github.com/calnode/calnode/internal/booking"
)

func attendee(email string) booking.Attendee {
	return booking.Attendee{Name: "Booker", Email: email}
}

// TestCreate_hourlyThrottleCountsEveryBookingByTheSameEmail: the cap is per email
// address whatever its case, and cancelled bookings still count, so book, cancel and
// rebook cannot go round it.
func TestCreate_hourlyThrottleCountsEveryBookingByTheSameEmail(t *testing.T) {
	database := newTestDB(t)
	svc := booking.New(database)
	host := seedHost(t, database)
	etID := seedEventType(t, database, host)
	ctx := context.Background()
	mk := func(h int, email string) (*booking.Booking, error) {
		return svc.Create(ctx, booking.CreateParams{
			EventTypeID: etID, HostIDs: []string{host},
			StartAt: slot(h, 0), EndAt: slot(h, 30),
			Organizer: attendee(email), MaxBookingsPerHour: 2,
		})
	}
	first, err := mk(9, "busy@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelByID(ctx, first.ID, "changed my mind"); err != nil {
		t.Fatal(err)
	}
	if _, err := mk(10, "Busy@Example.com"); err != nil {
		t.Fatalf("second booking: %v", err)
	}
	if _, err := mk(11, "busy@example.com"); !errors.Is(err, booking.ErrEmailThrottled) {
		t.Errorf("third booking in the hour: %v, want ErrEmailThrottled", err)
	}
	if _, err := mk(11, "someone-else@example.com"); err != nil {
		t.Errorf("another address was throttled: %v", err)
	}
}

// TestCreate_roundRobinAllBusyAndOptionalHosts: a rotation with every host busy is
// refused as double-booked, and optional hosts join only when they are free.
func TestCreate_roundRobinAllBusyAndOptionalHosts(t *testing.T) {
	database := newTestDB(t)
	svc := booking.New(database)
	h1, h2, opt1, opt2 := seedHost(t, database), seedHost(t, database), seedHost(t, database), seedHost(t, database)
	etID := seedEventType(t, database, h1)
	ctx := context.Background()
	for _, h := range []string{h1, h2, opt2} {
		if _, err := svc.Create(ctx, booking.CreateParams{
			EventTypeID: etID, HostIDs: []string{h}, StartAt: slot(9, 0), EndAt: slot(9, 30),
			Organizer: attendee(h + "@example.com"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.Create(ctx, booking.CreateParams{
		EventTypeID: etID, HostIDs: []string{h1, h2}, RoutingMode: "round_robin",
		StartAt: slot(9, 0), EndAt: slot(9, 30), Organizer: attendee("late@example.com"),
	}); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Errorf("every rotation host busy: %v, want ErrDoubleBooked", err)
	}

	b, err := svc.Create(ctx, booking.CreateParams{
		EventTypeID: etID, HostIDs: []string{h1}, OptionalHosts: []string{h1, opt1, opt2},
		StartAt: slot(10, 0), EndAt: slot(10, 30), Organizer: attendee("team@example.com"),
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := database.Query(`SELECT user_id FROM booking_hosts WHERE booking_id = ?`, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	seated := map[string]bool{}
	for rows.Next() {
		var u string
		_ = rows.Scan(&u)
		seated[u] = true
	}
	rows.Close()
	// opt2's own booking is at 09:00, so at 10:00 it is free and joins too; the host
	// listed again as optional is seated once.
	if len(seated) != 3 || !seated[h1] || !seated[opt1] || !seated[opt2] {
		t.Errorf("seated = %v, want the host and both free optional hosts once each", seated)
	}

	if _, err := svc.Create(ctx, booking.CreateParams{
		EventTypeID: etID, HostIDs: []string{h2}, OptionalHosts: []string{opt2},
		StartAt: slot(9, 0), EndAt: slot(9, 30), Organizer: attendee("x@example.com"),
	}); !errors.Is(err, booking.ErrDoubleBooked) {
		// h2 is busy at 09:00 already.
		t.Errorf("required host busy: %v", err)
	}
	b2, err := svc.Create(ctx, booking.CreateParams{
		EventTypeID: etID, HostIDs: []string{opt1}, OptionalHosts: []string{opt2},
		StartAt: slot(9, 0), EndAt: slot(9, 30), Organizer: attendee("y@example.com"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM booking_hosts WHERE booking_id = ? AND user_id = ?`, b2.ID, opt2).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("a busy optional host was seated")
	}
}

// TestRescheduleAndReassign_rules: a cancelled booking moves nowhere, a move onto a
// busy host is refused, a legacy booking with no host rows still moves, and a reassign
// is a no-op onto the same host, refused onto a busy one or one already seated, and
// seats the new host on a legacy booking.
func TestRescheduleAndReassign_rules(t *testing.T) {
	database := newTestDB(t)
	svc := booking.New(database)
	host, other, guest := seedHost(t, database), seedHost(t, database), seedHost(t, database)
	etID := seedEventType(t, database, host)
	ctx := context.Background()
	mk := func(hosts []string, opt []string, h int, email string) *booking.Booking {
		t.Helper()
		b, err := svc.Create(ctx, booking.CreateParams{
			EventTypeID: etID, HostIDs: hosts, OptionalHosts: opt,
			StartAt: slot(h, 0), EndAt: slot(h, 30), Organizer: attendee(email),
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	main := mk([]string{host}, []string{guest}, 9, "a@example.com")
	_ = mk([]string{other}, nil, 11, "b@example.com")
	gone := mk([]string{host}, nil, 12, "c@example.com")
	if err := svc.CancelByID(ctx, gone.ID, ""); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Reschedule(ctx, gone.ID, slot(14, 0), slot(14, 30)); !errors.Is(err, booking.ErrAlreadyCancelled) {
		t.Errorf("reschedule a cancelled booking: %v", err)
	}
	if _, _, err := svc.ReassignHost(ctx, gone.ID, other); !errors.Is(err, booking.ErrAlreadyCancelled) {
		t.Errorf("reassign a cancelled booking: %v", err)
	}
	if _, err := svc.Reschedule(ctx, "no-such-booking", slot(14, 0), slot(14, 30)); !errors.Is(err, booking.ErrNotFound) {
		t.Errorf("reschedule an unknown booking: %v", err)
	}
	if same, old, err := svc.ReassignHost(ctx, main.ID, host); err != nil || old != nil || same.HostID != host {
		t.Errorf("reassign to the same host: %v %v %v; want no event to delete", same, old, err)
	}
	if _, _, err := svc.ReassignHost(ctx, main.ID, guest); !errors.Is(err, booking.ErrHostAlreadyAssigned) {
		t.Errorf("reassign to a host already seated: %v", err)
	}
	mk([]string{other}, nil, 9, "d@example.com")
	if _, _, err := svc.ReassignHost(ctx, main.ID, other); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Errorf("reassign onto a busy host: %v", err)
	}

	// A legacy booking: no booking_hosts rows at all.
	legacy := mk([]string{host}, nil, 15, "e@example.com")
	if _, err := database.Exec(`DELETE FROM booking_hosts WHERE booking_id = ?`, legacy.ID); err != nil {
		t.Fatal(err)
	}
	moved, err := svc.Reschedule(ctx, legacy.ID, slot(16, 0), slot(16, 30))
	if err != nil || !moved.StartAt.Equal(slot(16, 0)) {
		t.Fatalf("reschedule a legacy booking: %v %v", moved, err)
	}
	if _, err := svc.Reschedule(ctx, legacy.ID, slot(11, 0), slot(11, 30)); err != nil {
		t.Errorf("the legacy booking's host is free at 11:00: %v", err)
	}
	if _, err := svc.Reschedule(ctx, legacy.ID, slot(9, 0), slot(9, 30)); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Errorf("reschedule onto the host's own 09:00: %v", err)
	}
	re, _, err := svc.ReassignHost(ctx, legacy.ID, guest)
	if err != nil || re.HostID != guest {
		t.Fatalf("reassign a legacy booking: %v %v", re, err)
	}
	var primary string
	if err := database.QueryRow(`SELECT user_id FROM booking_hosts WHERE booking_id = ? AND is_primary = 1`, legacy.ID).Scan(&primary); err != nil || primary != guest {
		t.Errorf("legacy booking's seat = %q (%v), want the new host", primary, err)
	}
}
