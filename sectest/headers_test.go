package sectest_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/lowaa/go-server-kit/sectest"
	"github.com/lowaa/go-server-kit/web/middleware"
)

// kitApp is an app wired the way the kit means: SecurityHeaders around the
// whole mux, so the mux's own 404 carries them too.
func kitApp(tls bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/things", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) })
	return middleware.SecurityHeaders(mux, tls)
}

// failedNames is the guarantees a report says broke.
func failedNames(r *sectest.Report) []string {
	var names []string
	for _, c := range r.Failed() {
		names = append(names, c.Guarantee)
	}
	return names
}

func TestSecurityHeadersPassTheKitMiddleware(t *testing.T) {
	for _, tls := range []bool{false, true} {
		r := sectest.CheckSecurityHeaders(kitApp(tls), &sectest.HeaderOptions{Paths: []string{"/api/things"}, TLS: tls})
		assert.Empty(t, failedNames(r), "tls=%t", tls)
		assert.NotEmpty(t, r.Checks())
	}
	sectest.AssertSecurityHeaders(t, kitApp(true), &sectest.HeaderOptions{Paths: []string{"/api/things"}, TLS: true})
}

func TestSecurityHeadersAcceptStricterOrEquivalentPolicies(t *testing.T) {
	app := withHeaders(map[string]string{
		"Content-Security-Policy":   "default-src 'self' https://*.cdn.example; script-src 'self' 'nonce-abc'; script-src-attr 'none'",
		"X-Frame-Options":           "deny",
		"X-Content-Type-Options":    "nosniff",
		"Referrer-Policy":           "no-referrer-when-downgrade, strict-origin-when-cross-origin",
		"Strict-Transport-Security": "max-age=63072000; includeSubDomains; preload",
	})
	r := sectest.CheckSecurityHeaders(app, &sectest.HeaderOptions{TLS: true})
	assert.Empty(t, failedNames(r))
}

// Browsers skip an empty directive, ignore a repeated one, and take HSTS's
// directives in any order.
func TestSecurityHeadersAreReadAsABrowserReadsThem(t *testing.T) {
	app := withHeaders(map[string]string{
		"Content-Security-Policy":   "default-src 'none';; default-src *; frame-ancestors 'none'; frame-ancestors *;",
		"X-Content-Type-Options":    "nosniff",
		"Referrer-Policy":           "no-referrer",
		"Strict-Transport-Security": "other=1; includeSubDomains; max-age=31536000",
	})
	assert.Empty(t, failedNames(sectest.CheckSecurityHeaders(app, &sectest.HeaderOptions{TLS: true})))
}

func withHeaders(headers map[string]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range headers {
			w.Header().Set(k, v)
		}
	})
}

func TestSecurityHeadersNameEachBrokenGuarantee(t *testing.T) {
	good := map[string]string{
		"Content-Security-Policy":   "default-src 'none'; frame-ancestors 'none'",
		"X-Content-Type-Options":    "nosniff",
		"Referrer-Policy":           "no-referrer",
		"Strict-Transport-Security": "max-age=31536000",
	}
	for name, tc := range map[string]struct {
		header, value string
		broken        string
	}{
		"wildcard default-src":         {"Content-Security-Policy", "default-src *; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"wildcard behind a script-src": {"Content-Security-Policy", "default-src *; script-src 'self'; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"no default-src":               {"Content-Security-Policy", "script-src 'self'; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"unsafe-inline script":         {"Content-Security-Policy", "default-src 'self' 'unsafe-inline'; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"unsafe-eval script":           {"Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-eval'; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"unsafe script-src-attr":       {"Content-Security-Policy", "default-src 'self'; script-src 'self'; script-src-attr 'unsafe-inline'; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"unsafe script-src-elem":       {"Content-Security-Policy", "default-src 'self'; script-src-elem 'unsafe-eval'; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"any-host script-src-elem":     {"Content-Security-Policy", "default-src 'self'; script-src-elem https://*; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"any-host default-src":         {"Content-Security-Policy", "default-src https://*:443; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"bare-host wildcard":           {"Content-Security-Policy", "default-src *:443; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"blob: scheme":                 {"Content-Security-Policy", "default-src 'self' blob:; frame-ancestors 'none'", "Content-Security-Policy restricts sources"},
		"framing allowed":              {"Content-Security-Policy", "default-src 'none'", "framing refused"},
		"framing by others":            {"Content-Security-Policy", "default-src 'none'; frame-ancestors https://other.example", "framing refused"},
		"framing by others too":        {"Content-Security-Policy", "default-src 'none'; frame-ancestors 'self' https://other.example", "framing refused"},
		"no nosniff":                   {"X-Content-Type-Options", "", "X-Content-Type-Options nosniff"},
		"leaky referrer":               {"Referrer-Policy", "unsafe-url", "Referrer-Policy keeps paths same-origin"},
		"downgrade referrer":           {"Referrer-Policy", "strict-origin, no-referrer-when-downgrade", "Referrer-Policy keeps paths same-origin"},
		"no referrer policy":           {"Referrer-Policy", "", "Referrer-Policy keeps paths same-origin"},
		"no HSTS":                      {"Strict-Transport-Security", "", "Strict-Transport-Security for a year"},
		"short HSTS":                   {"Strict-Transport-Security", "max-age=86400", "Strict-Transport-Security for a year"},
		"HSTS max-age without a value": {"Strict-Transport-Security", "max-age", "Strict-Transport-Security for a year"},
		"malformed HSTS max-age":       {"Strict-Transport-Security", "max-age=forever", "Strict-Transport-Security for a year"},
	} {
		t.Run(name, func(t *testing.T) {
			headers := map[string]string{}
			for k, v := range good {
				headers[k] = v
			}
			if tc.value == "" {
				delete(headers, tc.header)
			} else {
				headers[tc.header] = tc.value
			}
			r := sectest.CheckSecurityHeaders(withHeaders(headers), &sectest.HeaderOptions{TLS: true})
			assert.Equal(t, []string{"GET /.sectest/no-such-route: " + tc.broken}, failedNames(r))
		})
	}
}

func TestSecurityHeadersWithoutCSPLoseFrameAncestors(t *testing.T) {
	r := sectest.CheckSecurityHeaders(withHeaders(map[string]string{
		"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer",
	}), &sectest.HeaderOptions{})
	assert.Equal(t, []string{
		"GET /.sectest/no-such-route: Content-Security-Policy restricts sources",
		"GET /.sectest/no-such-route: framing refused",
	}, failedNames(r))
}

func TestSecurityHeadersCheckTheUnmatchedRoute(t *testing.T) {
	// Headers set by the route's handler only: the mux's own 404 has none.
	mux := http.NewServeMux()
	mux.Handle("GET /api/things", middleware.SecurityHeaders(http.NotFoundHandler(), true))
	r := sectest.CheckSecurityHeaders(mux, &sectest.HeaderOptions{Paths: []string{"/api/things"}, TLS: true})
	for _, name := range failedNames(r) {
		assert.Contains(t, name, "GET /.sectest/no-such-route: ")
	}
	// The mux's 404 goes through http.Error, which sets nosniff itself.
	assert.Len(t, r.Failed(), 4)
}

func TestHSTSIsNotRequiredOverPlainHTTP(t *testing.T) {
	r := sectest.CheckSecurityHeaders(kitApp(false), nil)
	assert.Empty(t, failedNames(r))
	for _, c := range r.Checks() {
		assert.NotContains(t, c.Guarantee, "Strict-Transport-Security")
	}
}
