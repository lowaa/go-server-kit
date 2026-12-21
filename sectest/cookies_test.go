package sectest_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/lowaa/go-server-kit/sectest"
)

// setCookies is what a client parses from a response setting c, so the
// checks see the cookie as it travels, not as the handler built it.
func setCookies(cs ...*http.Cookie) []*http.Cookie {
	rec := httptest.NewRecorder()
	for _, c := range cs {
		http.SetCookie(rec, c)
	}
	return rec.Result().Cookies()
}

func sessionCookie() *http.Cookie {
	return &http.Cookie{
		Name: "app_session", Value: "v", Path: "/", MaxAge: 900,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	}
}

var sessionRule = &sectest.CookieRule{Name: "app_session", MaxLifetime: 15 * time.Minute}

func TestCookiesPassASafeCookie(t *testing.T) {
	r := sectest.CheckCookies(setCookies(sessionCookie()), sessionRule)
	assert.Empty(t, failedNames(r))
	assert.Len(t, r.Checks(), 5)
	sectest.AssertCookies(t, setCookies(sessionCookie()), sessionRule)
}

func TestCookiesNameEachBrokenGuarantee(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(c *http.Cookie)
		broken  string
	}{
		"script-readable": {func(c *http.Cookie) { c.HttpOnly = false }, "HttpOnly"},
		"sent over http":  {func(c *http.Cookie) { c.Secure = false }, "Secure"},
		"SameSite None":   {func(c *http.Cookie) { c.SameSite = http.SameSiteNoneMode }, "SameSite"},
		"SameSite unset":  {func(c *http.Cookie) { c.SameSite = 0 }, "SameSite"},
		"wrong path":      {func(c *http.Cookie) { c.Path = "/api" }, "Path"},
		"too long":        {func(c *http.Cookie) { c.MaxAge = 3600 }, "expiry"},
		"no expiry":       {func(c *http.Cookie) { c.MaxAge = 0 }, "expiry"},
		"being deleted":   {func(c *http.Cookie) { c.MaxAge = -1 }, "expiry"},
	} {
		t.Run(name, func(t *testing.T) {
			c := sessionCookie()
			tc.breakIt(c)
			r := sectest.CheckCookies(setCookies(c), sessionRule)
			assert.Equal(t, []string{"cookie app_session: " + tc.broken}, failedNames(r))
		})
	}
}

func TestCookiesBeingDeletedSaySo(t *testing.T) {
	c := sessionCookie()
	c.MaxAge = -1
	failed := sectest.CheckCookies(setCookies(c), sessionRule).Failed()
	if assert.Len(t, failed, 1) {
		assert.Contains(t, failed[0].Detail, "being deleted")
	}
}

func TestCookiesMissingIsAFailure(t *testing.T) {
	r := sectest.CheckCookies(setCookies(sessionCookie()), &sectest.CookieRule{Name: "app_consent"})
	assert.Equal(t, []string{"cookie app_consent: set"}, failedNames(r))
}

func TestCookieRuleRelaxations(t *testing.T) {
	c := sessionCookie()
	c.HttpOnly, c.Secure, c.Path, c.MaxAge = false, false, "/app", 0
	r := sectest.CheckCookies(setCookies(c), &sectest.CookieRule{Name: "app_session", ScriptReadable: true, Insecure: true, Path: "/app"})
	assert.Empty(t, failedNames(r), "a session cookie with the relaxations its rule names")

	strict := &sectest.CookieRule{Name: "app_session", SameSiteStrict: true, MaxLifetime: time.Hour}
	assert.Equal(t, []string{"cookie app_session: SameSite"}, failedNames(sectest.CheckCookies(setCookies(sessionCookie()), strict)))
	c = sessionCookie()
	c.SameSite = http.SameSiteStrictMode
	assert.Empty(t, failedNames(sectest.CheckCookies(setCookies(c), strict)))
}

func TestCookieExpiresIsMeasuredFromNow(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	rule := &sectest.CookieRule{Name: "app_session", MaxLifetime: time.Hour, Now: func() time.Time { return now }}
	c := sessionCookie()
	c.MaxAge = 0
	c.Expires = now.Add(30 * time.Minute)
	assert.Empty(t, failedNames(sectest.CheckCookies(setCookies(c), rule)))

	for _, expires := range []time.Time{now.Add(2 * time.Hour), now, now.Add(-time.Minute)} {
		c.Expires = expires
		assert.Equal(t, []string{"cookie app_session: expiry"}, failedNames(sectest.CheckCookies(setCookies(c), rule)), expires)
	}
}

func TestCookiesSetTwiceAreEachChecked(t *testing.T) {
	bad := sessionCookie()
	bad.Secure = false
	r := sectest.CheckCookies(setCookies(sessionCookie(), bad), sessionRule)
	assert.Equal(t, []string{"cookie app_session: Secure"}, failedNames(r))
}
