package microsoft

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"
)

func TestValidateGraphURLRestrictsOrigin(t *testing.T) {
	c := &Client{apiBase: "https://graph.microsoft.com/v1.0"}
	for _, raw := range []string{
		"https://graph.microsoft.com/v1.0/me/calendars?$skiptoken=page2",
		"https://graph.microsoft.com:443/v1.0/me/calendars?$skiptoken=page2",
	} {
		target, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.validateGraphURL(target); err != nil {
			t.Errorf("validateGraphURL(%q) = %v; want it accepted", raw, err)
		}
	}

	for _, raw := range []string{
		"http://graph.microsoft.com/v1.0/me/calendars",
		"https://other.example.test/v1.0/me/calendars",
		"https://graph.microsoft.com:8443/v1.0/me/calendars",
		"https://graph.microsoft.com@other.example.test/v1.0/me/calendars",
		"/v1.0/me/calendars?$skiptoken=page2",
	} {
		target, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse test URL %q: %v", raw, err)
		}
		if err := c.validateGraphURL(target); err == nil {
			t.Errorf("validateGraphURL accepted %q", raw)
		}
	}

	broken := &Client{apiBase: "https://graph.example.test/%zz"}
	if err := broken.validateGraphURL(&url.URL{}); err == nil {
		t.Error("validateGraphURL accepted an address against a base that does not parse")
	}
}

func TestListCalendarsRejectsForeignNextLink(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "u1")

	otherCalls := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		otherCalls++
	}))
	defer other.Close()

	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"value":           []map[string]any{},
			"@odata.nextLink": other.URL + "/private",
		})
	}))
	defer graph.Close()
	c.apiBase = graph.URL

	if _, err := c.ListCalendars(context.Background(), "u1", ""); err == nil {
		t.Fatal("foreign calendars nextLink was accepted")
	}
	if otherCalls != 0 {
		t.Fatalf("foreign nextLink received %d requests", otherCalls)
	}
}

func TestFreeBusyRejectsForeignNextLink(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "u1")

	otherCalls := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		otherCalls++
	}))
	defer other.Close()

	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"value":           []map[string]any{},
			"@odata.nextLink": other.URL + "/private",
		})
	}))
	defer graph.Close()
	c.apiBase = graph.URL

	if _, err := c.FreeBusy(context.Background(), "u1", time.Now(), time.Now().Add(time.Hour)); err == nil {
		t.Fatal("foreign calendarView nextLink was accepted")
	}
	if otherCalls != 0 {
		t.Fatalf("foreign nextLink received %d requests", otherCalls)
	}
}

func TestGraphClientRejectsForeignRedirect(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "u1")

	otherCalls := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		otherCalls++
	}))
	defer other.Close()

	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/private", http.StatusFound)
	}))
	defer graph.Close()
	c.apiBase = graph.URL

	if _, err := c.ListCalendars(context.Background(), "u1", ""); err == nil {
		t.Fatal("foreign Graph redirect was accepted")
	}
	if otherCalls != 0 {
		t.Fatalf("foreign redirect received %d requests", otherCalls)
	}
}

func TestFreeBusyFollowsSameOriginNextLink(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "u1")

	var graph *httptest.Server
	graph = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("$skiptoken")
		hour := 9
		next := ""
		if page == "" {
			next = graph.URL + "/me/calendarView?$skiptoken=page2"
		} else {
			hour = 10
		}
		start := time.Date(2026, 6, 22, hour, 0, 0, 0, time.UTC)
		value := []map[string]any{{
			"start": map[string]string{"dateTime": start.Format("2006-01-02T15:04:05.0000000"), "timeZone": "UTC"},
			"end":   map[string]string{"dateTime": start.Add(30 * time.Minute).Format("2006-01-02T15:04:05.0000000"), "timeZone": "UTC"},
		}}
		body := map[string]any{"value": value}
		if next != "" {
			body["@odata.nextLink"] = next
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer graph.Close()
	c.apiBase = graph.URL

	intervals, err := c.FreeBusy(context.Background(), "u1", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("FreeBusy: %v", err)
	}
	if len(intervals) != 2 {
		t.Fatalf("same-origin pagination returned %d intervals; want 2", len(intervals))
	}
}

func TestGraphRedirectPolicyAcceptsSameOriginAndCapsHops(t *testing.T) {
	c := &Client{apiBase: "https://graph.microsoft.com/v1.0"}
	req, err := http.NewRequest(http.MethodGet, "https://graph.microsoft.com/v1.0/me/calendars", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.checkGraphRedirect(req, []*http.Request{{}}); err != nil {
		t.Fatalf("same-origin Graph redirect rejected: %v", err)
	}
	if err := c.checkGraphRedirect(req, make([]*http.Request, 10)); err == nil {
		t.Fatal("redirect beyond the hop limit was accepted")
	}
}

// TestLists_thatDoNotEnd: a list that always names one more page, or that is far longer than a
// calendar, is an error. A part of it would offer times that are taken.
func TestLists_thatDoNotEnd(t *testing.T) {
	reads := map[string]func(*Client) (int, error){
		"calendars": func(c *Client) (int, error) {
			l, err := c.ListCalendars(context.Background(), "u1", "")
			return len(l), err
		},
		"busy times": func(c *Client) (int, error) {
			l, err := c.FreeBusy(context.Background(), "u1", time.Now(), time.Now().Add(time.Hour))
			return len(l), err
		},
	}
	for what, read := range reads {
		for _, l := range []struct {
			name           string
			entries, calls int
			more           bool
			ok             bool
		}{
			{"always one more page", 1, maxPages + 1, true, false},
			{"too many entries on one page", maxEntries + 1, 1, false, false},
			{"as many as there may be", maxEntries, 1, false, true},
		} {
			t.Run(what+", "+l.name, func(t *testing.T) {
				c := newTestClient(t)
				connect(t, c, "u1")
				calls := 0
				var graph *httptest.Server
				graph = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					entry := map[string]any{"id": "c", "start": map[string]string{"dateTime": "2026-06-22T09:00:00"}, "end": map[string]string{"dateTime": "2026-06-22T10:00:00"}}
					body := map[string]any{"value": slices.Repeat([]map[string]any{entry}, l.entries)}
					if l.more {
						body["@odata.nextLink"] = graph.URL + r.URL.Path
					}
					_ = json.NewEncoder(w).Encode(body)
				}))
				defer graph.Close()
				c.apiBase = graph.URL
				n, err := read(c)
				if (err == nil) != l.ok || (l.ok && n != l.entries) || (!l.ok && n != 0) {
					t.Errorf("%d read, %v; want ok %v", n, err, l.ok)
				}
				if calls != l.calls {
					t.Errorf("%d requests, want %d", calls, l.calls)
				}
			})
		}
	}
}
