package rpc_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
)

func TestErrors_KeepTheirIdentityAcrossTheWire(t *testing.T) {
	remote := connect.NewError(connect.CodeNotFound, "another service's words").WithRemote()
	for name, tc := range map[string]struct {
		err  error
		is   error
		code string
		// text is what the caller reads.
		text    string
		connect connect.Code
	}{
		"registered": {
			err: fmt.Errorf("select from notes where id=7: %w", notesapp.ErrNoNote), is: notesapp.ErrNoNote,
			code: "no_note", text: "there is no such note", connect: connect.CodeNotFound,
		},
		"whole text": {
			err: fmt.Errorf("%w since March", notesapp.ErrArchived), is: notesapp.ErrArchived,
			code: "archived", text: "the note is archived since March", connect: connect.CodeFailedPrecondition,
		},
		"with its own words": {
			err: fmt.Errorf("sql: %w", rpc.Refuse(notesapp.ErrNoNote, "there is no note %d", 7)), is: notesapp.ErrNoNote,
			code: "no_note", text: "there is no note 7", connect: connect.CodeNotFound,
		},
		"a Connect error with a registered cause": {
			err: connect.NewError(connect.CodeAborted, "note 7 is gone").WithCause(notesapp.ErrNoNote), is: notesapp.ErrNoNote,
			code: "no_note", text: "note 7 is gone", connect: connect.CodeNotFound,
		},
		"a plain Connect error": {
			err: connect.NewError(connect.CodeAborted, "try again").WithCause(errors.New("secret")), code: "",
			text: "try again", connect: connect.CodeAborted,
		},
		"the kit's own": {
			err: rpc.ErrInvalidCursor, is: rpc.ErrInvalidCursor, code: "invalid_cursor",
			text: "the cursor can't be resumed from", connect: connect.CodeOutOfRange,
		},
		"unregistered":         {err: errors.New("dsn=postgres://secret"), is: rpc.ErrInternal, code: "internal", connect: connect.CodeInternal},
		"internal, by name":    {err: fmt.Errorf("secret: %w", rpc.ErrInternal), is: rpc.ErrInternal, code: "internal", connect: connect.CodeInternal},
		"another service's":    {err: fmt.Errorf("%w: %w", notesapp.ErrNoNote, remote), is: rpc.ErrInternal, code: "internal", connect: connect.CodeInternal},
		"a timeout of its own": {err: fmt.Errorf("secret: %w", context.DeadlineExceeded), is: rpc.ErrInternal, code: "internal", connect: connect.CodeInternal},
	} {
		t.Run(name, func(t *testing.T) {
			log := &logs{}
			app := notesapp.New(t, &notesapp.Service{Get: func(context.Context, *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
				return nil, tc.err
			}}, func(cfg *rpc.Config) { cfg.Logger = log.handler() })

			_, err := app.Client(t, app.Listen(t, false)).GetNote(t.Context(), &notesv1.GetNoteRequest{})

			var got *rpc.RemoteError
			require.ErrorAs(t, err, &got)
			assert.Equal(t, tc.code, got.Code)
			assert.Equal(t, tc.connect, connect.CodeOf(err))
			if tc.is != nil {
				require.ErrorIs(t, err, tc.is)
			}
			assert.NotContains(t, err.Error(), "secret")
			assert.NotContains(t, err.Error(), "sql")
			assert.NotEmpty(t, got.RequestID)
			assert.Contains(t, log.String(), "request_id="+got.RequestID)
			assert.Contains(t, log.String(), tc.err.Error()[:6], "the log has the rest")
			if tc.code == "internal" {
				assert.Equal(t, "internal error (request "+got.RequestID+")", err.Error())
				assert.Contains(t, log.String(), "level=ERROR")
			} else {
				assert.Equal(t, tc.text, err.Error())
				assert.Contains(t, log.String(), "level=INFO")
			}
		})
	}
}

// A library's error can quote a value, as Postgres does. The app's handler
// gets the error itself, so it can find that error and leave the value out.
func TestErrors_TheAppsHandlerCanLeaveOutWhatAnErrorQuotes(t *testing.T) {
	log := &logs{}
	safely := slog.NewTextHandler(log, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if err, ok := a.Value.Any().(error); ok {
			if quoting := (*pgconn.PgError)(nil); errors.As(err, &quoting) {
				return slog.String(a.Key, "SQLSTATE "+quoting.Code)
			}
		}
		return a
	}})
	app := notesapp.New(t, &notesapp.Service{Get: func(context.Context, *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
		return nil, fmt.Errorf("find note: %w", &pgconn.PgError{Code: "22P02", Message: `invalid input syntax for type uuid: "a-secret"`})
	}}, func(cfg *rpc.Config) { cfg.Logger = safely })

	_, err := app.Client(t, app.Listen(t, false)).GetNote(t.Context(), &notesv1.GetNoteRequest{})

	require.ErrorIs(t, err, rpc.ErrInternal)
	assert.Contains(t, log.String(), `err="SQLSTATE 22P02"`)
	assert.NotContains(t, log.String(), "a-secret")
}

