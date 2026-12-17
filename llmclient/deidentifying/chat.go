package deidentifying

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"

	"github.com/lowaa/go-server-kit/deidentify"
	"github.com/lowaa/go-server-kit/llmclient"
)

// Chatter is the llmclient.Chatter that strips personal identifiers from
// every turn of a conversation before another Chatter sends it, and puts
// them back in the assistant's answer. Like Completer, it is on unless
// the caller opts out by name (WithoutDeidentification).
//
// The model sees the whole conversation on every turn, so every turn
// strips all of it again: the user's messages, the tool results, and the
// assistant's own earlier text and tool call arguments (which the caller
// holds restored). A value must get the same token each time, so a
// conversation has one session across its turns: see Conversation.
//
// What is stripped: message contents, tool call arguments, the SystemData
// values and the string members of every "enum" and "const" in the tools'
// parameter schemas. System and the tools' names and descriptions are
// instructions and are sent as written.
type Chatter struct {
	inner    llmclient.Chatter
	redactor *deidentify.Redactor
	logger   *slog.Logger
}

var _ llmclient.Chatter = (*Chatter)(nil)

// NewChat wraps inner so that every turn is de-identified, unless opts hold
// WithoutDeidentification. WithDetectors and WithLogHandler apply as for New.
func NewChat(inner llmclient.Chatter, opts ...Option) (*Chatter, error) {
	if inner == nil {
		return nil, errors.New("deidentifying: nil inner chatter")
	}
	redactor, logger, err := setup(inner.Info(), opts)
	if err != nil {
		return nil, err
	}
	return &Chatter{inner: inner, redactor: redactor, logger: logger}, nil
}

// Info is the inner Chatter's, with whether turns are de-identified and by
// which rules.
func (c *Chatter) Info() llmclient.Info {
	return deidentifiedInfo(c.inner.Info(), c.redactor)
}

// Conversation is the de-identification session of one conversation, so a
// value has the same token in every turn: across the turns of one process,
// and, with State and RestoreConversation, across requests.
//
// Give it to Chat with WithConversation, and store State after each turn
// that was given it. A Chat without one uses a session of its own for that
// turn: the tokens are then numbered in order of appearance in the whole
// conversation, which is the same each turn only while the identifiers the
// detectors find are -- fine for rule detectors, not a promise for a model
// detector -- so a conversation that is resumed should keep its state.
//
// Known values (WithKnownValues) are fixed when the session is first used:
// pass the same ones on every turn. It is safe for concurrent use, though
// a conversation's turns are sequential.
type Conversation struct {
	mu      sync.Mutex
	saved   []byte
	session *deidentify.Session
}

// NewConversation starts a conversation with no values seen yet.
func NewConversation() *Conversation { return &Conversation{} }

// RestoreConversation continues a conversation from state, which State
// returned. The state is checked when the conversation is first used. It
// must come from the caller's own storage, never from the client: see
// deidentify.Redactor.RestoreSession.
func RestoreConversation(state []byte) *Conversation {
	return &Conversation{saved: bytes.Clone(state)}
}

// State is what RestoreConversation needs to continue the conversation in
// another request: its values and their tokens. It holds the identifiers
// in the clear, so store it as carefully as they are (see
// deidentify.Session.MarshalState), and never log it. It is empty if the
// conversation has not been used.
func (c *Conversation) State() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == nil {
		return bytes.Clone(c.saved), nil
	}
	return c.session.MarshalState()
}

func (c *Conversation) use(r *deidentify.Redactor, known []deidentify.KnownValue) (*deidentify.Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session != nil {
		return c.session, nil
	}
	var s *deidentify.Session
	var err error
	if c.saved != nil {
		s, err = r.RestoreSession(c.saved, known...)
	} else {
		s, err = r.NewSession(known...)
	}
	if err != nil {
		return nil, fmt.Errorf("deidentifying: %w", err)
	}
	c.session = s
	return s, nil
}

type conversationKey struct{}

// WithConversation makes Chat calls under ctx part of conv.
func WithConversation(ctx context.Context, conv *Conversation) context.Context {
	return context.WithValue(ctx, conversationKey{}, conv)
}

