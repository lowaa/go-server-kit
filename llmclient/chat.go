package llmclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// Role is who a Message is from. The system prompt is not a message: it is
// ChatRequest.System, so that it stays instructions and nothing else.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	// RoleTool is a tool's result, answering one of the assistant's
	// ToolCalls.
	RoleTool Role = "tool"
)

// Message is one turn of a conversation.
type Message struct {
	Role Role
	// Content is the text of a user or assistant message, or a tool's
	// result (any text the tool returns; JSON is typical).
	Content string
	// Images are shown to the model with a user message's Content. Only a
	// user message has them.
	Images []Image
	// ToolCalls are the tools an assistant message asked for. Content may
	// be empty then.
	ToolCalls []ToolCall
	// ToolCallID is the ToolCall a RoleTool message answers.
	ToolCallID string
}

// ToolCall is the model asking the caller to run a tool.
type ToolCall struct {
	// ID ties the tool's result (a Message with this as its ToolCallID) to
	// the call.
	ID   string
	Name string
	// Arguments is a JSON object, as the model wrote it: validated to be
	// JSON, not against the tool's Parameters, so the caller checks them
	// before acting on them.
	Arguments json.RawMessage
}

// Tool is a function the model may call.
type Tool struct {
	// Name is letters, digits, '_' and '-', at most 64 of them.
	Name        string
	Description string
	// Parameters is a JSON Schema for the arguments: an object schema.
	Parameters json.RawMessage
}

// ChatRequest is one turn of a conversation: the model is given the whole
// conversation so far and answers with the next assistant message.
type ChatRequest struct {
	// System and SystemData are as for Request.
	System     string
	SystemData map[string]string
	// Messages is the conversation so far, oldest first, ending with the
	// message the model is to answer: a user message, or the results of the
	// tools its last message called.
	Messages []Message
	Tools    []Tool
}

// Usage is the tokens a provider counted for one turn: zero when it
// reported none.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	// CostMicros is what the provider says it charged, in micro-dollars:
	// nil when it doesn't say (Ollama, which is free to run, never does).
	CostMicros *int64
}

// ChatResponse is the assistant's turn: text, tool calls, or both.
type ChatResponse struct {
	// Message is the assistant's message, to be appended to the
	// conversation as it is.
	Message Message
	// Model is the model the provider says answered, which can differ from
	// the one asked for (a provider routing a model alias, say).
	Model string
	// FinishReason is the provider's: "stop", "tool_calls", "length" ...
	FinishReason string
	Usage        Usage
	// Unrestored lists the places in Message holding tokens that a
	// de-identifying Chatter could not put the identifiers back into (the
	// model made one up or mangled it), left as the model wrote them. They
	// are paths into the message, never values: "/content", or
	// "/tool_calls/0/arguments/note". Empty from a Chatter that does not
	// de-identify.
	Unrestored []string
}

// Chatter runs one turn of a tool-calling conversation with one model. The
// loop -- running the tools the assistant asked for, and asking again with
// their results -- is the caller's: a Chatter makes one request.
type Chatter interface {
	Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error)
	Info() Info
}

var (
	errNoAnswer = errors.New("llmclient: model answered with neither text nor tool calls")
	// errBadToolArguments says nothing of the arguments: they are the
	// model's, and can quote the user's text.
	errBadToolArguments = errors.New("llmclient: model's tool call arguments are not a JSON object")
)

var toolNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Validate checks the request is one every provider can send, so a mistake
// is reported the same way from each rather than as a provider's error.
func (r *ChatRequest) Validate() error {
	if len(r.Messages) == 0 {
		return errors.New("llmclient: chat request has no messages")
	}
	if err := validateTools(r.Tools); err != nil {
		return err
	}
	return validateMessages(r.Messages)
}

func validateTools(tools []Tool) error {
	names := map[string]bool{}
	for i := range tools {
		t := &tools[i]
		if !toolNameRe.MatchString(t.Name) {
			return fmt.Errorf("llmclient: tool %d: name must be 1-64 letters, digits, '_' or '-'", i)
		}
		if names[t.Name] {
			return fmt.Errorf("llmclient: tool %q is defined twice", t.Name)
		}
		names[t.Name] = true
		if !isJSONObject(t.Parameters) {
			return fmt.Errorf("llmclient: tool %q: parameters must be a JSON Schema object", t.Name)
		}
	}
	return nil
}

