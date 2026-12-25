package email

import (
	"context"
	"errors"
	"log/slog"
	"net/textproto"
	"sync"
	"time"
)

// Outbox sends email from a background worker, never from the request that
// asked for it.
//
// Not for throughput: a request that sends mail for a registered address
// and not for an unknown one would take a mail server's round trip longer,
// and that difference answers the question uniform responses are there to
// hide. A mail server that is down is also then a logged failure rather
// than a failed request.
//
// The queue lives in memory, so mail queued when the process dies is lost;
// the link can be asked for again.
//
// Its log never has a message's recipient, subject (which can carry a
// person's name, as an invitation's does) or body, nor a mail server's
// words. A Sender of the app's own is logged by the error it returns, as an
// error value: what that quotes is for it, or the log handler, to leave out.
type Outbox struct {
	sender  Sender
	logger  *slog.Logger
	timeout time.Duration

	mu     sync.Mutex
	closed bool
	queue  chan outboxMessage
	done   chan struct{}
}

type outboxMessage struct {
	to, subject, body string
}

const (
	DefaultQueueSize   = 256
	DefaultSendTimeout = 30 * time.Second
)

// OutboxConfig sizes the queue and bounds each send. Its zero value works:
// taken literally, no queue and no time to send would drop every message.
type OutboxConfig struct {
	// QueueSize is how many messages may wait. Zero or less means
	// DefaultQueueSize.
	QueueSize int
	// SendTimeout bounds each send. Zero or less means DefaultSendTimeout.
	SendTimeout time.Duration
}

func NewOutbox(sender Sender, cfg *OutboxConfig, logHandler slog.Handler) *Outbox {
	queueSize, timeout := cfg.QueueSize, cfg.SendTimeout
	if queueSize <= 0 {
		queueSize = DefaultQueueSize
	}
	if timeout <= 0 {
		timeout = DefaultSendTimeout
	}
	o := &Outbox{
		sender:  sender,
		logger:  slog.New(logHandler),
		timeout: timeout,
		queue:   make(chan outboxMessage, queueSize),
		done:    make(chan struct{}),
	}
	go o.run()
	return o
}

// Enqueue never blocks: a full queue drops the message, logged, rather
// than stall the request -- stalling would bring back the timing
// difference the outbox exists to remove.
func (o *Outbox) Enqueue(to, subject, body string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		o.logger.Error("email dropped: outbox closed")
		return
	}
	select {
	case o.queue <- outboxMessage{to: to, subject: subject, body: body}:
	default:
		o.logger.Error("email dropped: outbox full")
	}
}

// Close stops taking mail and waits for what is queued to be sent.
func (o *Outbox) Close() {
	o.mu.Lock()
	if !o.closed {
		o.closed = true
		close(o.queue)
	}
	o.mu.Unlock()
	<-o.done
}

func (o *Outbox) run() {
	defer close(o.done)
	for m := range o.queue {
		ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
		if err := o.sender.Send(ctx, m.to, m.subject, m.body); err != nil {
			// Not the send's context: its time may be what ran out.
			o.logger.LogAttrs(context.Background(), slog.LevelError, "send email", failure(err)...)
		}
		cancel()
	}
}

// failure is what the log may say of a failed send. A mail server often
// quotes the recipient in its reply ("550 <someone@example.com>: unknown
// user"), so a reply is logged by its code.
func failure(err error) []slog.Attr {
	var attrs []slog.Attr
	if at := (*stageError)(nil); errors.As(err, &at) {
		attrs = append(attrs, slog.String("stage", at.stage))
	}
	if reply := (*textproto.Error)(nil); errors.As(err, &reply) {
		return append(attrs, slog.Int("reply_code", reply.Code), slog.String("err", "refused by the mail server"))
	}
	if malformed := textproto.ProtocolError(""); errors.As(err, &malformed) {
		return append(attrs, slog.String("err", "malformed reply from the mail server"))
	}
	return append(attrs, slog.Any("err", err))
}