func TestErrors_APanicIsInternalAndItsValueStaysOutOfTheLog(t *testing.T) {
	log := &logs{}
	app := notesapp.New(t, &notesapp.Service{Get: func(_ context.Context, req *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
		panic("can't take " + req.GetId())
	}}, func(cfg *rpc.Config) { cfg.Logger = log.handler() })

	_, err := app.Client(t, app.Listen(t, false)).GetNote(t.Context(), &notesv1.GetNoteRequest{Id: "a-secret"})

	require.ErrorIs(t, err, rpc.ErrInternal)
	assert.Contains(t, log.String(), "panic_type=string")
	assert.Contains(t, log.String(), "errors_test.go", "the log says where")
	assert.NotContains(t, log.String(), "a-secret")
}

func TestErrors_AnAbortedHandlerAbortsTheResponse(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{Get: func(context.Context, *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
		panic(http.ErrAbortHandler)
	}}, func(cfg *rpc.Config) { cfg.Logger = discard })
	_, err := app.Client(t, app.Listen(t, false)).GetNote(t.Context(), &notesv1.GetNoteRequest{})
	var answered *rpc.RemoteError
	require.Error(t, err)
	assert.NotErrorAs(t, err, &answered)
}

func TestErrors_AMethodTheServerDoesNotHave(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	srv := app.Listen(t, false)
	c, err := rpc.NewClient(&rpc.ClientConfig{HTTP: srv.Client(), URL: srv.URL})
	require.NoError(t, err)
	err = c.CallUnary(t.Context(), connect.Spec{Procedure: "/notes.v1.NoteService/Newer"}, &notesv1.SignInRequest{}, &notesv1.SignInResponse{})
	require.ErrorIs(t, err, rpc.ErrUnknownMethod)
}

// A newer server's error keeps its name, and an app's error may share one of
// the kit's codes.
func TestErrors_CodesTheClientKnowsOtherwise(t *testing.T) {
	mine := errors.New("my own invalid")
	app := notesapp.New(t, &notesapp.Service{Get: func(_ context.Context, req *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
		if req.GetId() == "new" {
			return nil, notesapp.ErrNoNote
		}
		return nil, mine
	}}, func(cfg *rpc.Config) {
		cfg.Errors = rpc.NewErrors(rpc.ErrorCode{Err: mine, Code: "invalid", Connect: connect.CodeInvalidArgument},
			rpc.ErrorCode{Err: notesapp.ErrNoNote, Code: "brand_new", Connect: connect.CodeNotFound})
	})
	srv := app.Listen(t, false)
	c, err := rpc.NewClient(&rpc.ClientConfig{HTTP: srv.Client(), URL: srv.URL, Errors: rpc.NewErrors(rpc.ErrorCode{Err: mine, Code: "invalid", Connect: connect.CodeInvalidArgument}),
		Token: func(context.Context) (string, error) { return app.User.Valid, nil }})
	require.NoError(t, err)
	client := notesv1connect.NewNoteServiceClient(c)

	_, err = client.GetNote(t.Context(), &notesv1.GetNoteRequest{Id: "new"})
	var got *rpc.RemoteError
	require.ErrorAs(t, err, &got)
	assert.Equal(t, "brand_new", got.Code)

	_, err = client.GetNote(t.Context(), &notesv1.GetNoteRequest{})
	require.ErrorIs(t, err, mine)
	require.ErrorIs(t, err, rpc.ErrInvalid)
}

func TestNewErrors_RefusesWhatItCouldNotTellApart(t *testing.T) {
	good := rpc.ErrorCode{Err: errors.New("x"), Code: "x", Connect: connect.CodeNotFound}
	for name, codes := range map[string][]rpc.ErrorCode{
		"twice":           {good, good},
		"no error":        {{Code: "x", Connect: connect.CodeNotFound}},
		"no code":         {{Err: good.Err, Connect: connect.CodeNotFound}},
		"no Connect code": {{Err: good.Err, Code: "x"}},
	} {
		assert.Panics(t, func() { rpc.NewErrors(codes...) }, name)
	}
}

func TestInvalid_FieldErrorsReachTheClient(t *testing.T) {
	log := &logs{}
	app := notesapp.New(t, &notesapp.Service{Create: func(context.Context, *notesv1.CreateNoteRequest) (*notesv1.CreateNoteResponse, error) {
		return nil, fmt.Errorf("insert: %w", rpc.Invalid(&rpc.FieldError{Field: "note.id", Rule: "taken", Message: "is already taken"}))
	}}, func(cfg *rpc.Config) { cfg.Logger = log.handler() })
	client := app.Client(t, app.Listen(t, false))

	// The schema's rule.
	_, err := client.CreateNote(t.Context(), &notesv1.CreateNoteRequest{Note: &notesv1.Note{Title: strings.Repeat("secret", 5)}})
	require.ErrorIs(t, err, rpc.ErrInvalid)
	var invalid *rpc.InvalidError
	require.ErrorAs(t, err, &invalid)
	require.Len(t, invalid.Fields, 1)
	assert.Equal(t, "note.title", invalid.Fields[0].Field)
	assert.Equal(t, "string.max_len", invalid.Fields[0].Rule)
	assert.Equal(t, "must be at most 20 characters", invalid.Fields[0].Message)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Contains(t, log.String(), "string.max_len")

	// The handler's own.
	_, err = client.CreateNote(t.Context(), &notesv1.CreateNoteRequest{Note: &notesv1.Note{Title: "ok"}})
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, []*rpc.FieldError{{Field: "note.id", Rule: "taken", Message: "is already taken"}}, invalid.Fields)
	assert.Equal(t, "the request is invalid: note.id: is already taken", err.Error())
	assert.NotContains(t, log.String(), "already taken", "a message can quote the request")
}

