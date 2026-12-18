package handler

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/mailer"
)

// TestMintMeetingLink_eachLocationGetsTheLinkItsAttendeesJoinBy: a built-in video
// booking gets a room and two signed links (the host's with controls on its calendar
// events, the attendee's in the email and the stored record), a phone booking or a
// meeting link nothing can generate carries the organizer's value through, and an
// in-person one carries none.
func TestMintMeetingLink_eachLocationGetsTheLinkItsAttendeesJoinBy(t *testing.T) {
	h, lk, _ := newRoomFixture(t)
	h.SetBaseURL("https://book.example.com")
	ctx := context.Background()
	start := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	hosts := []assignedHost{{UserID: "u1", Name: "Host", IsPrimary: true}}
	mint := func(locType, value string) (string, bool, string, booking.Booking, mailer.BookingData) {
		b := booking.Booking{ID: "b1", StartAt: start, EndAt: start.Add(30 * time.Minute), LocationValue: value}
		data := mailer.BookingData{LocationValue: value}
		meet, auto, hostURL := h.mintMeetingLink(ctx, &b, bookingConfirmationInput{LocationType: locType, EventTypeName: "Intro", OrganizerName: "Ada"}, &data, hosts)
		return meet, auto, hostURL, b, data
	}

	meet, auto, hostURL, b, data := mint("livekit", "")
	if auto || meet == "" || hostURL != meet {
		t.Fatalf("livekit: meet %q auto %v host %q", meet, auto, hostURL)
	}
	if !strings.HasPrefix(b.LocationValue, "https://book.example.com/room/booking-b1?t=") || data.LocationValue != b.LocationValue || b.LocationValue == meet {
		t.Errorf("attendee link = %q (email %q), host link %q", b.LocationValue, data.LocationValue, meet)
	}
	roleOf := func(link string) string {
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		room, role, exp, err := lk.VerifyRoomToken(u.Query().Get("t"))
		if err != nil || room != "booking-b1" {
			t.Fatalf("link %q does not open the booking's room (%q, %v)", link, room, err)
		}
		// Valid past the end of the meeting, for overruns, and no longer.
		if want := start.Add(30*time.Minute + 2*time.Hour); !exp.Equal(want) {
			t.Errorf("link expires %v, want %v", exp, want)
		}
		return role
	}
	if roleOf(meet) != "host" || roleOf(b.LocationValue) != "" {
		t.Errorf("roles: host link %q, attendee link %q", roleOf(meet), roleOf(b.LocationValue))
	}
	var stored, room string
	if err := h.db.QueryRow(`SELECT location_value, livekit_room FROM bookings WHERE id = 'b1'`).Scan(&stored, &room); err != nil {
		t.Fatal(err)
	}
	if stored != b.LocationValue || room != "booking-b1" {
		t.Errorf("stored location %q room %q", stored, room)
	}

	for _, c := range []struct{ loc, value, want string }{
		{"phone", "tel:+15555550100", "tel:+15555550100"},
		// No calendar to generate a Meet link and no Zoom client: the manual link stands.
		{"google_meet", "https://meet.google.com/abc-defg-hij", "https://meet.google.com/abc-defg-hij"},
		{"zoom", "https://example.zoom.us/j/123", "https://example.zoom.us/j/123"},
		{"in_person", "12 Main St", ""},
	} {
		if meet, auto, hostURL, _, _ := mint(c.loc, c.value); meet != c.want || auto || hostURL != "" {
			t.Errorf("%s: meet %q auto %v host %q, want %q", c.loc, meet, auto, hostURL, c.want)
		}
	}

	// LiveKit turned off after the event type was made: the booking stands, with no link.
	h.SetLiveKit(nil)
	if meet, _, hostURL, b, _ := mint("livekit", ""); meet != "" || hostURL != "" || b.LocationValue != "" {
		t.Errorf("livekit off: meet %q host %q location %q", meet, hostURL, b.LocationValue)
	}
}
