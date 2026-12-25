package rpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
	"connectrpc.com/otelconnect"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/lowaa/go-server-kit/clock"
)

// Limits bound what one call can hold. A zero field is its default, never
// "no limit".
type Limits struct {
	// MaxMessage is the size of a message received, in bytes, compressed and
	// not: 4 MiB. A stream's is each message's.
	MaxMessage int
	// Read is how long the request may take to arrive, or a stream's next
	// message: 10 seconds.
	Read time.Duration
	// Handle is how long a call may take to answer, reading its request
	// included: 30 seconds. Its context ends then. A stream has none, as its
	// caller is admitted again every Config.Recheck.
	Handle time.Duration
	// Write is how long the answer may take to be taken, or a stream's next
	// message: 30 seconds.
	Write time.Duration
}

var defaultLimits = Limits{MaxMessage: 4 << 20, Read: 10 * time.Second, Handle: 30 * time.Second, Write: 30 * time.Second}

// or is l with what it leaves zero taken from other.
func (l Limits) or(other *Limits) *Limits {
	if l.MaxMessage == 0 {
		l.MaxMessage = other.MaxMessage
	}
	if l.Read == 0 {
		l.Read = other.Read
	}
	if l.Handle == 0 {
		l.Handle = other.Handle
	}
	if l.Write == 0 {
		l.Write = other.Write
	}
	return &l
}

func (l *Limits) check() error {
	if l.MaxMessage < 0 || l.Read < 0 || l.Handle < 0 || l.Write < 0 {
		return fmt.Errorf("rpc: a limit can't be negative: %+v", *l)
	}
	return nil
}

// DefaultRecheck is how often a stream's caller is admitted again.
const DefaultRecheck = 15 * time.Second

// Config configures NewServer. Access and Authenticator are required.
type Config struct {
	// Access is who may call each method (NewAccess).
	Access Access
	// Authenticator tells who is calling (NewUsers, NewBearer).
	Authenticator Authenticator
	// Errors are the errors callers are told apart; nil is the kit's alone.
	Errors *Errors
	// Logger gets a line per call; nil is slog's default handler.
	Logger slog.Handler
	// Limits bound every call, and LimitsFor, when set, those of one method:
	// what it leaves zero, or a nil, is Limits'.
	Limits    Limits
	LimitsFor func(spec connect.Spec) *Limits
	// AllowJSON accepts JSON as well as binary Protobuf.
	AllowJSON bool
	// RefuseUnknownFields refuses a request with a field this build doesn't
	// know, which is otherwise ignored (README.md, "Version skew").
	RefuseUnknownFields bool
	// Interceptors are the app's own. They run once the caller is admitted.
	Interceptors []connect.ServerInterceptor
	// Recheck is how often an open stream's caller is admitted again, so how
	// long a stream can outlive a sign-out: DefaultRecheck.
	Recheck time.Duration
	// TracerProvider and MeterProvider are OpenTelemetry's; nil is the
	// global one.
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
	Clock          clock.Clock
}

// Server serves an app's methods, each held to its rule. Register them on
// Connect, then Mount it.
type Server struct {
	cfg       Config
	limits    *Limits
	log       *slog.Logger
	clock     clock.Clock
	connect   *connect.Server
	validator protovalidate.Validator
	// stopping ends when the server is to stop, which open streams, never
	// done by themselves, have to be told.
	stopping   context.Context
	stop       context.CancelFunc
	noDeadline sync.Once
	noTransfer sync.Once
	routes     []*Route
}

// NewServer is a server with no methods yet.
func NewServer(cfg *Config) (*Server, error) {
	if cfg.Access == nil || cfg.Authenticator == nil {
		return nil, errors.New("rpc: a server needs its access rules and an authenticator")
	}
	s := &Server{cfg: *cfg, clock: clock.Or(cfg.Clock)}
	if err := s.cfg.Limits.check(); err != nil {
		return nil, err
	}
	s.limits = s.cfg.Limits.or(&defaultLimits)
	if s.cfg.Errors == nil {
		s.cfg.Errors = NewErrors()
	}
	if s.cfg.Recheck < 0 {
		return nil, errors.New("rpc: how often a stream's caller is rechecked can't be negative")
	}
	if s.cfg.Recheck == 0 {
		s.cfg.Recheck = DefaultRecheck
	}
	if s.cfg.Logger == nil {
		s.cfg.Logger = slog.Default().Handler()
	}
	s.log = slog.New(s.cfg.Logger)
	var err error
	if s.validator, err = protovalidate.New(); err != nil {
		return nil, fmt.Errorf("rpc: validator: %w", err)
	}
	telemetry, err := otelconnect.NewServerInterceptor(telemetryOptions(cfg.TracerProvider, cfg.MeterProvider)...)
	if err != nil {
		return nil, fmt.Errorf("rpc: telemetry: %w", err)
	}
	s.stopping, s.stop = context.WithCancel(context.Background())
	s.connect = connect.NewServer(append([]connect.ServerInterceptor{telemetry, s.intercept}, s.cfg.Interceptors...)...)
	return s, nil
}

