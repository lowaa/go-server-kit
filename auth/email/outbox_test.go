package email

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingSender struct {
	mu      sync.Mutex
	sent    []string
	block   chan struct{}
	failing bool
}

func (s *recordingSender) Send(_ context.Context, to, subject, body string) error {
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, to+"|"+subject+"|"+body)
	if s.failing {
		return errors.New("smtp is down")
	}
	return nil
}

func (s *recordingSender) messages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sent...)
}

func TestOutbox_CloseSendsWhatIsQueued(t *testing.T) {
	s := &recordingSender{}
	o := NewOutbox(s, &OutboxConfig{QueueSize: 4, SendTimeout: time.Second}, slog.NewTextHandler(&bytes.Buffer{}, nil))
	o.Enqueue("a@example.test", "one", "body one")
	o.Enqueue("b@example.test", "two", "body two")
	o.Close()
	assert.Equal(t, []string{"a@example.test|one|body one", "b@example.test|two|body two"}, s.messages())
}

// deadlineSender records the time its last send was given. Read it once the
// outbox is closed.
type deadlineSender struct {
	recordingSender
	given time.Duration
}

func (s *deadlineSender) Send(ctx context.Context, to, subject, body string) error {
	deadline, _ := ctx.Deadline()
	s.given = time.Until(deadline)
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.recordingSender.Send(ctx, to, subject, body)
}

// A config left empty, or with nonsense in it, still delivers.
func TestOutbox_AnUnsetConfigTakesTheDefaults(t *testing.T) {
	for name, cfg := range map[string]*OutboxConfig{
		"zero":     {},
		"negative": {QueueSize: -1, SendTimeout: -time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			s := &deadlineSender{}
			o := NewOutbox(s, cfg, slog.NewTextHandler(&bytes.Buffer{}, nil))
			assert.Equal(t, DefaultQueueSize, cap(o.queue))
			o.Enqueue("a@example.test", "one", "body one")
			o.Close()
			assert.Equal(t, []string{"a@example.test|one|body one"}, s.messages())
			assert.InDelta(t, DefaultSendTimeout, s.given, float64(DefaultSendTimeout/2))
		})
	}
}

// A request must never wait on the mail server: a full queue drops.
func TestOutbox_FullQueueDropsWithoutBlocking(t *testing.T) {
	s := &recordingSender{block: make(chan struct{})}
	var logs bytes.Buffer
	o := NewOutbox(s, &OutboxConfig{QueueSize: 1, SendTimeout: time.Second}, slog.NewTextHandler(&logs, nil))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 5; i++ {
			o.Enqueue("a@example.test", "Ada invited you", "secret-link")
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Enqueue blocked on a stuck sender")
	}
	close(s.block)
	o.Close()
	assert.Less(t, len(s.messages()), 5)
	assert.Contains(t, logs.String(), "outbox full")
	for _, private := range []string{"a@example.test", "Ada", "secret-link"} {
		assert.NotContains(t, logs.String(), private, "nothing of a dropped message is logged")
	}
}

func TestOutbox_SendFailureIsLoggedWithoutTheBody(t *testing.T) {
	s := &recordingSender{failing: true}
	var logs bytes.Buffer
	o := NewOutbox(s, &OutboxConfig{QueueSize: 1, SendTimeout: time.Second}, slog.NewTextHandler(&logs, nil))
	o.Enqueue("a@example.test", "Reset", "https://example.test/reset#token=secret")
	o.Close()
	require.Len(t, s.messages(), 1)
	assert.Contains(t, logs.String(), "smtp is down")
	assert.NotContains(t, logs.String(), "token=secret")
}

// A mail server's reply often quotes the recipient: the log has where the
// send failed and the reply's code, and none of the reply's words.
func TestOutbox_ARefusalIsLoggedByStageAndCodeAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		verb, reply string
		want        []string
	}{
		"recipient": {"RCPT", "550 <someone@example.test>: unknown user", []string{`stage="rcpt to"`, "reply_code=550"}},
		"data":      {"DATA", "554 no mail for someone@example.test", []string{"stage=data", "reply_code=554"}},
		"message":   {".", "554 no mail for someone@example.test", []string{`stage="send via smtp"`, "reply_code=554"}},
		"malformed": {"RCPT", "what someone@example.test?", []string{`stage="rcpt to"`, "malformed reply"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSMTP(t, tc.verb, tc.reply)
			var logs bytes.Buffer
			o := NewOutbox(f.sender(t, true), &OutboxConfig{QueueSize: 1, SendTimeout: 5 * time.Second}, slog.NewTextHandler(&logs, nil))
			o.Enqueue("someone@example.test", "Ada invited you", "secret-link")
			o.Close()

			for _, want := range tc.want {
				assert.Contains(t, logs.String(), want)
			}
			for _, private := range []string{"someone", "Ada", "secret-link"} {
				assert.NotContains(t, logs.String(), private)
			}
		})
	}
}

