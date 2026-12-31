package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/db"
)

var (
	zoomMoveStart = time.Date(2099, 2, 1, 14, 0, 0, 0, time.UTC)
	zoomMoveEnd   = zoomMoveStart.Add(45 * time.Minute)
)

const zoomMovedTime = "2099-02-01T14:00:00Z, 45 min"

func moveZoomBooking(t *testing.T, h *Handler, start, end time.Time) booking.Booking {
	t.Helper()
	b, err := h.bookingSvc.Reschedule(context.Background(), "b-pay", start, end)
	if err != nil {
		t.Fatal(err)
	}
	return *b
}

// zoomMoves returns how many moves are queued with a status, and the last error of any.
func zoomMoves(t *testing.T, database *db.DB, status string) (n int, lastError string) {
	t.Helper()
	if err := database.QueryRow(`SELECT COUNT(*), COALESCE(MAX(last_error), '') FROM jobs
		WHERE type = 'zoom.move' AND status = ?`, status).Scan(&n, &lastError); err != nil {
		t.Fatal(err)
	}
	return n, lastError
}

// The booking is moved while Zoom makes its meeting. The move finds no meeting, so the meeting is
// moved once it is saved, also when the process stops right after that.
func TestZoomMeeting_madeWhileTheBookingIsMoved(t *testing.T) {
	old := time.Date(2099, 1, 1, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name       string
		start, end time.Time
		want       string
	}{
		{"to another time", zoomMoveStart, zoomMoveEnd, zoomMovedTime},
		{"to another end", old, old.Add(time.Hour), "2099-01-01T10:00:00Z, 60 min"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, database, fake, poll := newZoomFixture(t)
			fake.onCreated = func() {
				moved := moveZoomBooking(t, h, c.start, c.end)
				h.rescheduleSideEffects(moved, "et-pay", old, old.Add(30*time.Minute))
			}
			mintZoomMeeting(t, h, database)
			poll()
			if got := fake.meetingTime(); got != c.want {
				t.Errorf("the meeting is at %s; want %s", got, c.want)
			}
		})
	}
}

// A meeting made for the time the booking still has is not moved.
func TestZoomMeeting_noMoveWithoutAReschedule(t *testing.T) {
	h, database, _, _ := newZoomFixture(t)
	mintZoomMeeting(t, h, database)
	if n, _ := zoomMoves(t, database, "pending"); n != 0 {
		t.Errorf("%d moves queued; want none", n)
	}
}

// A move reaches Zoom with the reschedule, and leaves nothing queued.
func TestReschedule_movesTheZoomMeeting(t *testing.T) {
	for _, payment := range []string{"none", "paid", "pending"} { // only an older version made a meeting for pending
		t.Run(payment, func(t *testing.T) {
			h, database, fake, _ := newZoomFixture(t)
			mustExec(t, database, `UPDATE bookings SET payment_status = ? WHERE id = 'b-pay'`, payment)
			b := moveZoomBooking(t, h, zoomMoveStart, zoomMoveEnd)
			h.rescheduleSideEffects(b, "et-pay", b.StartAt, b.EndAt)
			if got := fake.meetingTime(); got != zoomMovedTime || fake.done("PATCH") != 1 {
				t.Errorf("the meeting is at %q after %v; want %s after one change", got, fake.seen(), zoomMovedTime)
			}
			if n, _ := zoomMoves(t, database, "pending"); n != 0 {
				t.Errorf("%d moves still queued; want none", n)
			}
		})
	}
}

// The process stops after the reschedule is saved, before any side effect ran.
func TestReschedule_zoomMoveSurvivesAStop(t *testing.T) {
	h, _, fake, poll := newZoomFixture(t)
	moveZoomBooking(t, h, zoomMoveStart, zoomMoveEnd)
	poll()
	if got := fake.meetingTime(); got != zoomMovedTime {
		t.Errorf("the meeting is at %q; want %s", got, zoomMovedTime)
	}
}

