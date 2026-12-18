// Package authntest helps test what sits behind authn. Guard builds the
// middleware's pieces for handler tests that authenticate by bearer token
// (or not at all) and so never reach the guard's checks. CheckAuthentication
// and CheckCSRF check, from an app's own tests, that its routes refuse the
// sessions and cross-site writes authn is there to refuse.
package authntest

import (
	"log/slog"

	"github.com/lowaa/go-server-kit/auth/audit"
	"github.com/lowaa/go-server-kit/auth/authn"
)

// AppURL is the app the guard from Guard protects.
const AppURL = "https://app.example"

// Guard is a BrowserGuard for AppURL that accepts no CSRF token, so a
// cookie-authenticated write through it is always refused.
func Guard() *authn.BrowserGuard {
	g, err := authn.NewBrowserGuard(AppURL, func(string, string) bool { return false },
		audit.New(&audit.Config{Logger: slog.DiscardHandler}))
	if err != nil {
		// AppURL is a constant with an origin; this cannot happen.
		panic(err)
	}
	return g
}
