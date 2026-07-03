package secrets

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestEmptyAppKeyWarnsLoudly is the silent-ephemeral-key regression: creating
// a Manager without an APP_KEY must log a warning that the key is ephemeral.
func TestEmptyAppKeyWarnsLoudly(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	m, err := New("")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if m == nil {
		t.Fatal("nil manager")
	}
	out := buf.String()
	if !strings.Contains(out, "EPHEMERAL") || !strings.Contains(out, "WARN") {
		t.Fatalf("expected loud ephemeral-key warning, got: %q", out)
	}

	// A configured key must not warn.
	buf.Reset()
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(key); err != nil {
		t.Fatalf("New with generated key: %v", err)
	}
	if strings.Contains(buf.String(), "EPHEMERAL") {
		t.Fatalf("configured key should not warn, got: %q", buf.String())
	}
}
