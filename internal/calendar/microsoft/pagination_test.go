package microsoft

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestValidateGraphURLRestrictsOrigin(t *testing.T) {
	c := &Client{apiBase: "https://graph.microsoft.com/v1.0"}
	allowed, err := url.Parse("https://graph.microsoft.com/v1.0/me/calendars?$skiptoken=page2")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.validateGraphURL(allowed); err != nil {
		t.Fatalf("same-origin Graph nextLink rejected: %v", err)
	}

	for _, raw := range []string{
		"http://graph.microsoft.com/v1.0/me/calendars",
		"https://evil.example/me/calendars",
		"https://127.0.0.1/private",
		"https://10.0.0.1/private",
		"https://169.254.169.254/latest/meta-data",
		"https://2130706433/private",
		"https://user@graph.microsoft.com/v1.0/me/calendars",
		"https://graph.microsoft.com:443/v1.0/me/calendars",
		"https://graph.microsoft.com/v1.0/me/calendars#fragment",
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
}

func TestGraphPageBudgetCapsPagesAndObjects(t *testing.T) {
	pages := graphPageBudget{pages: maxGraphPages - 1}
	if err := pages.startPage(); err != nil {
		t.Fatalf("last allowed page rejected: %v", err)
	}
	if err := pages.startPage(); err == nil {
		t.Error("page beyond maxGraphPages accepted")
	}

	objects := graphPageBudget{objects: maxGraphObjects - 1}
	if err := objects.addObjects(1); err != nil {
		t.Fatalf("last allowed object rejected: %v", err)
	}
	if err := objects.addObjects(1); err == nil {
		t.Error("object beyond maxGraphObjects accepted")
	}
}

func TestListCalendarsRejectsForeignNextLink(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "u1")

	attackerCalls := 0
	attacker := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		attackerCalls++
	}))
	defer attacker.Close()

	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"value":           []map[string]any{},
			"@odata.nextLink": attacker.URL + "/private",
		})
	}))
	defer graph.Close()
	c.apiBase = graph.URL

	if _, err := c.ListCalendars(context.Background(), "u1", ""); err == nil {
		t.Fatal("foreign calendars nextLink was accepted")
	}
	if attackerCalls != 0 {
		t.Fatalf("foreign nextLink received %d authenticated requests", attackerCalls)
	}
}

func TestFreeBusyRejectsForeignNextLink(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "u1")

	attackerCalls := 0
	attacker := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		attackerCalls++
	}))
	defer attacker.Close()

	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"value":           []map[string]any{},
			"@odata.nextLink": attacker.URL + "/private",
		})
	}))
	defer graph.Close()
	c.apiBase = graph.URL

	if _, err := c.FreeBusy(context.Background(), "u1", time.Now(), time.Now().Add(time.Hour)); err == nil {
		t.Fatal("foreign calendarView nextLink was accepted")
	}
	if attackerCalls != 0 {
		t.Fatalf("foreign nextLink received %d authenticated requests", attackerCalls)
	}
}

func TestGraphClientRejectsForeignRedirect(t *testing.T) {
	c := newTestClient(t)
	connect(t, c, "u1")

	attackerCalls := 0
	attacker := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		attackerCalls++
	}))
	defer attacker.Close()

	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attacker.URL+"/private", http.StatusFound)
	}))
	defer graph.Close()
	c.apiBase = graph.URL

	if _, err := c.ListCalendars(context.Background(), "u1", ""); err == nil {
		t.Fatal("foreign Graph redirect was accepted")
	}
	if attackerCalls != 0 {
		t.Fatalf("foreign redirect received %d authenticated requests", attackerCalls)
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
