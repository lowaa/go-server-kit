package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
