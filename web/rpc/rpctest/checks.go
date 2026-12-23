package rpctest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/lowaa/go-server-kit/auth/authn"
	"github.com/lowaa/go-server-kit/auth/authn/authntest"
	"github.com/lowaa/go-server-kit/sectest"
	"github.com/lowaa/go-server-kit/web/rpc"
)

// crossOrigin is a site that is not the app's.
const crossOrigin = "https://attacker.example"

// App is the app under check. Its Server's methods are all checked, so a new
// one is from the day it is added.
type App struct {
	Server *rpc.Server
	// Handler is how the app serves them, middleware and all.
	Handler http.Handler
	// Origin is the app's public base URL. A Public method that browsers
	// call needs it.
	Origin string
	// Header is what every call carries, whoever makes it: which record it is
	// about, for an app that reads that from a header. A Caller can't replace
	// it.
	Header http.Header
}

// Caller is one kind of caller: nobody, a user, an admin.
type Caller struct {
	Name string
	// Header is what makes a call this caller's, its Origin aside.
	Header http.Header
	// May is which methods it may call (Methods).
	May func(md protoreflect.MethodDescriptor) bool
	// Refusal is the error, one of the app's rpc.Errors, that a method it may
	// not call must refuse it with: a "not found", say, that keeps to itself
	// that there is something to find. nil, and a nil from it, is either of
	// unauthenticated and not permitted.
	Refusal func(md protoreflect.MethodDescriptor) error
}

func (c *Caller) refusal(md protoreflect.MethodDescriptor) error {
	if c.Refusal == nil {
		return nil
	}
	return c.Refusal(md)
}

// Methods are those whose option has one of values: what a Caller may call.
func Methods[E interface {
	comparable
	protoreflect.Enum
}](option protoreflect.ExtensionType, values ...E) func(md protoreflect.MethodDescriptor) bool {
	return func(md protoreflect.MethodDescriptor) bool {
		got, ok := proto.GetExtension(md.Options(), option).(E)
		if !ok {
			return false
		}
		for _, v := range values {
			if got == v {
				return true
			}
		}
		return false
	}
}

// CheckAccess checks every method against every caller: refused, as
// unauthenticated or not permitted, or with its Refusal, unless it May. The
// refusal has to come before the request is read, as what is sent isn't a
// readable one: an admitted caller is told so. No handler of a unary or
// server-streaming method runs, then. One that takes a stream runs until its
// first Receive.
//
// A Refusal that isn't about the caller, a "not found", would also be the
// answer were the thing really missing. So it only counts when the method
// admits another of callers, about the same thing: put what the calls are
// about in App.Header, and only who is calling in Caller.Header.
func CheckAccess(app *App, callers ...*Caller) *sectest.Report {
	r := &sectest.Report{}
	for spec := range app.Server.Connect().Specs() {
		md, ok := spec.Schema.(protoreflect.MethodDescriptor)
		if !ok {
			r.Addf(spec.Procedure+": has a schema", false, "it has none")
			continue
		}
		for _, get := range methodsOf(spec) {
			app.checkAccess(r, spec, md, get, callers)
		}
	}
	return r
}

func (app *App) checkAccess(r *sectest.Report, spec connect.Spec, md protoreflect.MethodDescriptor, get bool, callers []*Caller) {
	at := name(spec, get)
	answers := make([]error, len(callers))
	someoneIn := false
	for i, c := range callers {
		answers[i] = app.call(spec, c.Header, get)
		someoneIn = someoneIn || (c.May(md) && errors.Is(answers[i], rpc.ErrUnreadable))
	}
	for i, c := range callers {
		err, want := answers[i], c.refusal(md)
		switch {
		case c.May(md):
			r.Addf(at+": admits "+c.Name, errors.Is(err, rpc.ErrUnreadable), "want it admitted, and its request unreadable; got %v", err)
		case want == nil:
			r.Addf(at+": refuses "+c.Name, refused(err), "want unauthenticated or permission_denied; got %v", err)
		case errors.Is(err, rpc.ErrUnreadable) || !errors.Is(err, want):
			r.Addf(at+": refuses "+c.Name, false, "want %q, as one of the app's rpc.Errors; got %v", want, err)
		default:
			r.Addf(at+": refuses "+c.Name, refused(err) || someoneIn,
				"%q proves nothing: no other caller is admitted, so what the call is about (App.Header) may really be missing", err)
		}
	}
}

// AssertAccess is CheckAccess, failing t on each broken guarantee.
func AssertAccess(t testing.TB, app *App, callers ...*Caller) {
	t.Helper()
	CheckAccess(app, callers...).Assert(t)
}

// Browser is a signed-in user's browser.
type Browser struct {
	// SessionCookie names the cookie the access token rides in
	// (rpc.UsersConfig's).
	SessionCookie string
	Credentials   *authntest.Credentials
	// May is which methods the user may call.
	May func(md protoreflect.MethodDescriptor) bool
}

// CheckBrowser checks every method the user may call, by POST and, for one
// without side effects, by GET. In the session cookie it refuses every one of
// Credentials.Refused; no CSRF token, another session's, and a malformed one;
// and the right one from another origin, or from none. It admits the right
// one from the app's origin. As a bearer token it refuses the refused ones
// and admits the valid one, with no CSRF token.
func CheckBrowser(app *App, b *Browser) *sectest.Report {
	r := &sectest.Report{}
	for spec := range app.Server.Connect().Specs() {
		md, ok := spec.Schema.(protoreflect.MethodDescriptor)
		if !ok || !b.May(md) {
			continue
		}
		for _, get := range methodsOf(spec) {
			b.check(r, app, spec, get)
		}
	}
	return r
}

