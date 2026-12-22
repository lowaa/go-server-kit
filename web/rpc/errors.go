package rpc

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	"github.com/lowaa/go-server-kit/auth/authn"
	rpcv1 "github.com/lowaa/go-server-kit/web/rpc/gen/serverkit/rpc/v1"
)

// The errors every server and client has, besides the app's own.
var (
	// ErrUnauthenticated is a call with no credential, or one that isn't
	// good: which, only the log says.
	ErrUnauthenticated = errors.New("sign in first")
	// ErrForbidden is a caller the method isn't for.
	ErrForbidden = errors.New("you may not do this")
	// ErrCrossOrigin and ErrCSRF are calls a browser may have been made to
	// send by another site.
	ErrCrossOrigin = errors.New("this request did not come from this site")
	ErrCSRF        = errors.New("this session's CSRF token is missing or wrong; sign in again")
	// ErrInvalid is a request with something wrong in it: InvalidError says
	// what.
	ErrInvalid = errors.New("the request is invalid")
	// ErrUnreadable is a request that isn't the method's message.
	ErrUnreadable = errors.New("the request can't be read")
	// ErrTooLarge is a message over the server's limit.
	ErrTooLarge = errors.New("the request is too large")
	// ErrUnknownField is a request with a field the server doesn't know:
	// the caller is newer than the server.
	ErrUnknownField = errors.New("the server doesn't know a field of the request")
	// ErrUnknownMethod is a method the server doesn't have. Only a client
	// meets it.
	ErrUnknownMethod = errors.New("the server has no such method")
	// ErrRequestReused is a request id that already named another write.
	ErrRequestReused = errors.New("this request id was used for a different request")
	// ErrInvalidCursor is a cursor the server can't resume from: start again
	// without one.
	ErrInvalidCursor = errors.New("the cursor can't be resumed from")
	// ErrStopping is a stream the server ended because it is stopping: open
	// it again.
	ErrStopping = errors.New("the server is stopping")
	// ErrTimeout is a call that ran out of time, and ErrCanceled one whose
	// caller went.
	ErrTimeout  = errors.New("the call took too long")
	ErrCanceled = errors.New("the call was canceled")
	// ErrInternal is the server failing. Its log has the detail, under the
	// request id the error names.
	ErrInternal = errors.New("internal error")
)

// ErrorCode is how one error crosses the wire.
type ErrorCode struct {
	Err error
	// Code is the error's stable name, which clients match on: "not_found".
	Code string
	// Connect is the Connect code, which decides the HTTP status.
	Connect connect.Code
	// WholeText tells the caller the text of the error the handler returned,
	// not just Err's own. Only for an app that writes every error wrapping
	// Err for its callers: such text easily carries SQL or another service's
	// answer.
	WholeText bool
}

var internalCode = &ErrorCode{Err: ErrInternal, Code: "internal", Connect: connect.CodeInternal}

func kitCodes() []ErrorCode {
	return []ErrorCode{
		{Err: ErrUnauthenticated, Code: "unauthenticated", Connect: connect.CodeUnauthenticated},
		{Err: ErrForbidden, Code: "forbidden", Connect: connect.CodePermissionDenied},
		{Err: ErrCrossOrigin, Code: authn.CodeCrossOrigin, Connect: connect.CodePermissionDenied},
		{Err: ErrCSRF, Code: authn.CodeCSRF, Connect: connect.CodePermissionDenied},
		{Err: ErrInvalid, Code: "invalid", Connect: connect.CodeInvalidArgument},
		{Err: ErrUnreadable, Code: "unreadable", Connect: connect.CodeInvalidArgument},
		{Err: ErrTooLarge, Code: "too_large", Connect: connect.CodeResourceExhausted},
		{Err: ErrUnknownField, Code: "unknown_field", Connect: connect.CodeUnimplemented},
		{Err: ErrUnknownMethod, Code: "unknown_method", Connect: connect.CodeUnimplemented},
		{Err: ErrRequestReused, Code: "request_reused", Connect: connect.CodeInvalidArgument},
		{Err: ErrInvalidCursor, Code: "invalid_cursor", Connect: connect.CodeOutOfRange},
		{Err: ErrStopping, Code: "stopping", Connect: connect.CodeUnavailable},
		{Err: ErrTimeout, Code: "timeout", Connect: connect.CodeDeadlineExceeded},
		{Err: ErrCanceled, Code: "canceled", Connect: connect.CodeCanceled},
		*internalCode,
	}
}