func TestInvalidError_AboutTheWholeRequest(t *testing.T) {
	err := rpc.Invalid(&rpc.FieldError{Message: "ends before it starts"})
	assert.Equal(t, "the request is invalid: ends before it starts", err.Error())
}

func TestUnknownFields(t *testing.T) {
	newer := &notesv1.CreateNoteRequest{Note: &notesv1.Note{Title: "ok"}}
	newer.GetNote().ProtoReflect().SetUnknown([]byte{0xba, 0x3e, 0x01, 'x'}) // field 999, "x"
	for name, tc := range map[string]struct {
		refuse bool
		json   string
		want   string
	}{
		"ignored":            {},
		"refused":            {refuse: true, want: "the server doesn't know field number 999 of notes.v1.Note"},
		"JSON, ignored":      {json: `{"note":{"title":"ok","colour":"red"}}`},
		"JSON, refused":      {refuse: true, json: `{"note":{"title":"ok","colour":"red"}}`, want: `the server doesn't know the field \"colour\"`},
		"JSON, a long name":  {refuse: true, json: `{"` + strings.Repeat("x", 101) + `":1}`, want: "the server doesn't know a field of the request"},
		"JSON, all known":    {refuse: true, json: `{"note":{"title":"ok"}}`},
		"JSON, not JSON":     {refuse: true, json: `{"note":`, want: "the request can't be read"},
		"JSON, wrong shape":  {refuse: true, json: `{"note":7}`, want: "the request can't be read"},
		"JSON, bad, ignored": {json: `{"note":7}`, want: "the request can't be read"},
	} {
		t.Run(name, func(t *testing.T) {
			app := notesapp.New(t, &notesapp.Service{}, func(cfg *rpc.Config) { cfg.RefuseUnknownFields, cfg.AllowJSON = tc.refuse, tc.json != "" })
			srv := app.Listen(t, false)
			if tc.json != "" {
				status, body := postJSON(t, srv.URL, app, tc.json)
				if tc.want == "" {
					assert.Equal(t, http.StatusOK, status, body)
					return
				}
				assert.NotEqual(t, http.StatusOK, status)
				assert.Contains(t, body, tc.want)
				return
			}
			_, err := app.Client(t, srv).CreateNote(t.Context(), newer)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, rpc.ErrUnknownField)
			assert.Equal(t, tc.want, err.Error())
		})
	}
}

func TestJSON_IsRefusedUnlessAllowed(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	status, _ := postJSON(t, app.Listen(t, false).URL, app, `{}`)
	assert.Equal(t, http.StatusUnsupportedMediaType, status)
}

func TestGet_IsAnswersForItsCallerAlone(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	srv := app.Listen(t, false)
	c, err := rpc.NewClient(&rpc.ClientConfig{Transport: connecthttp.NewTransport(srv.Client(), srv.URL, connecthttp.WithHTTPGet()),
		Token: func(context.Context) (string, error) { return app.User.Valid, nil }})
	require.NoError(t, err)
	ctx, info := connect.NewClientContext(t.Context())
	_, err = notesv1connect.NewNoteServiceClient(c).GetNote(ctx, &notesv1.GetNoteRequest{Id: "7"})
	require.NoError(t, err)
	sent, ok := connecthttp.ClientInfoForContext(ctx)
	require.True(t, ok)
	assert.Equal(t, http.MethodGet, sent.HTTPMethod())
	assert.Equal(t, "no-store", info.ResponseHeader().Get("Cache-Control"))
}

func TestClient_ATokenItCannotGetSendsNothing(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	srv := app.Listen(t, false)
	none := errors.New("no token")
	c, err := rpc.NewClient(&rpc.ClientConfig{HTTP: srv.Client(), URL: srv.URL, Token: func(context.Context) (string, error) { return "", none }})
	require.NoError(t, err)
	_, err = notesv1connect.NewNoteServiceClient(c).GetNote(t.Context(), &notesv1.GetNoteRequest{})
	require.ErrorIs(t, err, none)
}

func TestNewClient_NeedsAServerAndALimit(t *testing.T) {
	for name, cfg := range map[string]*rpc.ClientConfig{
		"no HTTP client": {URL: "https://a.example"}, "no URL": {HTTP: http.DefaultClient},
		"negative limit": {HTTP: http.DefaultClient, URL: "https://a.example", MaxMessage: -1},
	} {
		_, err := rpc.NewClient(cfg)
		require.Error(t, err, name)
	}
}