// AssertBrowser is CheckBrowser, failing t on each broken guarantee.
func AssertBrowser(t testing.TB, app *App, b *Browser) {
	t.Helper()
	CheckBrowser(app, b).Assert(t)
}

func (b *Browser) check(r *sectest.Report, app *App, spec connect.Spec, get bool) {
	creds, at := b.Credentials, name(spec, get)
	expect := func(guarantee string, h http.Header, want error) {
		err := app.call(spec, h, get)
		r.Addf(at+": "+guarantee, errors.Is(err, want), "want %q; got %v", want, err)
	}
	for _, refused := range creds.Refused {
		csrf := refused.CSRFToken
		if csrf == "" {
			csrf = creds.CSRFToken
		}
		expect("refuses "+refused.Guarantee+" (cookie)", b.cookie(refused.Token, csrf, app.Origin), rpc.ErrUnauthenticated)
		expect("refuses "+refused.Guarantee+" (bearer)", bearer(refused.Token), rpc.ErrUnauthenticated)
	}
	expect("refuses no CSRF token", b.cookie(creds.Valid, "", app.Origin), rpc.ErrCSRF)
	expect("refuses another session's CSRF token", b.cookie(creds.Valid, creds.OtherSessionCSRFToken, app.Origin), rpc.ErrCSRF)
	expect("refuses a malformed CSRF token", b.cookie(creds.Valid, "not-a-csrf-token", app.Origin), rpc.ErrCSRF)
	expect("refuses the right CSRF token from another origin", b.cookie(creds.Valid, creds.CSRFToken, crossOrigin), rpc.ErrCrossOrigin)
	expect("refuses the right CSRF token with no Origin or Referer", b.cookie(creds.Valid, creds.CSRFToken, ""), rpc.ErrCrossOrigin)
	expect("admits the right CSRF token from the app's origin", b.cookie(creds.Valid, creds.CSRFToken, app.Origin), rpc.ErrUnreadable)
	expect("admits a valid bearer token", bearer(creds.Valid), rpc.ErrUnreadable)
}

func (b *Browser) cookie(token, csrf, origin string) http.Header {
	h := http.Header{"Cookie": {b.SessionCookie + "=" + token}}
	// Present and empty stops call from adding the app's.
	h["Origin"] = nil
	if origin != "" {
		h.Set("Origin", strings.TrimSuffix(origin, "/"))
	}
	if csrf != "" {
		h.Set(authn.CSRFHeader, csrf)
	}
	return h
}

func bearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

// methodsOf is the ways to call spec: false is POST, true GET.
func methodsOf(spec connect.Spec) []bool {
	if spec.StreamType == connect.StreamTypeUnary && spec.IdempotencyLevel == connect.IdempotencyNoSideEffects {
		return []bool{false, true}
	}
	return []bool{false}
}

func name(spec connect.Spec, get bool) string {
	if get {
		return "GET " + spec.Procedure
	}
	return "POST " + spec.Procedure
}

func refused(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnauthenticated, connect.CodePermissionDenied:
		return true
	}
	return false
}

// call calls spec with a request no server can read, and is its error.
func (app *App) call(spec connect.Spec, header http.Header, get bool) error {
	if _, set := header["Origin"]; !set && app.Origin != "" {
		header = header.Clone()
		if header == nil {
			header = http.Header{}
		}
		header.Set("Origin", strings.TrimSuffix(app.Origin, "/"))
	}
	base := app.Origin
	if base == "" {
		base = "https://app.example"
	}
	opts := []connecthttp.Option{connecthttp.WithCodecs(unreadable{})}
	if get {
		opts = append(opts, connecthttp.WithHTTPGet())
	}
	client, err := rpc.NewClient(&rpc.ClientConfig{Transport: connecthttp.NewTransport(inProcess{app.Handler}, base, opts...),
		Errors: app.Server.Errors(), Interceptors: []connect.ClientInterceptor{with(header), with(app.Header)}})
	if err != nil {
		return err
	}
	ctx := context.Background()
	if spec.StreamType == connect.StreamTypeUnary {
		return client.CallUnary(ctx, spec, &emptypb.Empty{}, &emptypb.Empty{})
	}
	stream, err := client.CallClientStream(ctx, spec)
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	if err := stream.Send(&emptypb.Empty{}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	return stream.Receive(&emptypb.Empty{})
}

// inProcess is an HTTP client whose every request the handler answers.
type inProcess struct{ h http.Handler }

func (c inProcess) Do(r *http.Request) (*http.Response, error) {
	served := r.Clone(r.Context())
	served.RequestURI = r.URL.RequestURI()
	served.RemoteAddr = "192.0.2.1:1234" // as net/http/httptest's
	if served.Body == nil {
		served.Body = http.NoBody
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, served)
	return rec.Result(), nil
}

// unreadable is binary Protobuf that no message is.
type unreadable struct{}

func (unreadable) Name() string   { return connect.CodecNameProto }
func (unreadable) IsBinary() bool { return true }

func (unreadable) MarshalWrite(_ context.Context, dst io.Writer, _ any) error {
	// A field tag that never ends.
	_, err := dst.Write([]byte{0xff, 0xff, 0xff})
	return err
}

func (c unreadable) MarshalWriteStable(ctx context.Context, dst io.Writer, msg any) error {
	return c.MarshalWrite(ctx, dst, msg)
}

func (unreadable) UnmarshalRead(_ context.Context, src io.Reader, _ any) error {
	_, err := io.Copy(io.Discard, src)
	return err
}
