package llmclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/ollama/ollama/api"
)

// ollamaGenerator is the subset of *api.Client this package calls, narrowed
// so tests can substitute a mock instead of needing a live Ollama server.
type ollamaGenerator interface {
	Generate(ctx context.Context, req *api.GenerateRequest, fn api.GenerateResponseFunc) error
	Chat(ctx context.Context, req *api.ChatRequest, fn api.ChatResponseFunc) error
}

// OllamaCompleter is the Completer backed by an Ollama server (local or
// remote), via github.com/ollama/ollama/api. Ollama's structured outputs
// (GenerateRequest.Format) take the same JSON Schema OpenRouter does, and
// are more lenient about it, so one schema serves both.
type OllamaCompleter struct {
	client ollamaGenerator
	model  string
	logger *slog.Logger
}

var (
	_ Completer = (*OllamaCompleter)(nil)
	_ Chatter   = (*OllamaCompleter)(nil)
)

// NewOllamaCompleter sends every request to model (e.g. "llama3.2") on the
// Ollama server at host (e.g. "http://localhost:11434").
func NewOllamaCompleter(host, model string, opts ...Option) (*OllamaCompleter, error) {
	base, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("llmclient: parse ollama host %q: %w", host, err)
	}
	if applyOptions(opts).dataPolicy != nil {
		return nil, errors.New("llmclient: a data policy is OpenRouter's provider routing; an Ollama server has no providers to route between")
	}
	return newOllamaCompleter(api.NewClient(base, http.DefaultClient), model, opts...), nil
}

func newOllamaCompleter(client ollamaGenerator, model string, opts ...Option) *OllamaCompleter {
	return &OllamaCompleter{client: client, model: model, logger: slog.New(applyOptions(opts).logHandler)}
}

func (c *OllamaCompleter) Info() Info {
	return Info{Provider: "ollama", Model: c.model}
}

func (c *OllamaCompleter) Complete(ctx context.Context, in *Request) (json.RawMessage, error) {
	system, err := in.SystemPrompt()
	if err != nil {
		return nil, err
	}
	stream := false
	req := &api.GenerateRequest{
		Model:  c.model,
		System: system,
		Prompt: in.User,
		Stream: &stream,
		Format: in.Schema,
	}

	var raw string
	var used Usage
	err = c.client.Generate(ctx, req, func(resp api.GenerateResponse) error {
		raw = resp.Response
		used = Usage{PromptTokens: resp.PromptEvalCount, CompletionTokens: resp.EvalCount,
			TotalTokens: resp.PromptEvalCount + resp.EvalCount}
		return nil
	})
	if err != nil {
		return nil, c.generateError(ctx, err)
	}
	ReportUsage(ctx, &CallUsage{Usage: used})
	return asJSON(raw)
}

// Chat is one turn of a conversation. Ollama's tool parameters are typed,
// so a tool's schema keeps only the keywords api.ToolFunctionParameters
// has (types, descriptions, enums, required, nested properties and items).
func (c *OllamaCompleter) Chat(ctx context.Context, in *ChatRequest) (*ChatResponse, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	system, err := in.ChatSystemPrompt()
	if err != nil {
		return nil, err
	}
	req, err := c.chatRequest(in, system)
	if err != nil {
		return nil, err
	}

	var final api.ChatResponse
	var calls []api.ToolCall
	var content string
	err = c.client.Chat(ctx, req, func(resp api.ChatResponse) error {
		// Not streaming, so one response; accumulate anyway so a server
		// that streams regardless loses nothing.
		content += resp.Message.Content
		calls = append(calls, resp.Message.ToolCalls...)
		if resp.Done {
			final = resp
		}
		return nil
	})
	if err != nil {
		return nil, c.generateError(ctx, err)
	}

	msg := Message{Role: RoleAssistant, Content: content}
	for i := range calls {
		args, err := json.Marshal(calls[i].Function.Arguments)
		if err != nil {
			return nil, errBadToolArguments
		}
		id := calls[i].ID
		if id == "" {
			// Ollama doesn't always give calls an id; a result needs one to
			// say which call it answers. Random, so ids stay unique over
			// the conversation's later turns (and across restarts).
			id = newCallID()
		}
		msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: id, Name: calls[i].Function.Name, Arguments: args})
	}
	if msg.Content == "" && len(msg.ToolCalls) == 0 {
		return nil, errNoAnswer
	}
	return &ChatResponse{
		Message:      msg,
		Model:        final.Model,
		FinishReason: final.DoneReason,
		Usage: Usage{PromptTokens: final.PromptEvalCount, CompletionTokens: final.EvalCount,
			TotalTokens: final.PromptEvalCount + final.EvalCount},
	}, nil
}

