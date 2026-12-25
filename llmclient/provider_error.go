package llmclient

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
)

// ProviderError is a provider refusing or failing a request. It carries
// only the status and the provider's error code, never the provider's
// message or response body: a provider can echo the request back in
// those (some quote the offending input in a 4xx), and an error's text
// ends up in places that outlive a log, such as a job's stored error. The
// body goes to the Completer's log handler instead (see WithLogHandler).
type ProviderError struct {
	Provider string
	// Status is the HTTP status, or 0 when the provider reported the error
	// in a successful response.
	Status int
	// Code is the provider's error code, empty when it gave none or gave
	// one that doesn't look like a code.
	Code string
}

func (e *ProviderError) Error() string {
	msg := fmt.Sprintf("llmclient: %s request failed", e.Provider)
	if e.Status != 0 {
		msg += fmt.Sprintf(": status %d", e.Status)
	}
	if e.Code != "" {
		msg += ": code " + e.Code
	}
	return msg
}

// safeCodeRe is what a provider's error code is allowed to look like to be
// put in an error. Codes are identifiers (OpenRouter's are numbers,
// OpenAI-style ones words like "invalid_api_key"); anything else could be
// free text.
var safeCodeRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// providerCode is raw (a JSON error code, number or string) if it looks
// like a code, else "".
func providerCode(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil && safeCodeRe.MatchString(n.String()) {
		return n.String()
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil && safeCodeRe.MatchString(s) {
		return s
	}
	return ""
}

// maxLoggedBody caps the provider's response in a log record: enough for
// any error a provider sends, short of a whole echoed request.
const maxLoggedBody = 4 << 10

// maxAnswerBytes bounds a provider's response. For Ollama: an answer's one
// line, as Ollama's client did, and its lines together when the server
// streams anyway, which that client left unbounded. For OpenRouter: the
// whole body, whose base URL can be any server's.
const maxAnswerBytes = 8 << 20

type options struct {
	logHandler    slog.Handler
	dataPolicy    *DataPolicy
	maxImageBytes int
	noThinking    bool
	httpClient    *http.Client
}

// Option configures a Completer's constructor.
type Option func(*options)

// WithLogHandler is where a provider's error responses go, body and all
// (capped), at warn level, so they can be debugged without being in the
// error. The handler must be one whose records may hold request text: logs
// that rotate away, not a durable store. Discarded unless given.
func WithLogHandler(h slog.Handler) Option {
	return func(o *options) { o.logHandler = h }
}

// WithDataPolicy restricts which of OpenRouter's providers every request
// may reach (see DataPolicy). Only the OpenRouter completer routes between
// providers, so NewOllamaCompleter refuses it rather than ignore it.
// The policy is copied, so changing p afterwards changes nothing sent.
func WithDataPolicy(p *DataPolicy) Option {
	return func(o *options) { o.dataPolicy = p.clone() }
}

// WithMaxImageBytes is the largest image, in bytes before encoding, a
// request may carry; DefaultMaxImageBytes unless given. A request with a
// larger one is refused before anything is sent. n below 1 keeps the
// default.
func WithMaxImageBytes(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.maxImageBytes = n
		}
	}
}

// WithoutThinking has Ollama's model answer without thinking first: every
// request says "think": false. Some models that can think do so at length
// unless told not to. Unless given, the field is not sent and the server
// decides. Only the Ollama completer sends it; the OpenRouter completer
// ignores it.
func WithoutThinking() Option {
	return func(o *options) { o.noThinking = true }
}

// WithHTTPClient is the client requests go through; http.DefaultClient
// unless given (or given nil). Neither sets a timeout of its own: a call
// lasts as long as its context, so a client with one bounds every call
// with it, a generation that legitimately takes minutes included.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) { o.httpClient = c }
}

func applyOptions(opts []Option) *options {
	o := &options{logHandler: slog.DiscardHandler, maxImageBytes: DefaultMaxImageBytes}
	for _, opt := range opts {
		opt(o)
	}
	if o.logHandler == nil {
		o.logHandler = slog.DiscardHandler
	}
	if o.httpClient == nil {
		o.httpClient = http.DefaultClient
	}
	return o
}

// providerFailure logs a provider's error response under ctx (so a
// trace-aware handler joins it to the caller's own error log) and returns
// the error that stands for it.
func providerFailure(ctx context.Context, logger *slog.Logger, model string, e *ProviderError, body string) *ProviderError {
	truncated := len(body) > maxLoggedBody
	if truncated {
		body = body[:maxLoggedBody]
	}
	logger.WarnContext(ctx, "llmclient: provider error response",
		"provider", e.Provider, "model", model, "status", e.Status, "code", e.Code,
		"body", body, "body_truncated", truncated)
	return e
}
