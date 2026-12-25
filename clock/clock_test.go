package clock

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestFakeTickerFiresOnAdvance(t *testing.T) {
	f := NewFake(t0)
	tk := f.NewTicker(time.Second)
	defer tk.Stop()
	f.Advance(999 * time.Millisecond)
	select {
	case <-tk.C():
		t.Fatal("ticked early")
	default:
	}
	f.Advance(time.Millisecond)
	require.Equal(t, t0.Add(time.Second), <-tk.C())
	require.Equal(t, t0.Add(time.Second), f.Now())
	f.Advance(time.Second)
	require.Equal(t, t0.Add(2*time.Second), <-tk.C())
}

func TestFakeAfterZeroFiresAtOnce(t *testing.T) {
	f := NewFake(t0)
	require.Equal(t, t0, <-f.After(0))
}

func TestFakeAfterFiresOnce(t *testing.T) {
	f := NewFake(t0)
	ch := f.After(time.Minute)
	require.Equal(t, 1, f.Waiters())
	f.Advance(time.Minute)
	<-ch
	require.Equal(t, 0, f.Waiters())
}

func TestFakeStoppedTickerDoesNotFire(t *testing.T) {
	f := NewFake(t0)
	tk := f.NewTicker(time.Second)
	tk.Stop()
	f.Advance(time.Hour)
	select {
	case <-tk.C():
		t.Fatal("stopped ticker fired")
	default:
	}
}

func TestWithDeadlineEndsWhenFakeAdvances(t *testing.T) {
	f := NewFake(t0)
	ctx, cancel := WithDeadline(t.Context(), f, t0.Add(time.Minute))
	defer cancel()
	child, stop := context.WithCancel(ctx)
	defer stop()
	f.BlockUntil(1)
	require.NoError(t, ctx.Err())
	f.Advance(time.Minute)
	<-ctx.Done()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
	<-child.Done()
	require.ErrorIs(t, child.Err(), context.DeadlineExceeded, "what derives from it ends the same way")
	cancel()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded, "cancelling after it ended changes nothing")
}

// A deadline's context ends the same ways on the wall clock and on a Fake.
func TestWithTimeoutEndsWhenFakeAdvancesPastIt(t *testing.T) {
	f := NewFake(t0)
	f.Advance(time.Hour) // the timeout runs from the clock's now, not from t0
	ctx, cancel := WithTimeout(t.Context(), f, time.Minute)
	defer cancel()
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	require.Equal(t, t0.Add(time.Hour+time.Minute), deadline)
	f.BlockUntil(1)
	f.Advance(time.Minute - time.Nanosecond)
	require.NoError(t, ctx.Err())
	f.Advance(time.Nanosecond)
	<-ctx.Done()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}

func TestWithTimeoutTakesNilAsTheWallClock(t *testing.T) {
	before := time.Now()
	ctx, cancel := WithTimeout(t.Context(), nil, time.Hour)
	after := time.Now()
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	require.False(t, deadline.Before(before.Add(time.Hour)))
	require.False(t, deadline.After(after.Add(time.Hour)))
	cancel()
	require.ErrorIs(t, ctx.Err(), context.Canceled)

	// A timeout already past ends the context at once, with no waiting.
	ctx, cancel = WithTimeout(t.Context(), nil, -time.Second)
	defer cancel()
	<-ctx.Done()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}

func TestWithDeadlineEndsAsTheStandardLibrarys(t *testing.T) {
	for name, c := range map[string]Clock{"real": Real{}, "fake": NewFake(t0)} {
		t.Run(name, func(t *testing.T) {
			at := c.Now().Add(time.Hour)

			ctx, cancel := WithDeadline(t.Context(), c, at)
			got, ok := ctx.Deadline()
			require.True(t, ok)
			require.Equal(t, at, got)
			require.NoError(t, ctx.Err())
			cancel()
			require.ErrorIs(t, ctx.Err(), context.Canceled, "cancelled")
			require.ErrorIs(t, context.Cause(ctx), context.Canceled)

			parent, end := context.WithCancelCause(t.Context())
			why := errors.New("why")
			ctx, cancel = WithDeadline(parent, c, at)
			defer cancel()
			end(why)
			require.ErrorIs(t, ctx.Err(), context.Canceled, "the parent cancelled")
			require.ErrorIs(t, context.Cause(ctx), why)

			parent, end = context.WithCancelCause(t.Context())
			end(context.DeadlineExceeded)
			ctx, cancel = WithDeadline(parent, c, c.Now().Add(-time.Second))
			defer cancel()
			require.ErrorIs(t, ctx.Err(), context.Canceled, "a parent cancelled before, with a deadline for its cause")
			require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
			select {
			case <-ctx.Done():
			default:
				require.Fail(t, "the parent ended before it was made")
			}

			ctx, cancel = WithDeadline(t.Context(), c, c.Now().Add(-time.Second))
			defer cancel()
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded, "already past")
			require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)

			early, stop := context.WithDeadline(t.Context(), c.Now().Add(time.Minute))
			defer stop()
			ctx, cancel = WithDeadline(early, c, c.Now().Add(24*time.Hour))
			defer cancel()
			parentAt, _ := early.Deadline()
			got, _ = ctx.Deadline()
			require.Equal(t, parentAt, got, "the parent's earlier deadline")
		})
	}
}

func TestRealTicks(t *testing.T) {
	tk := Real{}.NewTicker(time.Millisecond)
	defer tk.Stop()
	<-tk.C()
}

func TestFuncIsNow(t *testing.T) {
	var c Clock = Func(func() time.Time { return t0 })
	require.Equal(t, t0, c.Now())
}
