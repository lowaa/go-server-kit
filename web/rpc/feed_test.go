package rpc_test

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/clock"
	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
	"github.com/lowaa/go-server-kit/web/server"
)

func beat() *notesv1.WatchNotesResponse {
	return &notesv1.WatchNotesResponse{Message: &notesv1.WatchNotesResponse_Heartbeat{Heartbeat: &notesv1.Heartbeat{}}}
}

func noteAt(cursor string) *notesv1.WatchNotesResponse {
	return &notesv1.WatchNotesResponse{Message: &notesv1.WatchNotesResponse_Note{Note: &notesv1.Note{}}, Cursor: cursor}
}

// feeding is an app whose feed gives what comes on batches, by a clock the
// test moves.
type feeding struct {
	*notesapp.App
	clock   *clock.Fake
	batches chan []*notesv1.WatchNotesResponse
	// asked has the cursor of each feed opened.
	asked chan string
	log   *logs
}

func newFeeding(t *testing.T) *feeding {
	f := &feeding{clock: clock.NewFake(time.Unix(0, 0)), batches: make(chan []*notesv1.WatchNotesResponse, 1), asked: make(chan string, 10), log: &logs{}}
	wake := make(chan struct{}, 1)
	f.App = notesapp.New(t, &notesapp.Service{Watch: func(ctx context.Context, req *notesv1.WatchNotesRequest, send func(*notesv1.WatchNotesResponse) error) error {
		if req.GetCursor() == "too old" {
			return rpc.ErrInvalidCursor
		}
		f.asked <- req.GetCursor()
		return rpc.ServeFeed(ctx, send, &rpc.Feed[*notesv1.WatchNotesResponse]{Heartbeat: beat, Next: func(context.Context) ([]*notesv1.WatchNotesResponse, <-chan struct{}, error) {
			select {
			case b := <-f.batches:
				wake <- struct{}{} // so an empty batch is asked again
				return b, nil, nil
			default:
				return nil, wake, nil
			}
		}})
	}}, func(cfg *rpc.Config) { cfg.Clock, cfg.Logger = f.clock, f.log.handler() })
	return f
}

func (f *feeding) open(t *testing.T) notesv1connect.NoteServiceWatchNotesClientStream {
	t.Helper()
	stream, err := f.Client(t, f.Listen(t, false)).WatchNotes(t.Context(), &notesv1.WatchNotesRequest{Cursor: "7"})
	require.NoError(t, err)
	m, err := stream.Receive()
	require.NoError(t, err)
	require.NotNil(t, m.GetHeartbeat(), "the first says it is connected")
	return stream
}

func TestServeFeed_HeartbeatsWhileQuiet(t *testing.T) {
	f := newFeeding(t)
	stream := f.open(t)
	for range 3 {
		f.clock.BlockUntil(2) // the recheck, and the feed's heartbeat
		f.clock.Advance(rpc.DefaultHeartbeat)
		m, err := stream.Receive()
		require.NoError(t, err)
		assert.NotNil(t, m.GetHeartbeat())
	}
	assert.Equal(t, "7", <-f.asked)
}

func TestServeFeed_SendsWhatComes(t *testing.T) {
	notes := []*notesv1.WatchNotesResponse{noteAt("8"), noteAt("9")}
	f := newFeeding(t)
	f.batches <- notes
	stream := f.open(t)
	for _, want := range []string{"8", "9"} {
		m, err := stream.Receive()
		require.NoError(t, err)
		assert.Equal(t, want, m.GetCursor())
	}
}

func TestStream_EndsOnSignOut(t *testing.T) {
	f := newFeeding(t)
	stream := f.open(t)
	f.SignOut()
	f.clock.BlockUntil(2)
	f.clock.Advance(rpc.DefaultRecheck)
	require.ErrorIs(t, last(stream), rpc.ErrUnauthenticated)
}

