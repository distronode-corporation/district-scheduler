package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/calnode/calnode/internal/handler"
)

func listOverrides(t *testing.T, h *handler.Handler, apiKey string) []map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.RequireAuth(h.ListAvailabilityOverrides)(rec, authReq(http.MethodGet, "/v1/availability-overrides", "", apiKey))
	body := mustJSON(t, rec, http.StatusOK, "list overrides")
	raw, _ := body["items"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		out = append(out, it.(map[string]any))
	}
	return out
}

func patchOverride(t *testing.T, h *handler.Handler, apiKey, id, body string) (int, map[string]any) {
	t.Helper()
	req := authReq(http.MethodPatch, "/v1/availability-overrides/"+id, body, apiKey)
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	h.RequireAuth(h.UpdateAvailabilityOverride)(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		out = mustJSON(t, rec, rec.Code, "patch override")
	}
	return rec.Code, out
}

func deleteGroup(t *testing.T, h *handler.Handler, apiKey, groupID string) int {
	t.Helper()
	req := authReq(http.MethodDelete, "/v1/availability-overrides/group/"+groupID, "", apiKey)
	req.SetPathValue("groupId", groupID)
	rec := httptest.NewRecorder()
	h.RequireAuth(h.DeleteAvailabilityOverrideGroup)(rec, req)
	return rec.Code
}

// TestOverrideRange_outOfOfficeSpanIsOneGroup: a multi-day out-of-office is stored as
// one blocked row per date sharing a group id, replaces whatever was on those dates,
// lists as that group, and is removed by the group in one call.
func TestOverrideRange_outOfOfficeSpanIsOneGroup(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	start, _ := time.Parse("2006-01-02", nextMonday())
	day := func(n int) string { return start.AddDate(0, 0, n).Format("2006-01-02") }

	// Custom hours inside the span, and a block outside it that must survive.
	if code, out := createOverride(t, h, apiKey, `{"date":"`+day(1)+`","reason":"custom_hours","start_time":"09:00","end_time":"12:00"}`); code != http.StatusCreated {
		t.Fatalf("custom hours: %d %v", code, out)
	}
	if code, out := createOverride(t, h, apiKey, `{"date":"`+day(10)+`","reason":"day_off"}`); code != http.StatusCreated {
		t.Fatalf("day off: %d %v", code, out)
	}

	code, out := createOverride(t, h, apiKey, `{"date":"`+day(0)+`","end_date":"`+day(4)+`","reason":"out_of_office"}`)
	if code != http.StatusCreated {
		t.Fatalf("range: %d %v", code, out)
	}
	groupID, _ := out["group_id"].(string)
	if groupID == "" || out["days"] != 5.0 || out["start"] != day(0) || out["end"] != day(4) || out["reason"] != "out_of_office" {
		t.Errorf("range response = %v", out)
	}

	items := listOverrides(t, h, apiKey)
	inGroup := 0
	for _, it := range items {
		if it["group_id"] == groupID {
			inGroup++
			if it["is_available"] != false || it["reason"] != "out_of_office" {
				t.Errorf("a row in the span is not a block: %v", it)
			}
		}
		if it["date"] == day(1) && it["is_available"] == true {
			t.Errorf("custom hours inside the span survived the block: %v", it)
		}
	}
	if inGroup != 5 || len(items) != 6 {
		t.Errorf("%d rows in the group and %d in all; want 5 and 6: %v", inGroup, len(items), items)
	}

	if code := deleteGroup(t, h, apiKey, groupID); code != http.StatusNoContent {
		t.Fatalf("delete group: %d", code)
	}
	if items := listOverrides(t, h, apiKey); len(items) != 1 || items[0]["date"] != day(10) {
		t.Errorf("after deleting the group: %v", items)
	}
	if code := deleteGroup(t, h, apiKey, groupID); code != http.StatusNotFound {
		t.Errorf("deleting the group again: %d, want 404", code)
	}
}

