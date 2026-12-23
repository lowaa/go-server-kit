package rpc

import (
	"context"
	"crypto/rand"
	"net/http"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/lowaa/go-server-kit/clock"
)

// Call is a call being served, or a request to a plain route, as far as its
// headers tell.
type Call struct {
	// ID names the call in the log and in every error its caller is told.
	ID string
	// Procedure is the method's path, "/acme.v1.ThingService/GetThing", or
	// the route's pattern, "GET /things/{id}/photo".
	Procedure string
	// Method is the method in the schema; nil for a plain route.
	Method protoreflect.MethodDescriptor

	info  *connect.CallInfo
	http  string
	clock clock.Clock
	// linked is a read that a page links to (Route.Linked).
	linked bool
}

type callKey struct{}

func newCall(ctx context.Context, spec connect.Spec, clk clock.Clock) *Call {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		info = &connect.CallInfo{}
	}
	c := &Call{ID: rand.Text(), Procedure: spec.Procedure, info: info, http: http.MethodPost, clock: clk}
	c.Method, _ = spec.Schema.(protoreflect.MethodDescriptor)
	if h, ok := connecthttp.ServerInfoForContext(ctx); ok {
		c.http = h.HTTPMethod()
	}
	return c
}

func newRouteCall(r *http.Request, route *Route, clk clock.Clock) *Call {
	c := &Call{ID: rand.Text(), Procedure: route.Pattern, info: &connect.CallInfo{}, http: r.Method, clock: clk,
		// Whatever a mux makes of the pattern, only a read is let off.
		linked: route.Linked && isRead(r)}
	for name, values := range r.Header {
		c.info.RequestHeader().SetValues(name, values)
	}
	return c
}

// CallFrom is the call ctx belongs to; nil outside one.
func CallFrom(ctx context.Context) *Call {
	c, _ := ctx.Value(callKey{}).(*Call)
	return c
}

// HTTPMethod is how the call came: POST, or GET for a method without side
// effects. A call in the same process counts as a POST. A plain route's is
// the request's.
func (c *Call) HTTPMethod() string { return c.http }

// Linked reports whether it is a read of a Linked route, which an
// Authenticator that takes cookies must not ask for an origin or a CSRF
// token, but holds to authn.BrowserGuard's CheckLinked.
func (c *Call) Linked() bool { return c.linked }

// Header is a request header's value, empty when there is none.
func (c *Call) Header(name string) string { return c.info.RequestHeader().Get(name) }

// Headers are all of a request header's values.
func (c *Call) Headers(name string) []string { return c.info.RequestHeader().Values(name) }

// Cookie is a request cookie's value, empty when there is none.
func (c *Call) Cookie(name string) string {
	r := http.Request{Header: http.Header{"Cookie": c.Headers("Cookie")}}
	cookie, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return cookie.Value
}
