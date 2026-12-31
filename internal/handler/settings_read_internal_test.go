package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/calnode/calnode/internal/mailer"
	"github.com/calnode/calnode/internal/worker"
)

// noRetryWait makes every use read again at once, so that a test need not wait.
func noRetryWait(h *Handler) {
	h.mailerCache.retryAfter, h.livekitCache.retryAfter, h.llmCache.retryAfter = 0, 0, 0
}

// TestSettings_aFailedReadIsNotRemembered: email, video and AI. While they cannot be read, each
// read is logged and none is kept, and an email fails instead of being dropped as sent.
func TestSettings_aFailedReadIsNotRemembered(t *testing.T) {
	h := newCacheHandler(t, false)
	database := h.db
	var logs bytes.Buffer
	h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	noRetryWait(h)
	mustExec(t, database, `INSERT INTO server_settings (id) VALUES (1) ON CONFLICT DO NOTHING`)
	mustExec(t, database, `UPDATE server_settings SET smtp_host = '127.0.0.1', smtp_port = '1', email_from = 'a@example.com',
		livekit_url = 'wss://lk.example.com', livekit_api_key = 'k',
		llm_enabled = 1, llm_endpoint = 'https://llm.example.com' WHERE id = 1`)

	mustExec(t, database, `ALTER TABLE server_settings RENAME TO server_settings_unavailable`)
	for n := 1; n <= 3; n++ {
		if h.getLiveKit() != nil || h.getLLM() != nil {
			t.Error("something was built with no settings to read")
		}
		if err := h.getMailer().Send(t.Context(), mailer.Message{}); err == nil {
			t.Error("an email counted as sent with no settings to read")
		}
		if got := strings.Count(logs.String(), "could not load settings"); got != 3*n {
			t.Errorf("%d log lines after %d failed reads of each kind; want %d", got, n, 3*n)
		}
	}
	if _, err := LoadGoogleSettingsFromDB(database, h.encKey); err == nil {
		t.Error("the sign-in settings read as not configured")
	}

	mustExec(t, database, `ALTER TABLE server_settings_unavailable RENAME TO server_settings`)
	if _, smtp := h.getMailer().(*mailer.SMTP); !smtp {
		t.Errorf("a failed read left email unconfigured: %T", h.getMailer())
	}
	if h.getLiveKit() == nil || h.getLLM() == nil {
		t.Error("a failed read left video or AI unconfigured")
	}
}

// TestSettings_notConfiguredIsQuiet: with nothing configured the answer is kept, and nothing is logged.
func TestSettings_notConfiguredIsQuiet(t *testing.T) {
	h := newCacheHandler(t, false)
	var logs bytes.Buffer
	h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	for range 2 {
		if _, noop := h.getMailer().(*mailer.Noop); !noop || h.getLiveKit() != nil || h.getLLM() != nil {
			t.Error("something was built with nothing configured")
		}
	}
	if h.mailerCache.size() != 1 || h.livekitCache.size() != 1 || h.llmCache.size() != 1 {
		t.Error("the answer was not kept")
	}
	if logs.Len() > 0 {
		t.Errorf("logged: %s", logs.String())
	}
}

// TestSettingsCache_oneReadAtATime: while a build fails, it is asked once per retryAfter however
// often the value is wanted, and each answer is the failure. A save ends the wait.
func TestSettingsCache_oneReadAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newSettingsCache[string]()
		reads, down := 0, true
		use := func() (string, error) {
			return c.getOrErr("ws", func() (string, error) {
				reads++
				if down {
					return "unread", context.DeadlineExceeded
				}
				return "settings", nil
			})
		}
		for second := 1; second <= 3; second++ {
			for range 100 {
				if v, err := use(); v != "unread" || err == nil {
					t.Fatalf("got %q, %v; want the failure", v, err)
				}
			}
			if reads != second {
				t.Fatalf("%d reads for 100 uses in each of %d seconds; want one a second", reads, second)
			}
			time.Sleep(settingsRetryAfter)
		}
		down = false
		for range 100 {
			if v, err := use(); v != "settings" || err != nil {
				t.Fatalf("got %q, %v after the database came back", v, err)
			}
		}
		if reads != 4 {
			t.Errorf("%d reads; want one more, whose answer is kept", reads)
		}

		c.invalidate("ws")
		down = true
		_, _ = use()
		c.set("ws", "saved")
		if v, err := use(); v != "saved" || err != nil {
			t.Errorf("got %q, %v after a save", v, err)
		}
		c.invalidate("ws")
		_, _ = use()
		c.invalidate("ws")
		down = false
		if v, err := use(); v != "settings" || err != nil {
			t.Errorf("got %q, %v after a change", v, err)
		}
	})
}

