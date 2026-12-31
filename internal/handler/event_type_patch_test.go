package handler_test

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/handler"
	"github.com/calnode/calnode/internal/uid"
)

// getET reads an event type back through the API.
func getET(t *testing.T, h *handler.Handler, apiKey, slug string) map[string]any {
	t.Helper()
	req := authReq(http.MethodGet, "/v1/event-types/"+slug, "", apiKey)
	req.SetPathValue("slug", slug)
	rec := httptest.NewRecorder()
	h.RequireAuth(h.GetEventType)(rec, req)
	return mustJSON(t, rec, http.StatusOK, "get event type "+slug)
}

// TestPatchEventType_rejectsInvalidValuesAndWritesNothing feeds the editor's PATCH one
// bad field at a time. Each must be refused with a message naming the field, and none
// may reach the row: a patch is validated whole before anything is written, so a
// request with one bad field and several good ones changes nothing.
func TestPatchEventType_rejectsInvalidValuesAndWritesNothing(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	slug := "patch-me-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug+`","name":"Original","duration_minutes":30}`)
	before := getET(t, h, apiKey, slug)

	long := strings.Repeat("x", 2001)
	longSubj := strings.Repeat("s", 201)
	for _, tc := range []struct {
		body, want string
	}{
		{`{"name":"Renamed","duration_minutes":`, "invalid JSON"},
		{`{"name":"Renamed","reminders":[3]}`, "reminder hours_before must be one of"},
		{`{"name":"Renamed","reminders":[1,2,4,8,12,24]}`, "at most 5 reminders"},
		{`{"name":""}`, "name cannot be empty"},
		{`{"name":"Renamed","duration_minutes":0}`, "duration_minutes must be positive"},
		{`{"name":"Renamed","slot_interval_minutes":-15}`, "slot_interval_minutes must be positive"},
		{`{"name":"Renamed","buffer_before_minutes":-15}`, "buffer_before_minutes cannot be negative"},
		{`{"name":"Renamed","buffer_after_minutes":-1}`, "buffer_after_minutes cannot be negative"},
		{`{"name":"Renamed","routing_mode":"random"}`, "routing_mode must be"},
		{`{"name":"Renamed","rr_strategy":"loudest"}`, "rr_strategy must be"},
		{`{"name":"Renamed","max_active_bookings":-1}`, "max_active_bookings cannot be negative"},
		{`{"name":"Renamed","price_cents":-100}`, "price_cents cannot be negative"},
		// A price with no payment provider would be an event type nobody can book.
		{`{"name":"Renamed","price_cents":2500}`, "connect Stripe"},
		{`{"name":"Renamed","currency":"dollars"}`, "currency must be a 3-letter"},
		{`{"name":"Renamed","invite_delivery":"carrier-pigeon"}`, "invite_delivery must be"},
		{`{"name":"Renamed","msg_confirmation":"` + long + `"}`, "msg_confirmation exceeds"},
		{`{"name":"Renamed","msg_cancellation":"` + long + `"}`, "msg_cancellation exceeds"},
		{`{"name":"Renamed","msg_reschedule":"` + long + `"}`, "msg_reschedule exceeds"},
		{`{"name":"Renamed","msg_reminder":"` + long + `"}`, "msg_reminder exceeds"},
		{`{"name":"Renamed","msg_greeting":"` + long + `"}`, "msg_greeting exceeds"},
		{`{"name":"Renamed","subj_reminder":"` + longSubj + `"}`, "subj_reminder exceeds 200"},
		{`{"name":"Renamed","slug":"!!!"}`, "slug cannot be empty"},
		{`{"name":"Renamed","location_type":"phone","location_value":""}`, ""},
	} {
		code, out := patchET(t, h, apiKey, slug, tc.body)
		if code != http.StatusBadRequest {
			t.Errorf("PATCH %.60s: status %d, want 400 (%v)", tc.body, code, out)
			continue
		}
		if msg, _ := out["error"].(string); !strings.Contains(msg, tc.want) {
			t.Errorf("PATCH %.60s: error %q does not mention %q", tc.body, msg, tc.want)
		}
	}

	after := getET(t, h, apiKey, slug)
	for _, k := range []string{"name", "slug", "duration_minutes", "routing_mode", "location_type", "msg_confirmation", "reminders"} {
		if !reflect.DeepEqual(before[k], after[k]) {
			t.Errorf("%s changed from %v to %v although every patch was refused", k, before[k], after[k])
		}
	}
}

// TestPatchEventType_writesEveryEditableField sends the whole form, as the editor does,
// and reads every field back.
func TestPatchEventType_writesEveryEditableField(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	slug := "full-form-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug+`","name":"Original","duration_minutes":30}`)

	code, out := patchET(t, h, apiKey, slug, `{
		"name": "Consultation", "description": "Bring questions", "display_order": 3,
		"duration_minutes": 45, "slot_interval_minutes": 15,
		"routing_mode": "round_robin", "rr_strategy": "soonest",
		"buffer_before_minutes": 5, "buffer_after_minutes": 10,
		"min_notice_minutes": 120, "max_future_days": 30, "max_active_bookings": 2,
		"price_cents": 0, "currency": " EUR ",
		"is_active": false, "is_public": false, "allow_phone_call": true, "show_taken_slots": true,
		"invite_delivery": "calendar",
		"msg_confirmation": "See you soon", "msg_cancellation": "Sorry to miss you",
		"msg_reschedule": "New time noted", "msg_reminder": "Tomorrow!", "msg_greeting": "Hello",
		"subj_confirmation": "  Booked  ", "subj_cancellation": "Cancelled",
		"subj_reschedule": "Moved", "subj_reminder": "",
		"reminders": [24, 1]
	}`)
	if code != http.StatusOK {
		t.Fatalf("PATCH: status %d: %v", code, out)
	}
	want := map[string]any{
		"name": "Consultation", "description": "Bring questions",
		"duration_minutes": 45.0, "slot_interval_minutes": 15.0,
		"routing_mode": "round_robin", "rr_strategy": "soonest",
		"buffer_before_minutes": 5.0, "buffer_after_minutes": 10.0,
		"min_notice_minutes": 120.0, "max_future_days": 30.0, "max_active_bookings": 2.0,
		"currency": "eur", "is_active": false, "is_public": false,
		"allow_phone_call": true, "show_taken_slots": true,
		"msg_confirmation": "See you soon", "msg_cancellation": "Sorry to miss you",
		"msg_reschedule": "New time noted", "msg_reminder": "Tomorrow!", "msg_greeting": "Hello",
		// Subjects are trimmed, and an empty one means "use the default".
		"subj_confirmation": "Booked", "subj_cancellation": "Cancelled", "subj_reschedule": "Moved",
	}
	got := getET(t, h, apiKey, slug)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %#v, want %#v", k, got[k], v)
		}
	}
	if s, ok := got["subj_reminder"].(string); ok && s != "" {
		t.Errorf("subj_reminder = %q; an empty subject must clear it", s)
	}
	rem, _ := got["reminders"].([]any)
	if len(rem) != 2 || rem[0] != 24.0 || rem[1] != 1.0 {
		t.Errorf("reminders = %v, want [24 1]", got["reminders"])
	}

	// An empty list clears the reminders; leaving the key out keeps them.
	if code, out := patchET(t, h, apiKey, slug, `{"name":"Consultation"}`); code != http.StatusOK {
		t.Fatalf("PATCH without reminders: %d: %v", code, out)
	}
	if rem, _ := getET(t, h, apiKey, slug)["reminders"].([]any); len(rem) != 2 {
		t.Errorf("a patch that did not mention reminders changed them to %v", rem)
	}
	if code, out := patchET(t, h, apiKey, slug, `{"reminders":[]}`); code != http.StatusOK {
		t.Fatalf("PATCH reminders []: %d: %v", code, out)
	}
	if rem, _ := getET(t, h, apiKey, slug)["reminders"].([]any); len(rem) != 0 {
		t.Errorf("reminders [] left %v", rem)
	}
}

