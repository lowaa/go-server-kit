package rpctest_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
	"github.com/lowaa/go-server-kit/web/rpc/rpctest"
)

func notebooks(t *testing.T, change func(cfg *rpc.Config)) *rpctest.App {
	app := notesapp.NewNotebooks(t, notesv1connect.UnimplementedNotebookServiceHandler{}, change)
	return &rpctest.App{Server: app.Server, Handler: app.Handler, Header: http.Header{notesapp.NotebookHeader: {notesapp.Notebook}}}
}

// member may do actions, and is otherwise refused with refusal.
func member(name string, refusal error, actions ...notesv1.Action) *rpctest.Caller {
	return &rpctest.Caller{Name: name, Header: http.Header{"Authorization": {"Bearer " + name}},
		May:     rpctest.Methods(notesv1.E_Action, actions...),
		Refusal: func(protoreflect.MethodDescriptor) error { return refusal }}
}

func writer() *rpctest.Caller {
	return member(notesapp.Writer, nil, notesv1.Action_ACTION_READ, notesv1.Action_ACTION_WRITE)
}
func reader() *rpctest.Caller { return member(notesapp.Reader, nil, notesv1.Action_ACTION_READ) }
func outsider(refusal error) *rpctest.Caller {
	return member(notesapp.Outsider, refusal)
}

var everyRefusal = []string{
	"GET /notes.v1.NotebookService/GetPage: refuses outsider",
	"POST /notes.v1.NotebookService/GetPage: refuses outsider",
	"POST /notes.v1.NotebookService/WritePage: refuses outsider",
}

func TestCheckAccess_ARefusalTheAppNames(t *testing.T) {
	app := notebooks(t, nil)
	anonymous := &rpctest.Caller{Name: "nobody", May: rpctest.Methods[notesv1.Action](notesv1.E_Action)}
	rpctest.AssertAccess(t, app, anonymous, outsider(notesapp.ErrNoNotebook), reader(), writer())

	// Unless it is named, it is no refusal.
	assert.Equal(t, everyRefusal, failures(rpctest.CheckAccess(app, outsider(nil), writer())))
	// Another "not found" isn't the one named, nor is an error the app
	// doesn't register.
	assert.Equal(t, everyRefusal, failures(rpctest.CheckAccess(app, outsider(notesapp.ErrNoNote), writer())))
	assert.Equal(t, everyRefusal, failures(rpctest.CheckAccess(app, outsider(errors.New("mine")), writer())))
	// Nor is "not permitted", which tells an outsider there is something.
	assert.Equal(t, []string{"POST /notes.v1.NotebookService/WritePage: refuses reader"},
		failures(rpctest.CheckAccess(app, member(notesapp.Reader, notesapp.ErrNoNotebook, notesv1.Action_ACTION_READ), writer())))
	// One that is about the caller needs nobody else to prove it.
	assert.Empty(t, failures(rpctest.CheckAccess(app, member(notesapp.Reader, rpc.ErrForbidden, notesv1.Action_ACTION_READ))))
}

// A notebook that isn't there is refused with the same error, whoever asks.
func TestCheckAccess_ANotFoundProvesNothingWhenTheThingIsMissing(t *testing.T) {
	// Nobody shows that it exists.
	app := notebooks(t, nil)
	report := rpctest.CheckAccess(app, outsider(notesapp.ErrNoNotebook))
	assert.Equal(t, everyRefusal, failures(report))
	assert.Contains(t, report.Failed()[0].Detail, "may really be missing")

	// A reader shows it for what readers may do alone.
	assert.Equal(t, []string{"POST /notes.v1.NotebookService/WritePage: refuses outsider"},
		failures(rpctest.CheckAccess(app, outsider(notesapp.ErrNoNotebook), reader())))

	// It doesn't exist: the writer isn't admitted either.
	app.Header = http.Header{notesapp.NotebookHeader: {"no such"}}
	got := failures(rpctest.CheckAccess(app, outsider(notesapp.ErrNoNotebook), writer()))
	assert.Subset(t, got, everyRefusal)
	assert.Len(t, got, 6)

	// A caller can't ask about something else than the rest do.
	app.Header = http.Header{notesapp.NotebookHeader: {notesapp.Notebook}}
	elsewhere := writer()
	elsewhere.Header.Set(notesapp.NotebookHeader, "no such")
	assert.Empty(t, failures(rpctest.CheckAccess(app, elsewhere)))
}

func TestCheckAccess_NamesAMethodThatIsOpenToWhoShouldFindNothing(t *testing.T) {
	open := func(cfg *rpc.Config) {
		cfg.Access = func(protoreflect.MethodDescriptor) (*rpc.Rule, error) { return rpc.Public(), nil }
	}
	assert.Equal(t, everyRefusal, failures(rpctest.CheckAccess(notebooks(t, open), outsider(notesapp.ErrNoNotebook), writer())))
	// Being told that the request is unreadable is being let in.
	assert.Equal(t, everyRefusal, failures(rpctest.CheckAccess(notebooks(t, open), outsider(rpc.ErrUnreadable), writer())))
}

// needsNotebook refuses a call that doesn't say which notebook it is about.
type needsNotebook struct{ rpc.Authenticator }

func (n needsNotebook) Authenticate(ctx context.Context, call *rpc.Call) (context.Context, error) {
	ctx, err := n.Authenticator.Authenticate(ctx, call)
	if err == nil && call.Header(notesapp.NotebookHeader) == "" {
		return nil, notesapp.ErrNoNote
	}
	return ctx, err
}

func TestCheckBrowser_SendsWhatEveryCallCarries(t *testing.T) {
	notes := notesapp.New(t, &notesapp.Service{}, func(cfg *rpc.Config) { cfg.Authenticator = needsNotebook{cfg.Authenticator} })
	app := appOf(notes)
	app.Header = http.Header{notesapp.NotebookHeader: {notesapp.Notebook}}
	rpctest.AssertBrowser(t, app, browser(notes))

	app.Header = nil
	assert.NotEmpty(t, failures(rpctest.CheckBrowser(app, browser(notes))))
}
