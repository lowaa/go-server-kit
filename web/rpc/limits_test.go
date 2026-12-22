package rpc_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
)

func overBothVersions(t *testing.T, f func(t *testing.T, http2 bool)) {
	t.Run("HTTP/1.1", func(t *testing.T) { f(t, false) })
	t.Run("HTTP/2", func(t *testing.T) { f(t, true) })
}

func limited(l rpc.Limits) func(*rpc.Config) {
	return func(cfg *rpc.Config) { cfg.Limits, cfg.Logger = l, discard }
}

func TestLimits_MessageSize(t *testing.T) {
	big := &notesv1.GetNoteRequest{Id: strings.Repeat("x", 5<<20)}

	app := notesapp.New(t, &notesapp.Service{}, nil)
	_, err := app.Client(t, app.Listen(t, false)).GetNote(t.Context(), big)
	require.ErrorIs(t, err, rpc.ErrTooLarge)
	assert.Equal(t, "the request is larger than the limit of 4194304 bytes", err.Error())

	// One method may have its own, and what that leaves out is the rest's.
	app = notesapp.New(t, &notesapp.Service{}, func(cfg *rpc.Config) {
		cfg.Limits.MaxMessage = 10
		cfg.LimitsFor = func(spec connect.Spec) *rpc.Limits {
			switch spec.Procedure {
			case notesv1connect.NoteServiceGetNoteProcedure:
				return &rpc.Limits{MaxMessage: 6 << 20}
			case notesv1connect.NoteServiceCreateNoteProcedure:
				return &rpc.Limits{Handle: time.Minute}
			}
			return nil
		}
	})
	client := app.Client(t, app.Listen(t, false))
	_, err = client.GetNote(t.Context(), &notesv1.GetNoteRequest{Id: strings.Repeat("x", 3<<20)})
	require.NoError(t, err)
	_, err = client.CreateNote(t.Context(), &notesv1.CreateNoteRequest{RequestId: "more than ten bytes"})
	require.ErrorIs(t, err, rpc.ErrTooLarge)
	stream, err := client.WatchNotes(t.Context(), &notesv1.WatchNotesRequest{Cursor: "more than ten bytes"})
	require.NoError(t, err)
	_, err = stream.Receive()
	require.ErrorIs(t, err, rpc.ErrTooLarge)
}

func TestLimits_ACompressedMessageCountsAtItsFullSize(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	srv := app.Listen(t, false)
	var small bytes.Buffer
	z := gzip.NewWriter(&small)
	_, err := z.Write(make([]byte, 5<<20))
	require.NoError(t, err)
	require.NoError(t, z.Close())
	require.Less(t, small.Len(), 100<<10)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+notesv1connect.NoteServiceGetNoteProcedure, &small)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/proto")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer "+app.User.Valid)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	assert.Equal(t, http.StatusTooManyRequests, res.StatusCode)
}

func TestClient_LimitsWhatItReceives(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	srv := app.Listen(t, false)
	c, err := rpc.NewClient(&rpc.ClientConfig{HTTP: srv.Client(), URL: srv.URL, MaxMessage: 10,
		Token: func(context.Context) (string, error) { return app.User.Valid, nil }})
	require.NoError(t, err)
	_, err = notesv1connect.NewNoteServiceClient(c).GetNote(t.Context(), &notesv1.GetNoteRequest{Id: "more than ten bytes"})
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
}

const short = 50 * time.Millisecond

func TestLimits_ARequestThatNeverArrives(t *testing.T) {
	overBothVersions(t, func(t *testing.T, http2 bool) {
		app := notesapp.New(t, &notesapp.Service{}, limited(rpc.Limits{Read: short}))
		srv := app.Listen(t, http2)
		body, w := io.Pipe()
		defer func() { _ = w.Close() }()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+notesv1connect.NoteServiceGetNoteProcedure, body)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/proto")
		req.Header.Set("Authorization", "Bearer "+app.User.Valid)
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		assert.Equal(t, http.StatusGatewayTimeout, res.StatusCode)
		answer, _ := io.ReadAll(res.Body)
		assert.Contains(t, string(answer), "the request took too long to arrive")
	})
}

