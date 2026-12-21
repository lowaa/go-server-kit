package authntest

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lowaa/go-server-kit/auth/authn"
	"github.com/lowaa/go-server-kit/sectest"
)

// crossOrigin is a site that is not the app's.
const crossOrigin = "https://attacker.example"

// App is the app under check: its handler, as its server mounts it, and
// how it is reached.
type App struct {
	Handler http.Handler
	// Origin is the app's public base URL, the only origin its pages'
	// writes come from (authn.NewBrowserGuard's).
	Origin string
	// SessionCookie names the cookie the session's access token rides in
	// (authn.UserMiddlewareConfig's).
	SessionCookie string
	Credentials   *Credentials
}

// Route is one route to check. A write needs whatever body the app
// requires to get past validation, or the accepted case below can't tell
// an accepted request from a refused one: a 4xx other than 401 and 403
// counts as accepted, but a body that fails before the auth layer would
// hide the refusals too.
type Route struct {
	Method, Path string
	Body         []byte
	// ContentType defaults to application/json when there is a body.
	ContentType string
	// Reset, when set, runs after every request to the route, refused ones
	// included, to undo what the request did to the session the checks
	// present. A sign-out route needs it to make that session live again:
	// otherwise the next valid request is refused, and the refusals after
	// it pass because the session is gone. An error is a finding.
	Reset func() error
}

func (r *Route) String() string { return r.Method + " " + r.Path }

// transport is how a request carries its access token.
type transport struct {
	name string
	set  func(req *http.Request, app *App, token string)
}

var transports = []*transport{
	{name: "cookie", set: func(req *http.Request, app *App, token string) {
		req.AddCookie(&http.Cookie{Name: app.SessionCookie, Value: token}) // #nosec G124 -- a request's Cookie header carries no attributes
	}},
	{name: "bearer", set: func(req *http.Request, _ *App, token string) {
		req.Header.Set("Authorization", "Bearer "+token)
	}},
}

// CheckAuthentication checks that each route needs a signed-in user: it
// answers 401 to a request with no credential and to every one of
// app.Credentials.Refused, in the session cookie and as a bearer token,
// and does not answer 401 or 403 to the valid one. The valid case is what
// makes the refusals mean something: a route that refuses everyone passes
// the rest. Every request comes from the app's origin with the session's
// CSRF token (or the refused token's own), so a refusal can only be about
// the credential.
func CheckAuthentication(app *App, routes ...*Route) *sectest.Report {
	r := &sectest.Report{}
	c := &checker{app: app, report: r}
	for _, route := range routes {
		status := c.serve(route, nil, &request{csrf: app.Credentials.CSRFToken})
		r.Addf(route.String()+": refuses no credential", status == http.StatusUnauthorized, "want 401; got %d", status)
		for _, tr := range transports {
			for _, refused := range app.Credentials.Refused {
				csrf := refused.CSRFToken
				if csrf == "" {
					csrf = app.Credentials.CSRFToken
				}
				status := c.serve(route, tr, &request{token: refused.Token, csrf: csrf})
				r.Addf(route.String()+": refuses "+refused.Guarantee+" ("+tr.name+")",
					status == http.StatusUnauthorized, "want 401; got %d", status)
			}
			status := c.serve(route, tr, &request{token: app.Credentials.Valid, csrf: app.Credentials.CSRFToken})
			r.Addf(route.String()+": accepts a valid session ("+tr.name+")", accepted(status),
				"want neither 401 nor 403; got %d", status)
		}
	}
	return r
}

// AssertAuthentication is CheckAuthentication, failing t on each broken
// guarantee.
func AssertAuthentication(t testing.TB, app *App, routes ...*Route) {
	t.Helper()
	CheckAuthentication(app, routes...).Assert(t)
}

// CheckCSRF checks that each state-changing route, reached by a valid
// session cookie, answers 403 to a request with no CSRF token, another
// session's token, a malformed one, the right token from another origin,
// and the right token with neither Origin nor Referer; and does not answer
// 401 or 403 to the right token from the app's origin. A safe-method route
// fails: CSRF protection is for writes, so listing a read is a mistake in
// the list.
func CheckCSRF(app *App, routes ...*Route) *sectest.Report {
	r := &sectest.Report{}
	c := &checker{app: app, report: r}
	cookie := transports[0]
	valid := app.Credentials.Valid
	right := app.Credentials.CSRFToken
	for _, route := range routes {
		if isSafe(route.Method) {
			r.Addf(route.String()+": is a state-changing route", false, "%s is a safe method; list only writes", route.Method)
			continue
		}
		for _, refused := range []struct {
			guarantee string
			req       *request
		}{
			{"no CSRF token", &request{token: valid}},
			{"another session's CSRF token", &request{token: valid, csrf: app.Credentials.OtherSessionCSRFToken}},
			{"a malformed CSRF token", &request{token: valid, csrf: "not-a-csrf-token"}},
			{"the right CSRF token from another origin", &request{token: valid, csrf: right, origin: crossOrigin}},
			{"the right CSRF token with no Origin or Referer", &request{token: valid, csrf: right, noOrigin: true}},
		} {
			status := c.serve(route, cookie, refused.req)
			r.Addf(route.String()+": refuses "+refused.guarantee, status == http.StatusForbidden, "want 403; got %d", status)
		}
		status := c.serve(route, cookie, &request{token: valid, csrf: right})
		r.Addf(route.String()+": accepts the right CSRF token from the app's origin", accepted(status),
			"want neither 401 nor 403; got %d", status)
	}
	return r
}

// AssertCSRF is CheckCSRF, failing t on each broken guarantee.
func AssertCSRF(t testing.TB, app *App, routes ...*Route) {
	t.Helper()
	CheckCSRF(app, routes...).Assert(t)
}

// request is what one check's request carries besides the route.
type request struct {
	token string
	// csrf is the CSRF header's value; empty for none.
	csrf string
	// origin is the Origin header; empty means the app's own.
	origin   string
	noOrigin bool
}

// checker sends one check's requests and reports on them.
type checker struct {
	app    *App
	report *sectest.Report
}

// serve is App.serve, then the route's Reset.
func (c *checker) serve(route *Route, tr *transport, req *request) int {
	status := c.app.serve(route, tr, req)
	if route.Reset != nil {
		if err := route.Reset(); err != nil {
			c.report.Addf(route.String()+": is reset after a request", false, "%v", err)
		}
	}
	return status
}

// serve sends route with req's credential over tr, or with no credential
// when tr is nil, and returns the status.
func (app *App) serve(route *Route, tr *transport, req *request) int {
	origin := strings.TrimSuffix(app.Origin, "/")
	var body io.Reader
	if route.Body != nil {
		body = bytes.NewReader(route.Body)
	}
	httpReq := httptest.NewRequest(route.Method, origin+route.Path, body)
	if route.Body != nil {
		ct := route.ContentType
		if ct == "" {
			ct = "application/json"
		}
		httpReq.Header.Set("Content-Type", ct)
	}
	switch {
	case req.noOrigin:
	case req.origin != "":
		httpReq.Header.Set("Origin", req.origin)
	default:
		httpReq.Header.Set("Origin", origin)
	}
	if req.csrf != "" {
		httpReq.Header.Set(authn.CSRFHeader, req.csrf)
	}
	if tr != nil {
		tr.set(httpReq, app, req.token)
	}
	rec := httptest.NewRecorder()
	app.Handler.ServeHTTP(rec, httpReq)
	return rec.Code
}

func accepted(status int) bool {
	return status != http.StatusUnauthorized && status != http.StatusForbidden
}

func isSafe(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}
