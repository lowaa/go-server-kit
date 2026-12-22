package rpc_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
	"github.com/lowaa/go-server-kit/web/rpc/rpctest"
)

// writes is a store that answers as it is told, and records what it is asked.
type writes struct {
	earlier  *rpc.Write
	err      error
	begun    []*rpc.Write
	finished []*rpc.Write
}

func (w *writes) Begin(_ context.Context, write *rpc.Write) (*rpc.Write, error) {
	w.begun = append(w.begun, write)
	return w.earlier, w.err
}

func (w *writes) Finish(_ context.Context, write *rpc.Write) error {
	w.finished = append(w.finished, write)
	return nil
}

// creating is a client of an app that creates notes once, for caller, and
// how many it made.
func creating(t *testing.T, store *writes, caller string, fail error) (notesv1connect.NoteServiceClient, *int) {
	made := new(int)
	app := notesapp.New(t, &notesapp.Service{Create: func(ctx context.Context, req *notesv1.CreateNoteRequest) (*notesv1.CreateNoteResponse, error) {
		return rpc.Once(ctx, store, caller, req, func(context.Context) (*notesv1.CreateNoteResponse, error) {
			*made++
			return &notesv1.CreateNoteResponse{Note: &notesv1.Note{Id: "new", Title: req.GetNote().GetTitle()}}, fail
		})
	}}, func(cfg *rpc.Config) { cfg.Logger = discard })
	return notesv1connect.NewNoteServiceClient(rpctest.NewClient(t, app.Server, notesapp.Errors(), map[string][]string{"Authorization": {"Bearer " + app.User.Valid}})), made
}

func create(id, title string) *notesv1.CreateNoteRequest {
	return &notesv1.CreateNoteRequest{RequestId: id, Note: &notesv1.Note{Title: title}}
}

func TestOnce(t *testing.T) {
	store := &writes{}
	client, made := creating(t, store, "tenant/user", nil)
	id := rpc.NewRequestID()

	first, err := client.CreateNote(t.Context(), create(id, "a"))
	require.NoError(t, err)
	assert.Equal(t, 1, *made)
	require.Len(t, store.finished, 1)
	kept := store.finished[0]
	assert.Equal(t, "tenant/user", kept.Caller)
	assert.Equal(t, id, kept.ID)

	// The same again is answered as it was, and not done.
	store.earlier = kept
	again, err := client.CreateNote(t.Context(), create(id, "a"))
	require.NoError(t, err)
	assert.Equal(t, first.GetNote().GetTitle(), again.GetNote().GetTitle())
	assert.Equal(t, "new", again.GetNote().GetId())
	assert.Equal(t, 1, *made)

	// Another write under the same id is refused.
	_, err = client.CreateNote(t.Context(), create(id, "b"))
	require.ErrorIs(t, err, rpc.ErrRequestReused)
	assert.Equal(t, 1, *made)
	assert.Len(t, store.finished, 1)
}

func TestOnce_KeepsNothingForAWriteThatFailed(t *testing.T) {
	store := &writes{}
	client, _ := creating(t, store, "u", notesapp.ErrNoNote)
	_, err := client.CreateNote(t.Context(), create("1", "a"))
	require.ErrorIs(t, err, notesapp.ErrNoNote)
	assert.Empty(t, store.finished)

	store.err = errors.New("the store is down")
	_, err = client.CreateNote(t.Context(), create("1", "a"))
	require.ErrorIs(t, err, rpc.ErrInternal)
}

func TestOnce_NeedsARequestID(t *testing.T) {
	store := &writes{}
	client, made := creating(t, store, "u", nil)
	for _, id := range []string{"", strings.Repeat("x", 129)} {
		_, err := client.CreateNote(t.Context(), create(id, "a"))
		var invalid *rpc.InvalidError
		require.ErrorAs(t, err, &invalid)
		assert.Equal(t, "request_id", invalid.Fields[0].Field)
	}
	_, err := client.CreateNote(t.Context(), create(strings.Repeat("x", 128), "a"))
	require.NoError(t, err)
	assert.Equal(t, 1, *made)
	assert.Len(t, store.begun, 1)
	assert.NotEqual(t, rpc.NewRequestID(), rpc.NewRequestID())
}

func TestOnce_NeedsACallerAndACall(t *testing.T) {
	client, made := creating(t, &writes{}, "", nil)
	_, err := client.CreateNote(t.Context(), create("1", "a"))
	require.ErrorIs(t, err, rpc.ErrInternal)
	assert.Zero(t, *made)
	_, err = rpc.Once(t.Context(), &writes{}, "u", create("1", "a"), func(context.Context) (*notesv1.CreateNoteResponse, error) { return nil, nil })
	require.Error(t, err)
}
