package llmclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// echoed stands for request text a provider quoted back in its error:
// an invented name and an ACMA phone number for fiction.
const echoed = "Rosalind Fakename 0491 570 156"

type loggedRecord struct {
	ctx    context.Context
	record slog.Record
}

// recordingHandler keeps every record, and the context it was logged
// under, so a test can check both.
type recordingHandler struct {
	mu      sync.Mutex
	records []loggedRecord
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler            { return h }

func (h *recordingHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, loggedRecord{ctx: ctx, record: r})
	return nil
}

func (h *recordingHandler) all() []loggedRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]loggedRecord(nil), h.records...)
}

func attrs(r slog.Record) map[string]any {
	out := map[string]any{}
	r.Attrs(func(a slog.Attr) bool {
		out[a.Key] = a.Value.Any()
		return true
	})
	return out
}

// assertProviderFailure checks err is the ProviderError want, with no
// trace of the echoed text, and that the handler got exactly one warning,
// under the caller's context, whose body holds it.
func assertProviderFailure(t *testing.T, err error, want *ProviderError, h *recordingHandler, wantBody string) {
	t.Helper()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), echoed)
	var pe *ProviderError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, want, pe)

	records := h.all()
	require.Len(t, records, 1)
	assert.Equal(t, slog.LevelWarn, records[0].record.Level)
	assert.Equal(t, "caller", records[0].ctx.Value(ctxKey{}))
	got := attrs(records[0].record)
	assert.Equal(t, wantBody, got["body"])
	assert.Equal(t, false, got["body_truncated"])
	assert.Equal(t, int64(want.Status), got["status"])
	assert.Equal(t, want.Code, got["code"])
	assert.Equal(t, want.Provider, got["provider"])
}

func callerCtx() context.Context {
	return context.WithValue(context.Background(), ctxKey{}, "caller")
}

func TestOpenRouterCompleter_ProviderErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   *ProviderError
	}{
		{
			name:   "an error status with OpenRouter's numeric code",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":400,"message":"Invalid input: ` + echoed + `"}}`,
			want:   &ProviderError{Provider: "openrouter", Status: http.StatusBadRequest, Code: "400"},
		},
		{
			name:   "an error status with a word code",
			status: http.StatusUnauthorized,
			body:   `{"error":{"code":"invalid_api_key","message":"` + echoed + `"}}`,
			want:   &ProviderError{Provider: "openrouter", Status: http.StatusUnauthorized, Code: "invalid_api_key"},
		},
		{
			name:   "an error status whose code is free text",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":"` + echoed + `","message":"bad"}}`,
			want:   &ProviderError{Provider: "openrouter", Status: http.StatusBadRequest},
		},
		{
			name:   "an error status with a body that isn't JSON",
			status: http.StatusBadGateway,
			body:   "upstream said: " + echoed,
			want:   &ProviderError{Provider: "openrouter", Status: http.StatusBadGateway},
		},
		{
			name:   "an error status with JSON that names no error",
			status: http.StatusBadGateway,
			body:   `{"detail":"` + echoed + `"}`,
			want:   &ProviderError{Provider: "openrouter", Status: http.StatusBadGateway},
		},
		{
			name:   "an error status whose body only partly parses",
			status: http.StatusBadGateway,
			body:   `{"error":{"code":"half_read"},"model":5}`,
			want:   &ProviderError{Provider: "openrouter", Status: http.StatusBadGateway},
		},
		{
			name:   "a 200 carrying an error",
			status: http.StatusOK,
			body:   `{"error":{"code":502,"message":"provider rejected: ` + echoed + `"}}`,
			want:   &ProviderError{Provider: "openrouter", Code: "502"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()

			h := &recordingHandler{}
			_, err := NewOpenRouterCompleter(srv.URL, "test-key", "some-model", WithLogHandler(h)).Complete(callerCtx(), testRequest())
			assertProviderFailure(t, err, tt.want, h, tt.body)
		})
	}

	t.Run("caps the logged body", func(t *testing.T) {
		body := `{"error":{"message":"` + strings.Repeat("x", maxLoggedBody) + echoed + `"}}`
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.Anything).Return(jsonResponse(http.StatusBadRequest, body), nil)

		h := &recordingHandler{}
		_, err := newOpenRouterCompleter(doer, "https://example.test/v1", "k", "m", WithLogHandler(h)).Complete(context.Background(), testRequest())
		require.Error(t, err)
		records := h.all()
		require.Len(t, records, 1)
		got := attrs(records[0].record)
		assert.Equal(t, body[:maxLoggedBody], got["body"])
		assert.Equal(t, true, got["body_truncated"])
	})

	t.Run("logs a body at the cap whole", func(t *testing.T) {
		body := strings.Repeat("x", maxLoggedBody)
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.Anything).Return(jsonResponse(http.StatusBadRequest, body), nil)

		h := &recordingHandler{}
		_, err := newOpenRouterCompleter(doer, "https://example.test/v1", "k", "m", WithLogHandler(h)).Complete(context.Background(), testRequest())
		require.Error(t, err)
		records := h.all()
		require.Len(t, records, 1)
		got := attrs(records[0].record)
		assert.Equal(t, body, got["body"])
		assert.Equal(t, false, got["body_truncated"])
	})

	t.Run("fails the same without a handler", func(t *testing.T) {
		doer := &mockHTTPDoer{}
		doer.On("Do", mock.Anything).Return(jsonResponse(http.StatusBadRequest, echoed), nil)

		_, err := newOpenRouterCompleter(doer, "https://example.test/v1", "k", "m").Complete(context.Background(), testRequest())
		var pe *ProviderError
		assert.ErrorAs(t, err, &pe)
	})
}