// chatRequest is in as Ollama's request, with system as its first message.
func (c *OllamaCompleter) chatRequest(in *ChatRequest, system string) (*api.ChatRequest, error) {
	stream := false
	req := &api.ChatRequest{
		Model:    c.model,
		Messages: []api.Message{{Role: "system", Content: system}},
		Stream:   &stream,
	}
	// Ollama names the tool a result is from, not the call.
	toolNames := map[string]string{}
	for i := range in.Messages {
		out, err := toOllamaMessage(&in.Messages[i], toolNames)
		if err != nil {
			return nil, err
		}
		req.Messages = append(req.Messages, out)
	}
	for i := range in.Tools {
		t := &in.Tools[i]
		fn := api.ToolFunction{Name: t.Name, Description: t.Description}
		if err := json.Unmarshal(t.Parameters, &fn.Parameters); err != nil {
			return nil, fmt.Errorf("llmclient: tool %q: parameters are not a schema ollama reads: %w", t.Name, err)
		}
		req.Tools = append(req.Tools, api.Tool{Type: "function", Function: fn})
	}
	return req, nil
}

// toOllamaMessage is m as Ollama's message. toolNames maps the call ids seen
// so far to their tools' names; m's calls are added to it.
func toOllamaMessage(m *Message, toolNames map[string]string) (api.Message, error) {
	out := api.Message{Role: string(m.Role), Content: m.Content}
	for j := range m.ToolCalls {
		call := &m.ToolCalls[j]
		toolNames[call.ID] = call.Name
		args := api.NewToolCallFunctionArguments()
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return api.Message{}, errBadToolArguments
		}
		out.ToolCalls = append(out.ToolCalls, api.ToolCall{ID: call.ID,
			Function: api.ToolCallFunction{Index: j, Name: call.Name, Arguments: args}})
	}
	if m.Role == RoleTool {
		out.ToolCallID = m.ToolCallID
		out.ToolName = toolNames[m.ToolCallID]
	}
	return out, nil
}

// generateError is err from Generate, as an error that holds none of the
// Ollama server's text. The api client hands back the server's message
// either in a StatusError or, for a line it can't parse or an error in a
// successful response, as a bare errors.New of it; only failures to reach
// the server at all (url.Error, the context's own) are known to hold none,
// so they alone are wrapped as they are.
func (c *OllamaCompleter) generateError(ctx context.Context, err error) error {
	var urlErr *url.Error
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &urlErr) {
		return fmt.Errorf("llmclient: ollama generate: %w", err)
	}
	e := &ProviderError{Provider: "ollama"}
	var statusErr api.StatusError
	var authErr api.AuthorizationError
	switch {
	case errors.As(err, &statusErr):
		e.Status = statusErr.StatusCode
	case errors.As(err, &authErr):
		e.Status = authErr.StatusCode
	}
	return providerFailure(ctx, c.logger, c.model, e, err.Error())
}

func newCallID() string {
	var b [8]byte
	// crypto/rand does not fail on supported platforms.
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return "ollama_call_" + hex.EncodeToString(b[:])
}
