package handler

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestHostCancelReason(t *testing.T) {
	miri := AuthUser{Name: "Miri", Email: "miri@example.com"}
	for _, c := range []struct {
		name  string
		user  AuthUser
		typed string
		want  string
	}{
		{"no reason", miri, " \n ", "Cancelled by Miri"},
		{"a reason", miri, "  I am ill ", "Cancelled by Miri: I am ill"},
		{"the text older clients sent", miri, "Cancelled by admin", "Cancelled by Miri"},
		{"no name", AuthUser{Name: " ", Email: "miri@example.com"}, "ill", "Cancelled by miri@example.com: ill"},
		{"nobody known", AuthUser{}, "ill", "Cancelled by host: ill"},
		{"lines cannot be added to the email", miri, "ill\r\nEnd:\ttomorrow\u2028now", "Cancelled by Miri: ill End: tomorrow now"},
		{"control characters and direction marks", miri, "a\x00b\x1b[1m\u202ecod.exe\u2066", "Cancelled by Miri: ab[1mcod.exe"},
		{"markup is kept as text", miri, "<b>x</b>", "Cancelled by Miri: <b>x</b>"},
	} {
		if got := hostCancelReason(c.user, c.typed); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}

	full := strings.Repeat("é", maxCancelReasonLen)
	if got := cleanCancelReason(full); got != full {
		t.Errorf("a reason of the longest length was changed to %d characters", utf8.RuneCountInString(got))
	}
	if got := cleanCancelReason(full + "é"); utf8.RuneCountInString(got) != maxCancelReasonLen || !strings.HasSuffix(got, "é…") {
		t.Errorf("a longer reason became %d characters ending in %q", utf8.RuneCountInString(got), got[len(got)-5:])
	}
}

// TestCancelBooking_reasonIsEscapedInTheEmail: the typed reason reaches the booker as text.
func TestCancelBooking_reasonIsEscapedInTheEmail(t *testing.T) {
	f := newHostMailFixture(t)
	if err := f.h.bookingSvc.CancelByID(t.Context(), f.b.ID, hostCancelReason(AuthUser{Name: "Miri"}, `ill <img src=x>`)); err != nil {
		t.Fatal(err)
	}
	b, err := f.h.bookingSvc.Get(t.Context(), f.b.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.h.cancelSideEffects(*b)
	msg := f.cap.find(bookerEmail)
	if msg == nil {
		t.Fatal("no cancellation email to the booker")
	}
	if !strings.Contains(msg.Text, "Cancelled by Miri: ill <img src=x>") {
		t.Errorf("text part lacks the reason:\n%s", msg.Text)
	}
	if strings.Contains(msg.HTML, "<img src=x") || !strings.Contains(msg.HTML, "Cancelled by Miri: ill &lt;img src=x&gt;") {
		t.Errorf("html part does not carry the reason as text:\n%s", msg.HTML)
	}
}