// TestSettingsCache_oneReadForCallsAtOnce: calls for one workspace while its settings are being read
// wait for that read and get its answer, a failure or a panic included. A read for another workspace
// does not wait, and neither does a call after a change, which that read may have missed.
func TestSettingsCache_oneReadForCallsAtOnce(t *testing.T) {
	const calls = 50
	for name, tc := range map[string]struct {
		build func() (string, error)
		want  string
		err   error
	}{
		"read":   {func() (string, error) { return "settings", nil }, "settings", nil},
		"failed": {func() (string, error) { return "unread", context.DeadlineExceeded }, "unread", context.DeadlineExceeded},
		"panic":  {func() (string, error) { panic("the driver") }, "", errBuildEnded},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newSettingsCache[string]()
				var reads, answered atomic.Int32
				release := make(chan struct{})
				for range calls {
					go func() {
						defer func() { _ = recover() }() // as the HTTP server does for a request
						v, err := c.getOrErr("ws", func() (string, error) {
							reads.Add(1)
							<-release
							return tc.build()
						})
						if v != tc.want || !errors.Is(err, tc.err) {
							t.Errorf("got %q, %v; want %q, %v", v, err, tc.want, tc.err)
						}
						answered.Add(1)
					}()
				}
				synctest.Wait()
				if reads.Load() != 1 || answered.Load() != 0 {
					t.Errorf("%d reads and %d answers while the first read runs; want 1 and 0", reads.Load(), answered.Load())
				}

				now := func() (string, error) { return "at once", nil }
				if v, err := c.getOrErr("another", now); v != "at once" || err != nil {
					t.Errorf("another workspace got %q, %v", v, err)
				}

				close(release)
				synctest.Wait()
				want := int32(calls)
				if name == "panic" {
					want-- // the call whose read it was
				}
				if reads.Load() != 1 || answered.Load() != want {
					t.Errorf("%d reads and %d answers; want 1 and %d", reads.Load(), answered.Load(), want)
				}
				if len(c.building) != 0 {
					t.Error("the read still counts as under way")
				}
			})
		})
	}
}

// TestSettingsCache_changeDuringARead: a call after a change does not wait for a read that began
// before it, and that read's answer is not kept.
func TestSettingsCache_changeDuringARead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newSettingsCache[string]()
		release := make(chan struct{})
		go func() {
			v, err := c.getOrErr("ws", func() (string, error) { <-release; return "old", nil })
			if v != "new" || err != nil {
				t.Errorf("the first call got %q, %v; want what is stored by then", v, err)
			}
		}()
		synctest.Wait()
		c.invalidate("ws")
		if v, err := c.getOrErr("ws", func() (string, error) { return "new", nil }); v != "new" || err != nil {
			t.Errorf("got %q, %v after the change", v, err)
		}
		close(release)
		synctest.Wait()
		if v, _ := c.getOrErr("ws", nil); v != "new" || len(c.building) != 0 {
			t.Errorf("kept %q, %d reads under way; want the new settings and none", v, len(c.building))
		}
	})
}

// TestMailer_sharedServerWhileUnread: with a shared mail server, an email goes out through it while
// the settings cannot be read. That is logged and not remembered: a workspace with a server of its
// own uses that one again as soon as they can be read.
func TestMailer_sharedServerWhileUnread(t *testing.T) {
	for _, own := range []bool{false, true} {
		f, logs, back := settingsOutage(t)
		f.h.SetEnvMailer(f.cap)
		if own {
			mustExec(t, f.h.db, `UPDATE server_settings_unavailable SET smtp_host = '127.0.0.1', smtp_port = '1', email_from = 'own@example.com'`)
		}
		if err := f.h.getMailer().Send(t.Context(), mailer.Message{To: []string{bookerEmail}}); err != nil || len(f.cap.recipients()) != 1 {
			t.Errorf("own server %t: sent to %v (%v); want one email through the shared server", own, f.cap.recipients(), err)
		}
		if n := strings.Count(logs.String(), mailerUnread); n != 1 {
			t.Errorf("own server %t: %d log lines; want 1", own, n)
		}
		back()
		if _, smtp := f.h.getMailer().(*mailer.SMTP); smtp != own {
			t.Errorf("own server %t: the mailer afterwards is %T", own, f.h.getMailer())
		}
	}
}

