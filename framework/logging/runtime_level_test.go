package logging_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/onipixel/oniworks/framework/logging"
)

// TestSetLevelAtRuntime verifies the level can be raised/lowered after New.
func TestSetLevelAtRuntime(t *testing.T) {
	var buf bytes.Buffer
	log := logging.New(logging.Config{Level: "info", Format: "json", Output: &buf})

	log.Debug("hidden debug")
	if strings.Contains(buf.String(), "hidden debug") {
		t.Fatal("debug should be filtered at info level")
	}

	logging.SetLevel(slog.LevelDebug)
	log.Debug("visible debug")
	if !strings.Contains(buf.String(), "visible debug") {
		t.Fatal("debug should appear after SetLevel(debug)")
	}

	logging.SetLevelString("error")
	buf.Reset()
	log.Warn("hidden warn")
	if strings.Contains(buf.String(), "hidden warn") {
		t.Fatal("warn should be filtered after SetLevelString(error)")
	}
	logging.SetLevel(slog.LevelInfo) // restore for other tests
}

// TestDevEnvDefaultsToTextFormat is the doc-mismatch regression: with no
// explicit Format, dev environments get text output, others get JSON.
func TestDevEnvDefaultsToTextFormat(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	var buf bytes.Buffer
	log := logging.New(logging.Config{Output: &buf})
	log.Info("dev message")
	var m map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &m) == nil {
		t.Fatalf("dev default should be text, got JSON: %q", buf.String())
	}

	t.Setenv("APP_ENV", "production")
	buf.Reset()
	log = logging.New(logging.Config{Output: &buf})
	log.Info("prod message")
	if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &m); err != nil {
		t.Fatalf("prod default should be JSON, got: %q", buf.String())
	}
}

// TestUnknownLevelWarns verifies an unrecognized level string is not silently
// mapped to info.
func TestUnknownLevelWarns(t *testing.T) {
	var buf bytes.Buffer
	logging.New(logging.Config{Level: "verbose", Format: "json", Output: &buf})
	if !strings.Contains(buf.String(), "unknown level") {
		t.Fatalf("expected warning about unknown level, got: %q", buf.String())
	}
}
