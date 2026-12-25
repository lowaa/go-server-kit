package llmclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const testSchema = `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`

func testRequest() *Request {
	return &Request{System: "be helpful", User: "form text", SchemaName: "test_schema", Schema: json.RawMessage(testSchema)}
}

type mockHTTPDoer struct {
	mock.Mock
}

func (m *mockHTTPDoer) Do(req *http.Request) (*http.Response, error) {
	args := m.Called(req)
	resp, _ := args.Get(0).(*http.Response)
	return resp, args.Error(1)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// decodedRequestBody reads and re-populates req.Body (http.Request bodies
// are single-read), returning the decoded openRouterChatRequest for
// mock.MatchedBy assertions.
func decodedRequestBody(t *testing.T, req *http.Request) openRouterChatRequest {
	t.Helper()
	data, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	req.Body = io.NopCloser(strings.NewReader(string(data)))

	var body openRouterChatRequest
	require.NoError(t, json.Unmarshal(data, &body))
	return body
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var av, bv any
	require.NoError(t, json.Unmarshal(a, &av))
	require.NoError(t, json.Unmarshal(b, &bv))
	return reflect.DeepEqual(av, bv)
}

// ctxKey marks a caller's context, so a test can tell it reached the
// provider call: it is what carries a caller's deadline.
type ctxKey struct{}

func TestOpenRouterCompleter_Complete(t *testing.T) {
	t.Run("sends the URL, headers, model and messages under the caller's context", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), ctxKey{}, "caller")
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.MatchedBy(func(req *http.Request) bool {
			body := decodedRequestBody(t, req)
			return req.Context().Value(ctxKey{}) == "caller" &&
				req.URL.String() == "https://example.test/v1/chat/completions" &&
				req.Header.Get("Authorization") == "Bearer test-key" &&
				req.Header.Get("Content-Type") == "application/json" &&
				body.Model == "openai/gpt-5.6-luna" &&
				len(body.Messages) == 2 &&
				body.Messages[0].Role == "system" && *body.Messages[0].Content == "be helpful" &&
				body.Messages[1].Role == "user" && *body.Messages[1].Content == "form text"
		})).Return(jsonResponse(http.StatusOK, `{"choices":[{"message":{"content":"{\"a\":\"x\"}"}}]}`), nil)

		completer := newOpenRouterCompleter(doer, "https://example.test/v1", "test-key", "openai/gpt-5.6-luna")
		_, err := completer.Complete(ctx, testRequest())
		require.NoError(t, err)
		doer.AssertExpectations(t)
	})

	t.Run("sends the schema unchanged in strict mode under the request's name", func(t *testing.T) {
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.MatchedBy(func(req *http.Request) bool {
			body := decodedRequestBody(t, req)
			return body.ResponseFormat != nil &&
				body.ResponseFormat.Type == "json_schema" &&
				body.ResponseFormat.JSONSchema.Name == "test_schema" &&
				body.ResponseFormat.JSONSchema.Strict &&
				sameJSON(t, body.ResponseFormat.JSONSchema.Schema, []byte(testSchema))
		})).Return(jsonResponse(http.StatusOK, `{"choices":[{"message":{"content":"{\"a\":\"x\"}"}}]}`), nil)

		completer := newOpenRouterCompleter(doer, "https://example.test/v1", "test-key", "some-model")
		_, err := completer.Complete(context.Background(), testRequest())
		require.NoError(t, err)
		doer.AssertExpectations(t)
	})

	t.Run("sends the system prompt with its slots filled", func(t *testing.T) {
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.MatchedBy(func(req *http.Request) bool {
			body := decodedRequestBody(t, req)
			return len(body.Messages) == 2 && *body.Messages[0].Content == `choose from ["a"]`
		})).Return(jsonResponse(http.StatusOK, `{"choices":[{"message":{"content":"{\"a\":\"x\"}"}}]}`), nil)

		req := testRequest()
		req.System, req.SystemData = "choose from {{cats}}", map[string]string{"cats": `["a"]`}
		_, err := newOpenRouterCompleter(doer, "https://example.test/v1", "test-key", "some-model").Complete(context.Background(), req)
		require.NoError(t, err)
		doer.AssertExpectations(t)
	})

	t.Run("sends nothing when a slot has no data", func(t *testing.T) {
		doer := &mockHTTPDoer{}
		req := testRequest()
		req.System, req.SystemData = "choose from {{cats}}", map[string]string{}
		_, err := newOpenRouterCompleter(doer, "https://example.test/v1", "test-key", "some-model").Complete(context.Background(), req)
		assert.ErrorContains(t, err, "slots with no data")
		doer.AssertNotCalled(t, "Do", mock.Anything)
	})

	t.Run("returns the content as raw JSON", func(t *testing.T) {
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.Anything).Return(jsonResponse(http.StatusOK, `{"choices":[{"message":{"content":"{\"a\":\"x\"}"}}]}`), nil)

		completer := newOpenRouterCompleter(doer, "https://example.test/v1", "test-key", "some-model")
		raw, err := completer.Complete(context.Background(), testRequest())
		require.NoError(t, err)
		assert.JSONEq(t, `{"a":"x"}`, string(raw))
	})

	t.Run("propagates transport errors", func(t *testing.T) {
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.Anything).Return(nil, assert.AnError)

		completer := newOpenRouterCompleter(doer, "https://example.test/v1", "test-key", "some-model")
		_, err := completer.Complete(context.Background(), testRequest())
		assert.ErrorIs(t, err, assert.AnError)
	})

	t.Run("errors on no choices", func(t *testing.T) {
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.Anything).Return(jsonResponse(http.StatusOK, `{"choices":[]}`), nil)

		completer := newOpenRouterCompleter(doer, "https://example.test/v1", "test-key", "some-model")
		_, err := completer.Complete(context.Background(), testRequest())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no choices")
	})

	t.Run("errors on non-JSON model output", func(t *testing.T) {
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.Anything).Return(jsonResponse(http.StatusOK, `{"choices":[{"message":{"content":"not json"}}]}`), nil)

		completer := newOpenRouterCompleter(doer, "https://example.test/v1", "test-key", "some-model")
		_, err := completer.Complete(context.Background(), testRequest())
		assert.ErrorIs(t, err, errNotJSON)
	})
}