// settingsOutage gives a multi-tenant host-mail fixture without a shared mail server, whose email
// settings cannot be read until back is called. Email goes to f.cap from then on.
func settingsOutage(t *testing.T) (f hostMailFixture, logs *bytes.Buffer, back func()) {
	t.Helper()
	f = newHostMailFixture(t)
	logs = &bytes.Buffer{}
	f.h.logger = slog.New(slog.NewTextHandler(logs, nil))
	f.h.SetMultiTenant(true)
	f.h.live = nil
	mustExec(t, f.h.db, `INSERT INTO server_settings (id) VALUES (1) ON CONFLICT DO NOTHING`)
	f.h.mailerCache = newSettingsCache[mailer.Mailer]()
	noRetryWait(f.h)
	mustExec(t, f.h.db, `ALTER TABLE server_settings RENAME TO server_settings_unavailable`)
	return f, logs, func() {
		t.Helper()
		mustExec(t, f.h.db, `ALTER TABLE server_settings_unavailable RENAME TO server_settings`)
		f.h.SetEnvMailer(f.cap)
	}
}

const mailerUnread = "mailer: could not load settings"

// TestConfirmation_settingsUnread: an outage that lasts costs one confirmation two attempts and no
// more, and it is recorded as failed; one that ends between them costs nothing, and the email goes
// out once.
func TestConfirmation_settingsUnread(t *testing.T) {
	for _, ends := range []bool{false, true} {
		t.Run(map[bool]string{false: "lasts", true: "ends"}[ends], func(t *testing.T) {
			shortSideEffects(t)
			f, logs, back := settingsOutage(t)
			tries := 0
			f.h.sendConfirmation(f.b, "attendee", func(ctx context.Context, m mailer.Mailer, d mailer.BookingData) error {
				tries++
				err := mailer.SendConfirmationToAttendee(ctx, m, d)
				if tries == 1 && ends {
					back()
				}
				return err
			}, mailer.BookingData{BookingID: "b-1", OrganizerName: "Dana", OrganizerEmail: bookerEmail,
				StartAt: f.b.StartAt, EndAt: f.b.EndAt})

			failed, sent, unread := 1, 0, 2
			if ends {
				failed, sent, unread = 0, 1, 1
			}
			if tries != 2 || len(f.cap.recipients()) != sent {
				t.Errorf("%d attempts, sent to %v; want 2 attempts and %d sent", tries, f.cap.recipients(), sent)
			}
			if n := queryInt(t, f, `SELECT confirm_failed FROM bookings WHERE id = 'b-1'`); n != failed {
				t.Errorf("confirm_failed = %d; want %d", n, failed)
			}
			if n := strings.Count(logs.String(), mailerUnread); n != unread {
				t.Errorf("%d failed reads; want %d", n, unread)
			}
		})
	}
}

// TestReminder_settingsUnread: the same for a reminder, whose job has three attempts. The job counts
// as done only once the email went out, and polling on sends nothing more.
func TestReminder_settingsUnread(t *testing.T) {
	for _, ends := range []bool{false, true} {
		t.Run(map[bool]string{false: "lasts", true: "ends"}[ends], func(t *testing.T) {
			f, logs, back := settingsOutage(t)
			mustExec(t, f.h.db, `INSERT INTO jobs (id, type, payload, run_at, status, attempts, max_attempts)
				VALUES ('j-1', 'reminder.send', '{"booking_id":"b-1","hours_before":24}', '2020-01-01T00:00:00Z', 'pending', 0, 3)`)
			wrk := worker.New(f.h.db, nil, slog.New(slog.DiscardHandler),
				worker.WithTenantResolver(func(id string) worker.TenantDeps {
					return worker.TenantDeps{DB: f.h.db, Mailer: f.h.getMailer()}
				}))
			for poll := range 6 {
				mustExec(t, f.h.db, `UPDATE jobs SET run_at = '2020-01-01T00:00:00Z' WHERE status = 'pending'`)
				wrk.Poll(t.Context())
				if poll == 1 && ends {
					if len(f.cap.recipients()) != 0 {
						t.Fatalf("sent to %v with no settings to read", f.cap.recipients())
					}
					back()
				}
			}
			status, sent, unread := "failed", 0, 3
			if ends {
				status, sent, unread = "done", 1, 2
			}
			var got string
			var attempts int
			if err := f.h.db.QueryRow(`SELECT status, attempts FROM jobs WHERE id = 'j-1'`).Scan(&got, &attempts); err != nil {
				t.Fatal(err)
			}
			if got != status || attempts != 3 {
				t.Errorf("job %s after %d attempts; want %s after 3", got, attempts, status)
			}
			if len(f.cap.recipients()) != sent {
				t.Errorf("sent to %v; want %d", f.cap.recipients(), sent)
			}
			if n := strings.Count(logs.String(), mailerUnread); n != unread {
				t.Errorf("%d failed reads; want %d", n, unread)
			}
		})
	}
}

