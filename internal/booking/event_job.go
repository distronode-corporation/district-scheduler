package booking

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/calnode/calnode/internal/uid"
)

// EventDeleteJob is the worker job that deletes one calendar event no booking points at: that of
// the host a booking was reassigned from, or one that could not be saved.
const EventDeleteJob = "calendar.delete"

// eventDeleteMaxAttempts bounds the retries: with the worker's backoff ten attempts cover
// about 45 minutes, as for a refund. A job that runs out is failed, with the last error, and
// is purged after 30 days like any other.
const eventDeleteMaxAttempts = 10

// EventRef names a calendar event completely. It is the payload of an EventDeleteJob,
// because nothing else remembers the event.
type EventRef struct {
	BookingID  string `json:"booking_id"`
	UserID     string `json:"user_id"` // whose calendar it is on
	EventID    string `json:"event_id"`
	CalendarID string `json:"calendar_id"`
	Provider   string `json:"provider"`
}

// QueueEventDeletion queues the deletion of a calendar event. It runs a minute out, so that it
// does not race the attempt made at once.
func QueueEventDeletion(ctx context.Context, ex execer, e EventRef) error {
	payload, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("booking: queue event deletion: %w", err)
	}
	if _, err := ex.ExecContext(ctx, `
		INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
		VALUES (?, ?, ?, ?, 'pending', 0, ?)
		ON CONFLICT DO NOTHING`,
		uid.New(), EventDeleteJob, string(payload), time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
		eventDeleteMaxAttempts); err != nil {
		return fmt.Errorf("booking: queue event deletion: %w", err)
	}
	return nil
}

// EventDeleted removes the queued deletion of an event that is gone already.
func EventDeleted(ctx context.Context, ex execer, e EventRef) error {
	payload, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("booking: drop event deletion: %w", err)
	}
	if _, err := ex.ExecContext(ctx,
		`DELETE FROM jobs WHERE type = ? AND payload = ? AND status = 'pending'`, EventDeleteJob, string(payload)); err != nil {
		return fmt.Errorf("booking: drop event deletion: %w", err)
	}
	return nil
}
