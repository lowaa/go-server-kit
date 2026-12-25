package clock

import (
	"context"
	"sync"
	"time"
)

// WithDeadline is context.WithDeadline measured on c: a context's own
// deadline runs on the wall clock, which a Fake does not move. On any clock
// the context ends as context.WithDeadline's does: with
// context.DeadlineExceeded once the deadline passes, context.Canceled when
// cancelled, or the parent's error.
func WithDeadline(parent context.Context, c Clock, deadline time.Time) (context.Context, context.CancelFunc) {
	// The wall clock has a native deadline, which frees its timer when the
	// context ends early.
	if _, ok := c.(Real); ok {
		return context.WithDeadline(parent, deadline)
	}
	inner, end := context.WithCancelCause(parent)
	ctx := &deadlineCtx{inner: inner, deadline: deadline, done: make(chan struct{})}
	context.AfterFunc(inner, ctx.finish)
	cancel := func() {
		end(nil)
		ctx.finish()
	}
	expire := func() {
		ctx.expire(end)
		ctx.finish()
	}
	d := deadline.Sub(c.Now())
	if d <= 0 {
		expire()
		return ctx, cancel
	}
	timer := c.After(d)
	go func() {
		select {
		case <-timer:
			expire()
		case <-inner.Done():
		}
	}()
	return ctx, cancel
}

// WithTimeout is WithDeadline at d from c's now: context.WithTimeout
// measured on c. A nil c is the wall clock.
func WithTimeout(parent context.Context, c Clock, d time.Duration) (context.Context, context.CancelFunc) {
	c = Or(c)
	return WithDeadline(parent, c, c.Now().Add(d))
}

// deadlineCtx is a deadline a clock other than the wall clock ends.
//
// inner, a context.WithCancelCause, holds the parent's values and the Cause,
// but would report Canceled, so this ends its own Done with the right Err.
// That Done not being inner's also keeps contexts derived from this one from
// attaching to inner directly and copying inner's Canceled.
type deadlineCtx struct {
	inner    context.Context
	deadline time.Time
	once     sync.Once
	done     chan struct{}
	err      error

	mu      sync.Mutex
	expired bool // c's own deadline, not its parent or cancel, ended inner
}

// expire ends inner at c's deadline. A parent that ended first decides how c
// ends, as with the standard library's; so does one cancelled with a cause
// of its own as this does it.
func (c *deadlineCtx) expire(end context.CancelCauseFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	running := c.inner.Err() == nil
	end(context.DeadlineExceeded)
	c.expired = running && context.Cause(c.inner) == context.DeadlineExceeded //nolint:errorlint // the sentinel just set
}

// finish ends c, once, with inner's error, or DeadlineExceeded when c's own
// deadline is what ended inner. It runs on every path that ends c, and
// whenever c is looked at after inner has ended: AfterFunc tells it of the
// parent's end only on a goroutine of its own, later.
func (c *deadlineCtx) finish() {
	c.once.Do(func() {
		c.mu.Lock()
		expired := c.expired
		c.mu.Unlock()
		c.err = c.inner.Err()
		if expired {
			c.err = context.DeadlineExceeded
		}
		close(c.done)
	})
}

// sync finishes c if inner has ended, so that c is never seen still running
// after its parent has ended.
func (c *deadlineCtx) sync() {
	if c.inner.Err() != nil {
		c.finish()
	}
}

func (c *deadlineCtx) Done() <-chan struct{} {
	c.sync()
	return c.done
}

func (c *deadlineCtx) Err() error {
	c.sync()
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

func (c *deadlineCtx) Value(key any) any { return c.inner.Value(key) }

func (c *deadlineCtx) Deadline() (time.Time, bool) {
	if d, ok := c.inner.Deadline(); ok && d.Before(c.deadline) {
		return d, true
	}
	return c.deadline, true
}
