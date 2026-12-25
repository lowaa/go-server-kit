package llmclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
)

// DefaultOpenRouterBaseURL is OpenRouter's API -- the only real one, since
// OpenRouter is a single cloud service. NewOpenRouterCompleter takes another
// for a stand-in speaking the same API (an e2e stack can run one, so its
// suite needs neither a key nor a per-call cost).
const DefaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"

// openRouterChatRequest is OpenRouter's (OpenAI-compatible) chat completion
// request body -- only the fields this package actually sets.
type openRouterChatRequest struct {
	Model          string                    `json:"model"`
	Messages       []openRouterChatMessage   `json:"messages"`
	ResponseFormat *openRouterResponseFormat `json:"response_format,omitempty"`
	Provider       *openRouterProviderPrefs  `json:"provider,omitempty"`
	Tools          []openRouterTool          `json:"tools,omitempty"`
}

// openRouterChatMessage is a message in either direction. Content is a
// pointer because an assistant message that only calls tools has none, and
// providers differ on whether an empty string will do in its place.
type openRouterChatMessage struct {
	Role       string               `json:"role"`
	Content    *string              `json:"content"`
	ToolCalls  []openRouterToolCall `json:"tool_calls,omitempty"`
	ToolCallID string               `json:"tool_call_id,omitempty"`
	// Parts, when there are any, are sent as the content instead of
	// Content: a user message with images. A message without them keeps
	// its content a plain string, as every provider takes it.
	Parts []openRouterContentPart `json:"-"`
}

func (m openRouterChatMessage) MarshalJSON() ([]byte, error) {
	type plain openRouterChatMessage
	if len(m.Parts) == 0 {
		return json.Marshal(plain(m))
	}
	// The outer Content hides plain's, being less deeply nested.
	return json.Marshal(struct {
		plain
		Content []openRouterContentPart `json:"content"`
	}{plain(m), m.Parts})
}

// openRouterContentPart is one part of a message's content: text, or an
// image given inline as a data URL.
type openRouterContentPart struct {
	Type     string              `json:"type"`
	Text     string              `json:"text,omitempty"`
	ImageURL *openRouterImageURL `json:"image_url,omitempty"`
}

type openRouterImageURL struct {
	URL string `json:"url"`
}

// openRouterUserMessage is a user message: its text as a plain string, or,
// with images, its text part first and then a part per image, the order
// OpenRouter's docs recommend.
func openRouterUserMessage(text string, images []Image) openRouterChatMessage {
	m := openRouterChatMessage{Role: string(RoleUser), Content: &text}
	if len(images) == 0 {
		return m
	}
	if text != "" {
		m.Parts = append(m.Parts, openRouterContentPart{Type: "text", Text: text})
	}
	for i := range images {
		m.Parts = append(m.Parts, openRouterContentPart{Type: "image_url",
			ImageURL: &openRouterImageURL{URL: images[i].dataURL()}})
	}
	return m
}

type openRouterTool struct {
	Type     string             `json:"type"`
	Function openRouterFunction `json:"function"`
}

type openRouterFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type openRouterToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name string `json:"name"`
		// Arguments is JSON in a string, as OpenAI's API has it.
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// openRouterResponseFormat is OpenAI's (and so OpenRouter's)
// structured-outputs feature, via json_schema rather than the looser
// json_object mode, so a response that doesn't match the schema is rejected
// by the API itself rather than silently returned malformed.
type openRouterResponseFormat struct {
	Type       string               `json:"type"`
	JSONSchema openRouterJSONSchema `json:"json_schema"`
}

type openRouterJSONSchema struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

// openRouterChatResponse is only the fields this package reads. Both the
// success shape (Choices) and the error shape (Error) are checked, since
// OpenRouter returns HTTP 200 with an "error" body for some failure modes
// (e.g. an underlying provider outage).
type openRouterChatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content   string               `json:"content"`
			ToolCalls []openRouterToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
		// Cost is what OpenRouter charged, in US dollars, when it says.
		Cost *float64 `json:"cost"`
	} `json:"usage"`
	Error *openRouterError `json:"error"`
}

// openRouterError is OpenRouter's error object. Its message is not read:
// it can quote the request (see ProviderError).
type openRouterError struct {
	Code json.RawMessage `json:"code"`
}

var errOpenRouterAnswerTooLong = errors.New("llmclient: openrouter's answer is over the size limit")

