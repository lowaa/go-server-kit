package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lowaa/go-server-kit/clock"
)

// Received is a server stream as its client reads it: what a generated
// client's method returns.
type Received[M any] interface {
	Receive() (M, error)
	Close() error
}

// Follower reads a server's feed through restarts and lost connections.
type Follower[M any] struct {
	// Open opens the feed from the cursor the app has got to: it is called
	// again each time the feed is lost.
	Open func(ctx context.Context) (Received[M], error)
	// Each is given every message, heartbeats included, and is where the app
	// remembers the cursor. An error from it ends the follow.
	Each func(m M) error
	// Quiet is how long a feed may be silent before it counts as lost: three
	// DefaultHeartbeats.
	Quiet time.Duration
	// RetryEvery and RetryMax bound the wait before opening it again, which
	// doubles from one to the other: 1 and 30 seconds.
	RetryEvery, RetryMax time.Duration
	// Lost is told each time the feed is lost, or can't be opened; nil says
	// nothing.
	Lost  func(err error)
	Clock clock.Clock
}

var errQuiet = errors.New("rpc: the feed went quiet")

// Run follows until ctx ends or the server ends the feed, which are no error,
// Each fails, or the server refuses the feed: a caller who must sign in
// again, say, or a cursor that is too old.
func (f *Follower[M]) Run(ctx context.Context) error {
	clk := clock.Or(f.Clock)
	first, longest := orDefault(f.RetryEvery, time.Second), orDefault(f.RetryMax, 30*time.Second)
	wait := first
	for {
		heard, err := f.once(ctx, clk)
		if ctx.Err() != nil || err == nil {
			return nil
		}
		if own := (*eachError)(nil); errors.As(err, &own) {
			return own.err
		}
		if !passing(err) {
			return err
		}
		if f.Lost != nil {
			f.Lost(err)
		}
		if heard {
			wait = first
		}
		select {
		case <-ctx.Done():
			return nil
		case <-clk.After(wait):
		}
		wait = min(2*wait, longest)
	}
}

func orDefault(d, otherwise time.Duration) time.Duration {
	if d <= 0 {
		return otherwise
	}
	return d
}

// eachError is the app's own, whatever error it wraps.
type eachError struct{ err error }

func (e *eachError) Error() string { return e.err.Error() }

// once reads the feed until it ends; heard is whether anything came.
func (f *Follower[M]) once(ctx context.Context, clk clock.Clock) (heard bool, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	alive := make(chan struct{})
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-alive:
			case <-clk.After(orDefault(f.Quiet, 3*DefaultHeartbeat)):
				cancel(errQuiet)
				return
			}
		}
	}()
	stream, err := f.Open(ctx)
	if err != nil {
		return false, quietOr(ctx, err)
	}
	defer func() { _ = stream.Close() }()
	for {
		m, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return heard, nil
		}
		if err != nil {
			return heard, quietOr(ctx, err)
		}
		heard = true
		select {
		case alive <- struct{}{}:
		case <-ctx.Done():
		}
		if err := f.Each(m); err != nil {
			return heard, &eachError{err}
		}
	}
}

func quietOr(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), errQuiet) {
		return fmt.Errorf("%w: %w", errQuiet, err)
	}
	return err
}

// passing reports whether err may be gone by the next try: the connection or
// the server failing, rather than refusing.
func passing(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAlreadyExists, connect.CodePermissionDenied,
		connect.CodeFailedPrecondition, connect.CodeOutOfRange, connect.CodeUnimplemented, connect.CodeUnauthenticated:
		return false
	}
	return true
}
