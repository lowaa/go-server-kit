package rpc

import (
	"context"
	"time"

	"github.com/lowaa/go-server-kit/clock"
)

// DefaultHeartbeat is how often a quiet feed says it is still there.
const DefaultHeartbeat = 15 * time.Second

// Feed is a server stream that goes on until its caller leaves: M is the
// stream's response message.
type Feed[M any] struct {
	// Next is what has come since the last time it was asked, from the
	// request's cursor on the first. When there is nothing, it returns a
	// channel that is ready once there is; nil has it asked every heartbeat.
	// Each message carries the cursor to resume from after it.
	Next func(ctx context.Context) (batch []M, wake <-chan struct{}, err error)
	// Heartbeat is the message that says only that the feed is alive. The
	// first goes out at once, so that a client knows it is connected.
	Heartbeat func() M
	// Every is how long a feed may be silent: DefaultHeartbeat.
	Every time.Duration
}

// ServeFeed sends f with send, the stream's Send method. It returns once the
// caller goes, may no longer have it, or the server is stopping.
func ServeFeed[M any](ctx context.Context, send func(M) error, f *Feed[M]) error {
	every := f.Every
	if every <= 0 {
		every = DefaultHeartbeat
	}
	clk := clock.Clock(clock.Real{})
	if call := CallFrom(ctx); call != nil {
		clk = call.clock
	}
	if err := send(f.Heartbeat()); err != nil {
		return err
	}
	for {
		batch, wake, err := f.Next(ctx)
		if err != nil {
			return err
		}
		for _, m := range batch {
			if err := send(m); err != nil {
				return err
			}
		}
		if len(batch) > 0 {
			continue
		}
		select {
		case <-wake:
		case <-clk.After(every):
			if err := send(f.Heartbeat()); err != nil {
				return err
			}
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}
