// Package logging provides structured logging helpers built on top of log/slog.
// It configures the global logger with JSON or text output and log levels
// (adjustable at runtime via SetLevel), and provides a ContextLogger for
// per-request IDs. Log output goes to the configured writer (default stderr);
// pipe it to your process supervisor or a log shipper for rotation/retention.
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
)

// Config configures the logger.
type Config struct {
	// Level is the minimum log level: "debug", "info", "warn", "error" (default: "info").
	Level string
	// Format is "json" or "text". When empty it defaults to "text" in dev
	// environments (APP_ENV of "local", "dev", "development" or "debug") and
	// "json" otherwise.
	Format string
	// Output is the writer to send logs to (default: os.Stderr).
	Output io.Writer
	// AddSource includes caller file:line in each log record.
	AddSource bool
}

// contextKey is unexported to avoid collisions.
type contextKey struct{ name string }

var requestIDKey = contextKey{"request_id"}
var loggerKey = contextKey{"logger"}

// levelVar is the runtime-adjustable minimum level used by loggers created by
// New. Change it with SetLevel / SetLevelString.
var levelVar = new(slog.LevelVar)

// New creates a slog.Logger from config and sets it as the global logger.
// The level can be changed later at runtime with SetLevel.
func New(cfg Config) *slog.Logger {
	level, known := parseLevel(cfg.Level)
	levelVar.Set(level)
	out := cfg.Output
	if out == nil {
		out = os.Stderr
	}

	opts := &slog.HandlerOptions{
		Level:     levelVar,
		AddSource: cfg.AddSource,
	}

	format := strings.ToLower(cfg.Format)
	if format == "" {
		if isDevEnv(os.Getenv("APP_ENV")) {
			format = "text"
		} else {
			format = "json"
		}
	}

	var h slog.Handler
	if format == "text" {
		h = slog.NewTextHandler(out, opts)
	} else {
		h = slog.NewJSONHandler(out, opts)
	}

	log := slog.New(h)
	slog.SetDefault(log)
	if !known {
		log.Warn("logging: unknown level, defaulting to info", "level", cfg.Level)
	}
	return log
}

// SetLevel changes the minimum log level at runtime for all loggers created
// by New.
func SetLevel(level slog.Level) {
	levelVar.Set(level)
}

// SetLevelString changes the minimum log level at runtime from a string
// ("debug", "info", "warn", "error"). Unknown values default to info and log
// a warning.
func SetLevelString(s string) {
	level, known := parseLevel(s)
	if !known {
		slog.Warn("logging: unknown level, defaulting to info", "level", s)
	}
	levelVar.Set(level)
}

// WithRequestID returns a context and logger enriched with the request ID.
func WithRequestID(ctx context.Context, log *slog.Logger, id string) (context.Context, *slog.Logger) {
	enriched := log.With("request_id", id)
	ctx = context.WithValue(ctx, requestIDKey, id)
	ctx = context.WithValue(ctx, loggerKey, enriched)
	return ctx, enriched
}

// FromContext retrieves the logger from context, falling back to slog.Default().
func FromContext(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(loggerKey).(*slog.Logger); ok {
		return l
	}
	return slog.Default()
}

// RequestID retrieves the request ID from context.
func RequestID(ctx context.Context) string {
	if id, ok := ctx.Value(requestIDKey).(string); ok {
		return id
	}
	return ""
}

// isDevEnv reports whether env names a development environment, mirroring
// errors.HandlerForEnv.
func isDevEnv(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "local", "dev", "development", "debug":
		return true
	}
	return false
}

// parseLevel maps a level string to a slog.Level. The second return value
// reports whether the input was a recognized level (empty counts as
// recognized: it's the documented "default to info" case).
func parseLevel(s string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, true
	case "info", "":
		return slog.LevelInfo, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return slog.LevelInfo, false
	}
}