func last(stream notesv1connect.NoteServiceWatchNotesClientStream) error {
	for {
		if _, err := stream.Receive(); err != nil {
			return err
		}
	}
}

// Whatever the handler makes of its context ending: a stream cut short must
// not look finished.
func TestStream_CutShortNeverLooksFinished(t *testing.T) {
	sent := make(chan error, 1)
	app := notesapp.New(t, &notesapp.Service{Watch: func(ctx context.Context, _ *notesv1.WatchNotesRequest, send func(*notesv1.WatchNotesResponse) error) error {
		_ = send(beat())
		<-ctx.Done()
		sent <- send(noteAt("8"))
		return nil
	}}, nil)
	stream, err := app.Client(t, app.Listen(t, false)).WatchNotes(t.Context(), &notesv1.WatchNotesRequest{})
	require.NoError(t, err)
	_, err = stream.Receive()
	require.NoError(t, err)
	app.Server.EndStreams()
	_, err = stream.Receive()
	require.ErrorIs(t, err, rpc.ErrStopping)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorIs(t, <-sent, rpc.ErrStopping, "nothing more is sent")
}

func TestStream_AHandlerThatPanicsIsWatchedNoMore(t *testing.T) {
	watched := make(chan context.Context, 1)
	app := notesapp.New(t, &notesapp.Service{Watch: func(ctx context.Context, _ *notesv1.WatchNotesRequest, _ func(*notesv1.WatchNotesResponse) error) error {
		watched <- ctx
		panic("a bug")
	}}, func(cfg *rpc.Config) { cfg.Logger = discard })
	stream, err := app.Client(t, app.Listen(t, false)).WatchNotes(t.Context(), &notesv1.WatchNotesRequest{})
	require.NoError(t, err)
	require.ErrorIs(t, last(stream), rpc.ErrInternal)
	require.ErrorIs(t, (<-watched).Err(), context.Canceled, "what watches the stream goes by its context")
}

func TestStream_ACheckThatPanicsEndsOnlyTheStream(t *testing.T) {
	var asked atomic.Int32
	clk := clock.NewFake(time.Now())
	app := notesapp.New(t, &notesapp.Service{Watch: func(ctx context.Context, _ *notesv1.WatchNotesRequest, send func(*notesv1.WatchNotesResponse) error) error {
		_ = send(beat()) // or the client is still opening it
		<-ctx.Done()
		return nil
	}}, func(cfg *rpc.Config) {
		cfg.Clock, cfg.Logger = clk, discard
		cfg.Authenticator = rpc.NewBearer(func(ctx context.Context, _ string) (context.Context, error) {
			if asked.Add(1) == 2 {
				panic("a bug")
			}
			return ctx, nil
		})
	})
	stream, err := app.Client(t, app.Listen(t, false)).WatchNotes(t.Context(), &notesv1.WatchNotesRequest{})
	require.NoError(t, err)
	clk.BlockUntil(1)
	clk.Advance(rpc.DefaultRecheck)
	require.ErrorIs(t, last(stream), rpc.ErrInternal)
}

func TestStream_TheCallersOwnDeadline(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{Watch: func(ctx context.Context, _ *notesv1.WatchNotesRequest, _ func(*notesv1.WatchNotesResponse) error) error {
		<-ctx.Done()
		return nil
	}}, nil)
	srv := app.Listen(t, false)
	// Sent by hand: a client given a deadline would end the call itself.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+notesv1connect.NoteServiceWatchNotesProcedure, http.NoBody)
	require.NoError(t, err)
	req.Body = io.NopCloser(&fiveZeros{})
	req.Header.Set("Content-Type", "application/connect+proto")
	req.Header.Set("Connect-Timeout-Ms", "50")
	req.Header.Set("Authorization", "Bearer "+app.User.Valid)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	answer, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.Contains(t, string(answer), "deadline_exceeded")
}

// fiveZeros is an empty message as a stream sends it.
type fiveZeros struct{ n int }

