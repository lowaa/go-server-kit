package sectest

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// CookieRule is what one cookie must look like. Its zero value asks for
// the safe setting of every attribute; each field relaxes one, so a rule
// says out loud what a cookie gives up.
type CookieRule struct {
	Name string
	// ScriptReadable lets the cookie go without HttpOnly.
	ScriptReadable bool
	// Insecure lets the cookie go without Secure: local http development.
	Insecure bool
	// SameSiteStrict asks for Strict; otherwise Lax or Strict will do.
	// None, or no SameSite at all, never passes.
	SameSiteStrict bool
	// Path is the path the cookie must be scoped to; empty means "/".
	Path string
	// MaxLifetime bounds how long the cookie may live. Zero means it must
	// be a session cookie, with neither Max-Age nor Expires.
	MaxLifetime time.Duration
	// Now reads the time an Expires attribute is measured from; nil means
	// time.Now.
	Now func() time.Time
}

// CheckCookies checks each rule's cookie among cookies -- a response's
// Set-Cookies, e.g. httptest.ResponseRecorder.Result().Cookies(). A rule
// whose cookie is missing fails, and so does one being deleted (Max-Age
// below zero): check the response that sets it. A name set more than once
// is checked each time.
func CheckCookies(cookies []*http.Cookie, rules ...*CookieRule) *Report {
	r := &Report{}
	for _, rule := range rules {
		found := false
		for _, c := range cookies {
			if c.Name == rule.Name {
				found = true
				rule.check(r, c)
			}
		}
		if !found {
			r.Add("cookie "+rule.Name+": set", false, "the response sets no such cookie")
		}
	}
	return r
}

// AssertCookies is CheckCookies, failing t on each broken guarantee.
func AssertCookies(t testing.TB, cookies []*http.Cookie, rules ...*CookieRule) {
	t.Helper()
	CheckCookies(cookies, rules...).Assert(t)
}

func (rule *CookieRule) check(r *Report, c *http.Cookie) {
	where := "cookie " + rule.Name + ": "
	if !rule.ScriptReadable {
		r.Addf(where+"HttpOnly", c.HttpOnly, "HttpOnly is %t", c.HttpOnly)
	}
	if !rule.Insecure {
		r.Addf(where+"Secure", c.Secure, "Secure is %t", c.Secure)
	}
	r.Addf(where+"SameSite", rule.sameSiteOK(c.SameSite), "want %s; got %s", rule.wantSameSite(), sameSiteName(c.SameSite))

	wantPath := rule.Path
	if wantPath == "" {
		wantPath = "/"
	}
	r.Addf(where+"Path", c.Path == wantPath, "want %q; got %q", wantPath, c.Path)

	lifetime, persistent := rule.lifetime(c)
	switch {
	case c.MaxAge < 0:
		r.Add(where+"expiry", false, "the cookie is being deleted (Max-Age < 0); check the response that sets it")
	case rule.MaxLifetime == 0:
		r.Addf(where+"expiry", !persistent, "want a session cookie; it lives %s", lifetime)
	default:
		r.Addf(where+"expiry", persistent && lifetime > 0 && lifetime <= rule.MaxLifetime,
			"want a lifetime in (0, %s]; got %s", rule.MaxLifetime, describeLifetime(lifetime, persistent))
	}
}

// lifetime is how long c lives from now, and whether it outlives the
// browser session at all. Max-Age wins over Expires, as in browsers.
func (rule *CookieRule) lifetime(c *http.Cookie) (time.Duration, bool) {
	if c.MaxAge > 0 {
		return time.Duration(c.MaxAge) * time.Second, true
	}
	if c.Expires.IsZero() {
		return 0, false
	}
	now := time.Now
	if rule.Now != nil {
		now = rule.Now
	}
	return c.Expires.Sub(now()), true
}

func describeLifetime(d time.Duration, persistent bool) string {
	if !persistent {
		return "a session cookie"
	}
	return d.String()
}

func (rule *CookieRule) sameSiteOK(got http.SameSite) bool {
	if rule.SameSiteStrict {
		return got == http.SameSiteStrictMode
	}
	return got == http.SameSiteStrictMode || got == http.SameSiteLaxMode
}

func (rule *CookieRule) wantSameSite() string {
	if rule.SameSiteStrict {
		return "Strict"
	}
	return "Lax or Strict"
}

func sameSiteName(s http.SameSite) string {
	switch s {
	case http.SameSiteStrictMode:
		return "Strict"
	case http.SameSiteLaxMode:
		return "Lax"
	case http.SameSiteNoneMode:
		return "None"
	case 0, http.SameSiteDefaultMode:
		return "unset"
	}
	return fmt.Sprintf("unknown (%d)", s)
}
