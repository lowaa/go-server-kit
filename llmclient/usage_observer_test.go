package llmclient

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestUsageObserver_OpenRouterComplete(t *testing.T) {
	doer := &mockHTTPDoer{}
	doer.On("Do", mock.Anything).Return(jsonResponse(http.StatusOK,
		`{"model":"answering/model","choices":[{"message":{"content":"{\"a\":\"x\"}"}}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18,"cost":0.0025}}`), nil)

	var got []*CallUsage
	ctx := WithUsageObserver(context.Background(), func(u *CallUsage) { got = append(got, u) })
	_, err := newOpenRouterCompleter(doer, "https://example.test/v1", "k", "asked/model").Complete(ctx, testRequest())
	require.NoError(t, err)

	require.Len(t, got, 1)
	assert.Equal(t, "answering/model", got[0].Model)
	assert.Equal(t, 11, got[0].Usage.PromptTokens)
	assert.Equal(t, 7, got[0].Usage.CompletionTokens)
	require.NotNil(t, got[0].Usage.CostMicros)
	assert.EqualValues(t, 2500, *got[0].Usage.CostMicros)
}

func TestUsageObserver_OllamaComplete(t *testing.T) {
	gen := &mockOllamaGenerator{}
	gen.On("Generate", mock.Anything, mock.Anything).Return(&ollamaGenerateResponse{
		Response: `{"a":"x"}`, PromptEvalCount: 5, EvalCount: 3}, nil)

	var got []*CallUsage
	ctx := WithUsageObserver(context.Background(), func(u *CallUsage) { got = append(got, u) })
	_, err := newOllamaCompleter(gen, "llama3.2").Complete(ctx, testRequest())
	require.NoError(t, err)

	require.Len(t, got, 1)
	assert.Equal(t, 5, got[0].Usage.PromptTokens)
	assert.Equal(t, 3, got[0].Usage.CompletionTokens)
	assert.Nil(t, got[0].Usage.CostMicros)
}

func TestUsageObserver_NoObserverIsFine(t *testing.T) {
	gen := &mockOllamaGenerator{}
	gen.On("Generate", mock.Anything, mock.Anything).Return(&ollamaGenerateResponse{Response: `{"a":"x"}`}, nil)
	_, err := newOllamaCompleter(gen, "llama3.2").Complete(context.Background(), testRequest())
	require.NoError(t, err)
}

func TestUsageObserver_ANilObserverIsNone(t *testing.T) {
	assert.NotPanics(t, func() { ReportUsage(WithUsageObserver(context.Background(), nil), &CallUsage{}) })
}
