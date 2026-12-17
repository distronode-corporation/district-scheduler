package handler

import "testing"

func TestSMTPStartTLSOrDefault(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		starttls *bool
		tls      bool
		want     bool
	}{
		{nil, false, true},
		{nil, true, false},
		{&no, false, false},
		{&yes, true, true},
	}
	for _, c := range cases {
		if got := smtpStartTLSOrDefault(c.starttls, c.tls); got != c.want {
			t.Errorf("smtpStartTLSOrDefault(%v, %v) = %v, want %v", c.starttls, c.tls, got, c.want)
		}
	}
}
