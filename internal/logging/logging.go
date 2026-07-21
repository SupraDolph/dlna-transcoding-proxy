// Package logging provides a single shared *slog.Logger for the process.
//
// The original brief suggested zerolog; we use the stdlib log/slog instead
// (Go 1.21+) to keep the project dependency-free. Swap New() for a zerolog
// adapter later if structured-sink requirements grow beyond stdout JSON.
package logging

import (
	"log/slog"
	"os"
)

// New returns a JSON structured logger writing to stderr at the given level.
// level: "debug", "info" (default), "warn", "error".
func New(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	h := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl})
	return slog.New(h)
}
