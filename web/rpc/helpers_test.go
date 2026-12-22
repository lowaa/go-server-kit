package rpc_test

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
)

type (
	protoMethod = protoreflect.MethodDescriptor
	otherEnum   = otherAccess
)

// otherAccess is an enum that isn't the option's.
type otherAccess struct{ notesv1.Access }

var discard = slog.DiscardHandler

func mustURL(t testing.TB, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

// logs is a log a test reads.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logs) handler() slog.Handler { return slog.NewTextHandler(l, nil) }

var _ io.Writer = (*logs)(nil)

func postJSON(t testing.TB, url string, app *notesapp.App, body string) (status int, answer string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+notesv1connect.NoteServiceCreateNoteProcedure, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+app.User.Valid)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(b)
}

func listen(t testing.TB) net.Listener {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return l
}
