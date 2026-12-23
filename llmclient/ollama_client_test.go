package llmclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wireRequest is what an Ollama stand-in was sent.
type wireRequest struct {
	method, path, rawQuery string
	header                 http.Header
	body                   string
}

// wireServer stands in for an Ollama server under /base: it keeps each
// request and answers with status and body. The base path checks that the
// host's own path is kept.
func wireServer(t *testing.T, status int, body string, opts ...Option) (*OllamaCompleter, *[]wireRequest) {
	t.Helper()
	var got []wireRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		got = append(got, wireRequest{method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery, header: r.Header.Clone(), body: string(raw)})
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c, err := NewOllamaCompleter(srv.URL+"/base", "llama3.2", opts...)
	require.NoError(t, err)
	return c, &got
}

// The bodies below are byte for byte what github.com/ollama/ollama/api
// (v0.23.0) sent for the same calls. Order matters, not just content: the
// model is shown tools and arguments in the order they are sent.
const (
	wantGenerateBody = `{"model":"llama3.2","prompt":"form text","suffix":"","system":"be helpful","template":"","stream":false,"format":{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false},"options":null}`

	richToolParams = `{"type":"object","z_last":1,"properties":{"zeta":{"type":["string","null"],"description":"d","enum":["a",1,2.5,null]},"alpha":{"anyOf":[{"type":"string"},{"type":"integer","minimum":1}]},"list":{"type":"array","items":{"type":"object","properties":{"b":{"type":"string"},"a":{"type":"number"}},"required":["b"]}},"nested":{"type":"object","properties":{"y":{"type":"string"},"x":{"type":"string","const":"c"}},"additionalProperties":false},"zeta":{"type":"boolean"}},"required":["zeta"],"additionalProperties":false,"$defs":{"q":{"type":"string","b":1,"a":2}},"items":{"z":1,"a":2}}`

	wantRichChatBody = `{"model":"llama3.2","messages":[{"role":"system","content":"be helpful"},{"role":"user","content":"q \u003c\u0026\u003e"},{"role":"assistant","content":"thinking","tool_calls":[{"id":"a1","function":{"index":0,"name":"get_weather","arguments":{"z":1,"a":{"b":[3,{"c":2,"d":1}],"y":2},"big":12345678901234567000,"f":1.5,"e":1000,"h":"\u003c\u0026\u003e","u":"\u2028"}}},{"id":"a2","function":{"index":1,"name":"rich","arguments":{}}},{"id":"a3","function":{"index":2,"name":"rich","arguments":{"k":"w"}}}]},{"role":"tool","content":"r1","tool_name":"get_weather","tool_call_id":"a1"},{"role":"tool","content":"r2","tool_name":"rich","tool_call_id":"a2"},{"role":"tool","content":"r3","tool_name":"rich","tool_call_id":"a3"},{"role":"user","content":"again"}],"stream":false,"tools":[{"type":"function","function":{"name":"get_weather","description":"Weather for a city","parameters":{"type":"object","required":["city"],"properties":{"city":{"type":"string"}}}}},{"type":"function","function":{"name":"rich","parameters":{"type":"object","$defs":{"q":{"a":2,"b":1,"type":"string"}},"items":{"a":2,"z":1},"required":["zeta"],"properties":{"zeta":{"type":"boolean"},"alpha":{"anyOf":[{"type":"string"},{"type":"integer"}]},"list":{"type":"array","items":{"properties":{"a":{"type":"number"},"b":{"type":"string"}},"required":["b"],"type":"object"}},"nested":{"type":"object","properties":{"y":{"type":"string"},"x":{"type":"string"}}}}}}},{"type":"function","function":{"name":"noprops","description":"x","parameters":{"type":"object","properties":null}}}],"options":null}`
)

