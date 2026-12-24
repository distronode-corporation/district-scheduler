package worker

import (
	"testing"
	"time"
)

// SetReminderNow fixes the time a reminder is compared with, for one test.
func SetReminderNow(t *testing.T, now time.Time) {
	old := reminderNow
	reminderNow = func() time.Time { return now }
	t.Cleanup(func() { reminderNow = old })
}
