package rpc_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/clock"
	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
)

// script is a feed that gives its messages, then its end; nil waits for ctx.
type script struct {
	ctx      context.Context
	messages []string
	end      error
}

func (s *script) Receive() (string, error) {
	if len(s.messages) > 0 {
		m := s.messages[0]
		s.messages = s.messages[1:]
		return m, nil
	}
	if s.end == nil {
		<-s.ctx.Done()
		return "", s.ctx.Err()
	}
	return "", s.end
}

func (*script) Close() error { return nil }

var errLost = connect.NewError(connect.CodeUnavailable, "lost")

// following follows feeds one after another.
func following(clk clock.Clock, got *[]string, lost chan<- error, feeds ...*script) *rpc.Follower[string] {
	return &rpc.Follower[string]{
		Clock: clk, RetryEvery: time.Second, RetryMax: 4 * time.Second, Quiet: time.Hour,
		Open: func(ctx context.Context) (rpc.Received[string], error) {
			f := feeds[0]
			feeds = feeds[1:]
			if f.messages == nil && f.end != nil {
				return nil, f.end
			}
			f.ctx = ctx
			return f, nil
		},
		Each: func(m string) error {
			*got = append(*got, m)
			return nil
		},
		Lost: func(err error) { lost <- err },
	}
}

// retryClock tells of each wait to try again once it has begun. The quiet
// watch of an earlier feed leaves its own timer behind, so counting timers
// can't.
type retryClock struct {
	*clock.Fake
	waits chan time.Duration
}

func (c *retryClock) After(d time.Duration) <-chan time.Time {
	ch := c.Fake.After(d)
	if d != time.Hour { // following's Quiet
		c.waits <- d
	}
	return ch
}

func TestFollower_ReopensALostFeedWaitingLongerEachTime(t *testing.T) {
	clk := &retryClock{Fake: clock.NewFake(time.Unix(0, 0)), waits: make(chan time.Duration, 1)}
	var got []string
	lost := make(chan error)
	down := &script{end: errLost}
	f := following(clk, &got, lost, &script{messages: []string{"a"}, end: errLost}, down, down, down, down,
		&script{messages: []string{"b"}, end: errLost}, &script{messages: []string{"c"}, end: io.EOF})
	done := make(chan error, 1)
	go func() { done <- f.Run(t.Context()) }()

	// It starts again from the first wait once something was heard.
	for _, wait := range []time.Duration{1, 2, 4, 4, 4, 1} {
		require.ErrorIs(t, <-lost, errLost)
		require.Equal(t, wait*time.Second, <-clk.waits)
		clk.Advance(wait * time.Second)
	}
	require.NoError(t, <-done, "the server ended it")
	assert.Equal(t, []string{"a", "b", "c"}, got)
}

func TestFollower_AQuietFeedIsLost(t *testing.T) {
	clk := clock.NewFake(time.Unix(0, 0))
	var got []string
	lost := make(chan error, 1)
	f := following(clk, &got, lost, &script{}, &script{messages: []string{"a"}, end: io.EOF})
	f.Quiet = 0 // the default
	done := make(chan error, 1)
	go func() { done <- f.Run(t.Context()) }()
	clk.BlockUntil(1)
	clk.Advance(3*rpc.DefaultHeartbeat - 1)
	assert.Empty(t, lost)
	clk.Advance(1)
	require.ErrorContains(t, <-lost, "went quiet")
	clk.BlockUntil(1)
	clk.Advance(time.Second)
	require.NoError(t, <-done)
	assert.Equal(t, []string{"a"}, got)
}

func TestFollower_EndsWhenTheServerRefuses(t *testing.T) {
	for _, code := range []connect.Code{
		connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAlreadyExists, connect.CodePermissionDenied,
		connect.CodeFailedPrecondition, connect.CodeOutOfRange, connect.CodeUnimplemented, connect.CodeUnauthenticated,
	} {
		var got []string
		refused := connect.NewError(code, "no")
		f := following(nil, &got, nil, &script{end: refused})
		f.Lost = nil
		require.ErrorIs(t, f.Run(t.Context()), refused)
	}
}

func TestFollower_EndsWithEachsOwnError(t *testing.T) {
	var got []string
	own := connect.NewError(connect.CodeUnavailable, "the app's own, not the feed's")
	f := following(nil, &got, nil, &script{messages: []string{"a"}, end: errLost})
	f.Each = func(string) error { return own }
	require.Equal(t, error(own), f.Run(t.Context()))
}

func TestFollower_EndsWithItsContext(t *testing.T) {
	// While a feed is open.
	ctx, cancel := context.WithCancel(t.Context())
	var got []string
	f := following(nil, &got, nil, &script{messages: []string{"a"}})
	f.Each = func(string) error { cancel(); return nil }
	require.NoError(t, f.Run(ctx))

	// While waiting to open one again.
	ctx, cancel = context.WithCancel(t.Context())
	f = following(clock.NewFake(time.Unix(0, 0)), &got, nil, &script{end: errors.New("refused connection")})
	f.Lost = func(error) { time.AfterFunc(time.Millisecond, cancel) }
	require.NoError(t, f.Run(ctx))
}

// Through a real server: a feed cut by a restart resumes at the cursor.
func TestFollower_ResumesFromTheCursor(t *testing.T) {
	f := newFeeding(t)
	client := f.Client(t, f.Listen(t, false))
	cursor := "start"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opened := 0
	follower := &rpc.Follower[*notesv1.WatchNotesResponse]{
		RetryEvery: time.Millisecond,
		Open: func(ctx context.Context) (rpc.Received[*notesv1.WatchNotesResponse], error) {
			opened++
			return client.WatchNotes(ctx, &notesv1.WatchNotesRequest{Cursor: cursor})
		},
		Each: func(m *notesv1.WatchNotesResponse) error {
			if m.GetNote() != nil {
				cursor = m.GetCursor()
				f.Server.EndStreams()
			}
			return nil
		},
		Lost: func(err error) {
			if opened == 2 {
				cancel()
			}
		},
	}
	f.batches <- []*notesv1.WatchNotesResponse{noteAt("8")}
	require.NoError(t, follower.Run(ctx))
	assert.Equal(t, "start", <-f.asked)
	assert.Equal(t, "8", <-f.asked)
}

func TestFollower_EndsAtACursorTheServerCannotResume(t *testing.T) {
	f := newFeeding(t)
	client := f.Client(t, f.Listen(t, false))
	follower := &rpc.Follower[*notesv1.WatchNotesResponse]{
		Open: func(ctx context.Context) (rpc.Received[*notesv1.WatchNotesResponse], error) {
			return client.WatchNotes(ctx, &notesv1.WatchNotesRequest{Cursor: "too old"})
		},
		Each: func(*notesv1.WatchNotesResponse) error { return nil },
		Lost: func(err error) { t.Errorf("tried again after %v", err) },
	}
	require.ErrorIs(t, follower.Run(t.Context()), rpc.ErrInvalidCursor)
}
