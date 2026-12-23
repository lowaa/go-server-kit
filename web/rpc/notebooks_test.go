package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
	"github.com/lowaa/go-server-kit/web/rpc/rpctest"
)

// notebooks says who asked for what, as its handlers find it on the context.
type notebooks struct{ calls []string }

func (n *notebooks) called(ctx context.Context, what string) {
	m := notesapp.MemberFrom(ctx)
	n.calls = append(n.calls, m.Name+" "+what+" "+m.Notebook)
}

func (n *notebooks) GetPage(ctx context.Context, _ *notesv1.GetPageRequest) (*notesv1.GetPageResponse, error) {
	n.called(ctx, "reads")
	return &notesv1.GetPageResponse{}, nil
}

func (n *notebooks) WritePage(ctx context.Context, _ *notesv1.WritePageRequest) (*notesv1.WritePageResponse, error) {
	n.called(ctx, "writes")
	return &notesv1.WritePageResponse{}, nil
}

// README.md, "Access by record": which record a call is about is a header,
// what it does there is its method's option, and what was found on the way is
// the handler's.
func TestAccess_ByAHeaderAndAMethodOption(t *testing.T) {
	for _, tc := range []struct {
		caller, notebook string
		reads, writes    error
	}{
		{notesapp.Writer, notesapp.Notebook, nil, nil},
		{notesapp.Reader, notesapp.Notebook, nil, rpc.ErrForbidden},
		{notesapp.Outsider, notesapp.Notebook, notesapp.ErrNoNotebook, notesapp.ErrNoNotebook},
		{notesapp.Writer, "another", notesapp.ErrNoNotebook, notesapp.ErrNoNotebook},
		{notesapp.Writer, "", notesapp.ErrNoNotebook, notesapp.ErrNoNotebook},
	} {
		t.Run(tc.caller+" of "+tc.notebook, func(t *testing.T) {
			svc := &notebooks{}
			app := notesapp.NewNotebooks(t, svc, nil)
			header := http.Header{"Authorization": {"Bearer " + tc.caller}}
			if tc.notebook != "" {
				header.Set(notesapp.NotebookHeader, tc.notebook)
			}
			client := notesv1connect.NewNotebookServiceClient(rpctest.NewClient(t, app.Server, app.Server.Errors(), header))

			_, reads := client.GetPage(t.Context(), &notesv1.GetPageRequest{})
			_, writes := client.WritePage(t.Context(), &notesv1.WritePageRequest{})

			require.ErrorIs(t, reads, tc.reads)
			require.ErrorIs(t, writes, tc.writes)
			var want []string
			if tc.reads == nil {
				want = append(want, tc.caller+" reads "+tc.notebook)
			}
			if tc.writes == nil {
				want = append(want, tc.caller+" writes "+tc.notebook)
			}
			assert.Equal(t, want, svc.calls)
		})
	}
}

func TestAccess_ByAHeaderComesBeforeTheRequestIsRead(t *testing.T) {
	app := notesapp.NewNotebooks(t, &notebooks{}, nil)
	for caller, want := range map[string]string{notesapp.Outsider: "there is no such notebook", notesapp.Reader: "you may not do this"} {
		r := httptest.NewRequest(http.MethodPost, notesv1connect.NotebookServiceWritePageProcedure, unread{t})
		r.Header.Set("Content-Type", "application/proto")
		r.Header.Set("Authorization", "Bearer "+caller)
		r.Header.Set(notesapp.NotebookHeader, notesapp.Notebook)
		rec := httptest.NewRecorder()
		app.Handler.ServeHTTP(rec, r)
		assert.Contains(t, rec.Body.String(), want)
	}
}
