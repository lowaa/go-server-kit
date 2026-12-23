package llmclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// The wire types below are the parts of Ollama's /api/generate and
// /api/chat this package uses, with the field names, order and omitempty
// of Ollama's own Go client (github.com/ollama/ollama/api, v0.23.0), so a
// server is sent what that client sent. Fields that client sent zero
// (suffix, template, options) are kept: dropping them is a change to the
// request that nothing here needs.

type ollamaGenerateRequest struct {
	Model    string          `json:"model"`
	Prompt   string          `json:"prompt"`
	Suffix   string          `json:"suffix"`
	System   string          `json:"system"`
	Template string          `json:"template"`
	Stream   *bool           `json:"stream,omitempty"`
	Format   json.RawMessage `json:"format,omitempty"`
	Images   [][]byte        `json:"images,omitempty"`
	Options  map[string]any  `json:"options"`
	Think    *bool           `json:"think,omitempty"`
}

type ollamaChatRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
	Stream   *bool           `json:"stream,omitempty"`
	Tools    []ollamaTool    `json:"tools,omitempty"`
	Options  map[string]any  `json:"options"`
	Think    *bool           `json:"think,omitempty"`
}

type ollamaMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	Images     [][]byte         `json:"images,omitempty"`
	ToolCalls  []ollamaToolCall `json:"tool_calls,omitempty"`
	ToolName   string           `json:"tool_name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type ollamaToolCall struct {
	ID       string                 `json:"id,omitempty"`
	Function ollamaToolCallFunction `json:"function"`
}

type ollamaToolCallFunction struct {
	Index     int                `json:"index"`
	Name      string             `json:"name"`
	Arguments orderedObject[any] `json:"arguments"`
}

type ollamaTool struct {
	Type     string             `json:"type"`
	Function ollamaToolFunction `json:"function"`
}

type ollamaToolFunction struct {
	Name        string               `json:"name"`
	Description string               `json:"description,omitempty"`
	Parameters  ollamaToolParameters `json:"parameters"`
}

// ollamaToolParameters and ollamaToolProperty are typed, as Ollama's are:
// a schema keyword they don't name is dropped, not sent.
type ollamaToolParameters struct {
	Type       string                             `json:"type"`
	Defs       any                                `json:"$defs,omitempty"`
	Items      any                                `json:"items,omitempty"`
	Required   []string                           `json:"required,omitempty"`
	Properties *orderedObject[ollamaToolProperty] `json:"properties"`
}

type ollamaToolProperty struct {
	AnyOf       []ollamaToolProperty               `json:"anyOf,omitempty"`
	Type        ollamaPropertyType                 `json:"type,omitempty"`
	Items       any                                `json:"items,omitempty"`
	Description string                             `json:"description,omitempty"`
	Enum        []any                              `json:"enum,omitempty"`
	Properties  *orderedObject[ollamaToolProperty] `json:"properties,omitempty"`
	Required    []string                           `json:"required,omitempty"`
}

// ollamaPropertyType is a schema's "type": one name or a list of them.
type ollamaPropertyType []string

func (pt *ollamaPropertyType) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*pt = []string{s}
		return nil
	}
	var a []string
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*pt = a
	return nil
}

func (pt ollamaPropertyType) MarshalJSON() ([]byte, error) {
	if len(pt) == 1 {
		return json.Marshal(pt[0])
	}
	return json.Marshal([]string(pt))
}

type ollamaGenerateResponse struct {
	Response        string `json:"response"`
	PromptEvalCount int    `json:"prompt_eval_count"`
	EvalCount       int    `json:"eval_count"`
}

type ollamaChatResponse struct {
	Model           string        `json:"model"`
	Message         ollamaMessage `json:"message"`
	Done            bool          `json:"done"`
	DoneReason      string        `json:"done_reason"`
	PromptEvalCount int           `json:"prompt_eval_count"`
	EvalCount       int           `json:"eval_count"`
}

// orderedObject is a JSON object that keeps its members' order. Tool
// parameters and arguments are shown to the model in the order they are
// sent, so reordering them (as a Go map would, by key) changes the prompt.
type orderedObject[V any] struct {
	members []orderedMember[V]
	// null is whether it was read from JSON null rather than an object.
	null bool
}

type orderedMember[V any] struct {
	key   string
	value V
}

// UnmarshalJSON takes an object, or null (which it records). A key given
// twice keeps its first place and its last value.
func (o *orderedObject[V]) UnmarshalJSON(data []byte) error {
	o.members, o.null = nil, false
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err == nil && tok == nil {
		o.null = true
		return nil
	}
	if err != nil || tok != json.Delim('{') {
		return errors.New("llmclient: not a JSON object")
	}
	index := map[string]int{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := tok.(string) // inside an object a token here is always a key
		var value V
		if err := dec.Decode(&value); err != nil {
			return err
		}
		if i, ok := index[key]; ok {
			o.members[i].value = value
			continue
		}
		index[key] = len(o.members)
		o.members = append(o.members, orderedMember[V]{key: key, value: value})
	}
	return nil
}

// MarshalJSON writes {} for an object never set: Ollama's client sends
// arguments that way when a call has none.
func (o orderedObject[V]) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, m := range o.members {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, _ := json.Marshal(m.key) // a string always marshals
		value, err := json.Marshal(m.value)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

const (
	// maxOllamaAnswerBytes bounds a response: its one line, as Ollama's
	// client did, and its lines together when the server streams anyway,
	// which that client left unbounded.
	maxOllamaAnswerBytes = 8 << 20
	// maxOllamaErrorBytes bounds what is read of an error response. Only
	// its first line is used, and only maxLoggedBody of that is logged.
	maxOllamaErrorBytes = 64 << 10
)

// ollamaStatusError is an error status from the server. Its text is what
// Ollama's client gave (and so what is logged): the status, then the
// server's message. Message stays empty for a 401 whose body is JSON, as
// that client left it out.
type ollamaStatusError struct {
	StatusCode int
	Status     string
	Message    string
}

func (e *ollamaStatusError) Error() string {
	switch {
	case e.Status != "" && e.Message != "":
		return e.Status + ": " + e.Message
	case e.Status != "":
		return e.Status
	case e.Message != "":
		return e.Message
	default:
		return "something went wrong, please see the ollama server logs for details"
	}
}

// ollamaErrorBody is how Ollama's server reports an error. SigninURL is
// unused but kept: a line it doesn't fit is not read as this, as by
// Ollama's client.
type ollamaErrorBody struct {
	Error     string `json:"error"`
	SigninURL string `json:"signin_url"`
}

// ollamaStreamError is an error line in a response, or a line that isn't
// JSON: the server's own text, which can quote the request.
type ollamaStreamError struct{ text string }

func (e *ollamaStreamError) Error() string { return e.text }

var errAnswerTooLong = errors.New("llmclient: ollama's answer is over the size limit")

// ollamaClient speaks the two endpoints of Ollama's API this package uses.
// It never signs requests: a self-hosted server doesn't check signatures,
// and reaches ollama.com's cloud models with a key of its own.
type ollamaClient struct {
	generateURL string
	chatURL     string
	http        *http.Client
}

func newOllamaClient(base *url.URL, httpClient *http.Client) *ollamaClient {
	return &ollamaClient{
		generateURL: base.JoinPath("api", "generate").String(),
		chatURL:     base.JoinPath("api", "chat").String(),
		http:        httpClient,
	}
}

func (c *ollamaClient) Generate(ctx context.Context, req *ollamaGenerateRequest, fn func(*ollamaGenerateResponse) error) error {
	return c.stream(ctx, c.generateURL, req, func(line []byte) error {
		var resp ollamaGenerateResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			return err
		}
		return fn(&resp)
	})
}

func (c *ollamaClient) Chat(ctx context.Context, req *ollamaChatRequest, fn func(*ollamaChatResponse) error) error {
	return c.stream(ctx, c.chatURL, req, func(line []byte) error {
		var resp ollamaChatResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			return err
		}
		return fn(&resp)
	})
}

// stream posts body to endpoint and hands fn each line of the answer: one, or
// one a chunk when the server streams.
func (c *ollamaClient) stream(ctx context.Context, endpoint string, body any, fn func([]byte) error) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-ndjson")
	// No User-Agent of Ollama's: this is not its CLI, and the server
	// treats requests alike whatever they claim to be.
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= http.StatusBadRequest {
		return statusError(resp)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxOllamaAnswerBytes)
	read := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		if read += len(line); read > maxOllamaAnswerBytes {
			return errAnswerTooLong
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var errLine ollamaErrorBody
		if err := json.Unmarshal(line, &errLine); err != nil {
			return &ollamaStreamError{text: string(line)}
		}
		if errLine.Error != "" {
			return &ollamaStreamError{text: errLine.Error}
		}
		if err := fn(line); err != nil {
			return err
		}
	}
	// A line over the limit, or the connection failing mid-answer, is not
	// the end of the answer.
	return scanner.Err()
}

// statusError reads the server's message from the first line of an error
// response, as Ollama's client did: the "error" member of a JSON object,
// or the line itself.
func statusError(resp *http.Response) error {
	e := &ollamaStatusError{StatusCode: resp.StatusCode, Status: resp.Status}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOllamaErrorBytes))
	if err != nil {
		return fmt.Errorf("%w (reading the response: %w)", e, err)
	}
	line, _, _ := bytes.Cut(raw, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	var body ollamaErrorBody
	switch {
	case json.Unmarshal(line, &body) != nil:
		e.Message = string(line)
	case resp.StatusCode != http.StatusUnauthorized:
		e.Message = body.Error
	}
	return e
}