// TestPatchEventType_archiveTakesItOffSaleAndRestoreKeepsItOff: archiving also turns
// is_active off, so an archived type stops taking bookings, and restoring it does not
// switch it back on behind the operator's back.
func TestPatchEventType_archiveTakesItOffSaleAndRestoreKeepsItOff(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	slug := "archive-me-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug+`","name":"Archivable","duration_minutes":30}`)

	if code, out := patchET(t, h, apiKey, slug, `{"archived":true}`); code != http.StatusOK {
		t.Fatalf("archive: %d: %v", code, out)
	}
	got := getET(t, h, apiKey, slug)
	if got["archived"] != true || got["is_active"] != false {
		t.Errorf("after archive: archived=%v is_active=%v; want true, false", got["archived"], got["is_active"])
	}

	if code, out := patchET(t, h, apiKey, slug, `{"archived":false}`); code != http.StatusOK {
		t.Fatalf("restore: %d: %v", code, out)
	}
	got = getET(t, h, apiKey, slug)
	if got["archived"] != false || got["is_active"] != false {
		t.Errorf("after restore: archived=%v is_active=%v; want false, false", got["archived"], got["is_active"])
	}
}

// TestPatchEventType_archivedTogetherWithIsActive: one request may carry both, as a form that
// sends its whole state does. An archived type is never active, whatever is_active says, in the
// same request or a later one; a restore takes is_active as it is.
func TestPatchEventType_archivedTogetherWithIsActive(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	slug := "both-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug+`","name":"Both","duration_minutes":30}`)
	for _, c := range []struct {
		body             string
		archived, active bool
	}{
		{`{"archived":true,"is_active":true}`, true, false},
		{`{"is_active":true}`, true, false},
		{`{"archived":false,"is_active":true}`, false, true},
		{`{"archived":true,"is_active":false}`, true, false},
		{`{"archived":false,"is_active":false}`, false, false},
		{`{"is_active":true}`, false, true},
		{`{"is_active":false}`, false, false},
	} {
		if code, out := patchET(t, h, apiKey, slug, c.body); code != http.StatusOK {
			t.Errorf("%s: %d: %v", c.body, code, out)
		}
		if got := getET(t, h, apiKey, slug); got["archived"] != c.archived || got["is_active"] != c.active {
			t.Errorf("%s: archived=%v is_active=%v; want %v, %v", c.body, got["archived"], got["is_active"], c.archived, c.active)
		}
	}
}

