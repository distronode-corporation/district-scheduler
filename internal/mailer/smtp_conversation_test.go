package mailer

import (
	"bufio"
	"context"
	"encoding/base64"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMTPServer speaks just enough plaintext SMTP for one conversation per
// connection. ehlo is the extension list it advertises; reject maps a command verb
// (MAIL, RCPT, DATA, AUTH, BODY for the end of DATA) to the reply it gives instead
// of accepting.
type fakeSMTPServer struct {
	addr   string
	ehlo   []string
	reject map[string]string

	mu       sync.Mutex
	commands []string
	body     string
}

func startFakeSMTP(t *testing.T, ehlo []string, reject map[string]string) *fakeSMTPServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &fakeSMTPServer{addr: l.Addr().String(), ehlo: ehlo, reject: reject}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *fakeSMTPServer) serve(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	reply := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	reply("220 smtp.test ready")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		s.mu.Lock()
		s.commands = append(s.commands, line)
		s.mu.Unlock()
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		if verb == "MAIL" || verb == "RCPT" {
			verb = strings.ToUpper(line[:4])
		}
		if rej, ok := s.reject[verb]; ok {
			reply(rej)
			continue
		}
		switch verb {
		case "EHLO":
			lines := append([]string{"smtp.test"}, s.ehlo...)
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				reply("250" + sep + l)
			}
		case "AUTH":
			reply("235 2.7.0 authenticated")
		case "DATA":
			reply("354 go ahead")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			s.mu.Lock()
			s.body = b.String()
			s.mu.Unlock()
			if rej, ok := s.reject["BODY"]; ok {
				reply(rej)
				continue
			}
			reply("250 2.0.0 queued as T1")
		case "QUIT":
			reply("221 bye")
			return
		default:
			reply("250 ok")
		}
	}
}

func (s *fakeSMTPServer) sender(username, password string) *SMTP {
	host, port, _ := net.SplitHostPort(s.addr)
	// "localhost" as the identity: net/smtp sends PLAIN credentials over a plaintext
	// connection only to the local machine.
	return NewSMTP("localhost", "587", host, port, username, password, false, false, "bookings@example.com", "Example Bookings")
}

func (s *fakeSMTPServer) sent() (string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.body, append([]string(nil), s.commands...)
}

// TestSMTP_Send_deliversTheMessageOverAFullConversation: the client authenticates when
// it has credentials, names every recipient and hands over the whole MIME message.
func TestSMTP_Send_deliversTheMessageOverAFullConversation(t *testing.T) {
	srv := startFakeSMTP(t, []string{"AUTH PLAIN LOGIN", "8BITMIME"}, nil)
	msg := Message{
		To:      []string{"ada@example.com", "bo@example.com"},
		Subject: "Your booking",
		Text:    "See you Monday.",
		HTML:    "<p>See you Monday.</p>",
		Attachments: []Attachment{{
			Filename: "invite.ics", ContentType: "text/calendar; method=REQUEST", Content: []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"),
		}},
	}
	if err := srv.sender("relay-user", "relay-pass").Send(t.Context(), msg); err != nil {
		t.Fatalf("send: %v", err)
	}
	body, cmds := srv.sent()
	joined := strings.Join(cmds, "\n")
	wantAuth := "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00relay-user\x00relay-pass"))
	for _, want := range []string{wantAuth, "MAIL FROM:<bookings@example.com>", "RCPT TO:<ada@example.com>", "RCPT TO:<bo@example.com>", "DATA", "QUIT"} {
		if !strings.Contains(joined, want) {
			t.Errorf("conversation lacks %q:\n%s", want, joined)
		}
	}
	for _, want := range []string{"Subject: Your booking", "multipart/mixed", "multipart/alternative", "See you Monday.", "<p>See you Monday.</p>", `filename="invite.ics"`} {
		if !strings.Contains(body, want) {
			t.Errorf("message lacks %q", want)
		}
	}

	// No credentials: no AUTH at all, and a text-only message is a single part.
	srv2 := startFakeSMTP(t, []string{"8BITMIME"}, nil)
	if err := srv2.sender("", "").Send(t.Context(), Message{To: []string{"ada@example.com"}, Subject: "Plain", Text: "Just text."}); err != nil {
		t.Fatalf("send without auth: %v", err)
	}
	body, cmds = srv2.sent()
	if strings.Contains(strings.Join(cmds, "\n"), "AUTH") {
		t.Errorf("authenticated with no credentials: %v", cmds)
	}
	if !strings.Contains(body, "Content-Type: text/plain") || strings.Contains(body, "multipart") {
		t.Errorf("text-only message = %q", body)
	}
}

// TestSMTP_Send_reportsWhereTheServerRefused: each refusal stops the send with an error
// naming the step, and a refused login never repeats the server's words, which can
// carry detail about the credentials.
func TestSMTP_Send_reportsWhereTheServerRefused(t *testing.T) {
	msg := Message{To: []string{"ada@example.com"}, Subject: "s", Text: "t"}
	for _, c := range []struct {
		name     string
		ehlo     []string
		reject   map[string]string
		user     string
		want     string
		mustNotH string
	}{
		{"login refused", []string{"AUTH PLAIN"}, map[string]string{"AUTH": "535 5.7.8 bad password for relay-user"}, "relay-user", "SMTP authentication failed", "relay-user"},
		{"no usable auth method", []string{"AUTH CRAM-MD5"}, nil, "relay-user", "does not offer AUTH PLAIN or LOGIN", ""},
		{"LOGIN needs TLS", []string{"AUTH LOGIN"}, nil, "relay-user", "SMTP authentication failed", ""},
		{"sender refused", nil, map[string]string{"MAIL": "550 5.7.1 sender not allowed"}, "", "MAIL FROM", ""},
		{"recipient refused", nil, map[string]string{"RCPT": "550 5.1.1 no such user"}, "", "RCPT TO ada@example.com", ""},
		{"data refused", nil, map[string]string{"DATA": "554 5.3.0 no data today"}, "", "DATA", ""},
		{"message refused", nil, map[string]string{"BODY": "552 5.3.4 message too big"}, "", "close DATA writer", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := startFakeSMTP(t, c.ehlo, c.reject)
			err := srv.sender(c.user, "relay-pass").Send(context.Background(), msg)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one naming %q", err, c.want)
			}
			if c.mustNotH != "" && strings.Contains(err.Error(), c.mustNotH) {
				t.Errorf("error repeats the server's reply: %v", err)
			}
		})
	}
}