// Chat strips the conversation, sends it through the inner Chatter and
// restores the identifiers in the answer's text and tool call arguments. If
// stripping fails -- a detector errors, say -- nothing is sent, and a
// conversation with images anywhere in it is refused with
// ErrImagesNotDeidentified.
//
// A token in the answer that can't be restored (the model made it up or
// mangled it) is left as it is, and where it is goes in ChatResponse.Unrestored:
// the turn does not fail, since an answer worth reading is rarely worth
// losing for it.
func (c *Chatter) Chat(ctx context.Context, req *llmclient.ChatRequest) (*llmclient.ChatResponse, error) {
	if c.redactor == nil {
		return c.inner.Chat(ctx, req)
	}
	// Before Validate, so images anywhere, valid or not, get this error.
	for i := range req.Messages {
		if len(req.Messages[i].Images) > 0 {
			return nil, ErrImagesNotDeidentified
		}
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	s, err := c.session(ctx)
	if err != nil {
		return nil, err
	}
	stripped, err := stripChat(ctx, s, req)
	if err != nil {
		return nil, fmt.Errorf("deidentifying: request not sent: %w", err)
	}
	info := c.inner.Info()
	c.logger.InfoContext(ctx, "LLM request de-identified",
		"provider", info.Provider, "model", info.Model, "entities", s)

	resp, err := c.inner.Chat(ctx, stripped)
	if err != nil {
		return nil, err
	}
	restored := *resp
	restored.Message, restored.Unrestored, err = rehydrateMessage(s, &resp.Message)
	if err != nil {
		return nil, fmt.Errorf("deidentifying: restore answer: %w", err)
	}
	return &restored, nil
}

func (c *Chatter) session(ctx context.Context) (*deidentify.Session, error) {
	known := knownValues(ctx)
	if conv, ok := ctx.Value(conversationKey{}).(*Conversation); ok && conv != nil {
		return conv.use(c.redactor, known)
	}
	s, err := c.redactor.NewSession(known...)
	if err != nil {
		return nil, fmt.Errorf("deidentifying: %w", err)
	}
	return s, nil
}

// stripChat is req with every part that may hold the user's data stripped
// through s, in the order of the conversation (the SystemData values in key
// order first, then each message, then the tools' schemas), so that a
// request's tokens are numbered the same way every time it is made.
func stripChat(ctx context.Context, s *deidentify.Session, req *llmclient.ChatRequest) (*llmclient.ChatRequest, error) {
	var texts []string
	keys := sortedKeys(req.SystemData)
	for _, k := range keys {
		texts = append(texts, req.SystemData[k])
	}
	for i := range req.Messages {
		m := &req.Messages[i]
		texts = append(texts, m.Content)
		for j := range m.ToolCalls {
			texts = append(texts, string(m.ToolCalls[j].Arguments))
		}
	}
	schemas := make([]json.RawMessage, len(req.Tools))
	for i := range req.Tools {
		schemas[i] = req.Tools[i].Parameters
	}

	out, outSchemas, err := stripBatch(ctx, s, texts, schemas)
	if err != nil {
		return nil, err
	}

	result := *req
	if req.SystemData != nil {
		result.SystemData = make(map[string]string, len(keys))
		for i, k := range keys {
			result.SystemData[k] = out[i]
		}
	}
	out = out[len(keys):]
	result.Messages = make([]llmclient.Message, len(req.Messages))
	for i := range req.Messages {
		m := req.Messages[i]
		m.Content, out = out[0], out[1:]
		m.ToolCalls = make([]llmclient.ToolCall, len(req.Messages[i].ToolCalls))
		copy(m.ToolCalls, req.Messages[i].ToolCalls)
		for j := range m.ToolCalls {
			m.ToolCalls[j].Arguments, out = json.RawMessage(out[0]), out[1:]
		}
		if len(m.ToolCalls) == 0 {
			m.ToolCalls = nil
		}
		result.Messages[i] = m
	}
	result.Tools = make([]llmclient.Tool, len(req.Tools))
	for i := range req.Tools {
		result.Tools[i] = req.Tools[i]
		result.Tools[i].Parameters = outSchemas[i]
	}
	return &result, nil
}

// rehydrateMessage is the assistant's message with the session's tokens in
// its text and tool call arguments swapped back for their values, and the
// paths (never values) of those that could not be.
func rehydrateMessage(s *deidentify.Session, m *llmclient.Message) (llmclient.Message, []string, error) {
	out := *m
	var unrestored []string

	var rerr *deidentify.RehydrateError
	text, err := s.RehydrateText(m.Content)
	switch {
	case errors.As(err, &rerr):
		unrestored = append(unrestored, "/content")
	case err != nil:
		return llmclient.Message{}, nil, err
	}
	out.Content = text

	out.ToolCalls = make([]llmclient.ToolCall, len(m.ToolCalls))
	for i, call := range m.ToolCalls {
		out.ToolCalls[i] = call
		args, err := s.Rehydrate(call.Arguments)
		switch {
		case errors.As(err, &rerr):
			for _, p := range rerr.Pointers() {
				unrestored = append(unrestored, "/tool_calls/"+strconv.Itoa(i)+"/arguments"+p)
			}
		case err != nil:
			return llmclient.Message{}, nil, err
		}
		out.ToolCalls[i].Arguments = args
	}
	if len(m.ToolCalls) == 0 {
		out.ToolCalls = nil
	}
	return out, unrestored, nil
}