func TestReschedule_retriesAFailedZoomMove(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	fake.answer(http.StatusInternalServerError)
	b := moveZoomBooking(t, h, zoomMoveStart, zoomMoveEnd)
	h.rescheduleZoomMeeting(&b)
	poll()
	if n, lastError := zoomMoves(t, database, "pending"); n != 1 || !strings.Contains(lastError, "500") {
		t.Fatalf("%d moves queued (%q); want one, with the 500", n, lastError)
	}
	fake.answer(http.StatusNoContent)
	poll()
	if n, _ := zoomMoves(t, database, "done"); n != 1 || fake.meetingTime() != zoomMovedTime {
		t.Errorf("%d moves done, the meeting is at %q; want one, %s", n, fake.meetingTime(), zoomMovedTime)
	}
}

// A reassigned booking is moved on the old host's account, once that is connected again.
func TestReschedule_oldZoomHostDisconnected(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	addZoomHost(t, database, "u-new")
	b, err := h.bookingSvc.Get(context.Background(), "b-pay")
	if err != nil {
		t.Fatal(err)
	}
	reassignZoomBooking(t, h, "u-new")
	mustExec(t, database, `DELETE FROM zoom_connections WHERE user_id = ?`, b.HostID)
	moved := moveZoomBooking(t, h, zoomMoveStart, zoomMoveEnd)
	h.rescheduleZoomMeeting(&moved)
	poll()
	if n, lastError := zoomMoves(t, database, "pending"); n != 1 || !strings.Contains(lastError, "not connected") || len(fake.seen()) != 0 {
		t.Fatalf("%d moves queued (%q), Zoom saw %v; want one, not connected, nothing", n, lastError, fake.seen())
	}
	connectZoomAccount(t, database, b.HostID, "token", "2026-01-01T00:00:00Z")
	poll()
	if got := fake.meetingTime(); got != zoomMovedTime {
		t.Errorf("the meeting is at %q; want %s", got, zoomMovedTime)
	}
}

// The booking moves again while Zoom applies the first move: the meeting ends at its last time.
func TestReschedule_zoomMoveOvertaken(t *testing.T) {
	h, _, fake, _ := newZoomFixture(t)
	first := moveZoomBooking(t, h, zoomMoveStart.Add(24*time.Hour), zoomMoveEnd.Add(24*time.Hour))
	fake.onUpdate = func() {
		fake.onUpdate = nil
		moveZoomBooking(t, h, zoomMoveStart, zoomMoveEnd)
	}
	h.rescheduleZoomMeeting(&first)
	if got := fake.meetingTime(); got != zoomMovedTime {
		t.Errorf("the meeting is at %q; want %s", got, zoomMovedTime)
	}
}

// A booking that moves each time is left to a later attempt.
func TestReschedule_zoomMoveNeverCatchesUp(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	b := moveZoomBooking(t, h, zoomMoveStart.Add(240*time.Hour), zoomMoveEnd.Add(240*time.Hour))
	n := 0
	fake.onUpdate = func() {
		n++
		moveZoomBooking(t, h, zoomMoveStart.Add(time.Duration(n)*24*time.Hour), zoomMoveEnd.Add(time.Duration(n)*24*time.Hour))
	}
	h.rescheduleZoomMeeting(&b)
	if fake.done("PATCH") != maxZoomMoves {
		t.Errorf("%d changes; want %d", fake.done("PATCH"), maxZoomMoves)
	}
	fake.onUpdate = nil
	moveZoomBooking(t, h, zoomMoveStart, zoomMoveEnd)
	poll()
	if left, _ := zoomMoves(t, database, "pending"); left != 0 || fake.meetingTime() != zoomMovedTime {
		t.Errorf("%d moves queued, the meeting is at %q; want none, %s", left, fake.meetingTime(), zoomMovedTime)
	}
}

