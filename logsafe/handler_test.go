package logsafe_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/logsafe"
)

type lazy struct{ err error }

func (l lazy) LogValue() slog.Value { return slog.AnyValue(l.err) }

func TestHandlerMakesEveryErrorSafe(t *testing.T) {
	var buf bytes.Buffer
	refused := refusal()
	logger := slog.New(logsafe.NewHandler(slog.NewJSONHandler(&buf, nil))).With("first", refused).WithGroup("g")
	logger.Error("send email",
		"err", fmt.Errorf("send: %w", refused),
		slog.Group("inner", "cause", refused, "kept", "words"),
		"lazy", lazy{refused},
		"n", 3)
	line := buf.String()
	assert.Contains(t, line, `"level":"ERROR","msg":"send email","first":"smtp: reply 550",`+
		`"g":{"err":"send: smtp: reply 550","inner":{"cause":"smtp: reply 550","kept":"words"},"lazy":"smtp: reply 550","n":3}}`)
	assert.NotContains(t, line, canary)
}

func TestHandlerPassesOnAnErrorWithNothingToUnwrap(t *testing.T) {
	next := &recorder{Handler: slog.DiscardHandler}
	r := slog.Record{Message: "m"}
	r.AddAttrs(slog.Any("err", fmt.Errorf("send: %w", refusal())))
	require.NoError(t, logsafe.NewHandler(next).Handle(t.Context(), r))

	next.got.Attrs(func(a slog.Attr) bool {
		err, ok := a.Value.Any().(error)
		require.True(t, ok, "next can still tell it is an error")
		require.EqualError(t, err, "send: smtp: reply 550")
		assert.NoError(t, errors.Unwrap(err))
		return true
	})
	assert.Equal(t, 1, next.got.NumAttrs())
}

type recorder struct {
	slog.Handler
	got slog.Record
}

func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	r.got = rec
	return nil
}

func TestHandlerHasNextsLevel(t *testing.T) {
	h := logsafe.NewHandler(slog.NewJSONHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelWarn}))
	assert.False(t, h.Enabled(t.Context(), slog.LevelInfo))
	assert.True(t, h.Enabled(t.Context(), slog.LevelWarn))
}
