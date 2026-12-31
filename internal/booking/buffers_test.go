package booking_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/dbtest"
)

// setBuffers gives an event type its buffers, in minutes.
func setBuffers(t *testing.T, database *db.DB, etID string, before, after int) {
	t.Helper()
	if _, err := database.Exec(
		`UPDATE event_types SET buffer_before_minutes = ?, buffer_after_minutes = ? WHERE id = ?`,
		before, after, etID); err != nil {
		t.Fatalf("set buffers: %v", err)
	}
}

// create books one 30-minute slot at h:m for hosts and returns the outcome.
func create(svc *booking.Service, etID string, hosts []string, h, m int, email string) (*booking.Booking, error) {
	return svc.Create(context.Background(), booking.CreateParams{
		EventTypeID: etID, HostIDs: hosts,
		StartAt: slot(h, m), EndAt: slot(h, m).Add(30 * time.Minute), Organizer: attendee(email),
	})
}

// The slots page widens every busy interval by the event type's buffers, before the
// booking's start and after its end. Commit time has to reach the same answer in both
// directions, or a stale page or a direct API call books a start the page hides (#123).
func TestCreate_enforcesBuffersAgainstExistingBookings(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int
		h, m          int
		wantErr       error
	}{
		// The existing booking is 10:00-10:30.
		{"no buffers, back to back after", 0, 0, 10, 30, nil},
		{"no buffers, back to back before", 0, 0, 9, 30, nil},
		{"inside the after buffer", 0, 30, 10, 30, booking.ErrDoubleBooked},
		{"last start inside the after buffer", 0, 30, 10, 59, booking.ErrDoubleBooked},
		{"exactly at the end of the after buffer", 0, 30, 11, 0, nil},
		{"the after buffer does not reach backwards", 0, 30, 9, 30, nil},
		{"inside the before buffer", 30, 0, 9, 30, booking.ErrDoubleBooked},
		{"exactly clear of the before buffer", 30, 0, 9, 0, nil},
		{"the before buffer does not reach forwards", 30, 0, 10, 30, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := newTestDB(t)
			svc := booking.New(database)
			host := seedHost(t, database)
			etID := seedEventType(t, database, host)
			setBuffers(t, database, etID, tc.before, tc.after)
			if _, err := create(svc, etID, []string{host}, 10, 0, "a@example.com"); err != nil {
				t.Fatalf("first booking: %v", err)
			}
			if _, err := create(svc, etID, []string{host}, tc.h, tc.m, "b@example.com"); !errors.Is(err, tc.wantErr) {
				t.Errorf("booking at %02d:%02d: %v; want %v", tc.h, tc.m, err, tc.wantErr)
			}
		})
	}
}

// The buffers that count are those of the event type being booked, whatever the existing
// booking was for: that is the one set of buffers the slots page applies.
func TestCreate_usesTheBuffersOfTheEventTypeBeingBooked(t *testing.T) {
	database := newTestDB(t)
	svc := booking.New(database)
	host := seedHost(t, database)
	buffered, plain := seedEventType(t, database, host), seedEventType(t, database, host)
	setBuffers(t, database, buffered, 0, 30)

	if _, err := create(svc, plain, []string{host}, 10, 0, "a@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := create(svc, buffered, []string{host}, 10, 30, "b@example.com"); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Errorf("buffered type right after another type's booking: %v; want ErrDoubleBooked", err)
	}
	if _, err := create(svc, buffered, []string{host}, 14, 0, "c@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := create(svc, plain, []string{host}, 14, 30, "d@example.com"); err != nil {
		t.Errorf("unbuffered type right after a buffered booking: %v; want it accepted", err)
	}
}