func telemetryOptions(tp trace.TracerProvider, mp metric.MeterProvider) []otelconnect.Option {
	var opts []otelconnect.Option
	if tp != nil {
		opts = append(opts, otelconnect.WithTracerProvider(tp))
	}
	if mp != nil {
		opts = append(opts, otelconnect.WithMeterProvider(mp))
	}
	return opts
}

// Connect is the Connect server, to register the app's services on. Its
// methods are held to their rules however it is served.
func (s *Server) Connect() *connect.Server { return s.connect }

// EndStreams ends the server streams that are open, and any opened later,
// with ErrStopping, which tells a client to open them again. A stream never
// finishes by itself, so a shutdown would otherwise wait for it: register it
// with web/server's OnShutdown.
func (s *Server) EndStreams() { s.stop() }

// Errors are the errors callers are told apart: Config's, or the kit's alone.
func (s *Server) Errors() *Errors { return s.cfg.Errors }

// Mount serves the registered methods and the plain routes on mux. It is an
// error, and nothing is mounted, when a method has no rule, is a
// bidirectional stream, or has validation rules that don't compile, or when
// a route is incomplete.
func (s *Server) Mount(mux connecthttp.ServeMux) error {
	if err := s.check(); err != nil {
		return err
	}
	connecthttp.Mount(boundedMux{mux, s}, s.connect,
		connecthttp.WithCodecs(s.codecs()...),
		connecthttp.WithReadMaxBytes(s.limits.MaxMessage),
		connecthttp.WithConditionalOptions(func(spec connect.Spec) []connecthttp.Option {
			return []connecthttp.Option{connecthttp.WithReadMaxBytes(s.limitsOf(spec).MaxMessage)}
		}))
	for _, route := range s.routes {
		mux.Handle(route.Pattern, &routeHandler{s: s, route: route})
	}
	return nil
}

// check is everything wrong with the methods, found before any is served.
func (s *Server) check() error {
	var errs []error
	var inputs []protoreflect.MessageDescriptor
	for spec := range s.connect.Specs() {
		md, ok := spec.Schema.(protoreflect.MethodDescriptor)
		if !ok {
			errs = append(errs, fmt.Errorf("rpc: %s is registered without its schema", spec.Procedure))
			continue
		}
		inputs = append(inputs, md.Input())
		if rule, err := s.cfg.Access(md); err != nil {
			errs = append(errs, err)
		} else if rule == nil {
			errs = append(errs, fmt.Errorf("rpc: %s has no rule", md.FullName()))
		}
		if spec.StreamType == connect.StreamTypeBidi {
			errs = append(errs, fmt.Errorf("rpc: %s streams both ways, which isn't supported", md.FullName()))
		}
		if err := s.limitsOf(spec).check(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", md.FullName(), err))
		}
	}
	for _, route := range s.routes {
		errs = append(errs, route.check())
	}
	return errors.Join(append(errs, s.compile(inputs))...)
}