// httpDoer is the subset of *http.Client this package calls, narrowed so
// tests can substitute a mock instead of needing a live OpenRouter key.
type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// OpenRouterCompleter is the Completer backed by OpenRouter
// (https://openrouter.ai), or anything speaking its API.
type OpenRouterCompleter struct {
	client        httpDoer
	baseURL       string
	apiKey        string
	model         string
	policy        *DataPolicy
	logger        *slog.Logger
	maxImageBytes int
}

var (
	_ Completer = (*OpenRouterCompleter)(nil)
	_ Chatter   = (*OpenRouterCompleter)(nil)
)

// NewOpenRouterCompleter sends every request to model (OpenRouter's catalog
// slug, e.g. "openai/gpt-4o") at baseURL (the part before
// /chat/completions; DefaultOpenRouterBaseURL for OpenRouter itself). A
// trailing slash is dropped, so ".../v1/" and ".../v1" reach the same
// endpoint rather than ".../v1//chat/completions".
func NewOpenRouterCompleter(baseURL, apiKey, model string, opts ...Option) *OpenRouterCompleter {
	return newOpenRouterCompleter(applyOptions(opts).httpClient, strings.TrimRight(baseURL, "/"), apiKey, model, opts...)
}

func newOpenRouterCompleter(client httpDoer, baseURL, apiKey, model string, opts ...Option) *OpenRouterCompleter {
	o := applyOptions(opts)
	return &OpenRouterCompleter{client: client, baseURL: baseURL, apiKey: apiKey, model: model,
		policy: o.dataPolicy, logger: slog.New(o.logHandler), maxImageBytes: o.maxImageBytes}
}

func (c *OpenRouterCompleter) Info() Info {
	return Info{Provider: "openrouter", Model: c.model, DataPolicy: c.policy.String()}
}

// Complete sends in.Images in the user message, after its text.
func (c *OpenRouterCompleter) Complete(ctx context.Context, in *Request) (json.RawMessage, error) {
	if err := checkRequestImages(in, c.maxImageBytes); err != nil {
		return nil, err
	}
	system, err := in.SystemPrompt()
	if err != nil {
		return nil, err
	}
	prefs, err := c.providerPrefs()
	if err != nil {
		return nil, err
	}
	parsed, err := c.send(ctx, &openRouterChatRequest{
		Model: c.model,
		Messages: []openRouterChatMessage{
			{Role: "system", Content: &system},
			openRouterUserMessage(in.User, in.Images),
		},
		ResponseFormat: &openRouterResponseFormat{
			Type: "json_schema",
			JSONSchema: openRouterJSONSchema{
				Name:   in.SchemaName,
				Strict: true,
				Schema: in.Schema,
			},
		},
		Provider: prefs,
	})
	if err != nil {
		return nil, err
	}
	ReportUsage(ctx, &CallUsage{Model: parsed.Model, Usage: Usage{PromptTokens: parsed.Usage.PromptTokens,
		CompletionTokens: parsed.Usage.CompletionTokens, TotalTokens: parsed.Usage.TotalTokens,
		CostMicros: costMicros(parsed.Usage.Cost)}})
	return asJSON(parsed.Choices[0].Message.Content)
}

// Chat is one turn of a conversation. With tools, the request also says
// OpenRouter must route only to a provider that supports "tools" (see
// openRouterProviderPrefs.RequireParameters), or the tools could be
// silently dropped and the model answer without them.
func (c *OpenRouterCompleter) Chat(ctx context.Context, in *ChatRequest) (*ChatResponse, error) {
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
	prefs, err := c.providerPrefs()
	if err != nil {
		return nil, err
	}
	wire := &openRouterChatRequest{Model: c.model, Messages: []openRouterChatMessage{{Role: "system", Content: &system}}}
	for i := range in.Messages {
		wire.Messages = append(wire.Messages, toOpenRouterMessage(&in.Messages[i]))
	}
	for i := range in.Tools {
		t := &in.Tools[i]
		wire.Tools = append(wire.Tools, openRouterTool{Type: "function",
			Function: openRouterFunction{Name: t.Name, Description: t.Description, Parameters: t.Parameters}})
	}
	if len(wire.Tools) > 0 {
		if prefs == nil {
			prefs = &openRouterProviderPrefs{}
		}
		prefs.RequireParameters = true
	}
	wire.Provider = prefs

	parsed, err := c.send(ctx, wire)
	if err != nil {
		return nil, err
	}
	choice := &parsed.Choices[0]
	msg := Message{Role: RoleAssistant, Content: choice.Message.Content}
	for i := range choice.Message.ToolCalls {
		call := &choice.Message.ToolCalls[i]
		args, err := normalizeToolArguments(call.Function.Arguments)
		if err != nil {
			return nil, err
		}
		msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: call.ID, Name: call.Function.Name, Arguments: args})
	}
	if msg.Content == "" && len(msg.ToolCalls) == 0 {
		return nil, errNoAnswer
	}
	return &ChatResponse{
		Message:      msg,
		Model:        parsed.Model,
		FinishReason: choice.FinishReason,
		Usage: Usage{PromptTokens: parsed.Usage.PromptTokens, CompletionTokens: parsed.Usage.CompletionTokens,
			TotalTokens: parsed.Usage.TotalTokens, CostMicros: costMicros(parsed.Usage.Cost)},
	}, nil
}

