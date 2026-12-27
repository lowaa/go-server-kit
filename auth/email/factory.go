package email

import (
	"errors"
	"fmt"
	"log/slog"
)

// ErrUnknownBackend means Config.Backend names no Sender.
var ErrUnknownBackend = errors.New("email: unknown backend")

// New selects a Sender implementation per cfg.Backend. A missing or mistyped
// backend is an error, never a fallback: LogSender in production would write
// live links to the log and send nothing. logger is injected (nil ->
// slog.Default()) for the senders' own logging, and for the warning that
// LogSender was chosen.
func New(cfg *Config, logger *slog.Logger) (Sender, error) {
	if logger == nil {
		logger = slog.Default()
	}
	switch cfg.Backend {
	case "smtp":
		s := NewSMTPSender(cfg)
		s.logger = logger
		return s, nil
	case "log":
		logger.Warn("email is written to this log, one-time links included, and not sent: for development only", "backend", cfg.Backend)
		return LogSender{logger: logger}, nil
	default:
		return nil, fmt.Errorf("%w %q: want \"smtp\" or \"log\"", ErrUnknownBackend, cfg.Backend)
	}
}