func TestOverrideCreate_refusals(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	d := nextMonday()
	start, _ := time.Parse("2006-01-02", d)
	for _, tc := range []struct{ body, want string }{
		{`{"date":`, "invalid JSON"},
		{`{"reason":"day_off"}`, "date is required"},
		{`{"date":"` + d + `","reason":"vacation"}`, "reason must be"},
		{`{"date":"` + d + `","end_date":"` + d + `","reason":"custom_hours","start_time":"09:00","end_time":"10:00"}`, "only for 'day_off' or 'out_of_office'"},
		{`{"date":"` + d + `","end_date":"next week","reason":"day_off"}`, "end_date must be YYYY-MM-DD"},
		{`{"date":"` + d + `","end_date":"` + start.AddDate(0, 0, -1).Format("2006-01-02") + `","reason":"day_off"}`, "on or after date"},
		{`{"date":"` + d + `","end_date":"` + start.AddDate(1, 1, 0).Format("2006-01-02") + `","reason":"day_off"}`, "too long"},
	} {
		code, out := createOverride(t, h, apiKey, tc.body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (%v)", tc.body, code, out)
			continue
		}
		if msg, _ := out["error"].(string); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: error %q does not mention %q", tc.body, msg, tc.want)
		}
	}
	if items := listOverrides(t, h, apiKey); len(items) != 0 {
		t.Errorf("refused creates left rows: %v", items)
	}
}

// TestOverrideCreate_legacyIsAvailable: callers older than the reason field send only
// is_available, which must still mean the same thing.
func TestOverrideCreate_legacyIsAvailable(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	start, _ := time.Parse("2006-01-02", nextMonday())
	code, out := createOverride(t, h, apiKey, `{"date":"`+start.Format("2006-01-02")+`","is_available":true,"start_time":"10:00","end_time":"11:00"}`)
	if code != http.StatusCreated || out["reason"] != "custom_hours" || out["is_available"] != true {
		t.Errorf("is_available true: %d %v", code, out)
	}
	code, out = createOverride(t, h, apiKey, `{"date":"`+start.AddDate(0, 0, 1).Format("2006-01-02")+`","is_available":false}`)
	if code != http.StatusCreated || out["reason"] != "day_off" || out["is_available"] != false {
		t.Errorf("is_available false: %d %v", code, out)
	}
}

func TestOverrideUpdate_validationAndLegacyFlag(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	d := nextMonday()
	code, out := createOverride(t, h, apiKey, `{"date":"`+d+`","reason":"custom_hours","start_time":"09:00","end_time":"12:00"}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	id := out["id"].(string)

	for _, tc := range []struct{ body, want string }{
		{`{"reason":`, "invalid JSON"},
		{`{"reason":"sabbatical"}`, "reason must be"},
		{`{"start_time":"9am"}`, "start_time must be HH:MM"},
		{`{"end_time":"25:61x"}`, "end_time must be HH:MM"},
		{`{"start_time":"13:00"}`, "start_time must be before end_time"},
	} {
		code, out := patchOverride(t, h, apiKey, id, tc.body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (%v)", tc.body, code, out)
			continue
		}
		if msg, _ := out["error"].(string); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: error %q does not mention %q", tc.body, msg, tc.want)
		}
	}
	if code, _ := patchOverride(t, h, apiKey, "no-such-id", `{"reason":"day_off"}`); code != http.StatusNotFound {
		t.Errorf("unknown id: %d, want 404", code)
	}

	// Legacy is_available:false turns custom hours into a day off and drops the hours.
	code, out = patchOverride(t, h, apiKey, id, `{"is_available":false}`)
	if code != http.StatusOK || out["reason"] != "day_off" || out["is_available"] != false || out["start_time"] != nil {
		t.Errorf("is_available false: %d %v", code, out)
	}
	// And is_available:true back to custom hours needs the hours again.
	code, out = patchOverride(t, h, apiKey, id, `{"is_available":true}`)
	if code != http.StatusBadRequest {
		t.Errorf("custom hours with no times: %d %v", code, out)
	}
	code, out = patchOverride(t, h, apiKey, id, `{"is_available":true,"start_time":"14:00","end_time":"15:30"}`)
	if code != http.StatusOK || out["reason"] != "custom_hours" || out["start_time"] != "14:00" || out["end_time"] != "15:30" {
		t.Errorf("is_available true with times: %d %v", code, out)
	}

	// Two custom blocks on one date cannot be edited into exact duplicates.
	code, out = createOverride(t, h, apiKey, `{"date":"`+d+`","reason":"custom_hours","start_time":"16:00","end_time":"17:00"}`)
	if code != http.StatusCreated {
		t.Fatalf("second block: %d %v", code, out)
	}
	if code, out := patchOverride(t, h, apiKey, out["id"].(string), `{"start_time":"14:00","end_time":"15:30"}`); code != http.StatusConflict {
		t.Errorf("editing into a duplicate: %d %v", code, out)
	}
}
