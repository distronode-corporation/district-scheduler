package handler

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/calnode/calnode/internal/booking"
)

// maxCancelReasonLen bounds a typed cancellation reason, in characters.
const maxCancelReasonLen = 1000

// cleanCancelReason makes a typed reason safe to store and to send on. It becomes one line,
// so that it cannot add lines of its own to the plain-text email, without control characters
// or marks that change the reading direction, and at most maxCancelReasonLen characters.
// Escaping is up to whoever shows it.
func cleanCancelReason(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > maxCancelReasonLen {
		s = strings.TrimSpace(string([]rune(s)[:maxCancelReasonLen-1])) + "…"
	}
	return s
}

// hostCancelReason names who cancelled, followed by the reason they typed, if any. The name
// always comes from the session. "cancelled by admin" is what older clients sent for every
// caller (#90), so it is not a reason.
func hostCancelReason(user AuthUser, typed string) string {
	who := "Cancelled by host"
	if strings.TrimSpace(user.Name) != "" {
		who = "Cancelled by " + user.Name
	} else if strings.TrimSpace(user.Email) != "" {
		who = "Cancelled by " + user.Email
	}
	reason := cleanCancelReason(typed)
	if reason == "" || strings.EqualFold(reason, "cancelled by admin") {
		return who
	}
	return who + ": " + reason
}

// willEmailAttendee reports whether the booker gets an email about a change to a booking of
// hostID, its primary host: mail is set up and the host has not turned that kind off. The
// pages say that an email was sent only when this is true.
func (h *Handler) willEmailAttendee(ctx context.Context, bookingID, hostID string, kind func(hostPrefs) bool) *bool {
	yes := h.isEmailEnabled() && kind(h.hostPrefsOrDefault(ctx, bookingID, hostID))
	return &yes
}

// willEmailAboutMove is willEmailAttendee for a reschedule. A checkout nobody has paid for yet
// moves without a word (rescheduleSideEffects).
func (h *Handler) willEmailAboutMove(ctx context.Context, b *booking.Booking) *bool {
	if b.PaymentStatus == "pending" {
		no := false
		return &no
	}
	return h.willEmailAttendee(ctx, b.ID, b.HostID, reschedulePref)
}

func confirmationPref(p hostPrefs) bool { return p.NotifyConfirmation }
func cancellationPref(p hostPrefs) bool { return p.NotifyCancellation }
func reschedulePref(p hostPrefs) bool   { return p.NotifyReschedule }

// cancelNoticePref is for the manage page's question, which promises an email to the booker
// and to the host in one sentence: it holds only when both are sent.
func cancelNoticePref(p hostPrefs) bool { return p.NotifyCancellation && p.NotifyHostCancel }
