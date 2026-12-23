package notesapp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
)

// NotebookHeader says which notebook a call is about. Notebook is the only
// one there is: Writer may do anything in it, Reader read it, and Outsider
// isn't told that it exists.
const (
	NotebookHeader = "Notes-Notebook"
	Notebook       = "nb1"
	Writer         = "writer"
	Reader         = "reader"
	Outsider       = "outsider"
)

// ErrNoNotebook is for a notebook that doesn't exist, and for one the caller
// isn't a member of.
var ErrNoNotebook = errors.New("there is no such notebook")

// Member is who a call is from and where, once both are known.
type Member struct {
	Name     string
	Notebook string
	may      map[notesv1.Action]bool
}

type memberKey struct{}

// MemberFrom is ctx's member; nil without one.
func MemberFrom(ctx context.Context) *Member {
	m, _ := ctx.Value(memberKey{}).(*Member)
	return m
}

// members authenticates a caller, then finds what they are in the notebook
// the call's header names.
type members struct{ rpc.Authenticator }

func (a members) Authenticate(ctx context.Context, call *rpc.Call) (context.Context, error) {
	ctx, err := a.Authenticator.Authenticate(ctx, call)
	if err != nil {
		return nil, err
	}
	name, _ := ctx.Value(nameKey{}).(string)
	may := map[string]map[notesv1.Action]bool{
		Writer: {notesv1.Action_ACTION_READ: true, notesv1.Action_ACTION_WRITE: true},
		Reader: {notesv1.Action_ACTION_READ: true},
	}[name]
	if may == nil || call.Header(NotebookHeader) != Notebook {
		return nil, ErrNoNotebook
	}
	return context.WithValue(ctx, memberKey{}, &Member{Name: name, Notebook: Notebook, may: may}), nil
}

// may admits a member who may do action.
func may(action notesv1.Action) *rpc.Rule {
	return rpc.Allow(func(ctx context.Context) error {
		if m := MemberFrom(ctx); m == nil || !m.may[action] {
			return rpc.ErrForbidden
		}
		return nil
	})
}

type nameKey struct{}

// NewNotebooks serves svc, each caller's name being their bearer token, with
// change made to the app's config first.
func NewNotebooks(t testing.TB, svc notesv1connect.NotebookServiceHandler, change func(cfg *rpc.Config)) *App {
	t.Helper()
	cfg := &rpc.Config{
		Access: rpc.NewAccess(notesv1.E_Action, map[notesv1.Action]*rpc.Rule{
			notesv1.Action_ACTION_READ:  may(notesv1.Action_ACTION_READ),
			notesv1.Action_ACTION_WRITE: may(notesv1.Action_ACTION_WRITE),
		}),
		Authenticator: members{rpc.NewBearer(func(ctx context.Context, token string) (context.Context, error) {
			return context.WithValue(ctx, nameKey{}, token), nil
		})},
		Errors: rpc.NewErrors(
			rpc.ErrorCode{Err: ErrNoNotebook, Code: "no_notebook", Connect: connect.CodeNotFound},
			rpc.ErrorCode{Err: ErrNoNote, Code: "no_note", Connect: connect.CodeNotFound}),
		Logger: slog.DiscardHandler,
	}
	if change != nil {
		change(cfg)
	}
	server, err := rpc.NewServer(cfg)
	require.NoError(t, err)
	t.Cleanup(server.EndStreams)
	notesv1connect.RegisterNotebookServiceHandler(server.Connect(), svc)
	mux := http.NewServeMux()
	require.NoError(t, server.Mount(mux))
	return &App{Server: server, Handler: mux}
}
