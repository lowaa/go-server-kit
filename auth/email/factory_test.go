package email

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew_SMTPBackend(t *testing.T) {
	sender := New(&Config{Backend: "smtp", SMTPHost: "smtp.example.com", SMTPPort: "587", From: "noreply@example.com"}, nil)
	assert.IsType(t, &SMTPSender{}, sender)
}

func TestNew_LogBackend(t *testing.T) {
	sender := New(&Config{Backend: "log"}, nil)
	assert.IsType(t, LogSender{}, sender)
}

// New falls back to LogSender for any Backend other than "smtp" -- callers
// that want an unrecognized backend to be a hard error validate it
// themselves before calling New (see Config.Backend's doc comment).
func TestNew_UnknownBackendFallsBackToLog(t *testing.T) {
	sender := New(&Config{Backend: "bogus"}, nil)
	assert.IsType(t, LogSender{}, sender)
}

func TestNew_LogsToTheLoggerGivenOrTheDefault(t *testing.T) {
	var byDefault, given bytes.Buffer
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&byDefault, nil)))

	require.NoError(t, New(&Config{Backend: "log"}, nil).Send(t.Context(), "a@example.test", "one", "body"))
	require.NoError(t, New(&Config{Backend: "log"}, slog.New(slog.NewTextHandler(&given, nil))).
		Send(t.Context(), "a@example.test", "two", "body"))

	assert.Contains(t, byDefault.String(), "subject=one")
	assert.NotContains(t, byDefault.String(), "subject=two")
	assert.Contains(t, given.String(), "subject=two")
}

// LogSender writes live links, so choosing it, a mistyped backend included,
// is never silent.
func TestNew_WarnsWhenMailGoesToTheLog(t *testing.T) {
	for backend, warns := range map[string]bool{"log": true, "smpt": true, "smtp": false} {
		var logs bytes.Buffer
		New(&Config{Backend: backend}, slog.New(slog.NewTextHandler(&logs, nil)))
		if warns {
			assert.Contains(t, logs.String(), "level=WARN")
			assert.Contains(t, logs.String(), "backend="+backend)
		} else {
			assert.Empty(t, logs.String())
		}
	}
}
