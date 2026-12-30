package netutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ErrResponseTooLarge is returned when a remote response crosses the caller's
// operation-specific byte limit.
var ErrResponseTooLarge = errors.New("remote response exceeds byte limit")

// ErrTooManyJSONItems is returned when a provider-controlled JSON collection crosses
// the caller's object-count limit.
var ErrTooManyJSONItems = errors.New("remote response contains too many JSON items")

// DecodeJSONResponse decodes one JSON value while allowing the decoder to consume at
// most maxBytes. The extra byte distinguishes an exactly-at-limit response from an
// oversized one without ever buffering the complete remote body.
func DecodeJSONResponse(r io.Reader, maxBytes int64, dst any) error {
	if maxBytes <= 0 {
		return fmt.Errorf("netutil: response byte limit must be positive")
	}
	limited := &io.LimitedReader{R: r, N: maxBytes + 1}
	err := json.NewDecoder(limited).Decode(dst)
	if limited.N == 0 {
		return ErrResponseTooLarge
	}
	return err
}

// DecodeJSONArray decodes an array incrementally and rejects the first item beyond
// maxItems, avoiding the allocation amplification of decoding an attacker-sized array
// into a slice before checking its length.
func DecodeJSONArray[T any](data []byte, maxItems int) ([]T, error) {
	if maxItems <= 0 {
		return nil, fmt.Errorf("netutil: JSON array item limit must be positive")
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok != json.Delim('[') {
		return nil, fmt.Errorf("netutil: expected JSON array")
	}
	capacity := maxItems
	if capacity > 16 {
		capacity = 16
	}
	items := make([]T, 0, capacity)
	for dec.More() {
		if len(items) >= maxItems {
			return nil, fmt.Errorf("%w: maximum %d", ErrTooManyJSONItems, maxItems)
		}
		var item T
		if err := dec.Decode(&item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return items, nil
}

// DecodeJSONObject decodes an object incrementally and rejects the first member beyond
// maxItems before retaining its key or value.
func DecodeJSONObject[T any](data []byte, maxItems int) (map[string]T, error) {
	if maxItems <= 0 {
		return nil, fmt.Errorf("netutil: JSON object item limit must be positive")
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok != json.Delim('{') {
		return nil, fmt.Errorf("netutil: expected JSON object")
	}
	capacity := maxItems
	if capacity > 16 {
		capacity = 16
	}
	items := make(map[string]T, capacity)
	members := 0
	for dec.More() {
		if members >= maxItems {
			return nil, fmt.Errorf("%w: maximum %d", ErrTooManyJSONItems, maxItems)
		}
		var key string
		if err := dec.Decode(&key); err != nil {
			return nil, err
		}
		var item T
		if err := dec.Decode(&item); err != nil {
			return nil, err
		}
		items[key] = item
		members++
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return items, nil
}
