package otelproxy

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/auth/ratelimit"
	"github.com/lowaa/go-server-kit/privacy/telemetry"
)

// A store that stops answering holds one of a few forward slots, so it may
// do so only briefly.
func TestNewHandler_BoundsAForward(t *testing.T) {
	policy, err := telemetry.New(&telemetry.Config{ServiceName: "svc"})
	require.NoError(t, err)
	h, err := NewHandler(&Options{
		Logs:     policy,
		Limit:    &ratelimit.Config{Name: "otel_proxy", Limit: 1, Window: time.Hour, MaxKeys: 1},
		Identify: func(context.Context) *telemetry.Caller { return nil },
	})
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, h.client.Timeout)
}