// richChatRequest has what a chat request can carry: tools whose schemas
// use keywords Ollama doesn't model, out of key order and with a key given
// twice; and an assistant turn with text and three calls whose arguments
// nest, repeat a key, and hold numbers and characters JSON escapes.
func richChatRequest() *ChatRequest {
	r := chatRequest()
	r.Tools = append(r.Tools,
		Tool{Name: "rich", Parameters: json.RawMessage(richToolParams)},
		Tool{Name: "noprops", Description: "x", Parameters: json.RawMessage(`{"type":"object"}`)})
	r.Messages = []Message{
		{Role: RoleUser, Content: "q <&>"},
		{Role: RoleAssistant, Content: "thinking", ToolCalls: []ToolCall{
			{ID: "a1", Name: "get_weather", Arguments: json.RawMessage(`{"z":1,"a":{"y":2,"b":[3,{"d":1,"c":2}]},"big":12345678901234567890,"f":1.50,"e":1e3,"h":"<&>","u":"\u2028"}`)},
			{ID: "a2", Name: "rich", Arguments: json.RawMessage(`{}`)},
			{ID: "a3", Name: "rich", Arguments: json.RawMessage(` { "k" : "v" , "k":"w"} `)},
		}},
		{Role: RoleTool, ToolCallID: "a1", Content: "r1"},
		{Role: RoleTool, ToolCallID: "a2", Content: "r2"},
		{Role: RoleTool, ToolCallID: "a3", Content: "r3"},
		{Role: RoleUser, Content: "again"},
	}
	return r
}

func TestOllamaWire_Requests(t *testing.T) {
	t.Run("a completion is posted as Ollama's client posted it", func(t *testing.T) {
		c, got := wireServer(t, http.StatusOK, `{"response":"{\"a\":\"x\"}","done":true}`)
		_, err := c.Complete(context.Background(), testRequest())
		require.NoError(t, err)

		require.Len(t, *got, 1)
		req := (*got)[0]
		assert.Equal(t, http.MethodPost, req.method)
		assert.Equal(t, "/base/api/generate", req.path)
		assert.Equal(t, "application/json", req.header.Get("Content-Type"))
		assert.Equal(t, "application/x-ndjson", req.header.Get("Accept"))
		assert.Equal(t, wantGenerateBody, req.body)
	})

	t.Run("a completion without a schema sends no format", func(t *testing.T) {
		c, got := wireServer(t, http.StatusOK, `{"response":"{}","done":true}`)
		_, err := c.Complete(context.Background(), &Request{System: "s", User: "u"})
		require.NoError(t, err)
		assert.Equal(t, `{"model":"llama3.2","prompt":"u","suffix":"","system":"s","template":"","stream":false,"options":null}`, (*got)[0].body)
	})

	t.Run("a chat with tools and tool calls is posted as Ollama's client posted it", func(t *testing.T) {
		c, got := wireServer(t, http.StatusOK, `{"done":true,"message":{"role":"assistant","content":"ok"}}`)
		_, err := c.Chat(context.Background(), richChatRequest())
		require.NoError(t, err)

		require.Len(t, *got, 1)
		req := (*got)[0]
		assert.Equal(t, http.MethodPost, req.method)
		assert.Equal(t, "/base/api/chat", req.path)
		assert.Equal(t, "application/json", req.header.Get("Content-Type"))
		assert.Equal(t, "application/x-ndjson", req.header.Get("Accept"))
		assert.Equal(t, wantRichChatBody, req.body)
	})

	// The other bodies here are compared whole, so they show the field is
	// left out without the option.
	t.Run("WithoutThinking adds think false to a completion and a chat", func(t *testing.T) {
		c, got := wireServer(t, http.StatusOK, `{"response":"{}","done":true,"message":{"role":"assistant","content":"ok"}}`, WithoutThinking())
		_, err := c.Complete(context.Background(), testRequest())
		require.NoError(t, err)
		_, err = c.Chat(context.Background(), richChatRequest())
		require.NoError(t, err)

		require.Len(t, *got, 2)
		assert.Equal(t, strings.TrimSuffix(wantGenerateBody, "}")+`,"think":false}`, (*got)[0].body)
		assert.Equal(t, strings.TrimSuffix(wantRichChatBody, "}")+`,"think":false}`, (*got)[1].body)
	})

	t.Run("two calls in one message are numbered in order", func(t *testing.T) {
		c, got := wireServer(t, http.StatusOK, `{"done":true,"message":{"role":"assistant","content":"ok"}}`)
		req := chatRequest()
		req.Messages = []Message{
			req.Messages[0],
			{Role: RoleAssistant, ToolCalls: []ToolCall{
				{ID: "first", Name: "get_weather", Arguments: json.RawMessage(`{"city":"Perth"}`)},
				{ID: "second", Name: "get_weather", Arguments: json.RawMessage(`{"city":"Sydney"}`)},
			}},
			{Role: RoleTool, ToolCallID: "first", Content: "21"},
			{Role: RoleTool, ToolCallID: "second", Content: "25"},
		}
		_, err := c.Chat(context.Background(), req)
		require.NoError(t, err)

		var sent struct {
			Messages []struct {
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Index *int `json:"index"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"messages"`
		}
		require.NoError(t, json.Unmarshal([]byte((*got)[0].body), &sent))
		calls := sent.Messages[2].ToolCalls
		require.Len(t, calls, 2)
		assert.Equal(t, "first", calls[0].ID)
		require.NotNil(t, calls[0].Function.Index)
		assert.Equal(t, 0, *calls[0].Function.Index)
		assert.Equal(t, "second", calls[1].ID)
		require.NotNil(t, calls[1].Function.Index)
		assert.Equal(t, 1, *calls[1].Function.Index)
	})

	// Ollama's client signed requests (an Authorization header and a ts
	// parameter) when OLLAMA_AUTH was set; a self-hosted server never
	// checks a signature, so this client never signs.
	t.Run("requests are never signed, even with OLLAMA_AUTH set", func(t *testing.T) {
		t.Setenv("OLLAMA_AUTH", "1")
		c, got := wireServer(t, http.StatusOK, `{"response":"{}","done":true,"message":{"role":"assistant","content":"ok"}}`)
		_, err := c.Complete(context.Background(), testRequest())
		require.NoError(t, err)
		_, err = c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)

		require.Len(t, *got, 2)
		for _, req := range *got {
			assert.Empty(t, req.header.Values("Authorization"), req.path)
			assert.Empty(t, req.rawQuery, req.path)
		}
	})
}

