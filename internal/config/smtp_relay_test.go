package config

import "testing"

func TestLoadSMTPConnectAddress(t *testing.T) {
	t.Setenv("EMAIL_SMTP_HOST", "smtp.example.com")
	t.Setenv("EMAIL_SMTP_CONNECT_HOST", "relay.example.com")
	t.Setenv("EMAIL_SMTP_CONNECT_PORT", "2525")
	cfg := Load()
	if cfg.SMTPHost != "smtp.example.com" || cfg.SMTPConnectHost != "relay.example.com" || cfg.SMTPConnectPort != "2525" {
		t.Fatal("SMTP identity and relay address were not loaded separately")
	}
}

// TestLoadSMTPEncryptionDefaults pins the fork's secure default: with neither flag set
// the sender upgrades with STARTTLS, implicit TLS turns STARTTLS off, and plaintext
// needs an explicit EMAIL_SMTP_STARTTLS=false.
func TestLoadSMTPEncryptionDefaults(t *testing.T) {
	cases := []struct {
		name           string
		tls, startTLS  string
		wantTLS, wantS bool
	}{
		{name: "neither set", wantS: true},
		{name: "implicit TLS chosen", tls: "true", wantTLS: true},
		{name: "plaintext opted into", startTLS: "false"},
		{name: "both set explicitly", tls: "true", startTLS: "true", wantTLS: true, wantS: true},
		{name: "unparseable falls back to encrypted", startTLS: "maybe", wantS: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EMAIL_SMTP_TLS", tc.tls)
			t.Setenv("EMAIL_SMTP_STARTTLS", tc.startTLS)
			cfg := Load()
			if cfg.SMTPTLS != tc.wantTLS || cfg.SMTPStartTLS != tc.wantS {
				t.Fatalf("SMTPTLS=%v SMTPStartTLS=%v, want %v %v", cfg.SMTPTLS, cfg.SMTPStartTLS, tc.wantTLS, tc.wantS)
			}
		})
	}
}