// An outbox that logged a delivered message as failed would have someone
// chase, or resend, mail that arrived.
func TestOutbox_AnAcceptedMessageIsNotLoggedAsFailed(t *testing.T) {
	f := newFakeSMTP(t, "QUIT", "")
	var logs bytes.Buffer
	o := NewOutbox(f.sender(t, true), &OutboxConfig{QueueSize: 1, SendTimeout: 5 * time.Second}, slog.NewTextHandler(&logs, nil))
	o.Enqueue("someone@example.test", "Hello", "the body")
	o.Close()

	_, data := f.received()
	assert.Contains(t, data, "the body")
	assert.Empty(t, logs.String())
}

// An app's handler can only make an error safe if it is given the error.
func TestOutbox_AnyOtherFailureIsLoggedAsTheErrorItself(t *testing.T) {
	down := errors.New("down")
	attrs := failure(&stageError{stage: "dial", err: down})
	require.Len(t, attrs, 2)
	assert.Equal(t, "dial", attrs[0].Value.String())
	logged, ok := attrs[1].Value.Any().(error)
	require.True(t, ok)
	assert.ErrorIs(t, logged, down)
}

func TestOutbox_EnqueueAfterCloseDrops(t *testing.T) {
	s := &recordingSender{}
	var logs bytes.Buffer
	o := NewOutbox(s, &OutboxConfig{QueueSize: 1, SendTimeout: time.Second}, slog.NewTextHandler(&logs, nil))
	o.Close()
	o.Enqueue("a@example.test", "Ada invited you", "body")
	o.Close()
	assert.Empty(t, s.messages())
	assert.Contains(t, logs.String(), "outbox closed")
	assert.NotContains(t, logs.String(), "a@example.test")
	assert.NotContains(t, logs.String(), "Ada")
}

// hangingSender stands in for a mail server that accepts the connection and
// then never answers: its first send blocks until the outbox gives up on
// it, as SMTPSender's connection does when its context ends.
type hangingSender struct {
	recordingSender
	hung chan struct{}
	once sync.Once
}

func (s *hangingSender) Send(ctx context.Context, to, subject, body string) error {
	first := false
	s.once.Do(func() { first = true })
	if first {
		close(s.hung)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Minute):
			return errors.New("the outbox never gave up on the send")
		}
	}
	return s.recordingSender.Send(ctx, to, subject, body)
}

// A send the mail server never answers is abandoned at the send timeout,
// logged, and the outbox goes on to serve what came after it.
func TestOutbox_AHungSendIsAbandonedAtTheTimeoutAndTheOutboxCarriesOn(t *testing.T) {
	s := &hangingSender{hung: make(chan struct{})}
	var logs syncBuffer
	const timeout = 50 * time.Millisecond
	o := NewOutbox(s, &OutboxConfig{QueueSize: 4, SendTimeout: timeout}, slog.NewTextHandler(&logs, nil))

	start := time.Now()
	o.Enqueue("stuck@example.test", "Stuck", "https://example.test/reset#token=stuck-secret")
	<-s.hung
	o.Enqueue("later@example.test", "Later", "body later")
	o.Close()
	elapsed := time.Since(start)

	assert.Equal(t, []string{"later@example.test|Later|body later"}, s.messages(), "the next message is still sent")
	assert.GreaterOrEqual(t, elapsed, timeout)
	assert.Less(t, elapsed, 10*time.Second, "abandoned at the timeout, not waited out")
	assert.Contains(t, logs.String(), "send email")
	assert.NotContains(t, logs.String(), "Stuck", "not the subject")
	assert.Contains(t, logs.String(), context.DeadlineExceeded.Error())
	assert.NotContains(t, logs.String(), "stuck-secret", "not the body")
}

// liveHandler drops a record whose context has ended, as an exporting
// handler may.
type liveHandler struct{ slog.Handler }

func (h *liveHandler) Handle(ctx context.Context, r slog.Record) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return h.Handler.Handle(ctx, r)
}

// A send that ran out of time is logged on a context that hasn't.
func TestOutbox_ATimeoutIsLoggedOnALiveContext(t *testing.T) {
	s := &hangingSender{hung: make(chan struct{})}
	var logs bytes.Buffer
	o := NewOutbox(s, &OutboxConfig{QueueSize: 1, SendTimeout: time.Millisecond}, &liveHandler{slog.NewTextHandler(&logs, nil)})
	o.Enqueue("stuck@example.test", "Stuck", "body")
	o.Close()
	assert.Contains(t, logs.String(), context.DeadlineExceeded.Error())
}

// syncBuffer is a log sink safe to read after the outbox's worker wrote to
// it from another goroutine.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