func TestOllamaWire_Responses(t *testing.T) {
	t.Run("a completion streamed in chunks is joined, with the done chunk's counts", func(t *testing.T) {
		var got []*CallUsage
		ctx := WithUsageObserver(context.Background(), func(u *CallUsage) { got = append(got, u) })
		c, _ := wireServer(t, http.StatusOK,
			`{"response":"{\"a\"","done":false}`+"\n"+
				`{"response":":\"x\"}","done":false}`+"\n"+
				`{"response":"","done":true,"done_reason":"stop","prompt_eval_count":3,"eval_count":4}`+"\n")
		raw, err := c.Complete(ctx, testRequest())
		require.NoError(t, err)
		assert.JSONEq(t, `{"a":"x"}`, string(raw))
		require.Len(t, got, 1)
		assert.Equal(t, Usage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7}, got[0].Usage)
	})

	t.Run("a chat streamed in chunks is joined, with the done chunk's model, reason and counts", func(t *testing.T) {
		c, _ := wireServer(t, http.StatusOK,
			`{"model":"m","message":{"role":"assistant","content":"It "},"done":false}`+"\n"+
				`{"model":"m","message":{"role":"assistant","content":"is 21.","tool_calls":[{"id":"c1","function":{"name":"get_weather","arguments":{"z":1,"a":2}}}]},"done":false}`+"\r\n"+
				"\n"+
				`{"model":"m:latest","message":{"role":"assistant","content":""},"done":true,"done_reason":"length","prompt_eval_count":9,"eval_count":8}`+"\n")
		resp, err := c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		assert.Equal(t, "It is 21.", resp.Message.Content)
		assert.Equal(t, RoleAssistant, resp.Message.Role)
		require.Len(t, resp.Message.ToolCalls, 1)
		assert.Equal(t, "c1", resp.Message.ToolCalls[0].ID)
		assert.Equal(t, "get_weather", resp.Message.ToolCalls[0].Name)
		// In the order the model wrote them, not by key.
		assert.Equal(t, `{"z":1,"a":2}`, string(resp.Message.ToolCalls[0].Arguments))
		assert.Equal(t, "m:latest", resp.Model)
		assert.Equal(t, "length", resp.FinishReason)
		assert.Equal(t, Usage{PromptTokens: 9, CompletionTokens: 8, TotalTokens: 17}, resp.Usage)
	})

	t.Run("two tool calls in one answer keep their order, and a call without arguments has none", func(t *testing.T) {
		c, _ := wireServer(t, http.StatusOK, `{"model":"m","done":true,"message":{"role":"assistant","tool_calls":[`+
			`{"id":"c1","function":{"index":0,"name":"get_weather","arguments":{"city":"Perth","city":"Sydney","big":12345678901234567890,"n":{"y":1,"x":2}}}},`+
			`{"function":{"index":1,"name":"get_weather"}}]}}`)
		resp, err := c.Chat(context.Background(), chatRequest())
		require.NoError(t, err)
		require.Len(t, resp.Message.ToolCalls, 2)
		// As Ollama's client read them: a repeated key's last value, at
		// its first place; numbers as float64; nested objects by key.
		assert.Equal(t, `{"city":"Sydney","big":12345678901234567000,"n":{"x":2,"y":1}}`, string(resp.Message.ToolCalls[0].Arguments))
		assert.Equal(t, "c1", resp.Message.ToolCalls[0].ID)
		assert.Equal(t, `{}`, string(resp.Message.ToolCalls[1].Arguments))
		assert.Regexp(t, `^ollama_call_[0-9a-f]{16}$`, resp.Message.ToolCalls[1].ID)
	})

	t.Run("null tool arguments are not a JSON object", func(t *testing.T) {
		c, _ := wireServer(t, http.StatusOK, `{"done":true,"message":{"role":"assistant","tool_calls":[{"function":{"name":"get_weather","arguments":null}}]}}`)
		_, err := c.Chat(context.Background(), chatRequest())
		assert.ErrorIs(t, err, errBadToolArguments)
	})

	t.Run("chunks longer than the limit together are an error", func(t *testing.T) {
		chunk := `{"response":"` + strings.Repeat("a", maxOllamaAnswerBytes/2) + `","done":false}` + "\n"
		c, _ := wireServer(t, http.StatusOK, chunk+chunk)
		_, err := c.Complete(context.Background(), testRequest())
		var pe *ProviderError
		require.ErrorAs(t, err, &pe)
		assert.Equal(t, ProviderError{Provider: "ollama"}, *pe)
	})

	t.Run("chunks exactly at the limit together are an answer", func(t *testing.T) {
		line := func(open, end string) string {
			head, tail := `{"response":"`+open, end+`","done":false}`
			return head + strings.Repeat("a", maxOllamaAnswerBytes/2-len(head)-len(tail)) + tail
		}
		first, second := line(`\"`, ""), line("", `\"`)
		require.Equal(t, maxOllamaAnswerBytes, len(first)+len(second))
		c, _ := wireServer(t, http.StatusOK, first+"\n"+second+"\n")
		raw, err := c.Complete(context.Background(), testRequest())
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(raw), `"aaa`) && strings.HasSuffix(string(raw), `aaa"`))
	})

	t.Run("a line longer than the limit is an error, not a short answer", func(t *testing.T) {
		long := `{"response":"` + strings.Repeat("a", maxOllamaAnswerBytes) + `","done":true}`
		c, _ := wireServer(t, http.StatusOK, long)
		_, err := c.Complete(context.Background(), testRequest())
		var pe *ProviderError
		require.ErrorAs(t, err, &pe)
		assert.Equal(t, ProviderError{Provider: "ollama"}, *pe)
	})
}

