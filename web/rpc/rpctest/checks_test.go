package rpctest_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/lowaa/go-server-kit/auth/audit/audittest"
	"github.com/lowaa/go-server-kit/auth/authn"
	"github.com/lowaa/go-server-kit/sectest"
	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
	"github.com/lowaa/go-server-kit/web/rpc/rpctest"
)

func appOf(app *notesapp.App) *rpctest.App {
	return &rpctest.App{Server: app.Server, Handler: app.Handler, Origin: notesapp.Origin}
}

func nobody() *rpctest.Caller {
	return &rpctest.Caller{Name: "nobody", May: rpctest.Methods(notesv1.E_Access, notesv1.Access_ACCESS_PUBLIC)}
}

func user(app *notesapp.App, values ...notesv1.Access) *rpctest.Caller {
	return &rpctest.Caller{Name: "a user", Header: http.Header{"Authorization": {"Bearer " + app.User.Valid}},
		May: rpctest.Methods(notesv1.E_Access, append(values, notesv1.Access_ACCESS_PUBLIC, notesv1.Access_ACCESS_USER)...)}
}

func browser(app *notesapp.App) *rpctest.Browser {
	return &rpctest.Browser{SessionCookie: notesapp.Cookie, Credentials: app.User, May: rpctest.Methods(notesv1.E_Access, notesv1.Access_ACCESS_USER)}
}

func failures(r *sectest.Report) []string {
	var out []string
	for _, c := range r.Failed() {
		out = append(out, c.Guarantee)
	}
	slices.Sort(out)
	return out
}

func TestCheckAccess_PassesAnAppThatRefusesWhoItShould(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	rpctest.AssertAccess(t, appOf(app), nobody(), user(app))

	app.SetAdmin(true)
	rpctest.AssertAccess(t, appOf(app), nobody(), user(app, notesv1.Access_ACCESS_ADMIN))
}

// openTo is an app whose rule for value lets anyone in.
func openTo(t *testing.T, value notesv1.Access) *notesapp.App {
	return notesapp.New(t, &notesapp.Service{}, func(cfg *rpc.Config) {
		closed := cfg.Access
		cfg.Access = func(md protoreflect.MethodDescriptor) (*rpc.Rule, error) {
			if rpctest.Methods(notesv1.E_Access, value)(md) {
				return rpc.Public(), nil
			}
			return closed(md)
		}
	})
}

func TestCheckAccess_NamesAMethodThatIsOpen(t *testing.T) {
	app := openTo(t, notesv1.Access_ACCESS_ADMIN)
	assert.Equal(t, []string{
		"POST /notes.v1.NoteService/PurgeNotes: refuses a user",
		"POST /notes.v1.NoteService/PurgeNotes: refuses nobody",
	}, failures(rpctest.CheckAccess(appOf(app), nobody(), user(app))))

	app = openTo(t, notesv1.Access_ACCESS_USER)
	assert.Equal(t, []string{
		"GET /notes.v1.NoteService/GetNote: refuses nobody",
		"POST /notes.v1.NoteService/CreateNote: refuses nobody",
		"POST /notes.v1.NoteService/GetNote: refuses nobody",
		"POST /notes.v1.NoteService/ImportNotes: refuses nobody",
		"POST /notes.v1.NoteService/WatchNotes: refuses nobody",
	}, failures(rpctest.CheckAccess(appOf(app), nobody())))
}

// An app only machines call has no origin to give.
func TestCheckAccess_AnAppWithoutAnOrigin(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, func(cfg *rpc.Config) {
		cfg.Authenticator = rpc.NewBearer(func(ctx context.Context, _ string) (context.Context, error) {
			return authn.NewUserContext(ctx, &authn.User{}), nil
		})
	})
	machine := &rpctest.Caller{Name: "a machine", Header: http.Header{"Authorization": {"Bearer key"}},
		May: rpctest.Methods(notesv1.E_Access, notesv1.Access_ACCESS_PUBLIC, notesv1.Access_ACCESS_USER)}
	rpctest.AssertAccess(t, &rpctest.App{Server: app.Server, Handler: app.Handler}, nobody(), machine)
}

// A method that refuses everyone passes every refusal, so admission is
// checked too.
func TestCheckAccess_NamesAMethodThatIsShutToWhoMayCall(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	assert.Equal(t, []string{"POST /notes.v1.NoteService/PurgeNotes: admits a user"},
		failures(rpctest.CheckAccess(appOf(app), user(app, notesv1.Access_ACCESS_ADMIN))))
}

func TestChecks_AMethodWithoutASchema(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	app.Server.Connect().Register(connect.Method{Spec: connect.Spec{Procedure: "/a.B/C"}})
	assert.Equal(t, []string{"/a.B/C: has a schema"}, failures(rpctest.CheckAccess(appOf(app), nobody())))
	assert.Empty(t, failures(rpctest.CheckBrowser(appOf(app), browser(app))))
}

func TestCheckBrowser_PassesAnAppThatRefusesForgedCalls(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	rpctest.AssertBrowser(t, appOf(app), browser(app))
}

// lax is notesapp's users, with a hole in it.
func lax(t *testing.T, csrf authn.CSRFValidator, getUnchecked bool) *notesapp.App {
	var strict rpc.Authenticator
	return notesapp.New(t, &notesapp.Service{}, func(cfg *rpc.Config) {
		strict = cfg.Authenticator
		if csrf != nil {
			events, _ := audittest.NewRecorder()
			guard, err := authn.NewBrowserGuard(notesapp.Origin, csrf, events)
			assert.NoError(t, err)
			users, err := rpc.NewUsers(&rpc.UsersConfig{Guard: guard, SessionCookie: notesapp.Cookie,
				Verify: func(context.Context, string) (*authn.User, error) { return &authn.User{SessionID: "x"}, nil }})
			assert.NoError(t, err)
			strict = users
		}
		cfg.Authenticator = &holed{Authenticator: strict, getUnchecked: getUnchecked}
	})
}

type holed struct {
	rpc.Authenticator
	getUnchecked bool
}

func (h *holed) Authenticate(ctx context.Context, call *rpc.Call) (context.Context, error) {
	if h.getUnchecked && call.HTTPMethod() == http.MethodGet {
		return ctx, nil
	}
	return h.Authenticator.Authenticate(ctx, call)
}

func TestCheckBrowser_NamesWhatIsBroken(t *testing.T) {
	// As an app would be that thinks a read can't be forged.
	app := lax(t, nil, true)
	got := failures(rpctest.CheckBrowser(appOf(app), browser(app)))
	assert.NotEmpty(t, got)
	for _, g := range got {
		assert.True(t, strings.HasPrefix(g, "GET /notes.v1.NoteService/GetNote: refuses "), g)
	}
	assert.Contains(t, got, "GET /notes.v1.NoteService/GetNote: refuses no CSRF token")
	assert.Contains(t, got, "GET /notes.v1.NoteService/GetNote: refuses the right CSRF token from another origin")

	// Any CSRF token and any session will do: only the origin is checked.
	app = lax(t, func(string, string) bool { return true }, false)
	got = failures(rpctest.CheckBrowser(appOf(app), browser(app)))
	assert.Contains(t, got, "POST /notes.v1.NoteService/WatchNotes: refuses another session's CSRF token")
	assert.Contains(t, got, "POST /notes.v1.NoteService/CreateNote: refuses an expired token (cookie)")
	assert.Contains(t, got, "POST /notes.v1.NoteService/ImportNotes: refuses an expired token (bearer)")
	for _, g := range got {
		assert.NotContains(t, g, "origin")
	}
}