// TestInvite_emailSent: email_sent is true only when the mail server took the email.
func TestInvite_emailSent(t *testing.T) {
	f, logs, back := settingsOutage(t)
	invite := func(email string) bool {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/invites", strings.NewReader(`{"email":"`+email+`"}`))
		rec := httptest.NewRecorder()
		f.h.CreateInvite(rec, req.WithContext(context.WithValue(req.Context(), ctxKeyUser,
			AuthUser{ID: f.b.HostID, Name: bookingHostName, IsAdmin: true})))
		var got struct {
			EmailSent bool   `json:"email_sent"`
			InviteURL string `json:"invite_url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusCreated || got.InviteURL == "" {
			t.Fatalf("invite: %d %s (%v)", rec.Code, rec.Body.String(), err)
		}
		return got.EmailSent
	}
	if invite("one@example.com") {
		t.Error("email_sent is true for an email nothing could send")
	}
	if !strings.Contains(logs.String(), mailerUnread) {
		t.Errorf("the failed read is not logged: %s", logs.String())
	}
	back()
	if !invite("two@example.com") || len(f.cap.recipients()) != 1 {
		t.Errorf("email_sent is false, or not one email: %v", f.cap.recipients())
	}
}

// refusingMailer fails each send with an error that repeats the recipient, as SMTP's does.
type refusingMailer struct{}

func (refusingMailer) Send(_ context.Context, msg mailer.Message) error {
	return fmt.Errorf("mailer: RCPT TO %s: %w", msg.To[0], &textproto.Error{Code: 550, Msg: "no such\nmailbox"})
}

// TestInvite_failedEmailLogsTheKind: the log line of a failed invite names the kind and the invite,
// and holds nothing of the address or of the error's text. A line break in the address could
// otherwise pass for a line of its own.
func TestInvite_failedEmailLogsTheKind(t *testing.T) {
	const address = "one@example.com\nlevel=INFO msg=forged"
	for name, handler := range map[string]func(io.Writer) slog.Handler{
		"text": func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) },
		"json": func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newCacheHandler(t, false)
			var logs bytes.Buffer
			h.logger = slog.New(handler(&logs))
			h.SetMailer(mailer.NewLive(refusingMailer{}), h.baseURL)
			mustExec(t, h.db, `INSERT INTO users (id, email, name, is_admin) VALUES ('u-admin', 'admin@example.com', 'Admin', 1)`)
			body, err := json.Marshal(map[string]string{"email": address})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/invites", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			h.CreateInvite(rec, req.WithContext(context.WithValue(req.Context(), ctxKeyUser,
				AuthUser{ID: "u-admin", Name: "Admin", IsAdmin: true})))
			var got struct {
				ID        string `json:"id"`
				EmailSent bool   `json:"email_sent"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusCreated || got.ID == "" || got.EmailSent {
				t.Fatalf("invite: %d %s (%v)", rec.Code, rec.Body.String(), err)
			}
			line := logs.String()
			if strings.Count(line, "\n") != 1 || !strings.Contains(line, "refused") || !strings.Contains(line, got.ID) {
				t.Errorf("want one line with the kind and the invite: %s", line)
			}
			for _, no := range []string{"example.com", "forged", "RCPT", ": 550 ", "no such", "mailbox"} {
				if strings.Contains(line, no) {
					t.Errorf("the log line holds %q: %s", no, line)
				}
			}
		})
	}
}

