package authntest_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/auth/audit"
	"github.com/lowaa/go-server-kit/auth/auth"
	"github.com/lowaa/go-server-kit/auth/authn"
	"github.com/lowaa/go-server-kit/auth/authn/authntest"
	"github.com/lowaa/go-server-kit/sectest"
)

const (
	sessionCookie = "app_session"
	ttl           = 15 * time.Minute
)

var (
	secret = bytes.Repeat([]byte("k"), 32)
	now    = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	clock  = func() time.Time { return now }

	me     = &authntest.Route{Method: http.MethodGet, Path: "/api/me"}
	create = &authntest.Route{Method: http.MethodPost, Path: "/api/things", Body: []byte(`{"name":"x"}`)}
)

// appConfig is how an app wires authn; each test app below gets one piece
// of it wrong.
type appConfig struct {
	verify authn.UserVerifier
	csrf   authn.CSRFValidator
	// writesPublic marks the write Public, as if its author forgot it
	// changes a user's data.
	writesPublic bool
	// onWrite runs in the write's handler, once it is let through.
	onWrite func()
}

func goodConfig() *appConfig {
	tokens, err := auth.NewCSRFTokens(secret)
	if err != nil {
		panic(err)
	}
	return &appConfig{verify: verifierFor(signer().ParseAccessToken), csrf: tokens.Valid}
}

func signer() *auth.Signer { return auth.NewSigner(secret, ttl, ttl).WithClock(clock) }

func verifierFor(parse func(string) (auth.Claims, error)) authn.UserVerifier {
	return func(_ context.Context, token string) (*authn.User, error) {
		c, err := parse(token)
		if err != nil {
			return nil, err
		}
		return &authn.User{ID: c.UserID, TenantID: c.TenantID, SessionID: c.SessionID}, nil
	}
}

type thingInput struct {
	Body struct {
		Name string `json:"name"`
	}
}

// newApp is an app on the kit's stack, as an app's cmd/api mounts it.
func newApp(cfg *appConfig) http.Handler {
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("test", "0.0.0"))
	guard, err := authn.NewBrowserGuard(authntest.AppURL, cfg.csrf, audit.New(&audit.Config{Logger: slog.DiscardHandler}))
	if err != nil {
		panic(err)
	}
	api.UseMiddleware(authn.NewPolicy().DefaultDeny(api, slog.DiscardHandler))
	api.UseMiddleware(guard.PublicWrites(api))
	api.UseMiddleware(authn.UserMiddleware(api, &authn.UserMiddlewareConfig{
		Verify: cfg.verify, Guard: guard, SessionCookie: sessionCookie,
	}))
	huma.Register(api, huma.Operation{Method: http.MethodGet, Path: "/api/me", Metadata: authn.RequireUser()},
		func(context.Context, *struct{}) (*struct{}, error) { return &struct{}{}, nil })
	writeMarker := authn.RequireUser()
	if cfg.writesPublic {
		writeMarker = authn.Public()
	}
	huma.Register(api, huma.Operation{Method: http.MethodPost, Path: "/api/things", Metadata: writeMarker},
		func(context.Context, *thingInput) (*struct{}, error) {
			if cfg.onWrite != nil {
				cfg.onWrite()
			}
			return &struct{}{}, nil
		})
	return mux
}

func credentials(t *testing.T) *authntest.Credentials {
	t.Helper()
	creds, err := authntest.NewCredentials(&authntest.CredentialsConfig{
		Secret: secret, UserID: uuid.New(), TenantID: uuid.New(), AccessTTL: ttl, Now: clock,
	})
	require.NoError(t, err)
	return creds
}

func appUnderCheck(t *testing.T, h http.Handler) *authntest.App {
	t.Helper()
	return &authntest.App{Handler: h, Origin: authntest.AppURL, SessionCookie: sessionCookie, Credentials: credentials(t)}
}

func failedNames(r *sectest.Report) []string {
	var names []string
	for _, c := range r.Failed() {
		names = append(names, c.Guarantee)
	}
	slices.Sort(names)
	return names
}

func TestAuthenticationPassesTheKitStack(t *testing.T) {
	app := appUnderCheck(t, newApp(goodConfig()))
	r := authntest.CheckAuthentication(app, me, create)
	assert.Empty(t, failedNames(r))
	// Per route: no credential, then per transport six refused and one valid.
	assert.Len(t, r.Checks(), 2*(1+2*(6+1)))
	authntest.AssertAuthentication(t, app, me, create)
}

