package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// http.Server's zero timeouts mean no limit at all, and an unwanted change
// to one shows only under a slow client, so each is pinned here.
func TestNew_BoundsEveryPhaseOfAConnection(t *testing.T) {
	s := New("", http.NotFoundHandler(), nil)

	assert.Equal(t, 5*time.Second, s.httpServer.ReadHeaderTimeout)
	assert.Equal(t, 5*time.Second, s.httpServer.ReadTimeout)
	assert.Equal(t, 10*time.Second, s.httpServer.WriteTimeout)
	assert.Equal(t, 2*time.Minute, s.httpServer.IdleTimeout)
}

func TestNew_ShutdownTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		opts *Options
		want time.Duration
	}{
		"no options":     {nil, 15 * time.Second},
		"unset":          {&Options{}, 15 * time.Second},
		"negative":       {&Options{ShutdownTimeout: -time.Second}, 15 * time.Second},
		"set":            {&Options{ShutdownTimeout: time.Minute}, time.Minute},
		"set very short": {&Options{ShutdownTimeout: 1}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, New("", http.NotFoundHandler(), tc.opts).shutdownTimeout)
		})
	}
}

func TestNew_SetsWhatItsOptionsSay(t *testing.T) {
	type key struct{}
	s := New("", http.NotFoundHandler(), &Options{
		ReadHeaderTimeout: 1 * time.Second,
		ReadTimeout:       2 * time.Second,
		WriteTimeout:      3 * time.Second,
		IdleTimeout:       4 * time.Second,
		MaxHeaderBytes:    5,
		ErrorLog:          slog.DiscardHandler,
		BaseContext:       func(net.Listener) context.Context { return context.WithValue(context.Background(), key{}, "mine") },
	})

	assert.Equal(t, 1*time.Second, s.httpServer.ReadHeaderTimeout)
	assert.Equal(t, 2*time.Second, s.httpServer.ReadTimeout)
	assert.Equal(t, 3*time.Second, s.httpServer.WriteTimeout)
	assert.Equal(t, 4*time.Second, s.httpServer.IdleTimeout)
	assert.Equal(t, 5, s.httpServer.MaxHeaderBytes)
	require.NotNil(t, s.httpServer.ErrorLog)
	require.NotNil(t, s.httpServer.BaseContext)
	assert.Equal(t, "mine", s.httpServer.BaseContext(nil).Value(key{}))
}

// net/http takes a negative timeout, and not only a zero one, as none.
func TestNew_NoLimitIsForOneTimeoutAlone(t *testing.T) {
	s := New("", http.NotFoundHandler(), &Options{WriteTimeout: NoLimit})
	assert.Negative(t, s.httpServer.WriteTimeout)
	assert.Equal(t, 5*time.Second, s.httpServer.ReadHeaderTimeout)
	assert.Equal(t, 5*time.Second, s.httpServer.ReadTimeout)
	assert.Equal(t, 2*time.Minute, s.httpServer.IdleTimeout)

	s = New("", http.NotFoundHandler(), &Options{ReadHeaderTimeout: NoLimit, ReadTimeout: NoLimit, IdleTimeout: NoLimit})
	assert.Negative(t, s.httpServer.ReadHeaderTimeout)
	assert.Negative(t, s.httpServer.ReadTimeout)
	assert.Negative(t, s.httpServer.IdleTimeout)
	assert.Equal(t, 10*time.Second, s.httpServer.WriteTimeout)
}
