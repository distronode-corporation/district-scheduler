package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/textproto"
)

// FailureKind names why Send failed, for a log line. It is always one of the texts below: the error
// itself can repeat a recipient's address, or whatever a mail server answered.
func FailureKind(err error) string {
	var (
		cert    *tls.CertificateVerificationError
		answer  *textproto.Error
		timeout net.Error
	)
	switch {
	case errors.Is(err, ErrInvalidRecipient):
		return "invalid recipient address"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &cert):
		return "certificate not accepted"
	case errors.Is(err, ErrUnreachable):
		return "server unreachable"
	case errors.Is(err, ErrAuthFailed):
		return "sign-in to the mail server failed"
	case errors.Is(err, ErrEmailRejected):
		return "refused"
	case errors.Is(err, ErrEmailDeferred):
		return "refused for now"
	case errors.As(err, &answer):
		if answer.Code >= 400 && answer.Code < 500 {
			return "refused for now"
		}
		return "refused"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "timed out"
	default:
		return "other"
	}
}
