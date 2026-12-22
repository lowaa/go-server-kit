package rpc

import (
	"context"
	"fmt"
	"io"
	"regexp"

	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// UnknownField names a field of m that this build's schema doesn't have, or
// is empty. Binary Protobuf carries a field's number and not its name.
func UnknownField(m proto.Message) string {
	found := ""
	// Only this function's own error can come back.
	_ = protorange.Range(m.ProtoReflect(), func(p protopath.Values) error {
		at, ok := p.Index(-1).Value.Interface().(protoreflect.Message)
		if !ok || len(at.GetUnknown()) == 0 {
			return nil
		}
		number, _, _ := protowire.ConsumeField(at.GetUnknown())
		found = fmt.Sprintf("field number %d of %s", number, at.Descriptor().FullName())
		return protorange.Terminate
	})
	return found
}

// strictJSON tells a request with a field the schema doesn't have from one
// that isn't the message at all, which protojson answers alike.
type strictJSON struct{ *connectproto.JSONCodec }

type unknownJSONField struct{ name string }

func (e *unknownJSONField) Error() string {
	if e.name == "" {
		return "a field of the request"
	}
	return fmt.Sprintf("the field %q", e.name)
}

// protojson has no typed error for it, and says its text may change: when it
// does, the refusal stands and only the name is lost.
var unknownFieldText = regexp.MustCompile(`unknown field "([^"]*)"`)

// maxFieldName is the longest name worth repeating: it goes in the log and
// the answer, and a caller can make one as long as a message.
const maxFieldName = 100

func (c *strictJSON) UnmarshalRead(_ context.Context, src io.Reader, msg any) error {
	m, ok := msg.(proto.Message)
	if !ok {
		return connectproto.ErrNotProtoMessage
	}
	b, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	strict := (protojson.UnmarshalOptions{}).Unmarshal(b, m)
	if strict == nil {
		return nil
	}
	if (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, m) != nil {
		return strict
	}
	out := &unknownJSONField{}
	if found := unknownFieldText.FindStringSubmatch(strict.Error()); found != nil && len(found[1]) <= maxFieldName {
		out.name = found[1]
	}
	return out
}
