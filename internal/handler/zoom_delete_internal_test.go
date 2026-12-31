package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/calnode/calnode/internal/booking"
	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/secret"
	"github.com/calnode/calnode/internal/worker"
	"github.com/calnode/calnode/internal/zoom"
)

const zoomTestKey = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"

// fakeZoom answers the Zoom API: it records each call and answers a change or a delete with
// status. Meeting 987 is on the account of the token owner, and any other gets a 404 for it.
type fakeZoom struct {
	mu        sync.Mutex
	status    int
	owner     string
	calls     []string
	accepted  []string // the calls that were not answered with an error
	onCreated func()
	onDelete  func()
	onUpdate  func()
	at        string // when the meeting is, and for how long
}

func (f *fakeZoom) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	var body struct {
		Start    string `json:"start_time"`
		Duration int    `json:"duration"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Method == http.MethodPost {
		f.owner, f.at = account, fmt.Sprintf("%s, %d min", body.Start, body.Duration)
		if f.onCreated != nil {
			f.onCreated()
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":987,"join_url":"https://example.zoom.us/j/987"}`))
		return
	}
	if r.Method == http.MethodDelete && f.onDelete != nil {
		f.onDelete()
	}
	if r.Method == http.MethodPatch && f.onUpdate != nil {
		f.onUpdate()
	}
	if account != f.owner {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if f.status < 300 {
		f.accepted = append(f.accepted, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPatch {
			f.at = fmt.Sprintf("%s, %d min", body.Start, body.Duration)
		}
	}
	w.WriteHeader(f.status)
}

func (f *fakeZoom) answer(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

func (f *fakeZoom) deletes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == "DELETE /meetings/987" {
			n++
		}
	}
	return n
}

// seen returns every call so far.
func (f *fakeZoom) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// meetingTime is the time the meeting has at Zoom.
func (f *fakeZoom) meetingTime() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.at
}

// done counts the calls of a method that changed the meeting.
func (f *fakeZoom) done(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.accepted {
		if c == method+" /meetings/987" {
			n++
		}
	}
	return n
}

// connectZoomAccount connects the user to the Zoom account of token, in the place of any other.
func connectZoomAccount(t *testing.T, database *db.DB, userID, token, at string) {
	t.Helper()
	key, err := secret.ParseKey(zoomTestKey)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := secret.Encrypt(key, token)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, database, `DELETE FROM zoom_connections WHERE user_id = ?`, userID)
	mustExec(t, database, `INSERT INTO zoom_connections (user_id, access_token_enc, refresh_token_enc, expiry_at, created_at)
		VALUES (?, ?, '', '2099-01-01T00:00:00Z', ?)`, userID, enc, at)
}

// newZoomFixture is a workspace whose booking b-pay has Zoom meeting 987 on the account of
// its host, made by a version that did not keep the account, and a worker with every job of that workspace.
func newZoomFixture(t *testing.T) (*Handler, *db.DB, *fakeZoom, func()) {
	t.Helper()
	h, database, ownerID := newRefundTestSetup(t)
	mustExec(t, database, `UPDATE bookings SET payment_status = 'none', stripe_payment_intent_id = '', zoom_meeting_id = '987' WHERE id = 'b-pay'`)
	connectZoomAccount(t, database, ownerID, "token", "2024-01-01T00:00:00Z")
	fake := &fakeZoom{status: http.StatusNoContent, owner: "token"}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	zc, err := zoom.New(database, "id", "secret", "http://localhost/callback", zoomTestKey)
	if err != nil {
		t.Fatal(err)
	}
	zc.SetAPIBase(srv.URL)
	h.SetZoom(zc)

	wrk := worker.New(database, nil, slog.New(slog.DiscardHandler))
	wrk.RegisterHandler("zoom.delete", h.JobDeleteZoomMeeting)
	wrk.RegisterHandler("zoom.move", h.JobMoveZoomMeeting)
	return h, database, fake, func() {
		t.Helper()
		mustExec(t, database, `UPDATE jobs SET run_at = '2020-01-01T00:00:00Z' WHERE status = 'pending'`)
		wrk.Poll(context.Background())
	}
}

func zoomState(t *testing.T, database *db.DB) (meetingID, jobStatus, lastError string) {
	t.Helper()
	if err := database.QueryRow(`
		SELECT b.zoom_meeting_id, COALESCE(j.status, ''), COALESCE(j.last_error, '')
		FROM bookings b LEFT JOIN jobs j ON j.type = 'zoom.delete'
		WHERE b.id = 'b-pay'`).Scan(&meetingID, &jobStatus, &lastError); err != nil {
		t.Fatal(err)
	}
	return meetingID, jobStatus, lastError
}

