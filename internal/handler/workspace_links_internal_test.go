package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/mailer"
)

// The pages behind these links are found by the host of the request, so with several workspaces
// each link has to name its workspace's own host. With one, all of them are on BASE_URL.
func TestWorkspaceLinks_nameTheHostThatServesThem(t *testing.T) {
	const identity, own = "https://scheduler.example.com", "https://acme.example.com"
	for _, tc := range []struct {
		name string
		ws   *Workspace
		want string
	}{
		{"one workspace", nil, identity},
		{"several", &Workspace{ID: "default", PublicHost: "acme.example.com"}, own},
	} {
		h, lk, _ := newRoomFixture(t)
		mail := &captureMailer{}
		h.multiTenant, h.ws = tc.ws != nil, tc.ws
		h.SetMailer(mail, identity)
		h.SetLiveKit(lk)
		ctx := context.Background()
		mustExec(t, h.db, `INSERT INTO users (id, email, name, iana_timezone) VALUES ('u-link', 'link@example.com', 'L', 'UTC')`)
		is := func(what, got, path string) {
			t.Helper()
			if !strings.Contains(got, tc.want+path) {
				t.Errorf("%s, %s: %q; want an address that starts with %s", tc.name, what, got, tc.want+path)
			}
		}

		end := time.Now().Add(25 * time.Hour)
		b := booking.Booking{ID: "b1", StartAt: end.Add(-30 * time.Minute), EndAt: end}
		data := mailer.BookingData{}
		hostLink, _, _ := h.mintMeetingLink(&b, bookingConfirmationInput{LocationType: "livekit"}, &data, nil)
		is("room link of the host", hostLink, "/room/booking-b1?t=")
		is("room link of the guest", b.LocationValue, "/room/booking-b1?t=")
		b.LocationValue = ""
		h.remintLiveKitLinks(ctx, &b)
		is("room link after a move", b.LocationValue, "/room/booking-b1?t=")

		_, invite, _, _, err := h.issueInvite(ctx, "new@example.com", "Ada", "u-link")
		if err != nil {
			t.Fatal(err)
		}
		is("invitation", invite, "/admin/invite/")
		h.sendMagicLink(ctx, "u-link", "magic@example.com")
		is("sign-in link", mail.find("magic@example.com").Text, "/v1/auth/magic-link/verify?token=")
		h.sendPasswordReset(ctx, "u-link", "reset@example.com")
		is("password link", mail.find("reset@example.com").Text, "/admin/reset-password?token=")
	}
}

// A payment confirms the booking from Stripe's webhook, which comes to the identity host. The
// email it sends still links to the workspace's own.
func TestPaidBooking_emailLinksGoToTheWorkspacesHost(t *testing.T) {
	p := newRefundPlatform(t)
	mail := &captureMailer{}
	p.h.SetEnvMailer(mail)
	p.heldBooking(t, "b-pay", "confirmed", time.Minute)
	p.exec(t, `UPDATE bookings SET start_at = '2098-12-31T23:30:00Z' WHERE id = 'b-pay'`)
	p.exec(t, `INSERT INTO booking_attendees (id, workspace_id, booking_id, name, email, iana_timezone, is_organizer)
		VALUES ('a-pay', 'acme', 'b-pay', 'Guest', 'guest@example.com', 'UTC', 1)`)
	if code := deliverPaid(t, p.h.workspaceForJob("acme")); code != http.StatusOK {
		t.Fatalf("payment webhook = %d; want 200", code)
	}
	var got *mailer.Message
	for deadline := time.Now().Add(10 * time.Second); got == nil && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got = mail.find("guest@example.com") // sent after the webhook is answered
	}
	if got == nil {
		t.Fatalf("no confirmation email; sent to %v", mail.recipients())
	}
	if !strings.Contains(got.Text, "https://acme.example/manage/") {
		t.Errorf("the email does not link to the workspace's host:\n%s", got.Text)
	}
}
