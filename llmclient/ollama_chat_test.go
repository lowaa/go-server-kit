package llmclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ollamaServer stands in for an Ollama server's /api/chat: it keeps each
// request body and answers with status and body.
func ollamaServer(t *testing.T, status int, body string) (*OllamaCompleter, *[]map[string]json.RawMessage) {
	t.Helper()
	var got []map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/chat", r.URL.Path)
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &req))
		got = append(got, req)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c, err := NewOllamaCompleter(srv.URL, "llama3.2")
	require.NoError(t, err)
	return c, &got
}

const ollamaToolCallBody = `{"model":"llama3.2:latest","done":true,"done_reason":"stop","prompt_eval_count":11,"eval_count":7,"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"get_weather","arguments":{"city":"Sydney"}}}]}}`

func TestOllamaCompleter_Chat(t *testing.T) {
	t.Run("sends the conversation and the tool definitions, not streaming", func(t *testing.T) {
		c, got := ollamaServer(t, http.StatusOK, ollamaToolCallBody)
		_, err := c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)

		req := (*got)[0]
		assert.JSONEq(t, `false`, string(req["stream"]))
		assert.JSONEq(t, `"llama3.2"`, string(req["model"]))
		var msgs []map[string]any
		require.NoError(t, json.Unmarshal(req["messages"], &msgs))
		require.Len(t, msgs, 4)
		assert.Equal(t, "system", msgs[0]["role"])
		assert.Equal(t, "be helpful", msgs[0]["content"])
		assert.Equal(t, "user", msgs[1]["role"])
		call := msgs[2]["tool_calls"].([]any)[0].(map[string]any)
		assert.Equal(t, "call_1", call["id"])
		fn := call["function"].(map[string]any)
		assert.Equal(t, "get_weather", fn["name"])
		assert.Equal(t, map[string]any{"city": "Perth"}, fn["arguments"])
		assert.Equal(t, "tool", msgs[3]["role"])
		assert.Equal(t, "get_weather", msgs[3]["tool_name"])
		assert.Equal(t, "call_1", msgs[3]["tool_call_id"])
		assert.Equal(t, `{"temp":21}`, msgs[3]["content"])

		var tools []map[string]any
		require.NoError(t, json.Unmarshal(req["tools"], &tools))
		require.Len(t, tools, 1)
		tfn := tools[0]["function"].(map[string]any)
		assert.Equal(t, "get_weather", tfn["name"])
		assert.Equal(t, "Weather for a city", tfn["description"])
		assert.Equal(t, []any{"city"}, tfn["parameters"].(map[string]any)["required"])
		assert.Contains(t, tfn["parameters"].(map[string]any)["properties"], "city")
	})

	t.Run("parses a tool call, the usage and the model", func(t *testing.T) {
		c, _ := ollamaServer(t, http.StatusOK, ollamaToolCallBody)
		resp, err := c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)

		require.Len(t, resp.Message.ToolCalls, 1)
		assert.Regexp(t, `^ollama_call_[0-9a-f]{16}$`, resp.Message.ToolCalls[0].ID)
		assert.Equal(t, "stop", resp.FinishReason)
		assert.Equal(t, "get_weather", resp.Message.ToolCalls[0].Name)
		assert.JSONEq(t, `{"city":"Sydney"}`, string(resp.Message.ToolCalls[0].Arguments))
		assert.Equal(t, "llama3.2:latest", resp.Model)
		assert.Equal(t, Usage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18}, resp.Usage)
	})

	t.Run("parses a text answer", func(t *testing.T) {
		c, _ := ollamaServer(t, http.StatusOK, `{"model":"llama3.2","done":true,"done_reason":"stop","message":{"role":"assistant","content":"It is 21."}}`)
		resp, err := c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		assert.Equal(t, "It is 21.", resp.Message.Content)
		assert.Equal(t, "stop", resp.FinishReason)
		assert.Empty(t, resp.Message.ToolCalls)
	})

	t.Run("ids it makes up differ from call to call, so a history never repeats one", func(t *testing.T) {
		c, _ := ollamaServer(t, http.StatusOK, ollamaToolCallBody)
		a, err := c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		b, err := c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		assert.NotEqual(t, a.Message.ToolCalls[0].ID, b.Message.ToolCalls[0].ID)
	})

	t.Run("keeps nested schema keywords it models", func(t *testing.T) {
		c, got := ollamaServer(t, http.StatusOK, ollamaToolCallBody)
		req := chatRequest()
		req.Tools[0].Parameters = json.RawMessage(`{"type":"object","properties":{"kind":{"type":"string","enum":["a","b"]},"tags":{"type":"array","items":{"type":"string"}}},"required":["kind"]}`)
		_, err := c.Chat(context.Background(), req)
		require.NoError(t, err)
		var tools []struct {
			Function struct {
				Parameters map[string]any `json:"parameters"`
			} `json:"function"`
		}
		require.NoError(t, json.Unmarshal((*got)[0]["tools"], &tools))
		props := tools[0].Function.Parameters["properties"].(map[string]any)
		assert.Equal(t, []any{"a", "b"}, props["kind"].(map[string]any)["enum"])
		assert.Equal(t, "array", props["tags"].(map[string]any)["type"])
		assert.Equal(t, []any{"kind"}, tools[0].Function.Parameters["required"])
	})

	t.Run("maps a server error without its message", func(t *testing.T) {
		c, _ := ollamaServer(t, http.StatusBadRequest, `{"error":"SECRET weather in Perth"}`)
		_, err := c.Chat(context.Background(), chatRequest())
		var pe *ProviderError
		require.ErrorAs(t, err, &pe)
		assert.Equal(t, ProviderError{Provider: "ollama", Status: 400}, *pe)
		assert.NotContains(t, err.Error(), "SECRET")
	})

	t.Run("rejects an answer with neither text nor tool calls", func(t *testing.T) {
		c, _ := ollamaServer(t, http.StatusOK, `{"model":"m","done":true,"message":{"role":"assistant","content":""}}`)
		_, err := c.Chat(context.Background(), chatRequest())
		assert.ErrorIs(t, err, errNoAnswer)
	})

	t.Run("sends nothing when a system slot has no data", func(t *testing.T) {
		c, got := ollamaServer(t, http.StatusOK, ollamaToolCallBody)
		req := chatRequest()
		req.System, req.SystemData = "choose from {{cats}}", map[string]string{}
		_, err := c.Chat(context.Background(), req)
		assert.ErrorContains(t, err, "slots with no data")
		assert.Empty(t, *got)
	})

	t.Run("sends nothing when a tool's schema is not one Ollama reads", func(t *testing.T) {
		c, got := ollamaServer(t, http.StatusOK, ollamaToolCallBody)
		req := chatRequest()
		req.Tools[0].Parameters = json.RawMessage(`{"type":"object","properties":{"city":{"type":5}}}`)
		_, err := c.Chat(context.Background(), req)
		assert.ErrorContains(t, err, `tool "get_weather": parameters are not a schema ollama reads`)
		assert.Empty(t, *got)
	})

	t.Run("sends nothing for an invalid request", func(t *testing.T) {
		c, got := ollamaServer(t, http.StatusOK, ollamaToolCallBody)
		_, err := c.Chat(context.Background(), &ChatRequest{})
		require.Error(t, err)
		assert.Empty(t, *got)
	})
}