// Errors are the errors that keep their identity across the wire: the server
// writes an error's code, and the client turns the code back into the error,
// so errors.Is works on both sides. Give both the same one.
type Errors struct {
	codes []ErrorCode
}

// NewErrors is the app's codes, then the kit's own. An error crosses as the
// first it matches, so one that wraps another comes before it. An app may
// give one of the kit's codes to an error of its own, and a client then
// finds both.
//
// It panics on a code that is incomplete or given twice: they are the
// program's own, so it is a bug to find at startup.
func NewErrors(codes ...ErrorCode) *Errors {
	seen := map[string]bool{}
	for i := range codes {
		c := &codes[i]
		if c.Err == nil || c.Code == "" || c.Connect == 0 {
			panic(fmt.Sprintf("rpc: incomplete error code %+v", *c))
		}
		if seen[c.Code] {
			panic("rpc: error code " + c.Code + " given twice")
		}
		seen[c.Code] = true
	}
	return &Errors{codes: slices.Concat(codes, kitCodes())}
}

// refusal is an error with words for the caller.
type refusal struct {
	text string
	is   error
}

func (e *refusal) Error() string { return e.text }
func (e *refusal) Unwrap() error { return e.is }

// Refuse is err, a registered error, with its own words for the caller, who
// otherwise reads err's own text: Refuse(ErrNotFound, "there is no invoice %s", id).
func Refuse(err error, format string, args ...any) error {
	return &refusal{text: fmt.Sprintf(format, args...), is: err}
}

func (e *Errors) match(err error) *ErrorCode {
	for i := range e.codes {
		if errors.Is(err, e.codes[i].Err) {
			return &e.codes[i]
		}
	}
	return internalCode
}

// known reports whether err already says what its caller is to be told.
func (e *Errors) known(err error) bool {
	own := (*connect.Error)(nil)
	return e.match(err).Err != ErrInternal || (errors.As(err, &own) && !own.IsRemote())
}

// encode is err as the caller is told it, and the name it is logged under.
func (e *Errors) encode(err error, requestID string) (*connect.Error, string) {
	detail := &rpcv1.ErrorDetail{RequestId: requestID}
	own := (*connect.Error)(nil)
	if errors.As(err, &own) && own.IsRemote() {
		// Another service's answer to this one isn't this one's to its
		// caller, even when both register the same error.
		return withDetail(internalError(requestID), detail, internalCode.Code), internalCode.Code
	}
	c := e.match(err)
	if c.Err == ErrInternal {
		if own == nil {
			return withDetail(internalError(requestID), detail, c.Code), c.Code
		}
		// A handler's own Connect error was written for the caller.
		return withDetail(own, detail, ""), own.Code().String()
	}
	text := c.Err.Error()
	said, invalid := (*refusal)(nil), (*InvalidError)(nil)
	switch {
	case errors.As(err, &invalid):
		text = invalid.Error()
		detail.Fields = invalid.encode()
	case errors.As(err, &said):
		text = said.text
	case own != nil:
		text = own.Message()
	case c.WholeText:
		text = err.Error()
	}
	return withDetail(connect.NewError(c.Connect, text), detail, c.Code), c.Code
}

func internalError(requestID string) *connect.Error {
	return connect.Errorf(connect.CodeInternal, "%s (request %s)", ErrInternal.Error(), requestID)
}