func (z *fiveZeros) Read(p []byte) (int, error) {
	if z.n == 5 {
		return 0, io.EOF
	}
	p[0] = 0
	z.n++
	return 1, nil
}

// An upload isn't ended by a shutdown, but is by a sign-out.
func TestStream_AnUpload(t *testing.T) {
	clk := clock.NewFake(time.Unix(0, 0))
	started := make(chan struct{}, 2)
	app := notesapp.New(t, &notesapp.Service{Import: func(ctx context.Context, receive func() (*notesv1.ImportNotesRequest, error)) (*notesv1.ImportNotesResponse, error) {
		if _, err := receive(); err != nil {
			return nil, err
		}
		started <- struct{}{}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		_, err := receive()
		if err == io.EOF { //nolint:errorlint // only a clean end is one
			return &notesv1.ImportNotesResponse{Imported: 1}, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}, func(cfg *rpc.Config) { cfg.Clock, cfg.Logger = clk, discard })
	client := app.Client(t, app.Listen(t, false))
	upload := func() notesv1connect.NoteServiceImportNotesClientStream {
		stream, err := client.ImportNotes(t.Context())
		require.NoError(t, err)
		require.NoError(t, stream.Send(&notesv1.ImportNotesRequest{}))
		<-started
		return stream
	}

	stream := upload()
	app.Server.EndStreams()
	res, err := stream.CloseAndReceive()
	require.NoError(t, err)
	assert.Equal(t, int32(1), res.GetImported())

	stream = upload()
	app.SignOut()
	clk.BlockUntil(1)
	clk.Advance(rpc.DefaultRecheck)
	require.NoError(t, stream.Send(&notesv1.ImportNotesRequest{}))
	_, err = stream.CloseAndReceive()
	require.ErrorIs(t, err, rpc.ErrUnauthenticated)
}

func TestEndStreams_LetsAShutdownFinish(t *testing.T) {
	f := newFeeding(t)
	httpServer := server.New("", f.Handler, nil)
	httpServer.OnShutdown(f.Server.EndStreams)
	l := listen(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(ctx, l) }()
	c, err := rpc.NewClient(&rpc.ClientConfig{HTTP: http.DefaultClient, URL: "http://" + l.Addr().String(),
		Token: func(context.Context) (string, error) { return f.User.Valid, nil }})
	require.NoError(t, err)
	stream, err := notesv1connect.NewNoteServiceClient(c).WatchNotes(t.Context(), &notesv1.WatchNotesRequest{})
	require.NoError(t, err)
	_, err = stream.Receive()
	require.NoError(t, err)

	stop()

	require.ErrorIs(t, last(stream), rpc.ErrStopping)
	require.NoError(t, <-served, "a stream left open would be a shutdown that timed out")
}

func TestServeFeed_StopsAtTheFirstThingThatFails(t *testing.T) {
	gone := io.ErrClosedPipe
	quiet := func(context.Context) ([]int, <-chan struct{}, error) { return nil, nil, nil }
	fail := func(after int) func(int) error {
		return func(int) error {
			if after--; after < 0 {
				return gone
			}
			return nil
		}
	}
	for name, tc := range map[string]struct {
		send func(int) error
		next func(context.Context) ([]int, <-chan struct{}, error)
	}{
		"the first heartbeat": {send: fail(0), next: quiet},
		"a later heartbeat":   {send: fail(1), next: quiet},
		"a message":           {send: fail(1), next: func(context.Context) ([]int, <-chan struct{}, error) { return []int{1}, nil, nil }},
		"what comes next":     {send: fail(9), next: func(context.Context) ([]int, <-chan struct{}, error) { return nil, nil, gone }},
	} {
		t.Run(name, func(t *testing.T) {
			err := rpc.ServeFeed(t.Context(), tc.send, &rpc.Feed[int]{Next: tc.next, Heartbeat: func() int { return 0 }, Every: 1})
			require.ErrorIs(t, err, gone)
		})
	}
}
