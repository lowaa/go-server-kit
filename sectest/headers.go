package sectest

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// unmatchedPath is requested besides the app's own paths: a 404 the mux
// answers itself must carry the headers too, which it only does when the
// middleware wraps the whole mux rather than each route.
const unmatchedPath = "/.sectest/no-such-route"

// MinHSTSMaxAge is the shortest HSTS max-age accepted: a year, what
// browsers' preload lists ask for.
const MinHSTSMaxAge = 365 * 24 * 60 * 60

// HeaderOptions says where to look for the security headers.
type HeaderOptions struct {
	// Paths are requested with GET; each response, whatever its status,
	// must carry the headers. An unmatched path is always added.
	Paths []string
	// TLS says the app is served over https, so HSTS is required. Over
	// plain http browsers ignore it, so it is not checked.
	TLS bool
}

// CheckSecurityHeaders requests each path from h and checks the response's
// security headers: a CSP with a default-src and no wildcard or unsafe
// script source; framing refused (CSP frame-ancestors, or
// X-Frame-Options); X-Content-Type-Options nosniff; a Referrer-Policy
// that never sends a path cross-origin nor anything over a downgrade; and
// under TLS, HSTS for at least MinHSTSMaxAge. Nil opts checks only the
// unmatched path, over http. It checks properties rather
// than web/middleware's exact strings, so an app whose pages need a looser
// CSP than the kit's API policy still passes while the guarantees hold.
func CheckSecurityHeaders(h http.Handler, opts *HeaderOptions) *Report {
	if opts == nil {
		opts = &HeaderOptions{}
	}
	scheme := "http://"
	if opts.TLS {
		scheme = "https://"
	}
	r := &Report{}
	for _, path := range append(slices.Clone(opts.Paths), unmatchedPath) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, scheme+"app.example"+path, nil))
		checkHeaders(r, "GET "+path, rec.Header(), opts.TLS)
	}
	return r
}

// AssertSecurityHeaders is CheckSecurityHeaders, failing t on each broken
// guarantee.
func AssertSecurityHeaders(t testing.TB, h http.Handler, opts *HeaderOptions) {
	t.Helper()
	CheckSecurityHeaders(h, opts).Assert(t)
}

func checkHeaders(r *Report, where string, h http.Header, tls bool) {
	policies := parseCSPs(h.Values("Content-Security-Policy"))
	csp := strings.Join(h.Values("Content-Security-Policy"), ", ")

	r.Addf(where+": Content-Security-Policy restricts sources", slices.ContainsFunc(policies, restrictsSources),
		"want a default-src with no wildcard, and no 'unsafe-inline' or 'unsafe-eval' script source; got %q", csp)

	xfo := strings.ToUpper(strings.TrimSpace(h.Get("X-Frame-Options")))
	r.Addf(where+": framing refused", slices.ContainsFunc(policies, refusesFraming) || xfo == "DENY" || xfo == "SAMEORIGIN",
		"want CSP frame-ancestors 'none' or 'self', or X-Frame-Options DENY or SAMEORIGIN; got CSP %q, X-Frame-Options %q", csp, xfo)

	nosniff := h.Get("X-Content-Type-Options")
	r.Addf(where+": X-Content-Type-Options nosniff", strings.EqualFold(strings.TrimSpace(nosniff), "nosniff"),
		"got %q", nosniff)

	referrer := h.Get("Referrer-Policy")
	r.Addf(where+": Referrer-Policy keeps paths same-origin", safeReferrerPolicy(referrer),
		"want no-referrer, same-origin, strict-origin or strict-origin-when-cross-origin; got %q", referrer)

	if tls {
		hsts := h.Get("Strict-Transport-Security")
		r.Addf(where+": Strict-Transport-Security for a year", hstsMaxAge(hsts) >= MinHSTSMaxAge,
			"want max-age >= %d; got %q", MinHSTSMaxAge, hsts)
	}
}

// csp is one policy: each directive's sources, lower-cased.
type csp map[string][]string

// parseCSPs parses each header value; a value may itself hold several
// comma-separated policies, each enforced on its own.
func parseCSPs(values []string) []csp {
	var out []csp
	for _, v := range values {
		for _, policy := range strings.Split(v, ",") {
			p := csp{}
			for _, directive := range strings.Split(policy, ";") {
				fields := strings.Fields(strings.ToLower(directive))
				// A repeated directive is ignored by browsers after its first.
				if len(fields) > 0 && p[fields[0]] == nil {
					p[fields[0]] = append([]string{}, fields[1:]...)
				}
			}
			out = append(out, p)
		}
	}
	return out
}

// restrictsSources holds when the policy names a default-src without a
// wildcard, and the sources scripts fall back to allow neither inline
// script nor eval. Every enforced policy must be passed, so one such
// policy is enough.
func restrictsSources(p csp) bool {
	def, ok := p["default-src"]
	if !ok || hasWildcard(def) {
		return false
	}
	script, ok := p["script-src"]
	if !ok {
		script = def
	}
	// Script elements and inline handlers each take their own directive
	// first, so each of the three effective lists must be safe.
	for _, d := range []string{"script-src", "script-src-elem", "script-src-attr"} {
		sources, ok := p[d]
		if !ok {
			sources = script
		}
		if hasWildcard(sources) || slices.Contains(sources, "'unsafe-inline'") || slices.Contains(sources, "'unsafe-eval'") {
			return false
		}
	}
	return true
}

// hasWildcard holds for a source that allows any host: "*", a scheme
// alone ("https:"), or a scheme with a wildcard host ("https://*"). A
// subdomain wildcard ("*.example.com") stays within one site the app
// names, so it is allowed.
func hasWildcard(sources []string) bool {
	return slices.ContainsFunc(sources, func(s string) bool {
		if s == "*" || (strings.HasSuffix(s, ":") && !strings.HasPrefix(s, "'")) {
			return true
		}
		_, host, found := strings.Cut(s, "://")
		if !found {
			host = s
		}
		host, _, _ = strings.Cut(host, "/")
		host, _, _ = strings.Cut(host, ":")
		return host == "*"
	})
}

func refusesFraming(p csp) bool {
	ancestors, ok := p["frame-ancestors"]
	if !ok || len(ancestors) != 1 {
		return false
	}
	return ancestors[0] == "'none'" || ancestors[0] == "'self'"
}

// safeReferrerPolicy reads the policy the way a browser does: the last
// token it understands wins.
func safeReferrerPolicy(header string) bool {
	known := map[string]bool{
		"no-referrer": true, "same-origin": true, "strict-origin": true, "strict-origin-when-cross-origin": true,
		"no-referrer-when-downgrade": false, "origin": false, "origin-when-cross-origin": false, "unsafe-url": false,
	}
	safe := false
	for _, token := range strings.Split(header, ",") {
		if ok, isKnown := known[strings.ToLower(strings.TrimSpace(token))]; isKnown {
			safe = ok
		}
	}
	return safe
}

// hstsMaxAge is the header's max-age, or -1 for none.
func hstsMaxAge(header string) int {
	for _, directive := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(directive), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "max-age") {
			continue
		}
		n, err := strconv.Atoi(strings.Trim(strings.TrimSpace(value), `"`))
		if err != nil {
			return -1 //nomutant:invert-negatives any value under MinHSTSMaxAge fails the same
		}
		return n
	}
	return -1 //nomutant:invert-negatives any value under MinHSTSMaxAge fails the same
}
