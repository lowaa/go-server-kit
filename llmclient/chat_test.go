package llmclient

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const weatherParams = `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`

func chatRequest() *ChatRequest {
	return &ChatRequest{
		System: "be helpful",
		Messages: []Message{
			{Role: RoleUser, Content: "weather in Perth?"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_1", Name: "get_weather", Arguments: json.RawMessage(`{"city":"Perth"}`)}}},
			{Role: RoleTool, ToolCallID: "call_1", Content: `{"temp":21}`},
		},
		Tools: []Tool{{Name: "get_weather", Description: "Weather for a city", Parameters: json.RawMessage(weatherParams)}},
	}
}

// chatServer stands in for OpenRouter: it keeps each request body and
// answers with status and body.
func chatServer(t *testing.T, status int, body string) (*httptest.Server, *[]map[string]json.RawMessage) {
	t.Helper()
	var got []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &req))
		got = append(got, req)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

const toolCallBody = `{"model":"openai/gpt-6-luna-2026","choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,
"tool_calls":[{"id":"call_2","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Sydney\"}"}}]}}],
"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`

func TestOpenRouterCompleter_Chat(t *testing.T) {
	t.Run("sends the conversation and the tool definitions", func(t *testing.T) {
		srv, got := chatServer(t, http.StatusOK, toolCallBody)
		_, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		require.NoError(t, err)

		req := (*got)[0]
		assert.JSONEq(t, `[
			{"role":"system","content":"be helpful"},
			{"role":"user","content":"weather in Perth?"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Perth\"}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"{\"temp\":21}"}
		]`, string(req["messages"]))
		assert.JSONEq(t, `[{"type":"function","function":{"name":"get_weather","description":"Weather for a city","parameters":`+weatherParams+`}}]`,
			string(req["tools"]))
		assert.NotContains(t, req, "response_format")
	})

	t.Run("parses a tool call, the usage and the model the provider reports", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusOK, toolCallBody)
		resp, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		require.NoError(t, err)

		assert.Equal(t, RoleAssistant, resp.Message.Role)
		assert.Empty(t, resp.Message.Content)
		require.Len(t, resp.Message.ToolCalls, 1)
		assert.Equal(t, "call_2", resp.Message.ToolCalls[0].ID)
		assert.Equal(t, "get_weather", resp.Message.ToolCalls[0].Name)
		assert.JSONEq(t, `{"city":"Sydney"}`, string(resp.Message.ToolCalls[0].Arguments))
		assert.Equal(t, "openai/gpt-6-luna-2026", resp.Model)
		assert.Equal(t, "tool_calls", resp.FinishReason)
		assert.Equal(t, Usage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18}, resp.Usage)
	})

	t.Run("reports the cost OpenRouter charged, in micro-dollars", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusOK, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5,"cost":0.0012345}}`)
		resp, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		require.NotNil(t, resp.Usage.CostMicros)
		assert.EqualValues(t, 1235, *resp.Usage.CostMicros)
	})

	t.Run("has no cost when OpenRouter gives none or a nonsense one", func(t *testing.T) {
		for _, usage := range []string{`{"total_tokens":5}`, `{"cost":-1}`, `{"cost":1e12}`} {
			srv, _ := chatServer(t, http.StatusOK, `{"choices":[{"message":{"content":"ok"}}],"usage":`+usage+`}`)
			resp, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
			require.NoError(t, err)
			assert.Nil(t, resp.Usage.CostMicros, usage)
		}
	})

	t.Run("parses a text answer", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusOK, `{"choices":[{"finish_reason":"stop","message":{"content":"It is 21."}}]}`)
		resp, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		assert.Equal(t, "It is 21.", resp.Message.Content)
		assert.Empty(t, resp.Message.ToolCalls)
		assert.Empty(t, resp.Model)
	})

	t.Run("keeps text and tool calls together", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusOK, `{"choices":[{"message":{"content":"Checking.","tool_calls":[{"id":"c","function":{"name":"now","arguments":"{}"}}]}}]}`)
		resp, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		assert.Equal(t, "Checking.", resp.Message.Content)
		require.Len(t, resp.Message.ToolCalls, 1)
	})

	t.Run("a tool call with no arguments has an empty object", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusOK, `{"choices":[{"message":{"tool_calls":[{"id":"c","function":{"name":"now","arguments":""}}]}}]}`)
		resp, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		assert.JSONEq(t, `{}`, string(resp.Message.ToolCalls[0].Arguments))
	})

	t.Run("fills the system prompt's slots", func(t *testing.T) {
		srv, got := chatServer(t, http.StatusOK, toolCallBody)
		req := chatRequest()
		req.System, req.SystemData = "cats: {{cats}}", map[string]string{"cats": `["a"]`}
		_, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), req)
		require.NoError(t, err)
		assert.Contains(t, string((*got)[0]["messages"]), `"content":"cats: [\"a\"]"`)
	})

	t.Run("requires providers that support tools, only when it sends tools", func(t *testing.T) {
		srv, got := chatServer(t, http.StatusOK, toolCallBody)
		c := NewOpenRouterCompleter(srv.URL, "k", "openai/m")
		_, err := c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		assert.JSONEq(t, `{"require_parameters":true}`, string((*got)[0]["provider"]))

		noTools := chatRequest()
		noTools.Tools = nil
		_, err = c.Chat(context.Background(), noTools)
		require.NoError(t, err)
		assert.NotContains(t, (*got)[1], "provider")
		assert.NotContains(t, (*got)[1], "tools")
	})

	t.Run("sends the data policy with the tools", func(t *testing.T) {
		srv, got := chatServer(t, http.StatusOK, toolCallBody)
		c := NewOpenRouterCompleter(srv.URL, "k", "openai/m", WithDataPolicy(StrictDataPolicy("azure")))
		_, err := c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		assert.JSONEq(t, `{"zdr":true,"data_collection":"deny","only":["azure"],"require_parameters":true}`, string((*got)[0]["provider"]))
	})

	t.Run("an invalid data policy sends nothing", func(t *testing.T) {
		srv, got := chatServer(t, http.StatusOK, toolCallBody)
		c := NewOpenRouterCompleter(srv.URL, "k", "openai/m", WithDataPolicy(&DataPolicy{Providers: []string{"Not A Slug"}}))
		_, err := c.Chat(context.Background(), chatRequest())
		require.Error(t, err)
		assert.Empty(t, *got)
	})

	t.Run("no provider under the policy is a DataPolicyError", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusNotFound, `{"error":{"code":404,"message":"No endpoints found that support tool use"}}`)
		c := NewOpenRouterCompleter(srv.URL, "k", "openai/m", WithDataPolicy(StrictDataPolicy("azure")))
		_, err := c.Chat(context.Background(), chatRequest())
		assert.ErrorIs(t, err, ErrNoProviderForDataPolicy)
	})

	t.Run("a 404 without a policy is a ProviderError", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusNotFound, `{"error":{"code":404}}`)
		_, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		var pe *ProviderError
		require.ErrorAs(t, err, &pe)
		assert.Equal(t, 404, pe.Status)
		assert.NotErrorIs(t, err, ErrNoProviderForDataPolicy)
	})

	t.Run("maps errors without echoing the provider's message, which goes to the log", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusBadRequest, `{"error":{"code":"bad_request","message":"SECRET weather in Perth"}}`)
		var logged strings.Builder
		c := NewOpenRouterCompleter(srv.URL, "k", "openai/m", WithLogHandler(slog.NewTextHandler(&logged, nil)))
		_, err := c.Chat(context.Background(), chatRequest())
		var pe *ProviderError
		require.ErrorAs(t, err, &pe)
		assert.Equal(t, ProviderError{Provider: "openrouter", Status: 400, Code: "bad_request"}, *pe)
		assert.NotContains(t, err.Error(), "SECRET")
		assert.Contains(t, logged.String(), "SECRET")
	})

	t.Run("an error in a 200 response is a ProviderError", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusOK, `{"error":{"code":502,"message":"SECRET"}}`)
		_, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		var pe *ProviderError
		require.ErrorAs(t, err, &pe)
		assert.Equal(t, "502", pe.Code)
		assert.NotContains(t, err.Error(), "SECRET")
	})

	t.Run("rejects an answer with neither text nor tool calls", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusOK, `{"choices":[{"message":{"content":null}}]}`)
		_, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		assert.ErrorIs(t, err, errNoAnswer)
	})

	t.Run("rejects tool arguments that are not a JSON object without echoing them", func(t *testing.T) {
		srv, _ := chatServer(t, http.StatusOK, `{"choices":[{"message":{"tool_calls":[{"id":"c","function":{"name":"f","arguments":"SECRET not json"}}]}}]}`)
		_, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), chatRequest())
		assert.ErrorIs(t, err, errBadToolArguments)
		assert.NotContains(t, err.Error(), "SECRET")
	})

	t.Run("sends nothing for an invalid request", func(t *testing.T) {
		srv, got := chatServer(t, http.StatusOK, toolCallBody)
		_, err := NewOpenRouterCompleter(srv.URL, "k", "openai/m").Chat(context.Background(), &ChatRequest{})
		require.Error(t, err)
		assert.Empty(t, *got)
	})
}

func TestChatRequest_Validate(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*ChatRequest)
		want   string
	}{
		"no messages":           {func(r *ChatRequest) { r.Messages = nil }, "no messages"},
		"unknown role":          {func(r *ChatRequest) { r.Messages[0].Role = "system" }, "unknown role"},
		"tool result unmatched": {func(r *ChatRequest) { r.Messages[2].ToolCallID = "nope" }, "answers no outstanding tool call"},
		"empty assistant":       {func(r *ChatRequest) { r.Messages[1].ToolCalls = nil }, "needs text or tool calls"},
		"call without id":       {func(r *ChatRequest) { r.Messages[1].ToolCalls[0].ID = "" }, "needs an id"},
		"call args not object":  {func(r *ChatRequest) { r.Messages[1].ToolCalls[0].Arguments = json.RawMessage(`[1]`) }, "not a JSON object"},
		"call args null":        {func(r *ChatRequest) { r.Messages[1].ToolCalls[0].Arguments = json.RawMessage(`null`) }, "not a JSON object"},
		"bad tool name":         {func(r *ChatRequest) { r.Tools[0].Name = "get weather" }, "name must be"},
		// Tools are checked before messages, so a request wrong in both is
		// reported by its tools.
		"bad tool and bad message": {func(r *ChatRequest) {
			r.Tools[0].Name = "get weather"
			r.Messages[0].Role = "system"
		}, "name must be"},
		"duplicate tool":        {func(r *ChatRequest) { r.Tools = append(r.Tools, r.Tools[0]) }, "defined twice"},
		"parameters not object": {func(r *ChatRequest) { r.Tools[0].Parameters = json.RawMessage(`"x"`) }, "JSON Schema object"},
		"result answered twice": {func(r *ChatRequest) { r.Messages = append(r.Messages, r.Messages[2]) }, "answers no outstanding tool call"},
		"call left unanswered":  {func(r *ChatRequest) { r.Messages = r.Messages[:2] }, "not all answered"},
		"message between call and result": {func(r *ChatRequest) {
			r.Messages = []Message{r.Messages[0], r.Messages[1], r.Messages[0], r.Messages[2]}
		}, "not all answered"},
		"user with tool calls":       {func(r *ChatRequest) { r.Messages[0].ToolCalls = r.Messages[1].ToolCalls }, "user message has no tool calls"},
		"user answering a call":      {func(r *ChatRequest) { r.Messages[0].ToolCallID = "call_1" }, "user message has no tool calls"},
		"assistant answering a call": {func(r *ChatRequest) { r.Messages[1].ToolCallID = "call_1" }, "only a tool message answers"},
		"call with a bad name":       {func(r *ChatRequest) { r.Messages[1].ToolCalls[0].Name = "get weather" }, "valid tool name"},
		"call id used twice": {func(r *ChatRequest) {
			r.Messages = append(r.Messages, r.Messages[1], r.Messages[2])
		}, "tool call id used twice"},
		"tool result with tool calls": {func(r *ChatRequest) { r.Messages[2].ToolCalls = r.Messages[1].ToolCalls }, "a tool message has no tool calls"},
	} {
		t.Run(name, func(t *testing.T) {
			req := chatRequest()
			tc.mutate(req)
			assert.ErrorContains(t, req.Validate(), tc.want)
		})
	}
	assert.NoError(t, chatRequest().Validate())
}

func TestToOpenRouterMessage_ContentIsLeftOutOnlyForBareToolCalls(t *testing.T) {
	calls := []ToolCall{{ID: "call_1", Name: "get_weather", Arguments: json.RawMessage(`{}`)}}
	content := func(m *Message) *string { return toOpenRouterMessage(m).Content }

	assert.Equal(t, "looking", *content(&Message{Role: RoleAssistant, Content: "looking", ToolCalls: calls}))
	assert.Equal(t, "", *content(&Message{Role: RoleTool, ToolCallID: "call_1"}), "an empty tool result is still sent")
	assert.Nil(t, toOpenRouterMessage(&Message{Role: RoleAssistant, ToolCalls: calls}).Content)
}
