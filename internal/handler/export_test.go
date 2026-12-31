package handler

import "time"

// SetCalendarCheckTimeout overrides the booking-time free/busy deadline for a test and
// returns the restore func.
func SetCalendarCheckTimeout(d time.Duration) (restore func()) {
	orig := calendarCheckTimeout
	calendarCheckTimeout = d
	return func() { calendarCheckTimeout = orig }
}

// UseRealBookingClock puts validateBookingTime back on the wall clock for a test (TestMain
// pins it) and returns the restore func. A test needs it when it relies on the booking
// service, which always reads the wall clock, counting a booking as not yet ended.
func UseRealBookingClock() (restore func()) { return setBookingClock(time.Now) }

// SetBookingClock pins the clock of the same checks to at.
func SetBookingClock(at time.Time) (restore func()) {
	return setBookingClock(func() time.Time { return at })
}

func setBookingClock(now func() time.Time) (restore func()) {
	orig := bookingNow
	bookingNow = now
	return func() { bookingNow = orig }
}
