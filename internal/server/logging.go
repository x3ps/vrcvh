package server

import (
	"errors"
	"log/slog"
	"os"

	"vrcvh/internal/api"
)

func (s *Server) setupLogging() {
	var level slog.Level
	level.UnmarshalText([]byte(s.C.Logging.Level))
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewTextHandler(os.Stderr, opts)
	if s.C.Logging.Format == "json" {
		h = slog.NewJSONHandler(os.Stderr, opts)
	}
	s.logger = slog.New(h)
}

// Only static route patterns and numeric status codes are eligible for logging.
func (s *Server) logAction(pattern string, err error) {
	status := 200
	level := slog.LevelInfo
	if err != nil {
		status = 500
		level = slog.LevelWarn
		var e *api.Error
		if errors.As(err, &e) {
			status = e.Status
		}
		if status >= 500 {
			level = slog.LevelError
		}
	}
	s.logger.Log(s.pool.ctx, level, "request", "operation", pattern, "status", status)
}
