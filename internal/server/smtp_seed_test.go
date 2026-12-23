package server

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/calnode/calnode/internal/config"
	"github.com/calnode/calnode/internal/dbtest"
	"github.com/calnode/calnode/internal/secret"
)

// The environment's SMTP settings are stored only while no email settings are: an SMTP
// host or a Resend API key means there are some, also when the key cannot be read (a
// changed encryption key), where the environment serves that run alone.
func TestSMTPSeedKeepsStoredEmailSettings(t *testing.T) {
	otherKey, err := secret.Encrypt([32]byte{1}, "test-value")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, host, resend, want string
	}{
		{"nothing stored", "", "", "env.example.com"},
		{"stored host", "stored.example.com", "", "stored.example.com"},
		{"unreadable resend key alone", "", otherKey, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := dbtest.Open(t)
			res, err := database.Exec(`UPDATE server_settings SET smtp_host = ?, resend_api_key_enc = ? WHERE id = 1`, tc.host, tc.resend)
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				t.Fatalf("server_settings rows = %d; want 1", n)
			}
			ctx, cancel := context.WithCancel(t.Context())
			_, drain := BuildHandler(ctx, &config.Config{
				BaseURL: "https://calnode.localhost", SMTPHost: "env.example.com", SMTPPort: "587",
			}, database, slog.New(slog.NewTextHandler(io.Discard, nil)))
			defer func() { cancel(); drain() }()
			var host, resend string
			if err := database.QueryRow(`SELECT smtp_host, resend_api_key_enc FROM server_settings WHERE id = 1`).Scan(&host, &resend); err != nil {
				t.Fatal(err)
			}
			if host != tc.want || resend != tc.resend {
				t.Errorf("stored host = %q, key kept = %v; want host %q and the key kept", host, resend == tc.resend, tc.want)
			}
		})
	}
}