func cancelZoomBooking(t *testing.T, h *Handler) booking.Booking {
	t.Helper()
	ctx := context.Background()
	if err := h.bookingSvc.CancelByID(ctx, "b-pay", "conflict"); err != nil {
		t.Fatal(err)
	}
	b, err := h.bookingSvc.Get(ctx, "b-pay")
	if err != nil {
		t.Fatal(err)
	}
	return *b
}

// A deletion Zoom refuses is tried again by the worker, and ends with the meeting gone.
func TestCancelBooking_retriesAFailedZoomDeletion(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	fake.answer(http.StatusInternalServerError)
	h.cancelSideEffects(cancelZoomBooking(t, h))
	if fake.deletes() != 1 {
		t.Fatalf("Zoom saw %v; want one delete with the cancellation", fake.calls)
	}
	poll()
	if id, job, _ := zoomState(t, database); id != "987" || job != "pending" || fake.deletes() != 2 {
		t.Fatalf("after a second failure: meeting %q, job %q, %d deletes; want 987, pending, 2", id, job, fake.deletes())
	}
	fake.answer(http.StatusNoContent)
	poll()
	if id, job, _ := zoomState(t, database); id != "" || job != "done" || fake.deletes() != 3 {
		t.Errorf("after Zoom recovered: meeting %q, job %q, %d deletes; want none, done, 3", id, job, fake.deletes())
	}
}

// The process stopped after the cancellation was saved, before any side effect ran.
func TestCancelBooking_zoomDeletionSurvivesAStop(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	cancelZoomBooking(t, h)
	poll()
	if id, job, _ := zoomState(t, database); id != "" || job != "done" || fake.deletes() != 1 {
		t.Errorf("after the restart: meeting %q, job %q, %d deletes; want none, done, 1", id, job, fake.deletes())
	}
}

// Every way to cancel queues the deletion, for a booking with a meeting and for no other.
func TestCancel_everyWayQueuesTheZoomDeletion(t *testing.T) {
	h, database, _, _ := newZoomFixture(t)
	ctx := context.Background()
	b, err := h.bookingSvc.Get(ctx, "b-pay")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		cancel func() error
	}{
		{"the host", func() error { return h.bookingSvc.Cancel(ctx, b.HostID, "b-pay", "") }},
		{"an admin", func() error { return h.bookingSvc.CancelByID(ctx, "b-pay", "") }},
		{"the booker", func() error {
			token, err := h.bookingSvc.RotateManageToken(ctx, b)
			if err != nil {
				return err
			}
			_, err = h.bookingSvc.CancelByToken(ctx, token, "")
			return err
		}},
	} {
		for _, meeting := range []string{"987", ""} {
			mustExec(t, database, `DELETE FROM jobs`)
			mustExec(t, database, `UPDATE bookings SET status = 'confirmed', zoom_meeting_id = ? WHERE id = 'b-pay'`, meeting)
			if err := c.cancel(); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			want := ""
			if meeting != "" {
				want = "pending"
			}
			if _, job, _ := zoomState(t, database); job != want {
				t.Errorf("%s, meeting %q: job %q; want %q", c.name, meeting, job, want)
			}
		}
	}
}

// A cancellation whose deletion cannot be queued is not saved, so it can be repeated.
func TestCancel_isNotSavedWithoutItsZoomDeletion(t *testing.T) {
	h, database, _, _ := newZoomFixture(t)
	mustExec(t, database, `ALTER TABLE jobs RENAME TO jobs_unavailable`)
	if err := h.bookingSvc.CancelByID(context.Background(), "b-pay", ""); err == nil {
		t.Fatal("cancel succeeded with no job queued")
	}
	mustExec(t, database, `ALTER TABLE jobs_unavailable RENAME TO jobs`)
	cancelZoomBooking(t, h)
}

// Zoom never accepts the deletion: the job ends as failed with the reason, and the meeting
// id stays on the booking.
func TestJobDeleteZoomMeeting_endsVisiblyFailed(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	fake.answer(http.StatusForbidden)
	cancelZoomBooking(t, h)
	for range 12 {
		poll()
	}
	id, job, lastError := zoomState(t, database)
	if id != "987" || job != "failed" || !strings.Contains(lastError, "403") || fake.deletes() != 10 {
		t.Errorf("meeting %q, job %q (%q), %d deletes; want 987, failed with the 403, 10", id, job, lastError, fake.deletes())
	}
}

// A meeting somebody already deleted counts as deleted.
func TestJobDeleteZoomMeeting_alreadyGone(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	mintZoomMeeting(t, h, database)
	fake.answer(http.StatusNotFound)
	cancelZoomBooking(t, h)
	poll()
	if id, job, _ := zoomState(t, database); id != "" || job != "done" {
		t.Errorf("meeting %q, job %q; want none, done", id, job)
	}
}