func TestPatchEventType_unknownSlugIs404(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	if code, out := patchET(t, h, apiKey, "no-such-type", `{"name":"x"}`); code != http.StatusNotFound {
		t.Errorf("PATCH unknown slug: %d: %v", code, out)
	}
}

// TestPatchEventType_renameOntoATakenSlugIs409: two event types cannot share a booking
// URL, and the refusal says so instead of a 500.
func TestPatchEventType_renameOntoATakenSlugIs409(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	a := "first-" + uid.New()[:8]
	b := "second-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+a+`","name":"A","duration_minutes":30}`)
	createEventType(t, h, apiKey, `{"slug":"`+b+`","name":"B","duration_minutes":30}`)

	code, out := patchET(t, h, apiKey, b, `{"slug":"`+a+`"}`)
	if code != http.StatusConflict {
		t.Fatalf("rename onto a taken slug: %d: %v", code, out)
	}
	if got := getET(t, h, apiKey, b); got["name"] != "B" {
		t.Errorf("the refused rename changed the row: %v", got)
	}
}

// TestCreateEventType_rejectsInvalidValues is the create-side twin of the patch test.
func TestCreateEventType_rejectsInvalidValues(t *testing.T) {
	h, apiKey, _ := setupWorkspace(t)
	for _, tc := range []struct {
		body, want string
		status     int
	}{
		{`{"slug":`, "invalid JSON", 400},
		{`{"slug":"x","duration_minutes":30}`, "slug and name are required", 400},
		{`{"slug":"x","name":"X","duration_minutes":30,"max_active_bookings":-1}`, "cannot be negative", 400},
		{`{"slug":"x","name":"X"}`, "duration_minutes must be positive", 400},
		{`{"slug":"x","name":"X","duration_minutes":30,"slot_interval_minutes":0}`, "slot_interval_minutes must be positive", 400},
		{`{"slug":"x","name":"X","duration_minutes":30,"buffer_before_minutes":-1}`, "buffer_before_minutes cannot be negative", 400},
		{`{"slug":"x","name":"X","duration_minutes":30,"buffer_after_minutes":-30}`, "buffer_after_minutes cannot be negative", 400},
		{`{"slug":"x","name":"X","duration_minutes":30,"invite_delivery":"fax"}`, "invite_delivery must be", 400},
		{`{"slug":"x","name":"X","duration_minutes":30,"location_type":"teleport"}`, "", 400},
	} {
		req := authReq(http.MethodPost, "/v1/event-types", tc.body, apiKey)
		rec := httptest.NewRecorder()
		h.RequireAuth(h.CreateEventType)(rec, req)
		body := mustJSON(t, rec, tc.status, "create "+tc.body)
		if msg, _ := body["error"].(string); !strings.Contains(msg, tc.want) {
			t.Errorf("create %s: error %q does not mention %q", tc.body, msg, tc.want)
		}
	}

	// Every optional field, then the same slug again.
	slug := "full-create-" + uid.New()[:8]
	full := `{"slug":"` + slug + `","name":"Everything","duration_minutes":60,"slot_interval_minutes":30,
		"routing_mode":"collective","buffer_before_minutes":5,"buffer_after_minutes":5,
		"min_notice_minutes":60,"max_future_days":14,"max_active_bookings":3,
		"allow_phone_call":true,"show_taken_slots":true,"invite_delivery":"calendar"}`
	created := createEventType(t, h, apiKey, full)
	for k, v := range map[string]any{
		"routing_mode": "collective", "slot_interval_minutes": 30.0, "buffer_before_minutes": 5.0,
		"min_notice_minutes": 60.0, "max_future_days": 14.0, "max_active_bookings": 3.0,
		"allow_phone_call": true, "show_taken_slots": true, "owned": true,
	} {
		if created[k] != v {
			t.Errorf("created %s = %#v, want %#v", k, created[k], v)
		}
	}
	req := authReq(http.MethodPost, "/v1/event-types", full, apiKey)
	rec := httptest.NewRecorder()
	h.RequireAuth(h.CreateEventType)(rec, req)
	mustStatus(t, rec, http.StatusConflict, "create with a taken slug")
}

// The editor submits the whole form on every save, so a negative buffer stored before they
// were refused must not make the event type unsaveable. Only a new one is refused.
func TestPatchEventType_storedNegativeBufferStaysSaveable(t *testing.T) {
	h, database, apiKey, _ := setupWorkspaceWithDB(t)
	slug, etID := seedEventTypeHTTP(t, h, apiKey)
	calendarCheckExec(t, database, `UPDATE event_types SET buffer_before_minutes = -5, buffer_after_minutes = -10 WHERE id = ?`, etID)
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"name":"Renamed","buffer_before_minutes":-5,"buffer_after_minutes":-10}`, http.StatusOK},
		{`{"buffer_before_minutes":-6}`, http.StatusBadRequest},
		{`{"buffer_after_minutes":-9}`, http.StatusBadRequest},
		{`{"buffer_before_minutes":0,"buffer_after_minutes":15}`, http.StatusOK},
	} {
		if code, out := patchET(t, h, apiKey, slug, tc.body); code != tc.want {
			t.Errorf("PATCH %s: status %d, want %d (%v)", tc.body, code, tc.want, out)
		}
	}
}

