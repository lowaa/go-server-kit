package rpc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"
)

// maxRequestID bounds the name a caller gives a write.
const maxRequestID = 128

// NewRequestID names one write, for the request_id of its message. A client
// that sends the same write again, not having had its answer, sends the same
// id, so it takes effect once.
func NewRequestID() string { return rand.Text() }

// Write is one write by its request id, as a WriteStore keeps it.
type Write struct {
	// Caller is whose write it is. Two callers' ids never meet.
	Caller string
	// ID is the request id.
	ID string
	// Digest tells the write from another sent under the same id.
	Digest string
	// Answer is what its caller was told, once it is done.
	Answer []byte
}

// WriteStore keeps the writes that were made, by Caller and ID. Both methods
// take part in the transaction the write itself is made in, so that one is
// never kept without the other.
type WriteStore interface {
	// Begin keeps w and returns nil, or, when there is one already by its
	// Caller and ID, keeps nothing and returns that. It must wait for another
	// transaction that is keeping the same one, as Postgres's INSERT ... ON
	// CONFLICT DO NOTHING does.
	Begin(ctx context.Context, w *Write) (earlier *Write, err error)
	// Finish keeps w's Answer.
	Finish(ctx context.Context, w *Write) error
}

// Once does a write, unless req repeats one its caller already made: then it
// is the first one's answer, and do isn't called. A request id that named a
// different write is an ErrRequestReused.
//
// Call it in the write's transaction, and roll back when it fails. caller
// names who is asking, tenant and all, and req has the request id in a
// string field called request_id.
func Once[Req interface {
	proto.Message
	GetRequestId() string
}, Res proto.Message](ctx context.Context, store WriteStore, caller string, req Req, do func(ctx context.Context) (Res, error)) (Res, error) {
	var none Res
	w, err := writeOf(ctx, caller, req, req.GetRequestId())
	if err != nil {
		return none, err
	}
	earlier, err := store.Begin(ctx, w)
	if err != nil {
		return none, err
	}
	if earlier != nil {
		if earlier.Digest != w.Digest {
			return none, ErrRequestReused
		}
		res, ok := none.ProtoReflect().New().Interface().(Res)
		if !ok {
			return none, fmt.Errorf("rpc: %T can't be made again", none)
		}
		return res, proto.Unmarshal(earlier.Answer, res)
	}
	res, err := do(ctx)
	if err != nil {
		return none, err
	}
	if w.Answer, err = proto.Marshal(res); err != nil {
		return none, err
	}
	return res, store.Finish(ctx, w)
}

func writeOf(ctx context.Context, caller string, req proto.Message, id string) (*Write, error) {
	call := CallFrom(ctx)
	if call == nil || caller == "" {
		return nil, errors.New("rpc: a write needs its call and its caller")
	}
	if id == "" || len(id) > maxRequestID {
		return nil, Invalid(&FieldError{Field: "request_id", Rule: "request_id",
			Message: fmt.Sprintf("must be given, in at most %d characters", maxRequestID)})
	}
	// Unset fields leave no trace in it, so one that a later build adds
	// doesn't change an old write's digest.
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return nil, err
	}
	sum := sha256.New()
	_, _ = sum.Write([]byte(call.Procedure + "\x00"))
	_, _ = sum.Write(body)
	return &Write{Caller: caller, ID: id, Digest: hex.EncodeToString(sum.Sum(nil))}, nil
}
