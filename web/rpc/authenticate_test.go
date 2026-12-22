package rpc_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/auth/authn"
	"github.com/lowaa/go-server-kit/auth/authn/authntest"
	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
	"github.com/lowaa/go-server-kit/web/rpc/rpctest"
)

// unread fails the test when a request's body is read.
type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("the request was read")
	return 0, io.EOF
}

func TestAuthentication_ComesBeforeTheRequestIsRead(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	for _, procedure := range []string{notesv1connect.NoteServiceCreateNoteProcedure, notesv1connect.NoteServiceImportNotesProcedure} {
		r := httptest.NewRequest(http.MethodPost, procedure, unread{t})
		r.Header.Set("Content-Type", "application/proto")
		if procedure == notesv1connect.NoteServiceImportNotesProcedure {
			r.Header.Set("Content-Type", "application/connect+proto")
		}
		rec := httptest.NewRecorder()
		app.Handler.ServeHTTP(rec, r)
		assert.Contains(t, rec.Body.String(), "unauthenticated", procedure)
	}

	// A GET has no body to say the length of, but its caller can send one.
	r := httptest.NewRequest(http.MethodGet, notesv1connect.NoteServiceGetNoteProcedure+"?connect=v1&encoding=proto&message=", unread{t})
	require.EqualValues(t, -1, r.ContentLength)
	rec := httptest.NewRecorder()
	app.Handler.ServeHTTP(rec, r)
	assert.Contains(t, rec.Body.String(), "unauthenticated", "GET")
}

// users answers an API whose GetNote says who asked, and in what scope.
func users(t *testing.T, cookie, bearer string) *notesapp.App {
	type scopeKey struct{}
	byToken := map[string]*authn.User{cookie: {SessionID: "cookie"}, bearer: {SessionID: "bearer"}}
	u, err := rpc.NewUsers(&rpc.UsersConfig{
		Verify: func(_ context.Context, token string) (*authn.User, error) {
			if who := byToken[token]; who != nil {
				return who, nil
			}
			return nil, errors.New("expired: only the log may say so")
		},
		Guard: authntest.Guard(), SessionCookie: "s",
		Scope: func(ctx context.Context, u *authn.User) context.Context {
			return context.WithValue(ctx, scopeKey{}, "scope of "+u.SessionID)
		},
	})
	require.NoError(t, err)
	return notesapp.New(t, &notesapp.Service{Get: func(ctx context.Context, _ *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
		who, err := authn.UserFromContext(ctx)
		if err != nil {
			return nil, err
		}
		return &notesv1.GetNoteResponse{Note: &notesv1.Note{Id: who.SessionID, Title: ctx.Value(scopeKey{}).(string)}}, nil
	}}, func(cfg *rpc.Config) { cfg.Authenticator = u })
}

func TestUsers_ABearerTokenIsJudgedAlone(t *testing.T) {
	app := users(t, "good-cookie", "good-bearer")
	get := func(h http.Header) (*notesv1.GetNoteResponse, error) {
		return notesv1connect.NewNoteServiceClient(rpctest.NewClient(t, app.Server, notesapp.Errors(), h)).GetNote(t.Context(), &notesv1.GetNoteRequest{})
	}

	res, err := get(http.Header{"Authorization": {"Bearer good-bearer"}, "Cookie": {"s=good-cookie"}})
	require.NoError(t, err)
	assert.Equal(t, "bearer", res.GetNote().GetId())
	assert.Equal(t, "scope of bearer", res.GetNote().GetTitle())

	// A bad bearer token isn't rescued by a good cookie.
	_, err = get(http.Header{"Authorization": {"Bearer bad"}, "Cookie": {"s=good-cookie"}, "Origin": {authntest.AppURL}})
	require.ErrorIs(t, err, rpc.ErrUnauthenticated)
	assert.NotContains(t, err.Error(), "expired")

	// The cookie alone is held to the guard, which here accepts no token.
	_, err = get(http.Header{"Cookie": {"s=good-cookie"}, "Origin": {authntest.AppURL}})
	require.ErrorIs(t, err, rpc.ErrCSRF)
}

func TestNewUsers_NeedsAllItsParts(t *testing.T) {
	verify := func(context.Context, string) (*authn.User, error) { return nil, nil }
	for name, cfg := range map[string]*rpc.UsersConfig{
		"no verifier": {Guard: authntest.Guard(), SessionCookie: "s"},
		"no guard":    {Verify: verify, SessionCookie: "s"},
		"no cookie":   {Verify: verify, Guard: authntest.Guard()},
	} {
		_, err := rpc.NewUsers(cfg)
		require.Error(t, err, name)
	}
}

func TestBearer(t *testing.T) {
	type machine struct{}
	broken := errors.New("the token store is down")
	bearer := rpc.NewBearer(func(ctx context.Context, token string) (context.Context, error) {
		switch token {
		case "good":
			return context.WithValue(ctx, machine{}, "m1"), nil
		case "unlucky":
			return nil, broken
		}
		return nil, rpc.ErrUnauthenticated
	})
	app := notesapp.New(t, &notesapp.Service{Get: func(ctx context.Context, _ *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
		return &notesv1.GetNoteResponse{Note: &notesv1.Note{Id: ctx.Value(machine{}).(string)}}, nil
	}}, func(cfg *rpc.Config) { cfg.Authenticator, cfg.Logger = bearer, discard })

	for name, tc := range map[string]struct {
		header http.Header
		want   error
	}{
		"good":        {http.Header{"Authorization": {"Bearer good"}}, nil},
		"bad":         {http.Header{"Authorization": {"Bearer bad"}}, rpc.ErrUnauthenticated},
		"none":        {nil, rpc.ErrUnauthenticated},
		"not bearer":  {http.Header{"Authorization": {"Basic good"}}, rpc.ErrUnauthenticated},
		"two":         {http.Header{"Authorization": {"Bearer good", "Bearer bad"}}, rpc.ErrUnauthenticated},
		"a cookie":    {http.Header{"Cookie": {"s=good"}}, rpc.ErrUnauthenticated},
		"server down": {http.Header{"Authorization": {"Bearer unlucky"}}, rpc.ErrInternal},
	} {
		t.Run(name, func(t *testing.T) {
			client := notesv1connect.NewNoteServiceClient(rpctest.NewClient(t, app.Server, nil, tc.header))
			res, err := client.GetNote(t.Context(), &notesv1.GetNoteRequest{})
			require.ErrorIs(t, err, tc.want)
			if tc.want == nil {
				assert.Equal(t, "m1", res.GetNote().GetId())
			}
			// A machine has no origin to show for a Public method.
			_, err = client.SignIn(t.Context(), &notesv1.SignInRequest{})
			require.NoError(t, err)
		})
	}
}