func TestOpenRouterCompleter_Info(t *testing.T) {
	completer := newOpenRouterCompleter(&mockHTTPDoer{}, "https://example.test/v1", "test-key", "openai/gpt-5.6-luna")
	assert.Equal(t, Info{Provider: "openrouter", Model: "openai/gpt-5.6-luna", DataPolicy: "none"}, completer.Info())
}

// The constructor a stand-in for OpenRouter is reached through: a real
// request, over the real client, to wherever baseURL says.
func TestNewOpenRouterCompleter(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"a\":\"x\"}"}}]}`)
	}))
	defer srv.Close()

	for _, baseURL := range []string{srv.URL + "/api/v1", srv.URL + "/api/v1/"} {
		t.Run(baseURL, func(t *testing.T) {
			gotPath, gotAuth = "", ""
			raw, err := NewOpenRouterCompleter(baseURL, "test-key", "some-model").Complete(context.Background(), testRequest())
			require.NoError(t, err)

			assert.Equal(t, "/api/v1/chat/completions", gotPath)
			assert.Equal(t, "Bearer test-key", gotAuth)
			assert.JSONEq(t, `{"a":"x"}`, string(raw))
		})
	}
}

func TestCostMicros(t *testing.T) {
	dollars := func(v float64) *float64 { return &v }
	micros := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		in   *float64
		want *int64
	}{
		{nil, nil},
		{dollars(0), micros(0)},
		{dollars(0.0000015), micros(2)},
		{dollars(1e9), micros(1e15)},
		{dollars(-0.01), nil},
		{dollars(1e9 + 1), nil},
	} {
		assert.Equal(t, tc.want, costMicros(tc.in))
	}
}

// answerOfSize is a successful OpenRouter answer of exactly n bytes,
// padded with a member the completer doesn't read.
func answerOfSize(t *testing.T, n int) string {
	t.Helper()
	head := `{"choices":[{"message":{"content":"{\"a\":\"x\"}"}}],"pad":"`
	tail := `"}`
	require.Greater(t, n, len(head)+len(tail))
	return head + strings.Repeat("a", n-len(head)-len(tail)) + tail
}

