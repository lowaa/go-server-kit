package llmclient

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type mockOllamaGenerator struct {
	mock.Mock
}

func (m *mockOllamaGenerator) Generate(ctx context.Context, req *ollamaGenerateRequest, fn func(*ollamaGenerateResponse) error) error {
	args := m.Called(ctx, req)
	if resp, ok := args.Get(0).(*ollamaGenerateResponse); ok {
		if err := fn(resp); err != nil {
			return err
		}
	}
	return args.Error(1)
}

func (m *mockOllamaGenerator) Chat(context.Context, *ollamaChatRequest, func(*ollamaChatResponse) error) error {
	panic("Chat is tested against an HTTP server")
}

func TestOllamaCompleter_Complete(t *testing.T) {
	t.Run("sends the model, prompts and schema, not streaming, under the caller's context", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), ctxKey{}, "caller")
		gen := &mockOllamaGenerator{}
		gen.On("Generate", mock.MatchedBy(func(got context.Context) bool {
			return got.Value(ctxKey{}) == "caller"
		}), mock.MatchedBy(func(req *ollamaGenerateRequest) bool {
			return req.Model == "llama3.2" &&
				req.System == "be helpful" &&
				req.Prompt == "form text" &&
				string(req.Format) == testSchema &&
				req.Stream != nil && !*req.Stream
		})).Return(&ollamaGenerateResponse{Response: `{"a":"x"}`}, nil)

		_, err := newOllamaCompleter(gen, "llama3.2").Complete(ctx, testRequest())
		require.NoError(t, err)
		gen.AssertExpectations(t)
	})

	t.Run("sends the system prompt with its slots filled", func(t *testing.T) {
		gen := &mockOllamaGenerator{}
		gen.On("Generate", mock.Anything, mock.MatchedBy(func(req *ollamaGenerateRequest) bool {
			return req.System == `choose from ["a"]`
		})).Return(&ollamaGenerateResponse{Response: `{"a":"x"}`}, nil)

		req := testRequest()
		req.System, req.SystemData = "choose from {{cats}}", map[string]string{"cats": `["a"]`}
		_, err := newOllamaCompleter(gen, "llama3.2").Complete(context.Background(), req)
		require.NoError(t, err)
		gen.AssertExpectations(t)
	})

	t.Run("sends nothing when a slot has no data", func(t *testing.T) {
		gen := &mockOllamaGenerator{}
		req := testRequest()
		req.System, req.SystemData = "choose from {{cats}}", map[string]string{}
		_, err := newOllamaCompleter(gen, "llama3.2").Complete(context.Background(), req)
		assert.ErrorContains(t, err, "slots with no data")
		gen.AssertNotCalled(t, "Generate", mock.Anything, mock.Anything)
	})

	t.Run("returns the response as raw JSON", func(t *testing.T) {
		gen := &mockOllamaGenerator{}
		gen.On("Generate", mock.Anything, mock.Anything).Return(&ollamaGenerateResponse{Response: `{"a":"x"}`}, nil)

		raw, err := newOllamaCompleter(gen, "llama3.2").Complete(context.Background(), testRequest())
		require.NoError(t, err)
		assert.JSONEq(t, `{"a":"x"}`, string(raw))
	})

	t.Run("errors on non-JSON model output", func(t *testing.T) {
		gen := &mockOllamaGenerator{}
		gen.On("Generate", mock.Anything, mock.Anything).Return(&ollamaGenerateResponse{Response: "not json"}, nil)

		_, err := newOllamaCompleter(gen, "llama3.2").Complete(context.Background(), testRequest())
		assert.ErrorIs(t, err, errNotJSON)
	})
}

func TestOllamaCompleter_Info(t *testing.T) {
	assert.Equal(t, Info{Provider: "ollama", Model: "llama3.2"}, newOllamaCompleter(&mockOllamaGenerator{}, "llama3.2").Info())
}

func TestNewOllamaCompleter_InvalidHost(t *testing.T) {
	_, err := NewOllamaCompleter("://bad", "llama3.2")
	require.Error(t, err)
}