func TestAuthenticationNamesEachBrokenGuarantee(t *testing.T) {
	both := func(guarantee string) []string {
		return []string{"GET /api/me: refuses " + guarantee + " (bearer)", "GET /api/me: refuses " + guarantee + " (cookie)"}
	}
	for name, tc := range map[string]struct {
		verify authn.UserVerifier
		broken []string
	}{
		"ignores expiry": {
			verify: verifierFor(auth.NewSigner(secret, ttl, ttl).WithClock(func() time.Time { return now.Add(-time.Hour) }).ParseAccessToken),
			broken: both("an expired token"),
		},
		"takes refresh tokens": {
			verify: verifierFor(func(tok string) (auth.Claims, error) {
				if c, err := signer().ParseAccessToken(tok); err == nil {
					return c, nil
				}
				return signer().ParseRefreshToken(tok)
			}),
			broken: both("a refresh token"),
		},
		"skips the signature": {
			verify: verifierFor(func(tok string) (auth.Claims, error) {
				var c auth.Claims
				if _, _, err := jwt.NewParser().ParseUnverified(tok, &c); err != nil {
					return auth.Claims{}, err
				}
				if c.ExpiresAt == nil || !now.Before(c.ExpiresAt.Time) || c.Type != "access" {
					return auth.Claims{}, errors.New("expired")
				}
				return c, nil
			}),
			broken: slices.Concat(both("a tampered signature"), both("an unsigned token"),
				both("another secret's token"), both("tampered claims")),
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := goodConfig()
			cfg.verify = tc.verify
			r := authntest.CheckAuthentication(appUnderCheck(t, newApp(cfg)), me)
			want := slices.Clone(tc.broken)
			slices.Sort(want)
			assert.Equal(t, want, failedNames(r))
		})
	}
}

func TestAuthenticationCatchesAnOpenRoute(t *testing.T) {
	cfg := goodConfig()
	cfg.writesPublic = true
	r := authntest.CheckAuthentication(appUnderCheck(t, newApp(cfg)), create)
	names := failedNames(r)
	assert.Contains(t, names, "POST /api/things: refuses no credential")
	assert.Contains(t, names, "POST /api/things: refuses an expired token (cookie)")
	assert.NotContains(t, names, "POST /api/things: accepts a valid session (cookie)")
}

func TestAuthenticationCatchesARouteThatRefusesEveryone(t *testing.T) {
	cfg := goodConfig()
	cfg.verify = func(context.Context, string) (*authn.User, error) { return nil, errors.New("no") }
	r := authntest.CheckAuthentication(appUnderCheck(t, newApp(cfg)), me)
	assert.Equal(t, []string{"GET /api/me: accepts a valid session (bearer)", "GET /api/me: accepts a valid session (cookie)"},
		failedNames(r))
}

func TestCSRFPassesTheKitStack(t *testing.T) {
	app := appUnderCheck(t, newApp(goodConfig()))
	r := authntest.CheckCSRF(app, create)
	assert.Empty(t, failedNames(r))
	assert.Len(t, r.Checks(), 6)
	authntest.AssertCSRF(t, app, create)
}

func TestCSRFCatchesAnUncheckedToken(t *testing.T) {
	cfg := goodConfig()
	cfg.csrf = func(string, string) bool { return true }
	r := authntest.CheckCSRF(appUnderCheck(t, newApp(cfg)), create)
	assert.Equal(t, []string{
		"POST /api/things: refuses a malformed CSRF token",
		"POST /api/things: refuses another session's CSRF token",
		"POST /api/things: refuses no CSRF token",
	}, failedNames(r))
}

func TestCSRFCatchesAnUncheckedOrigin(t *testing.T) {
	// Checks the token but not where the request came from.
	tokens, err := auth.NewCSRFTokens(secret)
	require.NoError(t, err)
	verify := verifierFor(signer().ParseAccessToken)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		u, err := verify(r.Context(), c.Value)
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !tokens.Valid(u.SessionID, r.Header.Get(authn.CSRFHeader)) {
			w.WriteHeader(http.StatusForbidden)
		}
	})
	r := authntest.CheckCSRF(appUnderCheck(t, h), create)
	assert.Equal(t, []string{
		"POST /api/things: refuses the right CSRF token from another origin",
		"POST /api/things: refuses the right CSRF token with no Origin or Referer",
	}, failedNames(r))
}

