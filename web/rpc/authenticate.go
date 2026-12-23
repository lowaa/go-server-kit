package rpc

import (
	"context"
	"errors"
	"fmt"

	"github.com/lowaa/go-server-kit/auth/authn"
)

// Authenticator tells who is calling, from the call's headers alone: it runs
// before the request is read. NewUsers and NewBearer are the kit's.
type Authenticator interface {
	// Authenticate returns ctx with the caller on it, or ErrUnauthenticated,
	// or another error for the caller. A stream asks it again as it runs, so
	// it must look a session up afresh each time.
	Authenticate(ctx context.Context, call *Call) (context.Context, error)
	// Anonymous may refuse a call to a Public method, which Authenticate
	// never sees.
	Anonymous(ctx context.Context, call *Call) error
}

// UsersConfig configures NewUsers.
type UsersConfig struct {
	// Verify is given the access token. As in authn, any error from it is a
	// caller who isn't signed in.
	Verify authn.UserVerifier
	// Guard refuses the calls another site's page makes a browser send.
	Guard *authn.BrowserGuard
	// SessionCookie names the cookie that carries the access token.
	SessionCookie string
	// Scope is applied to the context along with the user, to scope the call
	// to the user's tenant, say. nil scopes nothing more.
	Scope func(ctx context.Context, u *authn.User) context.Context
}

// Users authenticates signed-in people, by a session cookie or a bearer
// token. authn.UserFromContext finds the user in a handler.
type Users struct{ cfg UsersConfig }

// NewUsers is authn.UserMiddleware for RPCs, with one difference: a call
// that a cookie authenticates needs the app's origin and the session's CSRF
// token whatever its method, reads by GET included (README.md, "Browsers").
// Only a Linked route doesn't.
func NewUsers(cfg *UsersConfig) (*Users, error) {
	if cfg.Verify == nil || cfg.Guard == nil || cfg.SessionCookie == "" {
		return nil, errors.New("rpc: users need a verifier, a browser guard and a session cookie name")
	}
	u := &Users{cfg: *cfg}
	if u.cfg.Scope == nil {
		u.cfg.Scope = func(ctx context.Context, _ *authn.User) context.Context { return ctx }
	}
	return u, nil
}

// Authenticate implements Authenticator. A call that names a bearer token is
// judged by it alone, never by a cookie it also carries, so that leaving it
// out of the browser check can't let a cookie through unchecked.
func (u *Users) Authenticate(ctx context.Context, call *Call) (context.Context, error) {
	token := authn.BearerToken(call.Header("Authorization"))
	fromCookie := token == ""
	if fromCookie {
		token = call.Cookie(u.cfg.SessionCookie)
	}
	if token == "" {
		return nil, ErrUnauthenticated
	}
	who, err := u.cfg.Verify(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	if fromCookie {
		var refused *authn.Problem
		if call.Linked() {
			refused = u.cfg.Guard.CheckLinked(ctx, guarded(call))
		} else {
			refused = u.cfg.Guard.CheckSession(ctx, guarded(call), who)
		}
		if refused != nil {
			return nil, forged(refused)
		}
	}
	return u.cfg.Scope(authn.NewUserContext(ctx, who), who), nil
}

// Anonymous implements Authenticator: a call to a Public method, signing in
// say, has no session to check, yet another site could make a browser send
// it. It must come from the app's origin, or for a Linked route not from
// another site.
func (u *Users) Anonymous(ctx context.Context, call *Call) error {
	check := u.cfg.Guard.CheckOrigin
	if call.Linked() {
		check = u.cfg.Guard.CheckLinked
	}
	if p := check(ctx, guarded(call)); p != nil {
		return forged(p)
	}
	return nil
}

func guarded(call *Call) *authn.GuardedRequest {
	return &authn.GuardedRequest{Operation: call.Procedure, Method: call.HTTPMethod(), Header: call.Header}
}

func forged(p *authn.Problem) error {
	if p.Code == authn.CodeCSRF {
		return ErrCSRF
	}
	return ErrCrossOrigin
}

// Bearer authenticates machines, by a bearer token alone. Cookies mean
// nothing to it, so there is nothing for another site to forge.
type Bearer struct {
	verify func(ctx context.Context, token string) (context.Context, error)
}

// NewBearer authenticates with verify, which returns ctx with the token's
// owner on it. It answers ErrUnauthenticated for a token that isn't good;
// any other error is the server failing.
func NewBearer(verify func(ctx context.Context, token string) (context.Context, error)) *Bearer {
	return &Bearer{verify: verify}
}

// Authenticate implements Authenticator.
func (b *Bearer) Authenticate(ctx context.Context, call *Call) (context.Context, error) {
	values := call.Headers("Authorization")
	if len(values) != 1 {
		return nil, ErrUnauthenticated
	}
	token := authn.BearerToken(values[0])
	if token == "" {
		return nil, ErrUnauthenticated
	}
	return b.verify(ctx, token)
}

// Anonymous implements Authenticator.
func (*Bearer) Anonymous(context.Context, *Call) error { return nil }