// TestSettings_aReadThatHangsIsGivenUp: nobody waits longer than settingsReadTimeout for a read that
// does not end, here for want of a free connection.
func TestSettings_aReadThatHangsIsGivenUp(t *testing.T) {
	h := newCacheHandler(t, false)
	defer func(was time.Duration) { settingsReadTimeout = was }(settingsReadTimeout)
	settingsReadTimeout = 50 * time.Millisecond
	h.db.SetMaxOpenConns(1)
	conn, err := h.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for what, read := range map[string]func() error{
		"email":   func() error { _, err := LoadEmailSettingsFromDB(h.db, h.encKey); return err },
		"video":   func() error { _, err := LoadLiveKitSettingsFromDB(h.db, h.encKey); return err },
		"AI":      func() error { _, err := LoadLLMSettingsFromDB(h.db, h.encKey); return err },
		"sign-in": func() error { _, err := LoadGoogleSettingsFromDB(h.db, h.encKey); return err },
	} {
		if err := read(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v; want the read to be given up", what, err)
		}
	}
	if err := h.getMailer().Send(t.Context(), mailer.Message{}); !errors.Is(err, errEmailUnread) {
		t.Errorf("an email meanwhile: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	noRetryWait(h)
	h.mailerCache.invalidate(h.cacheKey())
	if _, noop := h.getMailer().(*mailer.Noop); !noop {
		t.Errorf("after the database answers again: %T", h.getMailer())
	}
}

// TestPatchEmailSettings_newSenderAtOnce: with several workspaces the sender is built at its first use
// and kept. A save of the settings replaces it, also when email is switched off.
func TestPatchEmailSettings_newSenderAtOnce(t *testing.T) {
	h := newCacheHandler(t, true)
	mustExec(t, h.db, `INSERT INTO server_settings (id) VALUES (1) ON CONFLICT DO NOTHING`)
	save := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/v1/settings/email", strings.NewReader(body))
		rec := httptest.NewRecorder()
		h.PatchEmailSettings(rec, req.WithContext(context.WithValue(req.Context(), ctxKeyUser, AuthUser{ID: "u", IsAdmin: true})))
		if rec.Code != http.StatusOK {
			t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
		}
	}
	if h.isEmailEnabled() {
		t.Fatal("email is on before anything is configured")
	}
	save(`{"smtp_host":"one.example.com","email_from":"a@example.com"}`)
	first := h.getMailer()
	if _, smtp := first.(*mailer.SMTP); !smtp {
		t.Fatalf("after the first save: %T", first)
	}
	save(`{"smtp_host":"two.example.com","email_from":"a@example.com"}`)
	if h.getMailer() == first {
		t.Error("a saved mail server is not used")
	}
	save(`{}`)
	if h.isEmailEnabled() {
		t.Error("the mail server is still used after it was removed")
	}
}

// TestSender_keepsWhatWasChecked: email that is switched off between the check and the send does not
// turn the send into one that counts as sent and goes nowhere.
func TestSender_keepsWhatWasChecked(t *testing.T) {
	h := newCacheHandler(t, false)
	sent := &captureMailer{}
	live := mailer.NewLive(sent)
	h.SetMailer(live, h.baseURL)
	m, enabled := h.sender()
	live.Swap(&mailer.Noop{})
	if err := m.Send(t.Context(), mailer.Message{To: []string{"a@example.com"}}); err != nil || !enabled {
		t.Fatalf("send: %v, enabled %v", err, enabled)
	}
	if len(sent.recipients()) != 1 {
		t.Error("the email went to the sender that was swapped in")
	}
	if h.isEmailEnabled() {
		t.Error("email still counts as on")
	}
}

// TestTestEmail_settingsUnread: neither test email says that email is not configured, and neither
// shows the database error.
func TestTestEmail_settingsUnread(t *testing.T) {
	f, logs, _ := settingsOutage(t)
	mustExec(t, f.h.db, `INSERT INTO event_types (id, user_id, slug, name, duration_minutes) VALUES ('et-t', ?, 'try', 'Try', 30)`, f.b.HostID)
	for what, send := range map[string]http.HandlerFunc{
		"connection": f.h.TestEmailConnection,
		"preview":    f.h.SendTestEmail,
	} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"type":"reminder"}`))
		req.SetPathValue("slug", "try")
		rec := httptest.NewRecorder()
		send(rec, req.WithContext(context.WithValue(req.Context(), ctxKeyUser,
			AuthUser{ID: f.b.HostID, Email: "admin@example.com", IsAdmin: true})))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), emailUnreadMessage) {
			t.Errorf("%s: %d %s", what, rec.Code, rec.Body.String())
		}
	}
	if !strings.Contains(logs.String(), "server_settings") {
		t.Errorf("the log does not name the error: %s", logs.String())
	}
	// The read can also fail between the check and the send.
	err := f.h.getMailer().Send(t.Context(), mailer.Message{})
	if got := testEmailErrorMessage(err, TransportSMTP); got != emailUnreadMessage {
		t.Errorf("the send answers %q", got)
	}
	if f.h.isEmailEnabled() {
		t.Error("email counts as configured while nothing can be sent")
	}
}
