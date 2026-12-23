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
)

// ollamaGenerator is what OllamaCompleter needs of *ollamaClient, narrowed
// so tests can substitute a mock instead of needing a live Ollama server.
type ollamaGenerator interface {
	Generate(ctx context.Context, req *ollamaGenerateRequest, fn func(*ollamaGenerateResponse) error) error
	Chat(ctx context.Context, req *ollamaChatRequest, fn func(*ollamaChatResponse) error) error
}

// OllamaCompleter is the Completer backed by a self-hosted Ollama server,
// over its HTTP API. Ollama's structured outputs (the request's format)
// take the same JSON Schema OpenRouter does, and are more lenient about
// it, so one schema serves both.
type OllamaCompleter struct {
	client        ollamaGenerator
	model         string
	logger        *slog.Logger
	maxImageBytes int
	// think is every request's think field; nil leaves it out.
	think *bool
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
	return newOllamaCompleter(newOllamaClient(base, http.DefaultClient), model, opts...), nil
}

func newOllamaCompleter(client ollamaGenerator, model string, opts ...Option) *OllamaCompleter {
	o := applyOptions(opts)
	c := &OllamaCompleter{client: client, model: model, logger: slog.New(o.logHandler), maxImageBytes: o.maxImageBytes}
	if o.noThinking {
		think := false
		c.think = &think
	}
	return c
}

func (c *OllamaCompleter) Info() Info {
	return Info{Provider: "ollama", Model: c.model}
}

// Complete sends in.Images as the request's images, which Ollama shows the
// model with the prompt.
func (c *OllamaCompleter) Complete(ctx context.Context, in *Request) (json.RawMessage, error) {
	if err := checkRequestImages(in, c.maxImageBytes); err != nil {
		return nil, err
	}
	system, err := in.SystemPrompt()
	if err != nil {
		return nil, err
	}
	stream := false
	req := &ollamaGenerateRequest{
		Model:  c.model,
		System: system,
		Prompt: in.User,
		Stream: &stream,
		Format: in.Schema,
		Images: ollamaImages(in.Images),
		Think:  c.think,
	}

	var raw string
	var used Usage
	err = c.client.Generate(ctx, req, func(resp *ollamaGenerateResponse) error {
		// Not streaming, so one response; accumulate anyway, as Chat does,
		// so a server that streams regardless loses nothing. The last
		// response is the done one, with the counts.
		raw += resp.Response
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
// so a tool's schema keeps only the keywords ollamaToolParameters has
// (types, descriptions, enums, anyOf, required, nested properties and
// items).
func (c *OllamaCompleter) Chat(ctx context.Context, in *ChatRequest) (*ChatResponse, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	if err := checkChatImageSizes(in.Messages, c.maxImageBytes); err != nil {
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

	var final ollamaChatResponse
	var calls []ollamaToolCall
	var content string
	err = c.client.Chat(ctx, req, func(resp *ollamaChatResponse) error {
		// Not streaming, so one response; accumulate anyway so a server
		// that streams regardless loses nothing.
		content += resp.Message.Content
		calls = append(calls, resp.Message.ToolCalls...)
		if resp.Done {
			final = *resp
		}
		return nil
	})
	if err != nil {
		return nil, c.generateError(ctx, err)
	}

	msg := Message{Role: RoleAssistant, Content: content}
	for i := range calls {
		if calls[i].Function.Arguments.null {
			return nil, errBadToolArguments
		}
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
func (c *OllamaCompleter) chatRequest(in *ChatRequest, system string) (*ollamaChatRequest, error) {
	stream := false
	req := &ollamaChatRequest{
		Model:    c.model,
		Messages: []ollamaMessage{{Role: "system", Content: system}},
		Stream:   &stream,
		Think:    c.think,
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
		fn := ollamaToolFunction{Name: t.Name, Description: t.Description}
		if err := json.Unmarshal(t.Parameters, &fn.Parameters); err != nil {
			return nil, fmt.Errorf("llmclient: tool %q: parameters are not a schema ollama reads: %w", t.Name, err)
		}
		req.Tools = append(req.Tools, ollamaTool{Type: "function", Function: fn})
	}
	return req, nil
}

// toOllamaMessage is m as Ollama's message. toolNames maps the call ids seen
// so far to their tools' names; m's calls are added to it.
func toOllamaMessage(m *Message, toolNames map[string]string) (ollamaMessage, error) {
	out := ollamaMessage{Role: string(m.Role), Content: m.Content, Images: ollamaImages(m.Images)}
	for j := range m.ToolCalls {
		call := &m.ToolCalls[j]
		toolNames[call.ID] = call.Name
		var args orderedObject[any]
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return ollamaMessage{}, errBadToolArguments
		}
		out.ToolCalls = append(out.ToolCalls, ollamaToolCall{ID: call.ID,
			Function: ollamaToolCallFunction{Index: j, Name: call.Name, Arguments: args}})
	}
	if m.Role == RoleTool {
		out.ToolCallID = m.ToolCallID
		out.ToolName = toolNames[m.ToolCallID]
	}
	return out, nil
}

// ollamaImages is images as Ollama takes them: the bytes alone, which
// encoding/json sends as base64. Ollama reads the format from the data.
func ollamaImages(images []Image) [][]byte {
	var out [][]byte
	for i := range images {
		out = append(out, images[i].Data)
	}
	return out
}

// generateError is err from Generate or Chat, as an error that holds none
// of the Ollama server's text. The server's message comes back in an
// ollamaStatusError, or an ollamaStreamError for an error in a successful
// response; a response that fails to parse can quote it too. Only failures
// to reach the server at all (url.Error, the context's own) are known to
// hold none, so they alone are wrapped as they are.
func (c *OllamaCompleter) generateError(ctx context.Context, err error) error {
	var urlErr *url.Error
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &urlErr) {
		return fmt.Errorf("llmclient: ollama generate: %w", err)
	}
	e := &ProviderError{Provider: "ollama"}
	var statusErr *ollamaStatusError
	if errors.As(err, &statusErr) {
		e.Status = statusErr.StatusCode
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