func TestOllamaCompleter_ProviderErrors(t *testing.T) {
	tests := []struct {
		name     string
		genErr   error
		want     *ProviderError
		wantBody string
	}{
		{
			name:     "a status error",
			genErr:   &ollamaStatusError{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Message: echoed},
			want:     &ProviderError{Provider: "ollama", Status: http.StatusBadRequest},
			wantBody: "400 Bad Request: " + echoed,
		},
		{
			name:     "an authorization error",
			genErr:   &ollamaStatusError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"},
			want:     &ProviderError{Provider: "ollama", Status: http.StatusUnauthorized},
			wantBody: "401 Unauthorized",
		},
		{
			// An error in a successful response, or a line that isn't JSON.
			name:     "the server's text in a stream error",
			genErr:   &ollamaStreamError{text: echoed},
			want:     &ProviderError{Provider: "ollama"},
			wantBody: echoed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gen := &mockOllamaGenerator{}
			gen.On("Generate", mock.Anything, mock.Anything).Return(nil, tt.genErr)

			h := &recordingHandler{}
			_, err := newOllamaCompleter(gen, "llama3.2", WithLogHandler(h)).Complete(callerCtx(), testRequest())
			assertProviderFailure(t, err, tt.want, h, tt.wantBody)
		})
	}

	t.Run("a status error from a real server", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"`+echoed+`"}`)
		}))
		defer srv.Close()

		h := &recordingHandler{}
		c, err := NewOllamaCompleter(srv.URL, "llama3.2", WithLogHandler(h))
		require.NoError(t, err)
		_, err = c.Complete(callerCtx(), testRequest())
		assertProviderFailure(t, err, &ProviderError{Provider: "ollama", Status: http.StatusBadRequest}, h, "400 Bad Request: "+echoed)
	})

	// Not reaching the server holds none of its text, and callers need the
	// cause (a deadline, say) to tell it apart from a refusal.
	for name, genErr := range map[string]error{
		"a transport error": &url.Error{Op: "Post", URL: "http://localhost:11434/api/generate", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}},
		"the context's own": context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			gen := &mockOllamaGenerator{}
			gen.On("Generate", mock.Anything, mock.Anything).Return(nil, genErr)

			h := &recordingHandler{}
			_, err := newOllamaCompleter(gen, "llama3.2", WithLogHandler(h)).Complete(context.Background(), testRequest())
			assert.ErrorIs(t, err, genErr)
			var pe *ProviderError
			assert.False(t, errors.As(err, &pe))
			assert.Empty(t, h.all())
		})
	}
}

func TestProviderError_Text(t *testing.T) {
	for want, e := range map[string]*ProviderError{
		"llmclient: p request failed":                             {Provider: "p"},
		"llmclient: p request failed: status 400":                 {Provider: "p", Status: 400},
		"llmclient: p request failed: code 502":                   {Provider: "p", Code: "502"},
		"llmclient: p request failed: status 401: code bad_token": {Provider: "p", Status: 401, Code: "bad_token"},
	} {
		assert.Equal(t, want, e.Error())
	}
}

func TestProviderCode(t *testing.T) {
	for raw, want := range map[string]string{
		`429`:                               "429",
		`"rate_limited"`:                    "rate_limited",
		`"two words"`:                       "",
		strings.Repeat("9", 65):             "",
		`"` + strings.Repeat("a", 65) + `"`: "",
		`{}`:                                "",
		`null`:                              "",
		``:                                  "",
	} {
		assert.Equal(t, want, providerCode(json.RawMessage(raw)), raw)
	}
}