func TestCSRFCatchesARouteThatRefusesEveryWrite(t *testing.T) {
	cfg := goodConfig()
	cfg.csrf = func(string, string) bool { return false }
	r := authntest.CheckCSRF(appUnderCheck(t, newApp(cfg)), create)
	assert.Equal(t, []string{"POST /api/things: accepts the right CSRF token from the app's origin"}, failedNames(r))
}

func TestCSRFRefusesToCheckARead(t *testing.T) {
	r := authntest.CheckCSRF(appUnderCheck(t, newApp(goodConfig())), me)
	assert.Equal(t, []string{"GET /api/me: is a state-changing route"}, failedNames(r))
}

func TestCredentialsCSRFSecretDefaultsToTheSigningSecret(t *testing.T) {
	other := bytes.Repeat([]byte("c"), 32)
	creds, err := authntest.NewCredentials(&authntest.CredentialsConfig{Secret: secret, CSRFSecret: other, Now: clock})
	require.NoError(t, err)
	claims, err := signer().ParseAccessToken(creds.Valid)
	require.NoError(t, err)
	tokens, err := auth.NewCSRFTokens(other)
	require.NoError(t, err)
	assert.True(t, tokens.Valid(claims.SessionID, creds.CSRFToken))
	assert.False(t, tokens.Valid(claims.SessionID, creds.OtherSessionCSRFToken))

	_, err = authntest.NewCredentials(&authntest.CredentialsConfig{Secret: secret, CSRFSecret: []byte("short")})
	assert.Error(t, err, "a secret too short to key CSRF tokens")
	_, err = authntest.NewCredentials(&authntest.CredentialsConfig{Secret: []byte("short"), CSRFSecret: other})
	assert.Error(t, err, "a secret too short to sign tokens")
}

func TestCredentialsTamperedClaimsNameAnotherTenant(t *testing.T) {
	creds := credentials(t)
	var tampered string
	for _, r := range creds.Refused {
		if r.Guarantee == "tampered claims" {
			tampered = r.Token
		}
	}
	var valid, forged auth.Claims
	_, _, err := jwt.NewParser().ParseUnverified(creds.Valid, &valid)
	require.NoError(t, err)
	_, _, err = jwt.NewParser().ParseUnverified(tampered, &forged)
	require.NoError(t, err)
	assert.Equal(t, valid.UserID, forged.UserID)
	assert.NotEqual(t, valid.TenantID, forged.TenantID)
	assert.Equal(t, creds.Valid[strings.LastIndexByte(creds.Valid, '.'):], tampered[strings.LastIndexByte(tampered, '.'):],
		"the original signature is kept")
}

func TestRoutesCarryTheirBody(t *testing.T) {
	type seen struct{ body, contentType string }
	var got []seen
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b bytes.Buffer
		_, _ = b.ReadFrom(r.Body)
		got = append(got, seen{b.String(), r.Header.Get("Content-Type")})
	})
	app := appUnderCheck(t, h)
	authntest.CheckCSRF(app, create, &authntest.Route{Method: http.MethodPut, Path: "/form", Body: []byte("a=b"),
		ContentType: "application/x-www-form-urlencoded"}, &authntest.Route{Method: http.MethodDelete, Path: "/x/1/"})
	require.Len(t, got, 18)
	assert.Equal(t, seen{`{"name":"x"}`, "application/json"}, got[0])
	assert.Equal(t, seen{"a=b", "application/x-www-form-urlencoded"}, got[6])
	assert.Equal(t, seen{"", ""}, got[12])
}

// sessions is the app's own record of which sessions are live.
type sessions struct{ live map[string]bool }

func (s *sessions) verify(ctx context.Context, token string) (*authn.User, error) {
	u, err := verifierFor(signer().ParseAccessToken)(ctx, token)
	if err != nil {
		return nil, err
	}
	if !s.live[u.SessionID] {
		return nil, errors.New("no such session")
	}
	return u, nil
}

// signOutApp is an app whose every accepted write ends the session it came
// with, as a sign-out route does.
func (s *sessions) signOutApp() http.Handler {
	cfg := goodConfig()
	var current string
	cfg.verify = func(ctx context.Context, token string) (*authn.User, error) {
		u, err := s.verify(ctx, token)
		if err == nil {
			current = u.SessionID
		}
		return u, err
	}
	cfg.onWrite = func() { delete(s.live, current) }
	return newApp(cfg)
}