func toOpenRouterMessage(m *Message) openRouterChatMessage {
	if m.Role == RoleUser {
		return openRouterUserMessage(m.Content, m.Images)
	}
	out := openRouterChatMessage{Role: string(m.Role), ToolCallID: m.ToolCallID}
	if m.Content != "" || len(m.ToolCalls) == 0 {
		out.Content = &m.Content
	}
	for i := range m.ToolCalls {
		call := openRouterToolCall{ID: m.ToolCalls[i].ID, Type: "function"}
		call.Function.Name = m.ToolCalls[i].Name
		call.Function.Arguments = string(m.ToolCalls[i].Arguments)
		out.ToolCalls = append(out.ToolCalls, call)
	}
	return out
}

// providerPrefs is the request's provider preferences: the data policy's,
// nil if none. It is checked here as well as by whoever configured it,
// since the constructor can't fail: a policy OpenRouter would misread must
// never be sent, let alone a request without it.
func (c *OpenRouterCompleter) providerPrefs() (*openRouterProviderPrefs, error) {
	if err := c.policy.Validate(); err != nil {
		return nil, err
	}
	if c.policy == nil {
		return nil, nil
	}
	return c.policy.providerPrefs(), nil
}

// send posts body and returns OpenRouter's answer, which has a first choice.
func (c *OpenRouterCompleter) send(ctx context.Context, body *openRouterChatRequest) (*openRouterChatResponse, error) {
	reqBody, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("llmclient: marshal openrouter request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("llmclient: build openrouter request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("llmclient: openrouter request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// One byte past the cap tells an answer at the cap from one over it.
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil {
		return nil, fmt.Errorf("llmclient: read openrouter response: %w", err)
	}
	if len(respBody) > maxAnswerBytes {
		if resp.StatusCode == http.StatusOK {
			return nil, errOpenRouterAnswerTooLong
		}
		// An error's status is what matters; the cut body then fails to
		// parse and so carries no code.
		respBody = respBody[:maxAnswerBytes]
	}
	var parsed openRouterChatResponse
	parseErr := json.Unmarshal(respBody, &parsed)
	if resp.StatusCode != http.StatusOK {
		// The body is the provider's to shape, JSON or not, so only a code
		// it parses out of is kept.
		e := &ProviderError{Provider: "openrouter", Status: resp.StatusCode}
		if parseErr == nil && parsed.Error != nil {
			e.Code = providerCode(parsed.Error.Code)
		}
		pe := providerFailure(ctx, c.logger, c.model, e, string(respBody))
		// OpenRouter answers 404 when no provider serving the model is left
		// once the policy's filters apply (as for a model it doesn't have:
		// the body that would tell them apart is not read, see
		// ProviderError). Tools narrow the providers too (require_parameters),
		// so it is also the answer when none of the policy's supports them.
		if resp.StatusCode == http.StatusNotFound && c.policy.String() != "none" {
			return nil, &DataPolicyError{Model: c.model, Policy: c.policy.String(), Provider: pe}
		}
		return nil, pe
	}
	if parseErr != nil {
		return nil, fmt.Errorf("llmclient: parse openrouter response: %w", parseErr)
	}
	if parsed.Error != nil {
		e := &ProviderError{Provider: "openrouter", Code: providerCode(parsed.Error.Code)}
		return nil, providerFailure(ctx, c.logger, c.model, e, string(respBody))
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("llmclient: openrouter response had no choices")
	}
	return &parsed, nil
}

// costMicros is a cost in dollars as whole micro-dollars, nil when the
// provider gave none (or gave one no sum of counts could be).
func costMicros(dollars *float64) *int64 {
	if dollars == nil || *dollars < 0 || *dollars > 1e9 {
		return nil
	}
	micros := int64(math.Round(*dollars * 1e6))
	return &micros
}
