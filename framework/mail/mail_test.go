package mail

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onipixel/oniworks/framework/config"
)

// captureTransport records the last message instead of sending it.
type captureTransport struct{ last *Message }

func (c *captureTransport) Send(m *Message) error {
	c.last = m
	return nil
}

func newTestMailer() (*Mailer, *captureTransport) {
	cap := &captureTransport{}
	m := New(Config{Driver: "log", FromAddr: "noreply@app.test"})
	m.transport = cap
	return m, cap
}

// TestMessageBuildAndSend verifies the fluent builder sets fields and the
// transport receives them.
func TestMessageBuildAndSend(t *testing.T) {
	m, cap := newTestMailer()
	err := m.NewMessage(context.Background()).
		To("user@example.com").
		Subject("Welcome").
		HTML("<p>hi</p>").
		Text("hi").
		Send()
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if cap.last == nil {
		t.Fatal("transport received no message")
	}
	if len(cap.last.to) != 1 || cap.last.to[0] != "user@example.com" {
		t.Errorf("to = %v", cap.last.to)
	}
	if cap.last.subject != "Welcome" || cap.last.html != "<p>hi</p>" || cap.last.text != "hi" {
		t.Errorf("fields not set: %+v", cap.last)
	}
}

// TestSendRequiresRecipient verifies sending with no recipients errors.
func TestSendRequiresRecipient(t *testing.T) {
	m, _ := newTestMailer()
	if err := m.NewMessage(context.Background()).Subject("x").Send(); err == nil {
		t.Fatal("expected error sending with no recipients")
	}
}

// TestViewWithoutTemplatesAbortsSend is the diagnostics-leak regression: when
// the template engine is not loaded, Send must fail instead of mailing an
// internal error message to the recipient.
func TestViewWithoutTemplatesAbortsSend(t *testing.T) {
	m, cap := newTestMailer()
	err := m.NewMessage(context.Background()).
		To("a@b.com").Subject("s").View("welcome.html", map[string]any{"Name": "Al"}).Send()
	if err == nil {
		t.Fatal("expected error when template engine is not loaded")
	}
	if !strings.Contains(err.Error(), "welcome.html") {
		t.Errorf("error should name the template, got %v", err)
	}
	if cap.last != nil {
		t.Fatalf("message must NOT be sent on template failure, but transport got: %+v", cap.last)
	}
}

// TestViewTemplateErrorAbortsSend verifies a template execution error is
// returned from Send and the mail is not delivered with a diagnostic body.
func TestViewTemplateErrorAbortsSend(t *testing.T) {
	m, cap := newTestMailer()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad.html"), []byte(`{{template "missing"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.LoadTemplates(dir); err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	err := m.NewMessage(context.Background()).
		To("a@b.com").Subject("s").View("bad.html", nil).Send()
	if err == nil {
		t.Fatal("expected error from failing template")
	}
	if cap.last != nil {
		t.Fatalf("message must NOT be sent on template failure, but transport got: %+v", cap.last)
	}
}

// TestAttachMissingFileAbortsSend is the silent-drop regression: attaching a
// nonexistent file must fail the Send, not send the mail without it.
func TestAttachMissingFileAbortsSend(t *testing.T) {
	m, cap := newTestMailer()
	err := m.NewMessage(context.Background()).
		To("a@b.com").Subject("s").Text("hi").Attach("no/such/file.pdf").Send()
	if err == nil {
		t.Fatal("expected error for missing attachment")
	}
	if cap.last != nil {
		t.Fatal("message must NOT be sent when an attachment is missing")
	}
}

// TestHeaderCRLFRejected is the header-injection regression.
func TestHeaderCRLFRejected(t *testing.T) {
	m, cap := newTestMailer()
	err := m.NewMessage(context.Background()).
		To("a@b.com").Subject("s").Text("hi").
		Header("X-Custom", "evil\r\nBcc: attacker@evil.test").Send()
	if err == nil {
		t.Fatal("expected error for CRLF in header value")
	}
	if cap.last != nil {
		t.Fatal("message with injected header must not be sent")
	}
}

// TestSendHonorsContextCancellation verifies a cancelled message context stops
// the send before the transport is invoked.
func TestSendHonorsContextCancellation(t *testing.T) {
	m, cap := newTestMailer()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := m.NewMessage(ctx).To("a@b.com").Subject("s").Text("hi").Send()
	if err == nil {
		t.Fatal("expected error for cancelled context")
	}
	if cap.last != nil {
		t.Fatal("message must not be sent after context cancellation")
	}
}

// TestNewDefaultsToTLS verifies the secure default encryption.
func TestNewDefaultsToTLS(t *testing.T) {
	m := New(Config{})
	if m.cfg.Encryption != "tls" {
		t.Fatalf("New default encryption = %q, want tls", m.cfg.Encryption)
	}
}

// TestNewFromConfigDefaultsToTLS is the cleartext-default regression: a config
// without mail.encryption must NOT fall back to "none" (plaintext AUTH).
func TestNewFromConfigDefaultsToTLS(t *testing.T) {
	cfg := config.New()
	cfg.Set("mail.driver", "smtp")
	cfg.Set("mail.host", "smtp.example.com")
	// deliberately leave mail.encryption unset

	m := NewFromConfig(cfg)
	if m.cfg.Encryption != "tls" {
		t.Fatalf("NewFromConfig default encryption = %q, want tls (no cleartext fallback)", m.cfg.Encryption)
	}
}

// Port 587 is a STARTTLS port: defaulting it to implicit TLS times out every send.
func TestDefaultEncryptionByPort(t *testing.T) {
	for port, want := range map[int]string{587: "starttls", 465: "tls", 25: "tls"} {
		if got := New(Config{Port: port}).cfg.Encryption; got != want {
			t.Errorf("port %d: encryption = %q, want %q", port, got, want)
		}
	}
	if got := New(Config{Port: 587, Encryption: "tls"}).cfg.Encryption; got != "tls" {
		t.Errorf("explicit encryption overridden: %q", got)
	}
	cfg := config.New()
	cfg.Set("mail.port", 587)
	if got := NewFromConfig(cfg).cfg.Encryption; got != "starttls" {
		t.Errorf("NewFromConfig port 587: encryption = %q, want starttls", got)
	}
}
