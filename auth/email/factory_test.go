package email

import (
	"bytes"
	"log/slog"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew_SMTPBackend(t *testing.T) {
	sender, err := New(&Config{Backend: "smtp", SMTPHost: "smtp.example.com", SMTPPort: "587", From: "noreply@example.com"}, nil)
	require.NoError(t, err)
	assert.IsType(t, &SMTPSender{}, sender)
}

func TestNew_LogBackend(t *testing.T) {
	sender, err := New(&Config{Backend: "log"}, nil)
	require.NoError(t, err)
	assert.IsType(t, LogSender{}, sender)
}

// A mistyped or forgotten backend must not become the one that writes live
// links to the log.
func TestNew_RefusesAnUnknownBackend(t *testing.T) {
	for _, backend := range []string{"smpt", "", "SMTP"} {
		sender, err := New(&Config{Backend: backend}, nil)
		require.ErrorIs(t, err, ErrUnknownBackend)
		require.ErrorContains(t, err, strconv.Quote(backend))
		assert.Nil(t, sender)
	}
}

func TestNew_LogsToTheLoggerGivenOrTheDefault(t *testing.T) {
	var byDefault, given bytes.Buffer
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&byDefault, nil)))

	toDefault, err := New(&Config{Backend: "log"}, nil)
	require.NoError(t, err)
	require.NoError(t, toDefault.Send(t.Context(), "a@example.test", "one", "body"))
	toGiven, err := New(&Config{Backend: "log"}, slog.New(slog.NewTextHandler(&given, nil)))
	require.NoError(t, err)
	require.NoError(t, toGiven.Send(t.Context(), "a@example.test", "two", "body"))

	assert.Contains(t, byDefault.String(), "subject=one")
	assert.NotContains(t, byDefault.String(), "subject=two")
	assert.Contains(t, given.String(), "subject=two")
}

// LogSender writes live links, so choosing it is never silent.
func TestNew_WarnsWhenMailGoesToTheLog(t *testing.T) {
	for backend, warns := range map[string]bool{"log": true, "smtp": false} {
		var logs bytes.Buffer
		_, err := New(&Config{Backend: backend}, slog.New(slog.NewTextHandler(&logs, nil)))
		require.NoError(t, err)
		if warns {
			assert.Contains(t, logs.String(), "level=WARN")
			assert.Contains(t, logs.String(), "backend="+backend)
		} else {
			assert.Empty(t, logs.String())
		}
	}
}