// callLedger follows the tool calls through a conversation.
type callLedger struct {
	called map[string]bool
	// pending is the calls of the last assistant message not yet answered:
	// providers want every call answered, once, before the next message.
	pending map[string]bool
}

func validateMessages(msgs []Message) error {
	l := &callLedger{called: map[string]bool{}, pending: map[string]bool{}}
	for i := range msgs {
		if err := l.check(i, &msgs[i]); err != nil {
			return err
		}
	}
	if len(l.pending) > 0 {
		return errors.New("llmclient: the assistant's tool calls are not all answered")
	}
	return nil
}

func (l *callLedger) check(i int, m *Message) error {
	if m.Role != RoleTool && len(l.pending) > 0 {
		return fmt.Errorf("llmclient: message %d: the assistant's tool calls are not all answered", i)
	}
	if m.Role != RoleUser && len(m.Images) > 0 {
		return fmt.Errorf("llmclient: message %d: only a user message has images", i)
	}
	switch m.Role {
	case RoleUser:
		if len(m.ToolCalls) > 0 || m.ToolCallID != "" {
			return fmt.Errorf("llmclient: message %d: a user message has no tool calls", i)
		}
		if err := validateImages(m.Images); err != nil {
			return fmt.Errorf("llmclient: message %d: %w", i, err)
		}
		return nil
	case RoleAssistant:
		return l.checkAssistant(i, m)
	case RoleTool:
		return l.checkToolResult(i, m)
	default:
		return fmt.Errorf("llmclient: message %d: unknown role %q", i, m.Role)
	}
}

func (l *callLedger) checkAssistant(i int, m *Message) error {
	if m.ToolCallID != "" {
		return fmt.Errorf("llmclient: message %d: only a tool message answers a tool call", i)
	}
	if m.Content == "" && len(m.ToolCalls) == 0 {
		return fmt.Errorf("llmclient: message %d: an assistant message needs text or tool calls", i)
	}
	for j := range m.ToolCalls {
		c := &m.ToolCalls[j]
		if c.ID == "" || !toolNameRe.MatchString(c.Name) {
			return fmt.Errorf("llmclient: message %d: tool call %d needs an id and a valid tool name", i, j)
		}
		if l.called[c.ID] {
			return fmt.Errorf("llmclient: message %d: tool call id used twice", i)
		}
		l.called[c.ID] = true
		l.pending[c.ID] = true
		if !isJSONObject(c.Arguments) {
			return fmt.Errorf("llmclient: message %d: tool call %d: %w", i, j, errBadToolArguments)
		}
	}
	return nil
}

func (l *callLedger) checkToolResult(i int, m *Message) error {
	if !l.pending[m.ToolCallID] {
		return fmt.Errorf("llmclient: message %d: tool result answers no outstanding tool call", i)
	}
	delete(l.pending, m.ToolCallID)
	if len(m.ToolCalls) > 0 {
		return fmt.Errorf("llmclient: message %d: a tool message has no tool calls", i)
	}
	return nil
}

// ChatSystemPrompt is System with its slots filled from SystemData, as
// Request.SystemPrompt does.
func (r *ChatRequest) ChatSystemPrompt() (string, error) {
	return fillSlots(r.System, r.SystemData)
}

func isJSONObject(raw json.RawMessage) bool {
	var m map[string]json.RawMessage
	return json.Unmarshal(raw, &m) == nil && m != nil
}

// normalizeToolArguments is the arguments a provider sent as a JSON object,
// "{}" for none; errBadToolArguments for anything else.
func normalizeToolArguments(raw string) (json.RawMessage, error) {
	if raw == "" {
		return json.RawMessage("{}"), nil
	}
	if !isJSONObject(json.RawMessage(raw)) {
		return nil, errBadToolArguments
	}
	return json.RawMessage(raw), nil
}