func TestLimits_AHandlerThatTakesTooLong(t *testing.T) {
	overBothVersions(t, func(t *testing.T, http2 bool) {
		app := notesapp.New(t, &notesapp.Service{Get: func(ctx context.Context, _ *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}, limited(rpc.Limits{Handle: short}))
		_, err := app.Client(t, app.Listen(t, http2)).GetNote(t.Context(), &notesv1.GetNoteRequest{})
		require.ErrorIs(t, err, rpc.ErrTimeout)
		assert.Equal(t, connect.CodeDeadlineExceeded, connect.CodeOf(err))
	})
}

// A handler may take longer than the time to read: the read deadline must
// not outlive the reading, as net/http would then cancel the call.
func TestLimits_AMethodsOwnTimeIsItsAlone(t *testing.T) {
	left := make(chan time.Duration, 2)
	note := func(ctx context.Context) {
		ends, _ := ctx.Deadline()
		left <- time.Until(ends)
	}
	app := notesapp.New(t, &notesapp.Service{
		Get: func(ctx context.Context, _ *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
			note(ctx)
			return &notesv1.GetNoteResponse{}, nil
		},
		Create: func(ctx context.Context, _ *notesv1.CreateNoteRequest) (*notesv1.CreateNoteResponse, error) {
			note(ctx)
			return &notesv1.CreateNoteResponse{}, nil
		},
	}, func(cfg *rpc.Config) {
		cfg.LimitsFor = func(spec connect.Spec) *rpc.Limits {
			if spec.Procedure == notesv1connect.NoteServiceCreateNoteProcedure {
				return &rpc.Limits{Handle: time.Hour}
			}
			return nil
		}
	})
	client := app.Client(t, app.Listen(t, false))
	_, err := client.CreateNote(t.Context(), &notesv1.CreateNoteRequest{Note: &notesv1.Note{Title: "ok"}})
	require.NoError(t, err)
	assert.Greater(t, <-left, 30*time.Minute)
	_, err = client.GetNote(t.Context(), &notesv1.GetNoteRequest{Id: "1"})
	require.NoError(t, err)
	assert.LessOrEqual(t, <-left, 30*time.Second)
}

func TestLimits_HandlingOutlivesTheReadLimit(t *testing.T) {
	overBothVersions(t, func(t *testing.T, http2 bool) {
		app := notesapp.New(t, &notesapp.Service{Get: func(ctx context.Context, _ *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(4 * short):
				return &notesv1.GetNoteResponse{}, nil
			}
		}}, limited(rpc.Limits{Read: short}))
		_, err := app.Client(t, app.Listen(t, http2)).GetNote(t.Context(), &notesv1.GetNoteRequest{})
		require.NoError(t, err)
	})
}

// A quiet stream outlives every one of its server's limits, and the
// http.Server's own.
func TestLimits_AStreamOutlivesThemAll(t *testing.T) {
	overBothVersions(t, func(t *testing.T, http2 bool) {
		app := notesapp.New(t, &notesapp.Service{Watch: func(ctx context.Context, _ *notesv1.WatchNotesRequest, send func(*notesv1.WatchNotesResponse) error) error {
			for range 3 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(3 * short):
				}
				if err := send(&notesv1.WatchNotesResponse{}); err != nil {
					return err
				}
			}
			return nil
		}}, limited(rpc.Limits{Read: short, Handle: short, Write: short}))
		srv := app.Listen(t, http2)
		stream, err := app.Client(t, srv).WatchNotes(t.Context(), &notesv1.WatchNotesRequest{})
		require.NoError(t, err)
		for range 3 {
			_, err := stream.Receive()
			require.NoError(t, err)
		}
		_, err = stream.Receive()
		require.ErrorIs(t, err, io.EOF)
	})
}

func TestLimits_AnUploadOutlivesThemAllWhileItKeepsComing(t *testing.T) {
	overBothVersions(t, func(t *testing.T, http2 bool) {
		app := notesapp.New(t, &notesapp.Service{Import: func(_ context.Context, receive func() (*notesv1.ImportNotesRequest, error)) (*notesv1.ImportNotesResponse, error) {
			n := int32(0)
			for {
				_, err := receive()
				if errors.Is(err, io.EOF) {
					return &notesv1.ImportNotesResponse{Imported: n}, nil
				}
				if err != nil {
					return nil, err
				}
				n++
			}
		}}, limited(rpc.Limits{Read: 6 * short, Handle: short, Write: short}))
		client := app.Client(t, app.Listen(t, http2))
		stream, err := client.ImportNotes(t.Context())
		require.NoError(t, err)
		for range 3 {
			require.NoError(t, stream.Send(&notesv1.ImportNotesRequest{}))
			time.Sleep(3 * short)
		}
		res, err := stream.CloseAndReceive()
		require.NoError(t, err)
		assert.Equal(t, int32(3), res.GetImported())

		// One that stops coming is given up on.
		stream, err = client.ImportNotes(t.Context())
		require.NoError(t, err)
		require.NoError(t, stream.Send(&notesv1.ImportNotesRequest{}))
		require.ErrorIs(t, receiveOnly(stream), rpc.ErrTimeout)
	})
}