func TestOpenRouterCompleterReadsAnAnswerAtTheCap(t *testing.T) {
	body := answerOfSize(t, maxAnswerBytes)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	raw, err := NewOpenRouterCompleter(srv.URL, "k", "m").Complete(context.Background(), testRequest())
	require.NoError(t, err)
	assert.JSONEq(t, `{"a":"x"}`, string(raw))
}

// overCapServer answers with status and a body far over the cap, sent a
// chunk at a time, and reports how much of it went out before the client
// stopped reading.
func overCapServer(t *testing.T, status int) (url string, sent <-chan int) {
	t.Helper()
	const chunk, total = 1 << 20, 8 * maxAnswerBytes
	ch := make(chan int, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		piece := []byte(strings.Repeat("a", chunk))
		n := 0
		for n < total {
			if _, err := w.Write(piece); err != nil {
				break
			}
			n += chunk
		}
		ch <- n
	}))
	t.Cleanup(srv.Close)
	return srv.URL, ch
}

func TestOpenRouterCompleterRefusesAnAnswerOverTheCap(t *testing.T) {
	url, sent := overCapServer(t, http.StatusOK)
	_, err := NewOpenRouterCompleter(url, "k", "m").Complete(context.Background(), testRequest())
	require.ErrorIs(t, err, errOpenRouterAnswerTooLong)
	assert.Less(t, <-sent, 8*maxAnswerBytes, "the client stopped reading at the cap")
}

func TestOpenRouterCompleterReportsAnErrorStatusWhoseBodyIsOverTheCap(t *testing.T) {
	url, sent := overCapServer(t, http.StatusBadGateway)
	_, err := NewOpenRouterCompleter(url, "k", "m").Complete(context.Background(), testRequest())
	var pe *ProviderError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, http.StatusBadGateway, pe.Status)
	assert.Less(t, <-sent, 8*maxAnswerBytes, "the client stopped reading at the cap")
}

// recordingTransport answers every request itself, with body, and keeps
// the URLs it was asked for: no request can reach it except through the
// client it belongs to.
type recordingTransport struct {
	body string
	urls []string
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.urls = append(rt.urls, req.URL.String())
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(rt.body)), Request: req}, nil
}

func TestWithHTTPClientIsUsedByEachCompleter(t *testing.T) {
	t.Run("openrouter", func(t *testing.T) {
		rt := &recordingTransport{body: `{"choices":[{"message":{"content":"{\"a\":\"x\"}"}}]}`}
		c := NewOpenRouterCompleter("http://openrouter.invalid/v1", "k", "m", WithHTTPClient(&http.Client{Transport: rt}))
		_, err := c.Complete(context.Background(), testRequest())
		require.NoError(t, err)
		assert.Equal(t, []string{"http://openrouter.invalid/v1/chat/completions"}, rt.urls)
	})
	t.Run("ollama", func(t *testing.T) {
		rt := &recordingTransport{body: `{"response":"{\"a\":\"x\"}","done":true}`}
		c, err := NewOllamaCompleter("http://ollama.invalid", "m", WithHTTPClient(&http.Client{Transport: rt}))
		require.NoError(t, err)
		_, err = c.Complete(context.Background(), testRequest())
		require.NoError(t, err)
		assert.Equal(t, []string{"http://ollama.invalid/api/generate"}, rt.urls)
	})
	t.Run("nil keeps the default client", func(t *testing.T) {
		assert.Same(t, http.DefaultClient, applyOptions([]Option{WithHTTPClient(nil)}).httpClient)
	})
}
