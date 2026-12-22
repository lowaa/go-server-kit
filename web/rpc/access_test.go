package rpc_test

import (
	"context"
	"net/http"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
	"github.com/lowaa/go-server-kit/web/rpc/rpctest"
)

type anyone struct{}

func (anyone) Authenticate(ctx context.Context, _ *rpc.Call) (context.Context, error) {
	return ctx, nil
}
func (anyone) Anonymous(context.Context, *rpc.Call) error { return nil }

type undeclared struct{ called bool }

func (u *undeclared) Undeclared(context.Context, *notesv1.UndeclaredRequest) (*notesv1.UndeclaredResponse, error) {
	u.called = true
	return &notesv1.UndeclaredResponse{}, nil
}

func usersOnly() rpc.Access {
	return rpc.NewAccess(notesv1.E_Access, map[notesv1.Access]*rpc.Rule{notesv1.Access_ACCESS_USER: rpc.Authenticated()})
}

func TestMount_RefusesAMethodNobodyDecidedOn(t *testing.T) {
	for name, tc := range map[string]struct {
		access   rpc.Access
		limits   func(connect.Spec) *rpc.Limits
		register func(*connect.Server)
		want     string
	}{
		"no option": {
			register: func(s *connect.Server) { notesv1connect.RegisterUndeclaredServiceHandler(s, &undeclared{}) },
			want:     "UndeclaredService.Undeclared doesn't say who may call it",
		},
		"unspecified": {
			register: func(s *connect.Server) {
				notesv1connect.RegisterUnspecifiedServiceHandler(s, notesv1connect.UnimplementedUnspecifiedServiceHandler{})
			},
			want: "is unspecified",
		},
		"a rule nobody registered": {
			register: func(s *connect.Server) { notesv1connect.RegisterNoteServiceHandler(s, &notesapp.Service{}) },
			want:     "PurgeNotes has the option (notes.v1.access) = ACCESS_ADMIN, which no rule is registered for",
		},
		"another enum's rules": {
			access: rpc.NewAccess(notesv1.E_Access, map[otherEnum]*rpc.Rule{}),
			register: func(s *connect.Server) {
				notesv1connect.RegisterNoteServiceHandler(s, &notesapp.Service{})
			},
			want: "isn't the enum its rules are for",
		},
		"streams both ways": {
			register: func(s *connect.Server) {
				notesv1connect.RegisterBidiServiceHandler(s, notesv1connect.UnimplementedBidiServiceHandler{})
			},
			want: "streams both ways",
		},
		"validation that doesn't compile": {
			register: func(s *connect.Server) {
				notesv1connect.RegisterBadRuleServiceHandler(s, notesv1connect.UnimplementedBadRuleServiceHandler{})
			},
			want: "the validation rules of notes.v1.BadRule:",
		},
		"no schema": {
			register: func(s *connect.Server) { s.Register(connect.Method{Spec: connect.Spec{Procedure: "/a.B/C"}}) },
			want:     "/a.B/C is registered without its schema",
		},
		"no rule from the app's own Access": {
			access:   func(protoMethod) (*rpc.Rule, error) { return nil, nil },
			register: func(s *connect.Server) { notesv1connect.RegisterUndeclaredServiceHandler(s, &undeclared{}) },
			want:     "has no rule",
		},
		"a negative limit": {
			limits: func(connect.Spec) *rpc.Limits { return &rpc.Limits{MaxMessage: -1} },
			register: func(s *connect.Server) {
				notesv1connect.RegisterBidiServiceHandler(s, notesv1connect.UnimplementedBidiServiceHandler{})
			},
			want: "can't be negative",
		},
	} {
		t.Run(name, func(t *testing.T) {
			access := tc.access
			if access == nil {
				access = usersOnly()
			}
			srv, err := rpc.NewServer(&rpc.Config{Access: access, Authenticator: anyone{}, LimitsFor: tc.limits})
			require.NoError(t, err)
			tc.register(srv.Connect())
			mux := http.NewServeMux()

			assert.ErrorContains(t, srv.Mount(mux), tc.want)

			_, pattern := mux.Handler(&http.Request{Method: http.MethodPost, URL: mustURL(t, notesv1connect.NoteServiceGetNoteProcedure)})
			assert.Empty(t, pattern, "nothing is mounted")
		})
	}
}

// Skipping Mount's check doesn't open anything.
func TestServer_RefusesAnUndeclaredMethodHoweverItIsServed(t *testing.T) {
	srv, err := rpc.NewServer(&rpc.Config{Access: usersOnly(), Authenticator: anyone{}, Logger: discard})
	require.NoError(t, err)
	svc := &undeclared{}
	notesv1connect.RegisterUndeclaredServiceHandler(srv.Connect(), svc)

	_, err = notesv1connect.NewUndeclaredServiceClient(rpctest.NewClient(t, srv, nil, nil)).Undeclared(t.Context(), &notesv1.UndeclaredRequest{})

	require.ErrorIs(t, err, rpc.ErrInternal)
	assert.False(t, svc.called)
}

func TestServer_RefusesAMethodWithoutARuleOrSchemaHoweverItIsServed(t *testing.T) {
	srv, err := rpc.NewServer(&rpc.Config{Access: func(protoMethod) (*rpc.Rule, error) { return nil, nil }, Authenticator: anyone{}, Logger: discard})
	require.NoError(t, err)
	calls := 0
	served := func(context.Context, connect.Spec, connect.ServerStream) error {
		calls++
		return nil
	}
	srv.Connect().Register(connect.Method{Spec: connect.Spec{Procedure: "/a.B/C"}, Handler: served},
		connect.Method{Spec: connect.Spec{Procedure: "/a.B/D", Schema: notesv1.File_notes_v1_notes_proto.Services().Get(0).Methods().Get(0)}, Handler: served})
	client := rpctest.NewClient(t, srv, nil, nil)
	for _, procedure := range []string{"/a.B/C", "/a.B/D"} {
		err := client.CallUnary(t.Context(), connect.Spec{Procedure: procedure}, &notesv1.SignInRequest{}, &notesv1.SignInResponse{})
		require.ErrorIs(t, err, rpc.ErrInternal, procedure)
	}
	assert.Zero(t, calls)
}

func TestNewServer_RefusesAConfigThatWouldLeaveItOpen(t *testing.T) {
	for name, cfg := range map[string]*rpc.Config{
		"no access":        {Authenticator: anyone{}},
		"no authenticator": {Access: usersOnly()},
		"negative limit":   {Access: usersOnly(), Authenticator: anyone{}, Limits: rpc.Limits{Write: -1}},
		"negative recheck": {Access: usersOnly(), Authenticator: anyone{}, Recheck: -1},
	} {
		_, err := rpc.NewServer(cfg)
		require.Error(t, err, name)
	}
	assert.Panics(t, func() { rpc.Allow(nil) })
}
