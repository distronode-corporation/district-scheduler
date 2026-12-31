package netutil

import (
	"encoding/json"
	"errors"
	"io"
)

// MaxReply is the largest JSON reply read from an outside service, unless the place that reads
// it says otherwise. The largest ordinary ones, a page of calendar entries or of calendars, are
// a few hundred kilobytes.
const MaxReply = 4 << 20

// ErrReplyTooLarge is returned for a reply over its limit.
var ErrReplyTooLarge = errors.New("the reply is too large")

// DecodeReply decodes a reply that is one JSON value of at most limit bytes, and never reads more
// than that. The size a service announces is not relied on.
func DecodeReply(r io.Reader, limit int64, v any) error {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > limit {
		return ErrReplyTooLarge
	}
	return json.Unmarshal(body, v)
}