func withDetail(err *connect.Error, detail *rpcv1.ErrorDetail, code string) *connect.Error {
	detail.Code = code
	d, derr := connectproto.NewErrorDetail(detail)
	if derr != nil {
		return err
	}
	return err.WithDetail(d)
}

// RemoteError is an error a server answered with. errors.Is finds the
// registered error it stands for, and errors.As the *connect.Error it came
// as.
type RemoteError struct {
	// Code is the error's stable name. It is empty for a plain Connect
	// error, and unknown to this build when the server is newer.
	Code string
	// RequestID names the call in the server's log.
	RequestID string

	message string
	is      []error
}

func (e *RemoteError) Error() string   { return e.message }
func (e *RemoteError) Unwrap() []error { return e.is }

// decode is the error a server's answer stands for; err itself when it isn't
// a server's answer.
func (e *Errors) decode(err error) error {
	ce := (*connect.Error)(nil)
	if !errors.As(err, &ce) {
		return err
	}
	if already := (*RemoteError)(nil); errors.As(err, &already) {
		return err
	}
	for _, d := range ce.Details() {
		m, derr := connectproto.UnmarshalErrorDetail(d)
		detail, ok := m.(*rpcv1.ErrorDetail)
		if derr != nil || !ok {
			continue
		}
		out := &RemoteError{Code: detail.GetCode(), RequestID: detail.GetRequestId(), message: ce.Message(), is: []error{ce}}
		for i := range e.codes {
			if e.codes[i].Code == detail.GetCode() {
				out.is = append(out.is, e.codes[i].Err)
			}
		}
		if len(detail.GetFields()) > 0 {
			out.is = append(out.is, decodeInvalid(detail.GetFields()))
		}
		return out
	}
	if ce.Code() == connect.CodeUnimplemented {
		// Connect's own answer for a method the server doesn't have.
		return &RemoteError{Code: "unknown_method", message: ErrUnknownMethod.Error(), is: []error{ce, ErrUnknownMethod}}
	}
	return err
}

// FieldError is one thing wrong with one field of a request.
type FieldError struct {
	// Field is the field's path in the schema's names: "address.postcode",
	// "lines[2].amount". Empty is the request as a whole.
	Field string
	// Rule is the rule's stable name, "string.email".
	Rule string
	// Message is for a person to read beside the field.
	Message string
}

// InvalidError is a request with something wrong in its fields. It is an
// ErrInvalid. A client finds it with errors.As.
type InvalidError struct{ Fields []*FieldError }

// Invalid refuses a request for what only a handler can tell, an address
// already taken say, in the form the schema's own rules are answered in.
func Invalid(fields ...*FieldError) error { return &InvalidError{Fields: fields} }

func (e *InvalidError) Error() string {
	parts := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		parts[i] = strings.TrimPrefix(f.Field+": "+f.Message, ": ")
	}
	return ErrInvalid.Error() + ": " + strings.Join(parts, "; ")
}

func (*InvalidError) Unwrap() error { return ErrInvalid }

// rules is what a log may say of e: a path can hold a map's key, and a
// message a value, both from the request.
func (e *InvalidError) rules() string {
	rules := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		rules[i] = f.Rule
	}
	return ErrInvalid.Error() + ": " + strings.Join(rules, ", ")
}

func (e *InvalidError) encode() []*rpcv1.FieldError {
	out := make([]*rpcv1.FieldError, len(e.Fields))
	for i, f := range e.Fields {
		out[i] = &rpcv1.FieldError{Field: f.Field, Rule: f.Rule, Message: f.Message}
	}
	return out
}

func decodeInvalid(fields []*rpcv1.FieldError) *InvalidError {
	out := &InvalidError{}
	for _, f := range fields {
		out.Fields = append(out.Fields, &FieldError{Field: f.GetField(), Rule: f.GetRule(), Message: f.GetMessage()})
	}
	return out
}
