package rpc

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/otelconnect"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// ClientConfig configures NewClient.
type ClientConfig struct {
	// HTTP makes the requests, to the server at URL.
	HTTP connecthttp.HTTPClient
	URL  string
	// Transport replaces HTTP and URL: a server in the same process, say.
	Transport connect.Transport
	// Errors are the server's; nil is the kit's alone.
	Errors *Errors
	// Token is the bearer token each call carries; nil sends none. It is sent
	// to URL whatever its scheme, so give it an https one, or a network that
	// is already private.
	Token func(ctx context.Context) (string, error)
	// MaxMessage is the size of a message received, in bytes: 4 MiB when zero.
	MaxMessage int
	// Interceptors are the app's own.
	Interceptors []connect.ClientInterceptor
	// TracerProvider and MeterProvider are OpenTelemetry's; nil is the
	// global one.
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
}

// NewClient is what a generated client is made of. Its errors are the
// server's registered ones again (RemoteError). How long a call may take is
// its context's to say.
func NewClient(cfg *ClientConfig) (*connect.Client, error) {
	if cfg.MaxMessage < 0 {
		return nil, errors.New("rpc: a message limit can't be negative")
	}
	transport := cfg.Transport
	if transport == nil {
		if cfg.HTTP == nil || cfg.URL == "" {
			return nil, errors.New("rpc: a client needs an HTTP client and the server's URL")
		}
		limit := cfg.MaxMessage
		if limit == 0 {
			limit = defaultLimits.MaxMessage
		}
		transport = connecthttp.NewTransport(cfg.HTTP, cfg.URL, connecthttp.WithReadMaxBytes(limit))
	}
	errs := cfg.Errors
	if errs == nil {
		errs = NewErrors()
	}
	telemetry, err := otelconnect.NewClientInterceptor(telemetryOptions(cfg.TracerProvider, cfg.MeterProvider)...)
	if err != nil {
		return nil, fmt.Errorf("rpc: telemetry: %w", err)
	}
	chain := []connect.ClientInterceptor{errs.decoding, telemetry}
	if cfg.Token != nil {
		chain = append(chain, bearing(cfg.Token))
	}
	return connect.NewClient(transport, append(chain, cfg.Interceptors...)...), nil
}

func bearing(token func(ctx context.Context) (string, error)) connect.ClientInterceptor {
	return func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			t, err := token(ctx)
			if err != nil {
				return nil, err
			}
			info, ok := connect.CallInfoForClientContext(ctx)
			if !ok {
				return nil, errors.New("rpc: a call without its CallInfo")
			}
			info.RequestHeader().Set("Authorization", "Bearer "+t)
			return next(ctx, spec)
		}
	}
}

func (e *Errors) decoding(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		stream, err := next(ctx, spec)
		if err != nil {
			return nil, e.decode(err)
		}
		return &clientStream{ClientStream: stream, errs: e}, nil
	}
}

type clientStream struct {
	connect.ClientStream
	errs *Errors
}

func (st *clientStream) Send(msg any) error    { return st.errs.decode(st.ClientStream.Send(msg)) }
func (st *clientStream) Receive(msg any) error { return st.errs.decode(st.ClientStream.Receive(msg)) }
func (st *clientStream) CloseSend() error      { return st.errs.decode(st.ClientStream.CloseSend()) }
func (st *clientStream) Close() error          { return st.errs.decode(st.ClientStream.Close()) }