// Every seat is checked with the buffers: a rotation pick skips a host inside one, a fixed
// host blocks, a collective blocks on any host, and an optional host is left off.
func TestCreate_buffersApplyToEverySeat(t *testing.T) {
	database := newTestDB(t)
	svc := booking.New(database)
	ctx := context.Background()
	a, b, c := seedHost(t, database), seedHost(t, database), seedHost(t, database)
	etID := seedEventType(t, database, a)
	setBuffers(t, database, etID, 0, 30)
	if _, err := create(svc, etID, []string{a}, 10, 0, "a@example.com"); err != nil {
		t.Fatal(err)
	}
	at := func(p booking.CreateParams) booking.CreateParams {
		p.EventTypeID, p.StartAt, p.EndAt = etID, slot(10, 30), slot(11, 0)
		p.Organizer = attendee("b@example.com")
		return p
	}

	if _, err := svc.Create(ctx, at(booking.CreateParams{HostIDs: []string{b, a}, RoutingMode: "collective"})); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Errorf("collective with one host inside the buffer: %v", err)
	}
	if _, err := svc.Create(ctx, at(booking.CreateParams{HostIDs: []string{b}, RequiredHosts: []string{a}, RoutingMode: "round_robin"})); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Errorf("round robin with its fixed host inside the buffer: %v", err)
	}
	got, err := svc.Create(ctx, at(booking.CreateParams{HostIDs: []string{a, b}, RoutingMode: "round_robin", RRStrategy: "priority"}))
	if err != nil || got.HostID != b {
		t.Fatalf("round robin picked %v (%v); want the host outside the buffer", got, err)
	}
	got, err = svc.Create(ctx, at(booking.CreateParams{HostIDs: []string{c}, OptionalHosts: []string{a}}))
	if err != nil {
		t.Fatalf("booking with an optional host inside the buffer: %v", err)
	}
	var seats int
	if err := database.QueryRow(`SELECT COUNT(*) FROM booking_hosts WHERE booking_id = ?`, got.ID).Scan(&seats); err != nil || seats != 1 {
		t.Errorf("seats = %d (%v); want 1, the optional host left off", seats, err)
	}
}

func TestRescheduleAndReassign_enforceBuffers(t *testing.T) {
	database := newTestDB(t)
	svc := booking.New(database)
	ctx := context.Background()
	host, other := seedHost(t, database), seedHost(t, database)
	etID := seedEventType(t, database, host)
	setBuffers(t, database, etID, 0, 30)
	must := func(b *booking.Booking, err error) *booking.Booking {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	must(create(svc, etID, []string{host}, 10, 0, "a@example.com"))
	moving := must(create(svc, etID, []string{host}, 14, 0, "b@example.com"))

	if _, err := svc.Reschedule(ctx, moving.ID, slot(10, 30), slot(11, 0)); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Errorf("reschedule into the buffer: %v; want ErrDoubleBooked", err)
	}
	// Its own old time is not a conflict: a move of less than the buffer is fine.
	if _, err := svc.Reschedule(ctx, moving.ID, slot(14, 15), slot(14, 45)); err != nil {
		t.Errorf("reschedule within the booking's own buffer: %v", err)
	}
	if _, err := svc.Reschedule(ctx, moving.ID, slot(11, 0), slot(11, 30)); err != nil {
		t.Errorf("reschedule to the end of the buffer: %v", err)
	}

	near := must(create(svc, etID, []string{other}, 10, 30, "c@example.com"))
	if _, _, err := svc.ReassignHost(ctx, near.ID, host); !errors.Is(err, booking.ErrDoubleBooked) {
		t.Errorf("reassign to a host inside the buffer: %v; want ErrDoubleBooked", err)
	}
	far := must(create(svc, etID, []string{other}, 16, 0, "d@example.com"))
	if _, _, err := svc.ReassignHost(ctx, far.ID, host); err != nil {
		t.Errorf("reassign to a host clear of the buffer: %v", err)
	}
}

// Two bookers racing for back-to-back starts on a buffered event type: neither start
// overlaps the other, so only a buffer check made under the host lock stops the second.
// Both buffers are set, so whichever booking lands first rules the other out.
// Skipped on SQLite, whose single connection cannot interleave two transactions.
func TestCreate_concurrentInsideBuffer_postgres(t *testing.T) {
	database := dbtest.RequirePostgres(t)
	svc := booking.New(database)
	host := seedHost(t, database)
	etID := seedEventType(t, database, host)
	setBuffers(t, database, etID, 30, 30)

	const rounds = 40
	for round := range rounds {
		base := slot(0, 0).Add(time.Duration(round) * 3 * time.Hour)
		errs := make([]error, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				from := base.Add(time.Duration(i) * 30 * time.Minute)
				_, errs[i] = svc.Create(context.Background(), booking.CreateParams{
					EventTypeID: etID, HostIDs: []string{host},
					StartAt: from, EndAt: from.Add(30 * time.Minute), Organizer: attendee("a@example.com"),
				})
			}()
		}
		close(start)
		wg.Wait()
		created := 0
		for i, err := range errs {
			if err == nil {
				created++
			} else if !errors.Is(err, booking.ErrDoubleBooked) {
				t.Fatalf("round %d: booking %d: %v", round, i, err)
			}
		}
		if created != 1 {
			t.Fatalf("round %d: %d of 2 bookings inside one buffer were created; want 1", round, created)
		}
	}
}