// receiveOnly waits for the server to end the upload, which stays open.
func receiveOnly(stream notesv1connect.NoteServiceImportNotesClientStream) error {
	for {
		if err := stream.Send(&notesv1.ImportNotesRequest{}); err != nil {
			_, err = stream.CloseAndReceive()
			return err
		}
		// Longer than the server waits for the next one.
		time.Sleep(12 * short)
	}
}

// A caller who stops reading holds a stream no longer than one message's
// time to be taken.
func TestLimits_AStreamNobodyReads(t *testing.T) {
	overBothVersions(t, func(t *testing.T, http2 bool) {
		ended := make(chan error, 1)
		app := notesapp.New(t, &notesapp.Service{Watch: func(_ context.Context, _ *notesv1.WatchNotesRequest, send func(*notesv1.WatchNotesResponse) error) error {
			// Random, or it would be compressed to nothing.
			b := make([]byte, 1<<20)
			_, _ = rand.Read(b)
			big := &notesv1.WatchNotesResponse{Cursor: hex.EncodeToString(b)}
			for {
				if err := send(big); err != nil {
					ended <- err
					return err
				}
			}
		}}, limited(rpc.Limits{Write: 4 * short}))
		srv := app.Listen(t, http2)
		stream, err := app.Client(t, srv).WatchNotes(t.Context(), &notesv1.WatchNotesRequest{})
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()
		select {
		case err := <-ended:
			require.Error(t, err)
		case <-time.After(20 * time.Second):
			t.Fatal("the stream is still open")
		}
	})
}

// hidden is a middleware's response writer that hides the connection's.
type hidden struct{ http.ResponseWriter }

func (h hidden) Flush() { h.ResponseWriter.(http.Flusher).Flush() }

func TestLimits_SaysWhenAMiddlewareTurnsThemOff(t *testing.T) {
	log := &logs{}
	app := notesapp.New(t, &notesapp.Service{}, func(cfg *rpc.Config) { cfg.Logger = log.handler() })
	next := app.Handler
	app.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(hidden{w}, r) })
	client := app.Client(t, app.Listen(t, false))
	for range 2 {
		_, err := client.GetNote(t.Context(), &notesv1.GetNoteRequest{})
		require.NoError(t, err)
	}
	assert.Equal(t, 1, strings.Count(log.String(), "no read or write time limit"))
}

func TestServer_ACallerWhoLeaves(t *testing.T) {
	log := &logs{}
	started, left := make(chan struct{}), make(chan struct{})
	app := notesapp.New(t, &notesapp.Service{Get: func(ctx context.Context, _ *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
		close(started)
		<-ctx.Done()
		defer close(left)
		return nil, ctx.Err()
	}}, func(cfg *rpc.Config) { cfg.Logger = log.handler() })
	srv := app.Listen(t, false)
	client := app.Client(t, srv)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		cancel()
	}()
	_, err := client.GetNote(ctx, &notesv1.GetNoteRequest{})
	assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err))
	<-left
	srv.Close() // waits for the call's log line
	assert.Contains(t, log.String(), "code=canceled")
	assert.NotContains(t, log.String(), "ERROR")
}

func TestServer_NoWebSockets(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil)
	srv := app.Listen(t, false)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = io.WriteString(conn, "GET "+notesv1connect.NoteServiceImportNotesProcedure+" HTTP/1.1\r\nHost: a\r\nConnection: Upgrade, close\r\nUpgrade: websocket\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==\r\n\r\n")
	require.NoError(t, err)
	answer, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.NotContains(t, string(answer), "101 Switching")
	assert.Contains(t, string(answer), "HTTP/1.1 4")
}