// A PATCH that repeats a stored negative buffer reads it before it writes. If another PATCH
// corrects the buffer in between, writing the repeated value would put the negative back.
func TestPatchEventType_repeatedNegativeBufferIsNotWrittenBack(t *testing.T) {
	h, database, apiKey, _ := setupWorkspaceWithDB(t)
	slug, etID := seedEventTypeHTTP(t, h, apiKey)
	calendarCheckExec(t, database, `UPDATE event_types SET buffer_before_minutes = -5, buffer_after_minutes = -10 WHERE id = ?`, etID)
	const body = `{"name":"Renamed","buffer_before_minutes":-5,"buffer_after_minutes":-10}`

	if database.Dialect() != db.DialectPostgres {
		// One connection, so the two cannot be interleaved here: refuse the write itself.
		calendarCheckExec(t, database, `CREATE TRIGGER no_negative_buffer BEFORE UPDATE OF buffer_before_minutes, buffer_after_minutes ON event_types
			WHEN NEW.buffer_before_minutes < 0 OR NEW.buffer_after_minutes < 0
			BEGIN SELECT RAISE(ABORT, 'a negative buffer was written'); END`)
		if code, out := patchET(t, h, apiKey, slug, body); code != http.StatusOK {
			t.Errorf("status %d, want 200 (%v)", code, out)
		}
		return
	}

	// The correction holds the row, so the stale PATCH has read -5 and -10 when it waits.
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(t.Context(), `UPDATE event_types SET buffer_before_minutes = 0, buffer_after_minutes = 15 WHERE id = ?`, etID); err != nil {
		t.Fatalf("correct the buffers: %v", err)
	}
	rec, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		req := authReq(http.MethodPatch, "/v1/event-types/"+slug, body, apiKey)
		req.SetPathValue("slug", slug)
		h.RequireAuth(h.PatchEventType)(rec, req)
	}()
	waitForBlockedWrite(t, database, done, `UPDATE event_types SET `)
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	<-done
	mustStatus(t, rec, http.StatusOK, "stale patch")
	et := getET(t, h, apiKey, slug)
	if et["name"] != "Renamed" || et["buffer_before_minutes"] != 0.0 || et["buffer_after_minutes"] != 15.0 {
		t.Errorf("name %v, buffers %v and %v; want Renamed, 0 and 15",
			et["name"], et["buffer_before_minutes"], et["buffer_after_minutes"])
	}
}