func credentialsFor(t *testing.T, sessionID string) *authntest.Credentials {
	t.Helper()
	creds, err := authntest.NewCredentials(&authntest.CredentialsConfig{
		Secret: secret, UserID: uuid.New(), TenantID: uuid.New(), SessionID: sessionID, AccessTTL: ttl, Now: clock,
	})
	require.NoError(t, err)
	return creds
}

func TestCredentialsNameTheGivenSession(t *testing.T) {
	creds := credentialsFor(t, "session-1")
	tokens, err := auth.NewCSRFTokens(secret)
	require.NoError(t, err)
	assert.True(t, tokens.Valid("session-1", creds.CSRFToken))
	assert.False(t, tokens.Valid("session-1", creds.OtherSessionCSRFToken))
	for _, tok := range append([]*authntest.RefusedToken{{Guarantee: "valid", Token: creds.Valid}}, creds.Refused...) {
		var c auth.Claims
		_, _, err := jwt.NewParser().ParseUnverified(tok.Token, &c)
		require.NoError(t, err, tok.Guarantee)
		assert.Equal(t, "session-1", c.SessionID, tok.Guarantee)
	}
}

func TestCredentialsMintAFreshSessionByDefault(t *testing.T) {
	var ids []string
	for range 2 {
		claims, err := signer().ParseAccessToken(credentials(t).Valid)
		require.NoError(t, err)
		ids = append(ids, claims.SessionID)
	}
	assert.NotEmpty(t, ids[0])
	assert.NotEqual(t, ids[0], ids[1])
}

// A refused token for another session is sent with its own CSRF token, so
// a cookie write reaches the session check.
func TestRefusedTokensCarryTheirOwnCSRFToken(t *testing.T) {
	s := &sessions{live: map[string]bool{"live": true}}
	cfg := goodConfig()
	cfg.verify = s.verify
	app := appUnderCheck(t, newApp(cfg))
	app.Credentials = credentialsFor(t, "live")
	ended := credentialsFor(t, "ended")
	refused := &authntest.RefusedToken{Guarantee: "a signed-out session", Token: ended.Valid, CSRFToken: ended.CSRFToken}
	app.Credentials.Refused = append(app.Credentials.Refused, refused)
	assert.Empty(t, failedNames(authntest.CheckAuthentication(app, me, create)))

	// An app that never looks sessions up lets it through.
	app.Handler = newApp(goodConfig())
	r := authntest.CheckAuthentication(app, create)
	assert.Equal(t, []string{
		"POST /api/things: refuses a signed-out session (bearer)",
		"POST /api/things: refuses a signed-out session (cookie)",
	}, failedNames(r))
	for _, c := range r.Failed() {
		assert.Contains(t, c.Detail, "got 204", "accepted, not refused for the CSRF token")
	}
}

func TestResetRevivesTheSessionARouteEnds(t *testing.T) {
	s := &sessions{live: map[string]bool{"live": true}}
	app := appUnderCheck(t, s.signOutApp())
	app.Credentials = credentialsFor(t, "live")
	signOut := *create
	resets := 0
	signOut.Reset = func() error {
		resets++
		s.live["live"] = true
		return nil
	}
	auths := authntest.CheckAuthentication(app, &signOut, me)
	assert.Empty(t, failedNames(auths))
	assert.Equal(t, 1+2*(6+1), resets, "after every request to its route, refused ones included, and no other's")
	assert.Len(t, auths.Checks(), 2*(1+2*(6+1)), "a reset that works is not a check")

	resets = 0
	assert.Empty(t, failedNames(authntest.CheckCSRF(app, &signOut)))
	assert.Equal(t, 6, resets)
	assert.True(t, s.live["live"])

	// Without it, the session ends at the first accepted request.
	assert.Equal(t, []string{"POST /api/things: accepts a valid session (bearer)"},
		failedNames(authntest.CheckAuthentication(app, create)))
}

func TestAFailedResetIsAFinding(t *testing.T) {
	route := *create
	route.Reset = func() error { return errors.New("database is down") }
	r := authntest.CheckCSRF(appUnderCheck(t, newApp(goodConfig())), &route)
	require.Len(t, r.Failed(), 6)
	for _, c := range r.Failed() {
		assert.Equal(t, "POST /api/things: is reset after a request", c.Guarantee)
		assert.Contains(t, c.Detail, "database is down")
	}
}