func TestOllamaWire_Errors(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		want     ProviderError
		wantBody string
	}{
		{"a 4xx with Ollama's JSON error", http.StatusBadRequest, `{"error":"` + echoed + `"}`,
			ProviderError{Provider: "ollama", Status: 400}, "400 Bad Request: " + echoed},
		{"a 4xx that isn't JSON: its first line", http.StatusNotFound, echoed + "\nmore",
			ProviderError{Provider: "ollama", Status: 404}, "404 Not Found: " + echoed},
		{"a 4xx that isn't JSON, with CRLF line ends", http.StatusNotFound, echoed + "\r\nmore",
			ProviderError{Provider: "ollama", Status: 404}, "404 Not Found: " + echoed},
		{"a 401 with Ollama's JSON error leaves the message out", http.StatusUnauthorized, `{"error":"` + echoed + `","signin_url":"https://example.test/signin"}`,
			ProviderError{Provider: "ollama", Status: 401}, "401 Unauthorized"},
		{"a 401 that isn't JSON", http.StatusUnauthorized, echoed,
			ProviderError{Provider: "ollama", Status: 401}, "401 Unauthorized: " + echoed},
		{"a 401 whose JSON isn't Ollama's error shape", http.StatusUnauthorized, `{"error":"` + echoed + `","signin_url":5}`,
			ProviderError{Provider: "ollama", Status: 401}, `401 Unauthorized: {"error":"` + echoed + `","signin_url":5}`},
		{"a 5xx with Ollama's JSON error, first line only", http.StatusInternalServerError, `{"error":"` + echoed + `"}` + "\n" + `{"error":"second"}`,
			ProviderError{Provider: "ollama", Status: 500}, "500 Internal Server Error: " + echoed},
		{"a 5xx that is JSON but not an object", http.StatusServiceUnavailable, `["` + echoed + `"]`,
			ProviderError{Provider: "ollama", Status: 503}, `503 Service Unavailable: ["` + echoed + `"]`},
		{"a 5xx with a blank first line", http.StatusBadGateway, "\n" + echoed,
			ProviderError{Provider: "ollama", Status: 502}, "502 Bad Gateway"},
		// Ollama's client read an error status with no body as success.
		{"an error status with no body", http.StatusNotFound, "",
			ProviderError{Provider: "ollama", Status: 404}, "404 Not Found"},
		{"an error line in a successful response", http.StatusOK, `{"error":"` + echoed + `"}`,
			ProviderError{Provider: "ollama"}, echoed},
		{"an error line after a chunk", http.StatusOK, `{"response":"{}"}` + "\n" + `{"error":"` + echoed + `"}`,
			ProviderError{Provider: "ollama"}, echoed},
		{"a line that isn't JSON in a successful response", http.StatusOK, echoed,
			ProviderError{Provider: "ollama"}, echoed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name, call := range map[string]func(*OllamaCompleter) error{
				"complete": func(c *OllamaCompleter) error { _, err := c.Complete(callerCtx(), testRequest()); return err },
				"chat":     func(c *OllamaCompleter) error { _, err := c.Chat(callerCtx(), chatRequest()); return err },
			} {
				t.Run(name, func(t *testing.T) {
					h := &recordingHandler{}
					c, _ := wireServer(t, tt.status, tt.body, WithLogHandler(h))
					assertProviderFailure(t, call(c), &tt.want, h, tt.wantBody)
				})
			}
		})
	}

	// Cut off after a whole line, so what was read parses: only the read
	// error says the answer is incomplete.
	t.Run("a response cut off mid-answer is an error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(w, `{"response":"{\"a\":1}","done":false}`+"\n")
		}))
		defer srv.Close()
		c, err := NewOllamaCompleter(srv.URL, "llama3.2")
		require.NoError(t, err)
		_, err = c.Complete(context.Background(), testRequest())
		var pe *ProviderError
		assert.ErrorAs(t, err, &pe)
	})

	t.Run("a cancelled context is returned as itself, and nothing is sent", func(t *testing.T) {
		c, got := wireServer(t, http.StatusOK, `{"response":"{}","done":true}`)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := c.Complete(ctx, testRequest())
		assert.ErrorIs(t, err, context.Canceled)
		var pe *ProviderError
		assert.False(t, errors.As(err, &pe))
		assert.Empty(t, *got)
	})
}

func TestNewOllamaCompleter_DefaultHTTPClient(t *testing.T) {
	c, err := NewOllamaCompleter("http://localhost:11434", "llama3.2")
	require.NoError(t, err)
	client, ok := c.client.(*ollamaClient)
	require.True(t, ok)
	assert.Same(t, http.DefaultClient, client.http)
}

// closeTracker is a response body that records being closed and how much
// of it was read.
type closeTracker struct {
	r      io.Reader
	read   int
	closed bool
}

func (b *closeTracker) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.read += n
	return n, err
}

func (b *closeTracker) Close() error {
	b.closed = true
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOllamaClient_Bodies(t *testing.T) {
	base, err := url.Parse("http://ollama.test")
	require.NoError(t, err)
	clientFor := func(status int, body string) (*ollamaClient, *closeTracker) {
		tracker := &closeTracker{r: strings.NewReader(body)}
		return newOllamaClient(base, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: tracker, Header: http.Header{}}, nil
		})}), tracker
	}
	generate := func(c *ollamaClient) error {
		return c.Generate(context.Background(), &ollamaGenerateRequest{}, func(*ollamaGenerateResponse) error { return nil })
	}
	stop := errors.New("stop")

	for name, tc := range map[string]struct {
		status int
		body   string
		call   func(*ollamaClient) error
	}{
		"an answer":           {http.StatusOK, `{"response":"x","done":true}`, generate},
		"an error status":     {http.StatusBadRequest, `{"error":"x"}`, generate},
		"an error line":       {http.StatusOK, `{"error":"x"}`, generate},
		"a line not JSON":     {http.StatusOK, `x`, generate},
		"a response mistyped": {http.StatusOK, `{"eval_count":"x"}`, generate},
		"a chat": {http.StatusOK, `{"done":true}`, func(c *ollamaClient) error {
			return c.Chat(context.Background(), &ollamaChatRequest{}, func(*ollamaChatResponse) error { return nil })
		}},
		"a callback's error": {http.StatusOK, `{"done":true}`, func(c *ollamaClient) error {
			return c.Chat(context.Background(), &ollamaChatRequest{}, func(*ollamaChatResponse) error { return stop })
		}},
	} {
		t.Run(name+" closes the body", func(t *testing.T) {
			c, tracker := clientFor(tc.status, tc.body)
			_ = tc.call(c)
			assert.True(t, tracker.closed)
		})
	}

	t.Run("a callback's error is returned", func(t *testing.T) {
		c, _ := clientFor(http.StatusOK, `{"done":true}`)
		err := c.Chat(context.Background(), &ollamaChatRequest{}, func(*ollamaChatResponse) error { return stop })
		assert.ErrorIs(t, err, stop)
	})

	t.Run("an error body is read no further than the limit", func(t *testing.T) {
		c, tracker := clientFor(http.StatusInternalServerError, strings.Repeat("a", 4*maxOllamaErrorBytes))
		err := generate(c)
		var statusErr *ollamaStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusInternalServerError, statusErr.StatusCode)
		assert.Len(t, statusErr.Message, maxOllamaErrorBytes)
		assert.LessOrEqual(t, tracker.read, maxOllamaErrorBytes)
	})

	t.Run("a failure reading an error body keeps the status", func(t *testing.T) {
		readErr := errors.New("connection reset")
		c := newOllamaClient(base, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadGateway, Status: "502 Bad Gateway",
				Body: io.NopCloser(io.MultiReader(strings.NewReader("partial"), errReader{readErr})), Header: http.Header{}}, nil
		})})
		err := generate(c)
		var statusErr *ollamaStatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusBadGateway, statusErr.StatusCode)
		assert.ErrorIs(t, err, readErr)
	})

	t.Run("a chat response that doesn't parse is an error", func(t *testing.T) {
		c, _ := clientFor(http.StatusOK, `{"done":"yes"}`)
		called := false
		err := c.Chat(context.Background(), &ollamaChatRequest{}, func(*ollamaChatResponse) error { called = true; return nil })
		var typeErr *json.UnmarshalTypeError
		assert.ErrorAs(t, err, &typeErr)
		assert.False(t, called)
	})

	t.Run("a host that makes no URL is not sent to", func(t *testing.T) {
		c := newOllamaClient(&url.URL{Scheme: "http", Host: "[::1"}, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("unexpected")
		})})
		err := generate(c)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "unexpected")
	})

	t.Run("a request that can't be encoded is not sent", func(t *testing.T) {
		sent := false
		c := newOllamaClient(base, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			sent = true
			return nil, errors.New("unexpected")
		})})
		err := c.Generate(context.Background(), &ollamaGenerateRequest{Format: json.RawMessage(`{bad`)}, func(*ollamaGenerateResponse) error { return nil })
		require.Error(t, err)
		assert.False(t, sent)
	})
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestOllamaStatusError_Text(t *testing.T) {
	assert.Equal(t, "400 Bad Request: m", (&ollamaStatusError{Status: "400 Bad Request", Message: "m"}).Error())
	assert.Equal(t, "400 Bad Request", (&ollamaStatusError{Status: "400 Bad Request"}).Error())
	assert.Equal(t, "m", (&ollamaStatusError{Message: "m"}).Error())
	assert.Equal(t, "something went wrong, please see the ollama server logs for details", (&ollamaStatusError{}).Error())
}

func TestOrderedObject(t *testing.T) {
	t.Run("keeps the order, a repeated key's first place and last value", func(t *testing.T) {
		var o orderedObject[any]
		require.NoError(t, json.Unmarshal([]byte(`{"b":1,"a":{"d":1,"c":2},"b":3}`), &o))
		out, err := json.Marshal(o)
		require.NoError(t, err)
		assert.Equal(t, `{"b":3,"a":{"c":2,"d":1}}`, string(out))
	})

	t.Run("escapes keys", func(t *testing.T) {
		var o orderedObject[any]
		require.NoError(t, json.Unmarshal([]byte(`{"<\"k\u00e9\">":1}`), &o))
		out, err := json.Marshal(o)
		require.NoError(t, err)
		assert.Equal(t, `{"\u003c\"ké\"\u003e":1}`, string(out))
	})

	t.Run("records null", func(t *testing.T) {
		var o orderedObject[any]
		require.NoError(t, json.Unmarshal([]byte(`null`), &o))
		assert.True(t, o.null)
		out, err := json.Marshal(o)
		require.NoError(t, err)
		assert.Equal(t, `{}`, string(out))
	})

	t.Run("is reset by a second read", func(t *testing.T) {
		var o orderedObject[any]
		require.NoError(t, json.Unmarshal([]byte(`null`), &o))
		require.NoError(t, json.Unmarshal([]byte(`{"a":1}`), &o))
		assert.False(t, o.null)
		out, err := json.Marshal(o)
		require.NoError(t, err)
		assert.Equal(t, `{"a":1}`, string(out))
	})

	for _, notObject := range []string{`[1]`, `"x"`, `1`} {
		t.Run("refuses "+notObject, func(t *testing.T) {
			var o orderedObject[any]
			assert.Error(t, json.Unmarshal([]byte(notObject), &o))
		})
	}

	t.Run("refuses a key that isn't a string", func(t *testing.T) {
		// json.Unmarshal checks the syntax first; called directly, the
		// object's own reading has to.
		var o orderedObject[any]
		assert.Error(t, o.UnmarshalJSON([]byte(`{1:2}`)))
	})

	t.Run("refuses a member it can't decode", func(t *testing.T) {
		var o orderedObject[ollamaToolProperty]
		assert.Error(t, json.Unmarshal([]byte(`{"a":{"type":5}}`), &o))
	})

	t.Run("fails to write a value that isn't JSON", func(t *testing.T) {
		o := orderedObject[any]{members: []orderedMember[any]{{key: "a", value: func() {}}}}
		_, err := json.Marshal(o)
		assert.Error(t, err)
	})
}

func TestOllamaPropertyType(t *testing.T) {
	for in, want := range map[string]string{
		`"string"`:          `"string"`,
		`["string","null"]`: `["string","null"]`,
		`["string"]`:        `"string"`,
	} {
		var pt ollamaPropertyType
		require.NoError(t, json.Unmarshal([]byte(in), &pt))
		out, err := json.Marshal(pt)
		require.NoError(t, err)
		assert.Equal(t, want, string(out), in)
	}
	var pt ollamaPropertyType
	assert.Error(t, json.Unmarshal([]byte(`5`), &pt))
}
