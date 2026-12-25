# sectest

Security checks an app calls from its own tests, so the guarantees the kit's
middleware gives are checked on every pull request, in-process and fast.

Each check returns a `Report`, one entry per guarantee it checked, and has an
`Assert...` form that logs every check and fails the test once per broken
guarantee, by name (`GET /api/me: refuses an expired token (cookie)`). A
report with nothing in it fails too: an empty route list proves nothing.

| Check | Where | What it asserts |
|---|---|---|
| `CheckSecurityHeaders` | here | On each path, and on an unmatched one: a CSP with a `default-src` and no wildcard or unsafe script source; framing refused (`frame-ancestors`, or `X-Frame-Options`); `nosniff`; a Referrer-Policy that keeps paths same-origin; under TLS, HSTS for at least a year. |
| `CheckCookies` | here | Each named cookie is set with HttpOnly, Secure, SameSite Lax or Strict, its path, and a bounded lifetime. A `CookieRule` relaxes an attribute only by saying so (`Insecure`, `ScriptReadable`). |
| `CheckAuthentication` | `auth/authn/authntest` | A protected route answers 401 to no credential, an expired token, a tampered signature, tampered claims, an unsigned token, a refresh token and another secret's token, in the cookie and as a bearer token, and accepts a valid session. |
| `CheckCSRF` | `auth/authn/authntest` | A write answers 403 to no CSRF token, another session's, a malformed one, the right one from another origin and the right one with no origin, and accepts the right one from the app's origin. |
| `CheckAccess`, `CheckBrowser` | `web/rpc/rpctest` | Every method of a ConnectRPC server refuses each kind of caller it isn't for, before reading the request, and admits the others; a cookie call, reads by GET included, needs a live session, its CSRF token and the app's origin. |
| `CheckTenantIsolation` | `db/dbtest` | A row one tenant commits can't be read, updated, deleted or inserted in its name by another tenant, nor read with no tenant set; its owner sees it. No table in the schema is left off the list. |

The checks assert properties, not the kit's exact header strings, so an app
serving pages with its own CSP passes as long as the guarantees hold. Each
accepted case is there so the refusals mean something: a route that refuses
everyone would pass the rest.

```go
func TestSecurity(t *testing.T) {
	h := newServer(t) // the app's handler, middleware and all
	sectest.AssertSecurityHeaders(t, h, &sectest.HeaderOptions{Paths: []string{"/api/me"}, TLS: true})

	creds, err := authntest.NewCredentials(&authntest.CredentialsConfig{Secret: jwtSecret, UserID: user, TenantID: tenant})
	require.NoError(t, err)
	app := &authntest.App{Handler: h, Origin: "https://app.example", SessionCookie: "app_session", Credentials: creds}
	authntest.AssertAuthentication(t, app, &authntest.Route{Method: "GET", Path: "/api/me"})
	authntest.AssertCSRF(t, app, &authntest.Route{Method: "POST", Path: "/api/things", Body: []byte(`{"name":"x"}`)})
}
```

An app that also checks sessions against its own store passes a live one's
id, so a refusal is about the token and not an unknown session. Its own
refused sessions carry their own CSRF token, and a route that ends the
session revives it after each request:

```go
creds, err := authntest.NewCredentials(&authntest.CredentialsConfig{
	Secret: jwtSecret, UserID: user, TenantID: tenant, SessionID: live.ID,
})
require.NoError(t, err)
creds.Refused = append(creds.Refused, &authntest.RefusedToken{
	Guarantee: "a signed-out session", Token: ended.Access, CSRFToken: ended.CSRF,
})
signOut := &authntest.Route{Method: "POST", Path: "/api/sign-out", Reset: func() error { return revive(live.ID) }}
```

A table whose policies read a setting besides the tenant sets it in
`dbtest.IsolationTable`'s `Setup`, which runs in every transaction the check
opens.

## Tests

This library's tests are plain Go and need no Docker: `go test ./sectest/...` from the repo root. The repo's `./test.sh` runs them with everything else, including lint. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
