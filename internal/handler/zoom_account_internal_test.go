package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/calnode/calnode/internal/db"
)

// mintZoomMeeting has b-pay's meeting made anew by this version, for its host of now.
func mintZoomMeeting(t *testing.T, h *Handler, database *db.DB) {
	t.Helper()
	mustExec(t, database, `UPDATE bookings SET zoom_meeting_id = '' WHERE id = 'b-pay'`)
	b, err := h.bookingSvc.Get(context.Background(), "b-pay")
	if err != nil {
		t.Fatal(err)
	}
	h.dispatchBookingConfirmation(b, bookingConfirmationInput{LocationType: "zoom", EventTypeName: "Call", OrganizerName: "Ada"})
	if id, _, _ := zoomState(t, database); id != "987" {
		t.Fatalf("meeting %q; want 987", id)
	}
}

// addZoomHost adds a member who is connected to a Zoom account of their own.
func addZoomHost(t *testing.T, database *db.DB, id string) {
	t.Helper()
	mustExec(t, database, `INSERT INTO users (id, email, name, iana_timezone, is_admin, created_at)
		VALUES (?, ?, ?, 'UTC', 0, '2026-01-01T00:00:00Z')`, id, id+"@example.com", id)
	connectZoomAccount(t, database, id, "token-"+id, "2024-01-01T00:00:00Z")
}

func reassignZoomBooking(t *testing.T, h *Handler, hostID string) {
	t.Helper()
	b, old, err := h.bookingSvc.ReassignHost(context.Background(), "b-pay", hostID)
	if err != nil {
		t.Fatal(err)
	}
	h.reassignSideEffects(b, *old, "Call", "Ada", "ada@example.com", "en")
}

// A reassigned booking keeps its meeting, on the account of the host it was made for, and that
// is where it is moved and deleted, whoever is the host by then.
func TestReassign_zoomMeetingStaysOnItsAccount(t *testing.T) {
	for _, c := range []struct {
		name string
		made func(t *testing.T, h *Handler, database *db.DB)
	}{
		{"made by this version", mintZoomMeeting},
		{"made before the account was kept", func(*testing.T, *Handler, *db.DB) {}},
		{"for an unpaid checkout, by an older version", func(t *testing.T, _ *Handler, database *db.DB) {
			mustExec(t, database, `UPDATE bookings SET payment_status = 'pending' WHERE id = 'b-pay'`)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, database, fake, poll := newZoomFixture(t)
			addZoomHost(t, database, "u-new")
			addZoomHost(t, database, "u-third")
			c.made(t, h, database)
			var link string
			if err := database.QueryRow(`SELECT COALESCE(location_value, '') FROM bookings`).Scan(&link); err != nil {
				t.Fatal(err)
			}
			before := len(fake.seen())
			reassignZoomBooking(t, h, "u-new")
			reassignZoomBooking(t, h, "u-third")
			if calls := fake.seen()[before:]; len(calls) != 0 {
				t.Errorf("the reassignment called Zoom: %v", calls)
			}
			var after string
			if err := database.QueryRow(`SELECT COALESCE(location_value, '') FROM bookings`).Scan(&after); err != nil || after != link {
				t.Errorf("link %q, %v; want %q, which the booker has", after, err, link)
			}

			b, err := h.bookingSvc.Get(context.Background(), "b-pay")
			if err != nil {
				t.Fatal(err)
			}
			h.rescheduleZoomMeeting(context.Background(), b)
			if fake.done("PATCH") != 1 {
				t.Errorf("the meeting was not moved: %v", fake.seen())
			}
			cancelZoomBooking(t, h)
			poll()
			if id, job, lastError := zoomState(t, database); id != "" || job != "done" || fake.done("DELETE") != 1 {
				t.Errorf("meeting %q, job %q (%q), Zoom saw %v; want it deleted", id, job, lastError, fake.seen())
			}
		})
	}
}

// The booking is reassigned while Zoom makes its meeting, which is on the first host's account.
func TestReassign_whileTheZoomMeetingIsMade(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	addZoomHost(t, database, "u-new")
	fake.onCreated = func() {
		if _, _, err := h.bookingSvc.ReassignHost(context.Background(), "b-pay", "u-new"); err != nil {
			t.Error(err)
		}
	}
	mintZoomMeeting(t, h, database)
	cancelZoomBooking(t, h)
	poll()
	if id, job, lastError := zoomState(t, database); id != "" || job != "done" || fake.done("DELETE") != 1 {
		t.Errorf("meeting %q, job %q (%q), Zoom saw %v; want it deleted", id, job, lastError, fake.seen())
	}
}

// The process stops right after the reassignment is saved.
func TestReassign_zoomAccountSurvivesAStop(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	addZoomHost(t, database, "u-new")
	if _, _, err := h.bookingSvc.ReassignHost(context.Background(), "b-pay", "u-new"); err != nil {
		t.Fatal(err)
	}
	cancelZoomBooking(t, h)
	poll()
	if id, _, lastError := zoomState(t, database); id != "" || fake.done("DELETE") != 1 {
		t.Errorf("meeting %q (%q), Zoom saw %v; want it deleted", id, lastError, fake.seen())
	}
}

