package handlers

import (
	"bytes"
	"net/smtp"
	"testing"
)

func TestMailMessage(t *testing.T) {
	m := &mailer{From: "registry@example.com", To: []string{"a@example.com", "b@example.com"}}
	got := string(m.message("subject", "body"))
	want := "To: a@example.com, b@example.com\r\n" +
		"From: registry@example.com\r\n" +
		"Subject: subject\r\n" +
		"Content-Type: text/plain\r\n\r\n" +
		"body"
	if got != want {
		t.Fatalf("got message %q, want %q", got, want)
	}
}

func TestInsecurePlainAuthStart(t *testing.T) {
	a := &insecurePlainAuth{username: "user", password: "pass"}
	mech, resp, err := a.Start(&smtp.ServerInfo{Name: "smtp.example.com", TLS: false})
	if err != nil {
		t.Fatalf("Start() unexpected error: %v", err)
	}
	if mech != "PLAIN" {
		t.Errorf("Start() mechanism = %q, want %q", mech, "PLAIN")
	}
	// RFC 4616 §2: initial-response = NUL authcid NUL passwd (empty authzid)
	want := []byte("\x00user\x00pass")
	if !bytes.Equal(resp, want) {
		t.Errorf("Start() response = %q, want %q", resp, want)
	}
}

func TestInsecurePlainAuthNextNoChallenge(t *testing.T) {
	a := &insecurePlainAuth{username: "user", password: "pass"}
	resp, err := a.Next(nil, false)
	if err != nil {
		t.Fatalf("Next(false) unexpected error: %v", err)
	}
	if resp != nil {
		t.Errorf("Next(false) response = %v, want nil", resp)
	}
}

func TestInsecurePlainAuthNextUnexpectedChallenge(t *testing.T) {
	a := &insecurePlainAuth{username: "user", password: "pass"}
	_, err := a.Next([]byte("challenge"), true)
	if err == nil {
		t.Fatal("Next(more=true) expected error, got nil")
	}
}
