package deidentifying

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/deidentify"
	"github.com/lowaa/go-server-kit/llmclient"
)

// fakeChatter records what it is sent and answers with answer(req).
type fakeChatter struct {
	mu     sync.Mutex
	sent   []*llmclient.ChatRequest
	answer func(req *llmclient.ChatRequest) (*llmclient.ChatResponse, error)
}

func (f *fakeChatter) Chat(_ context.Context, req *llmclient.ChatRequest) (*llmclient.ChatResponse, error) {
	f.mu.Lock()
	f.sent = append(f.sent, req)
	f.mu.Unlock()
	if f.answer == nil {
		return &llmclient.ChatResponse{Message: llmclient.Message{Role: llmclient.RoleAssistant, Content: "ok"}}, nil
	}
	return f.answer(req)
}

func (f *fakeChatter) Info() llmclient.Info {
	return llmclient.Info{Provider: "fake", Model: "fake-model"}
}

func (f *fakeChatter) last() *llmclient.ChatRequest { return f.sent[len(f.sent)-1] }

func reply(text string, calls ...llmclient.ToolCall) func(*llmclient.ChatRequest) (*llmclient.ChatResponse, error) {
	return func(*llmclient.ChatRequest) (*llmclient.ChatResponse, error) {
		return &llmclient.ChatResponse{Message: llmclient.Message{Role: llmclient.RoleAssistant, Content: text, ToolCalls: calls}}, nil
	}
}

func newChatT(t *testing.T, inner llmclient.Chatter, opts ...Option) *Chatter {
	t.Helper()
	c, err := NewChat(inner, opts...)
	require.NoError(t, err)
	return c
}

