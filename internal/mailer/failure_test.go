package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"testing"
)

// TestFailureKind: each kind is told apart, and none repeats the error.
func TestFailureKind(t *testing.T) {
	for want, errs := range map[string][]error{
		"invalid recipient address":         {fmt.Errorf("%w: recipient 0", ErrInvalidRecipient)},
		"canceled":                          {fmt.Errorf("mailer: dial: %w: %w", ErrUnreachable, context.Canceled)},
		"certificate not accepted":          {fmt.Errorf("mailer: starttls: %w", &tls.CertificateVerificationError{Err: errors.New("x")})},
		"server unreachable":                {fmt.Errorf("mailer: dial: %w: %w", ErrUnreachable, os.ErrDeadlineExceeded)},
		"sign-in to the mail server failed": {ErrAuthFailed},
		"refused": {
			fmt.Errorf("mailer: RCPT TO a@example.com: %w", &textproto.Error{Code: 550, Msg: "no"}),
			fmt.Errorf("mailer: resend api 422: %w: no", ErrEmailRejected),
		},
		"refused for now": {
			fmt.Errorf("mailer: RCPT TO a@example.com: %w", &textproto.Error{Code: 451, Msg: "later"}),
			fmt.Errorf("mailer: resend api 503: %w: later", ErrEmailDeferred),
		},
		"timed out": {
			fmt.Errorf("mailer: DATA: %w", &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}),
			fmt.Errorf("mailer: DATA: %w", context.DeadlineExceeded),
		},
		"other": {errors.New("a@example.com")},
	} {
		for _, err := range errs {
			if got := FailureKind(err); got != want {
				t.Errorf("%v: %q, want %q", err, got, want)
			}
		}
	}
}

// TestResend_Send_failureKind: the kind follows the provider's status.
func TestResend_Send_failureKind(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusTooManyRequests:     "refused for now",
		http.StatusServiceUnavailable:  "refused for now",
		http.StatusUnprocessableEntity: "refused",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		was := resendEndpoint
		resendEndpoint = srv.URL
		err := NewResend("k", "a@example.com", "").Send(t.Context(), Message{To: []string{"b@example.com"}})
		resendEndpoint = was
		srv.Close()
		if got := FailureKind(err); got != want {
			t.Errorf("%d: %q, want %q (%v)", status, got, want, err)
		}
	}
}
