package rpc

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Rule is who may call the methods that name it.
type Rule struct {
	public bool
	allow  func(ctx context.Context) error
}

// Public lets anyone call. Nobody is authenticated, whatever the call
// carries, so its handler finds no caller on the context.
func Public() *Rule { return &Rule{public: true} }

// Authenticated lets any caller the Authenticator accepts call.
func Authenticated() *Rule { return &Rule{} }

// Allow lets a caller the Authenticator accepts call when allow returns nil.
// allow finds the caller on ctx, where the Authenticator put it, and refuses
// with ErrForbidden or an error of the app's own. A stream asks it again as
// it runs, so it must be safe to call more than once.
func Allow(allow func(ctx context.Context) error) *Rule {
	if allow == nil {
		panic("rpc: Allow needs a function: use Authenticated for any signed-in caller")
	}
	return &Rule{allow: allow}
}

// Access finds a method's rule. An error, from a method that doesn't declare
// one say, keeps the server from starting.
type Access func(md protoreflect.MethodDescriptor) (*Rule, error)

// NewAccess reads who may call a method from option, the app's own method
// option whose type is the enum E, and has a rule for each of its values.
// Zero is a method that doesn't say, as an enum's *_UNSPECIFIED is.
func NewAccess[E interface {
	comparable
	protoreflect.Enum
}](option protoreflect.ExtensionType, rules map[E]*Rule) Access {
	byNumber := make(map[protoreflect.EnumNumber]*Rule, len(rules))
	for value, rule := range rules {
		byNumber[value.Number()] = rule
	}
	return func(md protoreflect.MethodDescriptor) (*Rule, error) {
		name := option.TypeDescriptor().FullName()
		if !proto.HasExtension(md.Options(), option) {
			return nil, fmt.Errorf("rpc: %s doesn't say who may call it: give it the option (%s)", md.FullName(), name)
		}
		value, ok := proto.GetExtension(md.Options(), option).(E)
		if !ok {
			return nil, fmt.Errorf("rpc: the option (%s) isn't the enum its rules are for", name)
		}
		if value.Number() == 0 {
			return nil, fmt.Errorf("rpc: %s doesn't say who may call it: its option (%s) is unspecified", md.FullName(), name)
		}
		rule := byNumber[value.Number()]
		if rule == nil {
			return nil, fmt.Errorf("rpc: %s has the option (%s) = %v, which no rule is registered for", md.FullName(), name, value)
		}
		return rule, nil
	}
}

// admit is who is calling, once they may: ctx with the caller on it. It
// looks at nothing but the call's headers.
func (s *Server) admit(ctx context.Context, call *Call) (context.Context, error) {
	if call.Method == nil {
		return nil, fmt.Errorf("rpc: %s is served without its schema", call.Procedure)
	}
	rule, err := s.cfg.Access(call.Method)
	if err != nil {
		return nil, err
	}
	if rule == nil {
		return nil, errors.New("rpc: no rule for " + call.Procedure)
	}
	return s.admitBy(ctx, rule, call)
}

func (s *Server) admitBy(ctx context.Context, rule *Rule, call *Call) (context.Context, error) {
	if rule.public {
		return ctx, s.cfg.Authenticator.Anonymous(ctx, call)
	}
	ctx, err := s.cfg.Authenticator.Authenticate(ctx, call)
	if err != nil {
		return nil, err
	}
	if rule.allow != nil {
		if err := rule.allow(ctx); err != nil {
			return nil, err
		}
	}
	return ctx, nil
}