// The old host has no Zoom connection any more: the new host's account is not asked instead, and
// the deletion waits for the old host to connect again, or ends visibly failed.
func TestReassign_oldZoomHostDisconnected(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	addZoomHost(t, database, "u-new")
	mintZoomMeeting(t, h, database)
	b, err := h.bookingSvc.Get(context.Background(), "b-pay")
	if err != nil {
		t.Fatal(err)
	}
	owner := b.HostID
	reassignZoomBooking(t, h, "u-new")
	mustExec(t, database, `DELETE FROM zoom_connections WHERE user_id = ?`, owner)
	cancelZoomBooking(t, h)
	poll()
	id, job, lastError := zoomState(t, database)
	if id != "987" || job != "pending" || !strings.Contains(lastError, "not connected") || fake.deletes() != 0 {
		t.Fatalf("meeting %q, job %q (%q), Zoom saw %v; want 987, pending, not connected, no delete", id, job, lastError, fake.seen())
	}
	connectZoomAccount(t, database, owner, "token", "2026-01-01T00:00:00Z")
	poll()
	if id, job, _ := zoomState(t, database); id != "" || job != "done" {
		t.Errorf("after connecting again: meeting %q, job %q; want none, done", id, job)
	}
}

// Zoom finds no meeting on an account that is not certainly the one it was made on. That is not
// a deletion: the job fails with the reason, at once, and the meeting id stays.
func TestJobDeleteZoomMeeting_notFoundOnTheWrongAccount(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, h *Handler, database *db.DB)
	}{
		{"reassigned by an older version", func(t *testing.T, _ *Handler, database *db.DB) {
			mustExec(t, database, `UPDATE bookings SET host_id = 'u-new' WHERE id = 'b-pay'`)
		}},
		{"reassigned by an older version and again by this one", func(t *testing.T, h *Handler, database *db.DB) {
			mustExec(t, database, `UPDATE bookings SET host_id = 'u-new' WHERE id = 'b-pay'`)
			addZoomHost(t, database, "u-third")
			reassignZoomBooking(t, h, "u-third")
		}},
		{"the host connected another account", func(t *testing.T, h *Handler, database *db.DB) {
			mintZoomMeeting(t, h, database)
			b, err := h.bookingSvc.Get(context.Background(), "b-pay")
			if err != nil {
				t.Fatal(err)
			}
			connectZoomAccount(t, database, b.HostID, "token-other", "2026-01-01T00:00:00Z")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, database, fake, poll := newZoomFixture(t)
			addZoomHost(t, database, "u-new")
			c.setup(t, h, database)
			cancelZoomBooking(t, h)
			poll()
			poll()
			id, job, lastError := zoomState(t, database)
			if id != "987" || job != "failed" || !strings.Contains(lastError, "does not count as deleted") || fake.deletes() != 1 {
				t.Errorf("meeting %q, job %q (%q), Zoom saw %v; want 987, failed with the reason, one delete", id, job, lastError, fake.seen())
			}
		})
	}
}

// Whether the connection is still the same one cannot be read: that is an error, not a deletion.
func TestJobDeleteZoomMeeting_connectionUnreadable(t *testing.T) {
	h, database, fake, _ := newZoomFixture(t)
	mintZoomMeeting(t, h, database)
	cancelZoomBooking(t, h)
	fake.answer(http.StatusNotFound)
	fake.onDelete = func() { mustExec(t, database, `ALTER TABLE zoom_connections RENAME TO zoom_connections_unavailable`) }
	err := h.JobDeleteZoomMeeting(context.Background(), "", `{"booking_id":"b-pay"}`)
	if err == nil || !strings.Contains(err.Error(), "read connection") {
		t.Errorf("%v; want the read error", err)
	}
	if id, _, _ := zoomState(t, database); id != "987" {
		t.Errorf("meeting %q; want 987", id)
	}
}

// A reassignment that cannot keep the account is not saved.
func TestReassignHost_isNotSavedWithoutTheZoomAccount(t *testing.T) {
	h, database, _, _ := newZoomFixture(t)
	addZoomHost(t, database, "u-new")
	mustExec(t, database, `ALTER TABLE bookings RENAME COLUMN zoom_host_id TO zoom_host_unavailable`)
	if _, _, err := h.bookingSvc.ReassignHost(context.Background(), "b-pay", "u-new"); err == nil {
		t.Fatal("reassigned without keeping the account")
	}
	var host string
	if err := database.QueryRow(`SELECT host_id FROM bookings`).Scan(&host); err != nil || host == "u-new" {
		t.Errorf("host %q, %v; want the old one", host, err)
	}
}