// What the job must not do, and what it must not take for done.
func TestJobDeleteZoomMeeting_edges(t *testing.T) {
	h, database, fake, _ := newZoomFixture(t)
	run := func(payload string) error { return h.JobDeleteZoomMeeting(context.Background(), "", payload) }
	for _, payload := range []string{`{`, `{}`, `{"booking_id":"nope"}`, `{"booking_id":"b-pay"}`} {
		if err := run(payload); err != nil {
			t.Errorf("%s: %v; want nil", payload, err)
		}
	}
	if fake.deletes() != 0 {
		t.Fatal("deleted the meeting of a booking that stands")
	}
	cancelZoomBooking(t, h)
	h.SetZoom(nil)
	if err := run(`{"booking_id":"b-pay"}`); err == nil {
		t.Error("Zoom switched off: nil; want an error, the meeting is still there")
	}
	// Settings that cannot be read are an error for this attempt only, not "no Zoom app".
	h.zoomCache.invalidate(h.cacheKey())
	mustExec(t, database, `ALTER TABLE server_settings RENAME TO server_settings_unavailable`)
	if err := run(`{"booking_id":"b-pay"}`); err == nil || !strings.Contains(err.Error(), "read settings") {
		t.Errorf("unreadable settings: %v; want the read error", err)
	}
	if h.getZoom() != nil {
		t.Error("a client from unreadable settings")
	}
	mustExec(t, database, `ALTER TABLE server_settings_unavailable RENAME TO server_settings`)
	if zc, err := h.loadZoom(context.Background()); zc != nil || err != nil {
		t.Errorf("no Zoom app: %v, %v; want nil, nil", zc, err)
	}
	mustExec(t, database, `ALTER TABLE bookings RENAME TO bookings_unavailable`)
	if err := run(`{"booking_id":"b-pay"}`); err == nil {
		t.Error("unreadable booking: nil; want an error")
	}
}

// The booking is cancelled while Zoom makes its meeting. The cancellation had no meeting to
// delete, so the deletion is queued when the meeting is saved.
func TestZoomMeeting_madeWhileTheBookingIsCancelled(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	mustExec(t, database, `UPDATE bookings SET zoom_meeting_id = '' WHERE id = 'b-pay'`)
	b, err := h.bookingSvc.Get(context.Background(), "b-pay")
	if err != nil {
		t.Fatal(err)
	}
	fake.onCreated = func() {
		if err := h.bookingSvc.CancelByID(context.Background(), "b-pay", ""); err != nil {
			t.Error(err)
		}
	}
	h.dispatchBookingConfirmation(b, bookingConfirmationInput{LocationType: "zoom", EventTypeName: "Call", OrganizerName: "Ada"})
	if id, job, _ := zoomState(t, database); id != "987" || job != "pending" {
		t.Fatalf("meeting %q, job %q; want 987, pending", id, job)
	}
	poll()
	if id, _, _ := zoomState(t, database); id != "" || fake.deletes() != 1 {
		t.Errorf("meeting %q, %d deletes; want none, 1", id, fake.deletes())
	}
}

// A meeting is not saved on a cancelled booking without its deletion.
func TestSaveZoomMeeting_isAtomicWithTheDeletion(t *testing.T) {
	h, database, _, _ := newZoomFixture(t)
	mustExec(t, database, `UPDATE bookings SET status = 'cancelled', zoom_meeting_id = '' WHERE id = 'b-pay'`)
	mustExec(t, database, `ALTER TABLE jobs RENAME TO jobs_unavailable`)
	if err := h.saveZoomMeeting(zoomMeeting{bookingID: "b-pay", id: "987", joinURL: "https://example.zoom.us/j/987"}); err == nil {
		t.Error("saved with no job queued")
	}
	mustExec(t, database, `ALTER TABLE jobs_unavailable RENAME TO jobs`)
	if id, job, _ := zoomState(t, database); id != "" || job != "" {
		t.Errorf("meeting %q, job %q; want neither", id, job)
	}
}

// An imported booking can have any text as its id; the job still finds it.
func TestQueueZoomDeletion_encodesTheBookingID(t *testing.T) {
	h, database, fake, poll := newZoomFixture(t)
	mustExec(t, database, `UPDATE bookings SET id = 'a"b\c' WHERE id = 'b-pay'`)
	if err := h.bookingSvc.CancelByID(context.Background(), `a"b\c`, ""); err != nil {
		t.Fatal(err)
	}
	poll()
	if fake.deletes() != 1 {
		t.Errorf("%d deletes; want 1", fake.deletes())
	}
}
