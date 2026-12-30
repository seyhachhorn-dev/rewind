// Package logging configures rewind's structured diagnostic logger.
//
// Logs are diagnostics for developers and go to stderr. Command results go
// to stdout. Never pass secret values (tokens, passwords, file contents of
// sensitive files) as log attributes.
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
)

// EnvLevel is the environment variable that sets the default log level.
const EnvLevel = "REWIND_LOG_LEVEL"

// ParseLevel converts "debug", "info", "warn", or "error" to a slog.Level.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "", "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid log level %q (want debug, info, warn, or error)", s)
	}
}

// New returns a text logger that writes records at or above level to w.
func New(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
}