// Zoom does not find the meeting: the move fails at once with the reason, and the id stays. When
// the booking was cancelled meanwhile, its meeting is meant to be gone.
func TestJobMoveZoomMeeting_notFound(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	fake.answer(http.StatusNotFound)
	moveZoomBooking(t, h, zoomMoveStart, zoomMoveEnd)
	poll()
	if n, lastError := zoomMoves(t, database, "failed"); n != 1 || !strings.Contains(lastError, "another account") {
		t.Errorf("%d moves failed (%q); want one, with the reason", n, lastError)
	}
	if id, _, _ := zoomState(t, database); id != "987" {
		t.Errorf("meeting %q; want 987", id)
	}
	fake.onUpdate = func() { cancelZoomBooking(t, h) }
	if err := h.JobMoveZoomMeeting(context.Background(), "", `{"booking_id":"b-pay"}`); err != nil {
		t.Errorf("cancelled meanwhile: %v; want nil", err)
	}
}

func TestJobMoveZoomMeeting_edges(t *testing.T) {
	h, database, fake, _ := newZoomFixture(t)
	run := func(payload string) error { return h.JobMoveZoomMeeting(context.Background(), "", payload) }
	for _, payload := range []string{`{`, `{}`, `{"booking_id":"nope"}`} {
		if err := run(payload); err != nil {
			t.Errorf("%s: %v; want nil", payload, err)
		}
	}
	const move = `{"booking_id":"b-pay"}`
	mustExec(t, database, `UPDATE bookings SET start_at = 'soon' WHERE id = 'b-pay'`)
	if err := run(move); err == nil || !strings.Contains(err.Error(), "soon") {
		t.Errorf("unreadable time: %v; want the parse error", err)
	}
	mustExec(t, database, `UPDATE bookings SET start_at = '2099-01-01T10:00:00Z' WHERE id = 'b-pay'`)
	zc := h.getZoom()
	h.SetZoom(nil)
	if err := run(move); err == nil {
		t.Error("Zoom switched off: nil; want an error, the meeting is at its old time")
	}
	h.zoomCache.invalidate(h.cacheKey())
	mustExec(t, database, `ALTER TABLE server_settings RENAME TO server_settings_unavailable`)
	if err := run(move); err == nil || !strings.Contains(err.Error(), "read settings") {
		t.Errorf("unreadable settings: %v; want the read error", err)
	}
	mustExec(t, database, `ALTER TABLE server_settings_unavailable RENAME TO server_settings`)
	h.SetZoom(zc)
	cancelZoomBooking(t, h)
	if err := run(move); err != nil || len(fake.seen()) != 0 {
		t.Errorf("cancelled booking: %v, Zoom saw %v; want nil, nothing", err, fake.seen())
	}
	mustExec(t, database, `ALTER TABLE bookings RENAME TO bookings_unavailable`)
	if err := run(move); err == nil {
		t.Error("unreadable booking: nil; want an error")
	}
}

// Neither a move nor a late meeting is saved without the job that puts the meeting right.
func TestReschedule_isNotSavedWithoutItsZoomMove(t *testing.T) {
	h, database, _, _ := newZoomFixture(t)
	mustExec(t, database, `ALTER TABLE jobs RENAME TO jobs_unavailable`)
	if _, err := h.bookingSvc.Reschedule(context.Background(), "b-pay", zoomMoveStart, zoomMoveEnd); err == nil {
		t.Error("moved with no job queued")
	}
	mustExec(t, database, `UPDATE bookings SET zoom_meeting_id = '' WHERE id = 'b-pay'`)
	if err := h.saveZoomMeeting(zoomMeeting{bookingID: "b-pay", id: "987", start: zoomMoveStart, end: zoomMoveEnd}); err == nil {
		t.Error("saved with no job queued")
	}
	mustExec(t, database, `ALTER TABLE jobs_unavailable RENAME TO jobs`)
	b, err := h.bookingSvc.Get(context.Background(), "b-pay")
	if err != nil || b.StartAt.Equal(zoomMoveStart) {
		t.Errorf("booking at %v, %v; want the old time", b.StartAt, err)
	}
	if id, _, _ := zoomState(t, database); id != "" {
		t.Errorf("meeting %q; want none", id)
	}
}