// The editor submits the price on every save. An event type priced while Stripe was
// connected must stay editable after it is disconnected; only a new price is refused.
func TestPatchEventType_storedPriceIsSaveableWithoutStripe(t *testing.T) {
	h, database, apiKey, _ := setupWorkspaceWithDB(t)
	slug := "priced-" + uid.New()[:8]
	createEventType(t, h, apiKey, `{"slug":"`+slug+`","name":"Priced","duration_minutes":30}`)
	if _, err := database.Exec(`UPDATE event_types SET price_cents = 5000, currency = 'cad' WHERE slug = ?`, slug); err != nil {
		t.Fatal(err)
	}

	stored := func() (name string, price, active int) {
		t.Helper()
		if err := database.QueryRow(`SELECT name, price_cents, is_active FROM event_types WHERE slug = ?`, slug).
			Scan(&name, &price, &active); err != nil {
			t.Fatal(err)
		}
		return name, price, active
	}

	code, out := patchET(t, h, apiKey, slug, `{"name":"Renamed","is_active":false,"price_cents":5000,"currency":"cad"}`)
	if code != http.StatusOK {
		t.Fatalf("saving with the stored price: status = %d; want 200 - %v", code, out)
	}
	if name, price, active := stored(); name != "Renamed" || price != 5000 || active != 0 {
		t.Errorf("stored name, price, active = %q, %d, %d; want Renamed, 5000, 0", name, price, active)
	}

	for _, price := range []string{"6000", "4000"} {
		code, out = patchET(t, h, apiKey, slug, `{"name":"Not saved","price_cents":`+price+`}`)
		if code != http.StatusBadRequest {
			t.Errorf("price %s: status = %d; want 400 - %v", price, code, out)
		}
	}
	if name, price, _ := stored(); name != "Renamed" || price != 5000 {
		t.Errorf("a refused save wrote name %q, price %d", name, price)
	}

	// The stored price is not written back either: read a moment earlier, it could undo a
	// change made in between.
	if database.Dialect() == db.DialectSQLite {
		if _, err := database.Exec(`CREATE TRIGGER price_written BEFORE UPDATE OF price_cents ON event_types
			BEGIN SELECT RAISE(ABORT, 'price written'); END`); err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{`{"name":"Again","price_cents":5000}`, `{"price_cents":5000}`} {
			if code, out = patchET(t, h, apiKey, slug, body); code != http.StatusOK {
				t.Errorf("%s wrote the unchanged price: status = %d - %v", body, code, out)
			}
		}
		if _, err := database.Exec(`DROP TRIGGER price_written`); err != nil {
			t.Fatal(err)
		}
	}

	if code, out = patchET(t, h, apiKey, slug, `{"price_cents":0}`); code != http.StatusOK {
		t.Errorf("making it free: status = %d; want 200 - %v", code, out)
	}
	if code, _ = patchET(t, h, apiKey, slug, `{"price_cents":5000}`); code != http.StatusBadRequest {
		t.Errorf("pricing it again without Stripe: status = %d; want 400", code)
	}
}
