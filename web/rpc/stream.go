package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
)

// deadlines are one call's hold on its connection. Each is on only while
// something is being read or written: an expired read deadline cancels an
// HTTP/1 call at work, and an expired write deadline resets a quiet HTTP/2
// stream.
type deadlines struct {
	// rc is nil for a call that didn't come over HTTP.
	rc     *http.ResponseController
	limits *Limits
}

func (d *deadlines) read(within time.Duration) error {
	if d.rc == nil {
		return nil
	}
	return d.rc.SetReadDeadline(deadline(within))
}

func (d *deadlines) write(within time.Duration) error {
	if d.rc == nil {
		return nil
	}
	return d.rc.SetWriteDeadline(deadline(within))
}

// deadline is that far from now, by the clock connections go by; none for
// zero.
func deadline(within time.Duration) time.Time {
	if within == 0 {
		return time.Time{}
	}
	return time.Now().Add(within)
}

// serverStream holds each message to the limits, and each request to the
// schema.
type serverStream struct {
	connect.ServerStream
	s *Server
	d *deadlines
	// single is a call with one answer, rather than a stream.
	single bool
	// ctx is the admitted call's.
	ctx context.Context
}

func (st *serverStream) Receive(msg any) error {
	_ = st.d.read(st.d.limits.Read)
	err := st.ServerStream.Receive(msg)
	_ = st.d.read(0)
	if errors.Is(err, io.EOF) {
		return err
	}
	if err != nil {
		return st.unread(err)
	}
	m, ok := msg.(proto.Message)
	if !ok {
		return fmt.Errorf("rpc: %T isn't a message", msg)
	}
	if st.s.cfg.RefuseUnknownFields {
		if field := UnknownField(m); field != "" {
			return Refuse(ErrUnknownField, "the server doesn't know %s", field)
		}
	}
	return validate(st.s.validator, m)
}

// unread is why a request couldn't be read, in place of Connect's error,
// whose text can quote the request.
func (st *serverStream) unread(err error) error {
	unknown := (*unknownJSONField)(nil)
	switch {
	case errors.As(err, &unknown):
		return Refuse(ErrUnknownField, "the server doesn't know %s", unknown.Error())
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(st.ctx.Err(), context.DeadlineExceeded):
		return Refuse(ErrTimeout, "the request took too long to arrive")
	case st.ctx.Err() != nil:
		return ErrCanceled
	case connect.CodeOf(err) == connect.CodeResourceExhausted:
		return Refuse(ErrTooLarge, "the request is larger than the limit of %d bytes", st.d.limits.MaxMessage)
	}
	return ErrUnreadable
}

func (st *serverStream) Send(msg any) error {
	return st.sending(func() error { return st.ServerStream.Send(msg) })
}

func (st *serverStream) SendHeaders() error {
	return st.sending(st.ServerStream.SendHeaders)
}

func (st *serverStream) sending(send func() error) error {
	if !st.single && st.ctx.Err() != nil {
		// Nothing more for a caller who has signed out.
		return context.Cause(st.ctx)
	}
	_ = st.d.write(st.d.limits.Write)
	err := send()
	if !st.single {
		_ = st.d.write(0)
	}
	switch {
	case err == nil:
		return nil
	case connect.CodeOf(err) == connect.CodeInternal:
		// Without Connect's own error in it, which would pass for the
		// handler's.
		return fmt.Errorf("rpc: send: %v", err) //nolint:errorlint // see above
	case errors.Is(err, os.ErrDeadlineExceeded):
		return fmt.Errorf("%w: the caller stopped reading", ErrTimeout)
	}
	return fmt.Errorf("%w: %w", ErrCanceled, err)
}

// serveStream serves a stream for as long as its caller may have it. outer
// is the call's own context, and admitted the one its caller was put on.
func (s *Server) serveStream(outer, admitted context.Context, call *Call, spec connect.Spec, stream *serverStream, next connect.ServerFunc) error {
	// Everything admitted carries but its deadline, which was admission's.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(admitted))
	stopFollowing := context.AfterFunc(outer, func() { cancel(context.Cause(outer)) })
	defer stopFollowing()
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		s.watch(ctx, outer, call, spec, cancel)
	}()
	// Deferred, so that a handler that panics isn't watched for ever.
	defer func() {
		cancel(nil)
		<-watched
	}()
	_ = stream.d.write(0)
	stream.ctx = ctx
	err := next(ctx, spec, stream)
	cause := context.Cause(ctx)
	if cause != nil && outer.Err() == nil {
		// Whatever the handler made of it: a stream cut short must never
		// look finished.
		return cause
	}
	if err == nil {
		err = cause
	}
	return s.ended(outer, err)
}

// watch ends a stream whose caller may no longer have it, or once the server
// is stopping. An upload is left to finish.
func (s *Server) watch(ctx, outer context.Context, call *Call, spec connect.Spec, end context.CancelCauseFunc) {
	stopping := s.stopping.Done()
	if spec.StreamType == connect.StreamTypeClient {
		stopping = nil
	}
	tick := s.clock.NewTicker(s.cfg.Recheck)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stopping:
			end(ErrStopping)
			return
		case <-tick.C():
			if err := s.readmit(ctx, outer, call, spec); err != nil {
				end(err)
				return
			}
		}
	}
}

// readmit admits the caller of an open stream from the start: on outer, which
// has nobody on it yet, but for no longer than the stream lasts. It is on a
// goroutine of its own, where a panic would end the whole process.
func (s *Server) readmit(stream, outer context.Context, call *Call, spec connect.Spec) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = s.panicked(outer, call, r)
		}
	}()
	ctx, cancel := context.WithTimeout(outer, s.limitsOf(spec).Handle)
	defer cancel()
	stop := context.AfterFunc(stream, cancel)
	defer stop()
	_, err = s.admit(ctx, call)
	return err
}

func validate(v protovalidate.Validator, m proto.Message) error {
	err := v.Validate(m)
	broken := (*protovalidate.ValidationError)(nil)
	if !errors.As(err, &broken) {
		return err
	}
	out := &InvalidError{}
	for _, v := range broken.Violations {
		out.Fields = append(out.Fields, &FieldError{
			Field: protovalidate.FieldPathString(v.Proto.GetField()), Rule: v.Proto.GetRuleId(), Message: v.Proto.GetMessage(),
		})
	}
	return out
}