// compile finds validation rules that can't be: protovalidate keeps that to
// itself until a message with one arrives. It leaves the validator warm.
func (s *Server) compile(inputs []protoreflect.MessageDescriptor) error {
	var errs []error
	seen := map[protoreflect.FullName]bool{}
	for len(inputs) > 0 {
		md := inputs[0]
		inputs = inputs[1:]
		if seen[md.FullName()] {
			continue
		}
		seen[md.FullName()] = true
		broken := (*protovalidate.CompilationError)(nil)
		if err := s.validator.Validate(dynamicpb.NewMessage(md)); errors.As(err, &broken) {
			errs = append(errs, fmt.Errorf("rpc: the validation rules of %s: %w", md.FullName(), err))
		}
		for i := range md.Fields().Len() {
			if field := md.Fields().Get(i).Message(); field != nil {
				inputs = append(inputs, field)
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Server) limitsOf(spec connect.Spec) *Limits {
	if s.cfg.LimitsFor == nil {
		return s.limits
	}
	own := s.cfg.LimitsFor(spec)
	if own == nil {
		return s.limits
	}
	return own.or(s.limits)
}

func (s *Server) codecs() []connect.Codec {
	codecs := []connect.Codec{connectproto.NewBinaryCodec()}
	if !s.cfg.AllowJSON {
		return codecs
	}
	json := connectproto.NewJSONCodec()
	if s.cfg.RefuseUnknownFields {
		return append(codecs, &strictJSON{json})
	}
	return append(codecs, json)
}

type responseKey struct{}

// boundedMux gives every call its first deadlines, before Connect sees it.
// Its stream then moves them as it goes.
type boundedMux struct {
	mux connecthttp.ServeMux
	s   *Server
}

func (m boundedMux) Handle(pattern string, next http.Handler) {
	limits := m.s.limits
	for spec := range m.s.connect.Specs() {
		if spec.Procedure == pattern {
			limits = m.s.limitsOf(spec)
		}
	}
	m.mux.Handle(pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := &deadlines{rc: http.NewResponseController(w), limits: limits}
		if err := errors.Join(d.read(limits.Read), d.write(limits.Handle+limits.Write)); err != nil {
			m.s.noDeadline.Do(func() {
				m.s.log.ErrorContext(r.Context(), "rpc: calls have no read or write time limit: a middleware's http.ResponseWriter needs an Unwrap method", "err", err)
			})
		}
		r = r.WithContext(context.WithValue(r.Context(), responseKey{}, d))
		if r.Method == http.MethodGet && r.ContentLength < 0 {
			// Connect reads a byte to see whether there is a body, before the
			// caller is known. A call by GET is all in its URL.
			r.Body, r.ContentLength = http.NoBody, 0
		}
		next.ServeHTTP(w, r)
	}))
}

// intercept is every call: admitted by its headers, bounded, logged, and its
// error put in the caller's terms.
func (s *Server) intercept(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) (answer error) {
		start := s.clock.Now()
		call := newCall(ctx, spec, s.clock)
		ctx = context.WithValue(ctx, callKey{}, call)
		if call.HTTPMethod() == http.MethodGet {
			// An answer is for its caller alone. A handler may say otherwise.
			call.info.ResponseHeader().Set("Cache-Control", "no-store")
		}
		d, ok := ctx.Value(responseKey{}).(*deadlines)
		if !ok {
			d = &deadlines{limits: s.limitsOf(spec)}
		}
		defer func() {
			// The end of the answer is written once this returns.
			_ = errors.Join(d.read(d.limits.Read), d.write(d.limits.Write))
		}()
		return s.answer(ctx, call, start, s.serve(ctx, call, spec, &serverStream{ServerStream: stream, s: s, d: d, single: spec.StreamType == connect.StreamTypeUnary}, next))
	}
}

// answer logs a call and is what its caller is told.
func (s *Server) answer(ctx context.Context, call *Call, start time.Time, err error) error {
	attrs := []slog.Attr{slog.String("procedure", call.Procedure), slog.String("request_id", call.ID),
		slog.Duration("duration", clock.Since(s.clock, start))}
	if err == nil {
		s.log.LogAttrs(ctx, slog.LevelInfo, "call served", attrs...)
		return nil
	}
	told, code := s.cfg.Errors.encode(err, call.ID)
	level, msg := slog.LevelInfo, "call refused"
	switch told.Code() {
	case connect.CodeInternal, connect.CodeUnknown, connect.CodeDataLoss:
		level, msg = slog.LevelError, "call failed"
	}
	// The error itself, not its text, so that the app's handler can tell what
	// it is and leave out what it quotes.
	logged := slog.Any("err", err)
	if invalid := (*InvalidError)(nil); errors.As(err, &invalid) {
		logged = slog.String("err", invalid.rules())
	}
	s.log.LogAttrs(ctx, level, msg, append(attrs, slog.String("code", code), logged)...)
	return told
}

func (s *Server) serve(ctx context.Context, call *Call, spec connect.Spec, stream *serverStream, next connect.ServerFunc) (err error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if r == http.ErrAbortHandler {
			panic(r)
		}
		err = s.panicked(ctx, call, r)
	}()
	bounded, cancel := context.WithTimeout(ctx, stream.d.limits.Handle)
	defer cancel()
	admitted, err := s.admit(bounded, call)
	if err != nil {
		return s.ended(bounded, err)
	}
	if stream.single {
		stream.ctx = admitted
		return s.ended(admitted, next(admitted, spec, stream))
	}
	return s.serveStream(ctx, admitted, call, spec, stream, next)
}

// panicked logs a panic, from where it is recovered, and is the error it
// comes to.
func (s *Server) panicked(ctx context.Context, call *Call, value any) error {
	// The value itself can hold what the caller sent.
	s.log.ErrorContext(ctx, "call panicked", "procedure", call.Procedure, "request_id", call.ID,
		"panic_type", fmt.Sprintf("%T", value), "stack", string(debug.Stack()))
	return errors.New("rpc: the call panicked")
}

// ended is err, as its call's time or caller running out when that is what
// it comes of.
func (s *Server) ended(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil || s.cfg.Errors.known(err) {
		return err
	}
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	return fmt.Errorf("%w: %w", ErrCanceled, err)
}
