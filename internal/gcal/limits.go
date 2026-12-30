package gcal

const (
	maxGoogleCalendarListResponseBytes int64 = 2 << 20
	maxGoogleFreeBusyResponseBytes     int64 = 8 << 20
	maxGoogleEventResponseBytes        int64 = 1 << 20
	maxGoogleAccountResponseBytes      int64 = 64 << 10

	maxGoogleCalendarPages         = 100
	maxGoogleCalendarsPerPage      = 250
	maxGoogleCalendarMetadataBytes = 8 << 20
	maxGooglePageTokenBytes        = 16 << 10
	maxGoogleFreeBusyCalendars     = 1024
	maxGoogleFreeBusyIntervals     = 100000
	maxGoogleFreeBusyErrors        = 1024
	maxGoogleConferenceEndpoints   = 64
)