func lookupTool() llmclient.Tool {
	return llmclient.Tool{
		Name:        "find_event",
		Description: "Find an event by who it involved",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"who":{"type":"string"},"kind":{"type":"string","enum":["` + relative + `","other"]}},"required":["who","kind"],"additionalProperties":false}`),
	}
}

// everythingChat is every text of a request a model would see.
func everythingChat(t *testing.T, req *llmclient.ChatRequest) string {
	t.Helper()
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	return string(raw)
}

func call(id, args string) llmclient.ToolCall {
	return llmclient.ToolCall{ID: id, Name: "find_event", Arguments: json.RawMessage(args)}
}

func TestChat_StripsEveryPartOfTheConversation(t *testing.T) {
	inner := &fakeChatter{}
	c := newChatT(t, inner)
	ctx := withPerson(context.Background())

	_, err := c.Chat(ctx, &llmclient.ChatRequest{
		System:     "You help with {{topic}}. Never invent details.",
		SystemData: map[string]string{"topic": firstName + "'s travel plans"},
		Messages: []llmclient.Message{
			{Role: llmclient.RoleUser, Content: "I am " + firstName + ", call " + phone},
			{Role: llmclient.RoleAssistant, Content: "Hello " + firstName, ToolCalls: []llmclient.ToolCall{call("c1", `{"who":"`+relative+`","kind":"other"}`)}},
			{Role: llmclient.RoleTool, ToolCallID: "c1", Content: `{"emails":["` + email + `"],"count":3}`},
		},
		Tools: []llmclient.Tool{lookupTool()},
	})
	require.NoError(t, err)

	sent := inner.last()
	for _, id := range []string{firstName, phone, email} {
		assert.NotContains(t, everythingChat(t, sent), id)
	}
	assert.Equal(t, "You help with {{topic}}. Never invent details.", sent.System)
	assert.Equal(t, "Find an event by who it involved", sent.Tools[0].Description)
	assert.Contains(t, sent.Messages[0].Content, "[PERSON_1]")
	assert.Contains(t, sent.Messages[0].Content, "[PHONE_1]")
	assert.Contains(t, sent.Messages[1].Content, "[PERSON_1]")
	// A tool result that is JSON stays JSON.
	assert.JSONEq(t, `{"emails":["[EMAIL_1]"],"count":3}`, sent.Messages[2].Content)
}

func TestChat_StripsKnownValuesInToolSchemasAndArguments(t *testing.T) {
	inner := &fakeChatter{}
	c := newChatT(t, inner)
	ctx := WithKnownValues(context.Background(), deidentify.KnownValue{Type: deidentify.Person, Value: relative})

	tool := lookupTool()
	_, err := c.Chat(ctx, &llmclient.ChatRequest{
		Messages: []llmclient.Message{
			{Role: llmclient.RoleUser, Content: "events with " + relative},
			{Role: llmclient.RoleAssistant, ToolCalls: []llmclient.ToolCall{call("c1", `{"who":"`+relative+`","kind":"other"}`)}},
			{Role: llmclient.RoleTool, ToolCallID: "c1", Content: "none"},
		},
		Tools: []llmclient.Tool{tool},
	})
	require.NoError(t, err)

	sent := inner.last()
	assert.NotContains(t, everythingChat(t, sent), relative)
	assert.JSONEq(t, `{"who":"[PERSON_1]","kind":"other"}`, string(sent.Messages[1].ToolCalls[0].Arguments))
	assert.Contains(t, string(sent.Tools[0].Parameters), `"enum":["[PERSON_1]","other"]`)
	// The caller's own request is not touched.
	assert.Contains(t, string(tool.Parameters), relative)
}

func TestChat_RestoresTextAndToolCallArguments(t *testing.T) {
	inner := &fakeChatter{answer: reply("[PERSON_1] can be reached on [PHONE_1].",
		call("c9", `{"who":"[PERSON_1]","kind":"other"}`))}
	c := newChatT(t, inner)

	resp, err := c.Chat(withPerson(context.Background()), &llmclient.ChatRequest{
		Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: firstName + " " + phone}},
		Tools:    []llmclient.Tool{lookupTool()},
	})
	require.NoError(t, err)
	assert.Equal(t, firstName+" can be reached on "+phone+".", resp.Message.Content)
	assert.JSONEq(t, `{"who":"`+firstName+`","kind":"other"}`, string(resp.Message.ToolCalls[0].Arguments))
	assert.Equal(t, "c9", resp.Message.ToolCalls[0].ID)
	assert.Empty(t, resp.Unrestored)
}

func TestChat_KeepsTheResponsesMetadata(t *testing.T) {
	inner := &fakeChatter{answer: func(*llmclient.ChatRequest) (*llmclient.ChatResponse, error) {
		return &llmclient.ChatResponse{
			Message:      llmclient.Message{Role: llmclient.RoleAssistant, Content: "hi"},
			Model:        "provider/model-1",
			FinishReason: "stop",
			Usage:        llmclient.Usage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7},
		}, nil
	}}
	resp, err := newChatT(t, inner).Chat(context.Background(), &llmclient.ChatRequest{
		Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: "hi"}}})
	require.NoError(t, err)
	assert.Equal(t, "provider/model-1", resp.Model)
	assert.Equal(t, "stop", resp.FinishReason)
	assert.Equal(t, llmclient.Usage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7}, resp.Usage)
}

func TestChat_UnrestorableTokensAreReportedNotFatal(t *testing.T) {
	inner := &fakeChatter{answer: reply("Ask [PERSON_7] or [PERSON_1].",
		call("c9", `{"who":"[PERSON_1]","kind":"[phone_1]"}`))}
	c := newChatT(t, inner)

	resp, err := c.Chat(withPerson(context.Background()), &llmclient.ChatRequest{
		Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: firstName + " " + phone}},
		Tools:    []llmclient.Tool{lookupTool()},
	})
	require.NoError(t, err)
	// The text with a token that can't be restored is left whole.
	assert.Equal(t, "Ask [PERSON_7] or [PERSON_1].", resp.Message.Content)
	// The arguments are restored but for the value that is wrong.
	assert.JSONEq(t, `{"who":"`+firstName+`","kind":"[phone_1]"}`, string(resp.Message.ToolCalls[0].Arguments))
	assert.Equal(t, []string{"/content", "/tool_calls/0/arguments/kind"}, resp.Unrestored)
	assert.NotContains(t, strings.Join(resp.Unrestored, " "), firstName)
}

func TestChat_OneTokenPerValueAcrossTurns(t *testing.T) {
	inner := &fakeChatter{answer: reply("noted [PHONE_1] [PHONE_2]")}
	c := newChatT(t, inner)
	conv := NewConversation()
	ctx := WithConversation(withPerson(context.Background()), conv)

	history := []llmclient.Message{{Role: llmclient.RoleUser, Content: "mine is " + phone}}
	resp, err := c.Chat(ctx, &llmclient.ChatRequest{Messages: history})
	require.NoError(t, err)
	assert.Equal(t, "mine is [PHONE_1]", inner.last().Messages[0].Content)

	// The next turn: the history as the caller holds it, restored.
	history = append(history, resp.Message, llmclient.Message{Role: llmclient.RoleUser, Content: "and 0491 570 156, not " + phone})
	resp, err = c.Chat(ctx, &llmclient.ChatRequest{Messages: history})
	require.NoError(t, err)
	sent := inner.last().Messages
	assert.Equal(t, "mine is [PHONE_1]", sent[0].Content)
	assert.Equal(t, "and [PHONE_2], not [PHONE_1]", sent[2].Content)
	assert.Equal(t, "noted "+phone+" 0491 570 156", resp.Message.Content)
}

func TestChat_ResumedConversationKeepsItsTokens(t *testing.T) {
	inner := &fakeChatter{answer: reply("noted [PHONE_1] [PHONE_2]")}
	c := newChatT(t, inner)
	ctx := withPerson(context.Background())

	first := NewConversation()
	_, err := c.Chat(WithConversation(ctx, first), &llmclient.ChatRequest{
		Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: "mine is " + phone}}})
	require.NoError(t, err)
	state, err := first.State()
	require.NoError(t, err)

	// A later request: the history has gained a turn that introduced a
	// value first, then the user's new message. A fresh session would number
	// the values in order of appearance; the resumed one keeps what it issued.
	resumed := RestoreConversation(state)
	resp, err := c.Chat(WithConversation(ctx, resumed), &llmclient.ChatRequest{
		Messages: []llmclient.Message{
			{Role: llmclient.RoleUser, Content: "new number 0491 570 156 first, then " + phone},
		}})
	require.NoError(t, err)
	assert.Equal(t, "new number [PHONE_2] first, then [PHONE_1]", inner.last().Messages[0].Content)
	assert.Equal(t, "noted "+phone+" 0491 570 156", resp.Message.Content)

	// And the same without the state, which numbers by appearance.
	_, err = c.Chat(ctx, &llmclient.ChatRequest{
		Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: "new number 0491 570 156 first, then " + phone}}})
	require.NoError(t, err)
	assert.Equal(t, "new number [PHONE_1] first, then [PHONE_2]", inner.last().Messages[0].Content)
}

func TestChat_ResumedConversationRefusesBadState(t *testing.T) {
	inner := &fakeChatter{}
	c := newChatT(t, inner)
	_, err := c.Chat(WithConversation(context.Background(), RestoreConversation([]byte(`SECRET`))),
		&llmclient.ChatRequest{Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: "hi"}}})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET")
	assert.Empty(t, inner.sent)
}

func TestChat_FailsClosedWhenStrippingFails(t *testing.T) {
	inner := &fakeChatter{}
	c := newChatT(t, inner, WithDetectors(failingDetector{}))
	_, err := c.Chat(context.Background(), &llmclient.ChatRequest{
		Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: "hi"}}})
	require.Error(t, err)
	assert.Empty(t, inner.sent)
}

func TestChat_InfoAndOptOut(t *testing.T) {
	inner := &fakeChatter{answer: reply("[PERSON_1]")}
	on := newChatT(t, inner)
	assert.True(t, on.Info().Deidentified)
	assert.NotEmpty(t, on.Info().Redactor)
	assert.Equal(t, "fake", on.Info().Provider)

	off := newChatT(t, inner, WithoutDeidentification())
	assert.False(t, off.Info().Deidentified)
	assert.Empty(t, off.Info().Redactor)
	resp, err := off.Chat(withPerson(context.Background()), &llmclient.ChatRequest{
		Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: firstName}}})
	require.NoError(t, err)
	assert.Equal(t, firstName, inner.last().Messages[0].Content)
	assert.Equal(t, "[PERSON_1]", resp.Message.Content)
}

func TestChat_PassesTheInnerErrorThrough(t *testing.T) {
	inner := &fakeChatter{answer: func(*llmclient.ChatRequest) (*llmclient.ChatResponse, error) {
		return nil, &llmclient.ProviderError{Provider: "fake", Status: 500}
	}}
	_, err := newChatT(t, inner).Chat(context.Background(), &llmclient.ChatRequest{
		Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: "hi"}}})
	var pe *llmclient.ProviderError
	assert.True(t, errors.As(err, &pe))
}

func TestChat_RejectsAnInvalidRequestBeforeStripping(t *testing.T) {
	inner := &fakeChatter{}
	_, err := newChatT(t, inner).Chat(context.Background(), &llmclient.ChatRequest{})
	require.Error(t, err)
	assert.Empty(t, inner.sent)
}

func TestChat_ABatchDetectorIsAskedOncePerTurn(t *testing.T) {
	d := &batchDetector{fixedDetector: fixedDetector{word: "Zorblax"}}
	c := newChatT(t, &fakeChatter{}, WithDetectors(d))
	_, err := c.Chat(context.Background(), &llmclient.ChatRequest{
		SystemData: map[string]string{"ctx": "with Zorblax"},
		Messages: []llmclient.Message{
			{Role: llmclient.RoleUser, Content: "Zorblax said stop"},
			{Role: llmclient.RoleAssistant, ToolCalls: []llmclient.ToolCall{call("c1", `{"who":"Zorblax","kind":"x"}`)}},
			{Role: llmclient.RoleTool, ToolCallID: "c1", Content: "found Zorblax"},
		},
		Tools: []llmclient.Tool{{Name: "t", Parameters: json.RawMessage(`{"type":"object","properties":{"k":{"enum":["Zorblax"]}}}`)}},
	})
	require.NoError(t, err)
	require.Len(t, d.batches, 1)
	assert.Equal(t, []string{"with Zorblax", "Zorblax said stop", "", "Zorblax", "x", "found Zorblax", "Zorblax"}, d.batches[0])
}

func TestChat_ANilConversationIsNone(t *testing.T) {
	inner := &fakeChatter{}
	_, err := newChatT(t, inner).Chat(WithConversation(context.Background(), nil),
		&llmclient.ChatRequest{Messages: []llmclient.Message{{Role: llmclient.RoleUser, Content: "mine is " + phone}}})
	require.NoError(t, err)
	assert.Equal(t, "mine is [PHONE_1]", inner.last().Messages[0].Content)
}