// Up to 0.10.1 a time was saved with its fraction of a second, as text without trailing zeros, so
// within one second "10:30:00Z" sorts after "10:30:00.5Z". The overlap check has to compare
// instants, not that text, or a booking next to such a one is refused, or accepted, wrongly.
func TestOverlap_comparesInstantsNotText(t *testing.T) {
	const half = 500 * time.Millisecond
	for _, tc := range []struct {
		name       string
		before     int
		after      int
		start, end time.Time // the booking already there, which somebody wants 11:00 next to
		wantErr    error
	}{
		{"half a second clear of the after buffer", 0, 30, slot(10, 0), slot(10, 30).Add(-half), nil},
		{"half a second inside the after buffer", 0, 30, slot(10, 0), slot(10, 30).Add(half), booking.ErrDoubleBooked},
		{"half a second clear of the before buffer", 30, 0, slot(12, 0).Add(half), slot(12, 30), nil},
		{"half a second inside the before buffer", 30, 0, slot(12, 0).Add(-half), slot(12, 30), booking.ErrDoubleBooked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := newTestDB(t)
			svc := booking.New(database)
			ctx := context.Background()
			host, other := seedHost(t, database), seedHost(t, database)
			etID := seedEventType(t, database, host)
			setBuffers(t, database, etID, tc.before, tc.after)
			book := func(host string, start, end time.Time) (*booking.Booking, error) {
				return svc.Create(ctx, booking.CreateParams{
					EventTypeID: etID, HostIDs: []string{host},
					StartAt: start, EndAt: end, Organizer: attendee("a@example.com"),
				})
			}
			there, err := book(host, tc.start, tc.end)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.ExecContext(ctx, `UPDATE bookings SET start_at = ?, end_at = ? WHERE id = ?`,
				tc.start.Format(time.RFC3339Nano), tc.end.Format(time.RFC3339Nano), there.ID); err != nil {
				t.Fatal(err)
			}
			at, end := slot(11, 0), slot(11, 30)

			moving, err := book(host, slot(18, 0), slot(18, 30))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Reschedule(ctx, moving.ID, at, end); !errors.Is(err, tc.wantErr) {
				t.Errorf("reschedule: %v; want %v", err, tc.wantErr)
			}
			if err := svc.CancelByID(ctx, moving.ID, ""); err != nil {
				t.Fatal(err)
			}

			elsewhere, err := book(other, at, end)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := svc.ReassignHost(ctx, elsewhere.ID, host); !errors.Is(err, tc.wantErr) {
				t.Errorf("reassign: %v; want %v", err, tc.wantErr)
			}
			if err := svc.CancelByID(ctx, elsewhere.ID, ""); err != nil {
				t.Fatal(err)
			}

			if _, err := book(host, at, end); !errors.Is(err, tc.wantErr) {
				t.Errorf("create: %v; want %v", err, tc.wantErr)
			}
		})
	}
}

// A negative buffer stored before the API refused them must not shrink the span checked,
// which let two bookings of one host overlap.
func TestCreate_aStoredNegativeBufferCountsAsNone(t *testing.T) {
	database := newTestDB(t)
	svc := booking.New(database)
	host := seedHost(t, database)
	etID := seedEventType(t, database, host)
	setBuffers(t, database, etID, -30, -30)
	if _, err := create(svc, etID, []string{host}, 10, 0, "a@example.com"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []int{0, 15} {
		if _, err := create(svc, etID, []string{host}, 10, m, "b@example.com"); !errors.Is(err, booking.ErrDoubleBooked) {
			t.Errorf("overlapping booking at 10:%02d: %v; want ErrDoubleBooked", m, err)
		}
	}
	if _, err := create(svc, etID, []string{host}, 10, 30, "c@example.com"); err != nil {
		t.Errorf("back to back booking: %v", err)
	}
}
