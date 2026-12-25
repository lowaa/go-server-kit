// Package notesapp is the imaginary app this library's tests serve: people
// signed in by a session cookie or a bearer token, some of them admins.
package notesapp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/auth/audit/audittest"
	"github.com/lowaa/go-server-kit/auth/auth"
	"github.com/lowaa/go-server-kit/auth/authn"
	"github.com/lowaa/go-server-kit/auth/authn/authntest"
	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
)

const (
	Origin = "https://notes.example"
	Cookie = "notes_session"
)

var secret = []byte("a-test-secret-of-at-least-32-bytes")

// ErrNoNote and ErrArchived are the app's registered errors. An archived
// note's text is written for its reader.
var (
	ErrNoNote   = errors.New("there is no such note")
	ErrArchived = errors.New("the note is archived")
)

// Errors are the app's.
func Errors() *rpc.Errors {
	return rpc.NewErrors(
		rpc.ErrorCode{Err: ErrNoNote, Code: "no_note", Connect: connect.CodeNotFound},
		rpc.ErrorCode{Err: ErrArchived, Code: "archived", Connect: connect.CodeFailedPrecondition, WholeText: true},
	)
}

// Service answers with what a test gives it; a method it isn't given is
// unimplemented.
type Service struct {
	notesv1connect.UnimplementedNoteServiceHandler
	Get    func(ctx context.Context, req *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error)
	Create func(ctx context.Context, req *notesv1.CreateNoteRequest) (*notesv1.CreateNoteResponse, error)
	Watch  func(ctx context.Context, req *notesv1.WatchNotesRequest, send func(*notesv1.WatchNotesResponse) error) error
	Import func(ctx context.Context, receive func() (*notesv1.ImportNotesRequest, error)) (*notesv1.ImportNotesResponse, error)
}

func (*Service) SignIn(context.Context, *notesv1.SignInRequest) (*notesv1.SignInResponse, error) {
	return &notesv1.SignInResponse{}, nil
}

func (*Service) PurgeNotes(context.Context, *notesv1.PurgeNotesRequest) (*notesv1.PurgeNotesResponse, error) {
	return &notesv1.PurgeNotesResponse{}, nil
}

func (s *Service) GetNote(ctx context.Context, req *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
	if s.Get == nil {
		return &notesv1.GetNoteResponse{Note: &notesv1.Note{Id: req.GetId()}}, nil
	}
	return s.Get(ctx, req)
}

func (s *Service) CreateNote(ctx context.Context, req *notesv1.CreateNoteRequest) (*notesv1.CreateNoteResponse, error) {
	if s.Create == nil {
		return &notesv1.CreateNoteResponse{Note: req.GetNote()}, nil
	}
	return s.Create(ctx, req)
}

func (s *Service) WatchNotes(ctx context.Context, req *notesv1.WatchNotesRequest, stream notesv1connect.NoteServiceWatchNotesServerStream) error {
	return s.Watch(ctx, req, stream.Send)
}

func (s *Service) ImportNotes(ctx context.Context, stream notesv1connect.NoteServiceImportNotesServerStream) (*notesv1.ImportNotesResponse, error) {
	if s.Import == nil {
		_, err := stream.Receive()
		return &notesv1.ImportNotesResponse{}, err
	}
	return s.Import(ctx, stream.Receive)
}

// App is the app, served.
type App struct {
	Server  *rpc.Server
	Handler http.Handler
	User    *authntest.Credentials

	mu       sync.Mutex
	admin    bool
	signedIn bool
}

// SignOut ends every session, and SetAdmin says whether the user is an admin.
func (a *App) SignOut()          { a.set(func() { a.signedIn = false }) }
func (a *App) SetAdmin(yes bool) { a.set(func() { a.admin = yes }) }

func (a *App) set(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

func (a *App) verify(_ context.Context, token string) (*authn.User, error) {
	claims, err := auth.NewSigner(secret, time.Minute, time.Minute).ParseAccessToken(token)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.signedIn {
		return nil, errors.New("signed out")
	}
	return &authn.User{ID: claims.UserID, TenantID: claims.TenantID, SessionID: claims.SessionID}, nil
}

func (a *App) isAdmin(ctx context.Context) error {
	if _, err := authn.UserFromContext(ctx); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.admin {
		return rpc.ErrForbidden
	}
	return nil
}

// Access is the app's rules.
func (a *App) Access() rpc.Access {
	return rpc.NewAccess(notesv1.E_Access, map[notesv1.Access]*rpc.Rule{
		notesv1.Access_ACCESS_PUBLIC: rpc.Public(),
		notesv1.Access_ACCESS_USER:   rpc.Authenticated(),
		notesv1.Access_ACCESS_ADMIN:  rpc.Allow(a.isAdmin),
	})
}

// New serves svc and routes, with change made to the app's config first.
func New(t testing.TB, svc *Service, change func(cfg *rpc.Config), routes ...*rpc.Route) *App {
	t.Helper()
	a := &App{signedIn: true}
	var err error
	a.User, err = authntest.NewCredentials(&authntest.CredentialsConfig{Secret: secret, UserID: uuid.New(), TenantID: uuid.New(), AccessTTL: time.Minute})
	require.NoError(t, err)
	csrf, err := auth.NewCSRFTokens(secret)
	require.NoError(t, err)
	events, _ := audittest.NewRecorder()
	guard, err := authn.NewBrowserGuard(Origin, csrf.Valid, events)
	require.NoError(t, err)
	users, err := rpc.NewUsers(&rpc.UsersConfig{Verify: a.verify, Guard: guard, SessionCookie: Cookie})
	require.NoError(t, err)
	cfg := &rpc.Config{Access: a.Access(), Authenticator: users, Errors: Errors()}
	if change != nil {
		change(cfg)
	}
	a.Server, err = rpc.NewServer(cfg)
	require.NoError(t, err)
	t.Cleanup(a.Server.EndStreams)
	notesv1connect.RegisterNoteServiceHandler(a.Server.Connect(), svc)
	a.Server.Route(routes...)
	mux := http.NewServeMux()
	require.NoError(t, a.Server.Mount(mux))
	a.Handler = mux
	return a
}

// Listen serves the app over HTTP/1.1, or HTTP/2 without TLS.
func (a *App) Listen(t testing.TB, http2 bool) *httptest.Server {
	t.Helper()
	return a.ListenWith(t, http2, func(*http.Server) {})
}

// ListenWith is Listen on an http.Server that change has set up.
func (a *App) ListenWith(t testing.TB, http2 bool, change func(srv *http.Server)) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(a.Handler)
	change(srv.Config)
	if http2 {
		p := new(http.Protocols)
		p.SetUnencryptedHTTP2(true)
		srv.Config.Protocols = p
	}
	srv.Start()
	if http2 {
		srv.Client().Transport = &http.Transport{Protocols: srv.Config.Protocols}
	}
	t.Cleanup(srv.Close)
	t.Cleanup(a.Server.EndStreams) // before Close, which waits for them
	return srv
}

// Client calls the app at srv with the user's bearer token.
func (a *App) Client(t testing.TB, srv *httptest.Server) notesv1connect.NoteServiceClient {
	t.Helper()
	c, err := rpc.NewClient(&rpc.ClientConfig{HTTP: srv.Client(), URL: srv.URL, Errors: Errors(),
		Token: func(context.Context) (string, error) { return a.User.Valid, nil }})
	require.NoError(t, err)
	return notesv1connect.NewNoteServiceClient(c)
}
