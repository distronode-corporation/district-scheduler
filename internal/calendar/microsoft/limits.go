package microsoft

const (
	maxGraphCalendarListResponseBytes int64 = 2 << 20
	maxGraphCalendarViewResponseBytes int64 = 4 << 20
	maxGraphEventResponseBytes        int64 = 1 << 20

	maxGraphCalendarPages         = 100
	maxGraphCalendarsPerPage      = 100
	maxGraphCalendarMetadataBytes = 8 << 20
	maxGraphNextLinkBytes         = 16 << 10
	maxGraphCalendarViewPages     = 100
	maxGraphEventsPerPage         = 200
	maxGraphBusyIntervals         = 100000
)
