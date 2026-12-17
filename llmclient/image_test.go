package llmclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each fixture is its format's signature and a few bytes more: enough to
// read as that format, which is all the checks look at. Their lengths make
// base64 pad, and the JPEG's encoding holds '/', so a test catches the URL
// or unpadded alphabet as well as no encoding at all.
var (
	pngImage  = Image{MediaType: "image/png", Data: []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")}
	jpegImage = Image{MediaType: "image/jpeg", Data: []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00")}
	webpImage = Image{MediaType: "image/webp", Data: []byte("RIFF\x24\x00\x00\x00WEBPVP8 ")}
)

// The fixtures in base64, worked out apart from the code under test.
const (
	pngBase64  = "iVBORw0KGgoAAAANSUhEUg=="
	jpegBase64 = "/9j/4AAQSkZJRgA="
	webpBase64 = "UklGRiQAAABXRUJQVlA4IA=="
)

// recordingServer is a provider that keeps every request body it is sent
// and answers each path with its body in answers.
type recordingServer struct {
	mu     sync.Mutex
	bodies []string
	url    string
}

func newRecordingServer(t *testing.T, answers map[string]string) *recordingServer {
	t.Helper()
	rs := &recordingServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		rs.mu.Lock()
		rs.bodies = append(rs.bodies, string(raw))
		rs.mu.Unlock()
		answer, ok := answers[r.URL.Path]
		if !assert.True(t, ok, "unexpected path %s", r.URL.Path) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	rs.url = srv.URL
	return rs
}

func (rs *recordingServer) sent() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]string(nil), rs.bodies...)
}

const (
	ollamaGenerateAnswer = `{"response":"{\"a\":\"x\"}","done":true}`
	ollamaChatAnswer     = `{"model":"llava","done":true,"done_reason":"stop","message":{"role":"assistant","content":"a total of 12.50"}}`
	openRouterAnswer     = `{"model":"openai/gpt-6-luna","choices":[{"message":{"content":"{\"a\":\"x\"}"},"finish_reason":"stop"}]}`
)

func ollamaImageServer(t *testing.T, opts ...Option) (*OllamaCompleter, *recordingServer) {
	t.Helper()
	rs := newRecordingServer(t, map[string]string{"/api/generate": ollamaGenerateAnswer, "/api/chat": ollamaChatAnswer})
	c, err := NewOllamaCompleter(rs.url, "llava", opts...)
	require.NoError(t, err)
	return c, rs
}

func openRouterImageServer(t *testing.T, opts ...Option) (*OpenRouterCompleter, *recordingServer) {
	t.Helper()
	rs := newRecordingServer(t, map[string]string{"/v1/chat/completions": openRouterAnswer})
	return NewOpenRouterCompleter(rs.url+"/v1", "test-key", "openai/gpt-6-luna", opts...), rs
}

func imageRequest() *Request {
	req := testRequest()
	req.User = "Read the receipt"
	req.Images = []Image{pngImage, jpegImage}
	return req
}

// imageConversation has an image in its first user message and a second
// user message without one, so a test sees images go only where they were.
func imageConversation() *ChatRequest {
	return &ChatRequest{
		System: "be helpful",
		Messages: []Message{
			{Role: RoleUser, Content: "What is on this receipt?", Images: []Image{webpImage}},
			{Role: RoleAssistant, Content: "A coffee."},
			{Role: RoleUser, Content: "And the total?"},
		},
	}
}

func TestOllamaCompleter_Images(t *testing.T) {
	t.Run("Complete sends the images, base64, alongside the prompt and schema", func(t *testing.T) {
		c, rs := ollamaImageServer(t)
		got, err := c.Complete(context.Background(), imageRequest())
		require.NoError(t, err)
		assert.JSONEq(t, `{"a":"x"}`, string(got))

		require.Len(t, rs.sent(), 1)
		assert.JSONEq(t, `{
			"model": "llava",
			"prompt": "Read the receipt",
			"suffix": "",
			"system": "be helpful",
			"template": "",
			"stream": false,
			"format": `+testSchema+`,
			"images": ["`+pngBase64+`", "`+jpegBase64+`"],
			"options": null
		}`, rs.sent()[0])
	})

	t.Run("Chat sends a user message's images in its images field", func(t *testing.T) {
		c, rs := ollamaImageServer(t)
		resp, err := c.Chat(context.Background(), imageConversation())
		require.NoError(t, err)
		assert.Equal(t, "a total of 12.50", resp.Message.Content)

		require.Len(t, rs.sent(), 1)
		assert.JSONEq(t, `{
			"model": "llava",
			"messages": [
				{"role": "system", "content": "be helpful"},
				{"role": "user", "content": "What is on this receipt?", "images": ["`+webpBase64+`"]},
				{"role": "assistant", "content": "A coffee."},
				{"role": "user", "content": "And the total?"}
			],
			"stream": false,
			"options": null
		}`, rs.sent()[0])
	})

	t.Run("a request without images sends no images field", func(t *testing.T) {
		c, rs := ollamaImageServer(t)
		_, err := c.Complete(context.Background(), testRequest())
		require.NoError(t, err)
		assert.NotContains(t, rs.sent()[0], `"images"`)
	})
}

func TestOpenRouterCompleter_Images(t *testing.T) {
	t.Run("Complete sends the text part then an image_url part per image, with the schema and policy", func(t *testing.T) {
		c, rs := openRouterImageServer(t, WithDataPolicy(StrictDataPolicy("azure")))
		got, err := c.Complete(context.Background(), imageRequest())
		require.NoError(t, err)
		assert.JSONEq(t, `{"a":"x"}`, string(got))

		require.Len(t, rs.sent(), 1)
		assert.JSONEq(t, `{
			"model": "openai/gpt-6-luna",
			"messages": [
				{"role": "system", "content": "be helpful"},
				{"role": "user", "content": [
					{"type": "text", "text": "Read the receipt"},
					{"type": "image_url", "image_url": {"url": "data:image/png;base64,`+pngBase64+`"}},
					{"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,`+jpegBase64+`"}}
				]}
			],
			"response_format": {"type": "json_schema", "json_schema": {"name": "test_schema", "strict": true, "schema": `+testSchema+`}},
			"provider": {"zdr": true, "data_collection": "deny", "only": ["azure"]}
		}`, rs.sent()[0])
	})

	t.Run("Chat sends a user message with images as parts, and the rest as strings", func(t *testing.T) {
		c, rs := openRouterImageServer(t)
		_, err := c.Chat(context.Background(), imageConversation())
		require.NoError(t, err)

		require.Len(t, rs.sent(), 1)
		assert.JSONEq(t, `{
			"model": "openai/gpt-6-luna",
			"messages": [
				{"role": "system", "content": "be helpful"},
				{"role": "user", "content": [
					{"type": "text", "text": "What is on this receipt?"},
					{"type": "image_url", "image_url": {"url": "data:image/webp;base64,`+webpBase64+`"}}
				]},
				{"role": "assistant", "content": "A coffee."},
				{"role": "user", "content": "And the total?"}
			]
		}`, rs.sent()[0])
	})

	t.Run("images without text send only the image parts", func(t *testing.T) {
		c, rs := openRouterImageServer(t)
		req := imageRequest()
		req.User = ""
		req.Images = []Image{pngImage}
		_, err := c.Complete(context.Background(), req)
		require.NoError(t, err)

		var body struct {
			Messages []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		require.NoError(t, json.Unmarshal([]byte(rs.sent()[0]), &body))
		assert.JSONEq(t, `[{"type": "image_url", "image_url": {"url": "data:image/png;base64,`+pngBase64+`"}}]`,
			string(body.Messages[1].Content))
	})
}

// sender is one way of sending a request with images, through one
// provider, so every bad image is shown to be refused by each.
type sender struct {
	name string
	send func(t *testing.T, img Image, opts ...Option) (*recordingServer, error)
}

func imageSenders() []sender {
	complete := func(newC func(*testing.T, ...Option) (Completer, *recordingServer)) func(*testing.T, Image, ...Option) (*recordingServer, error) {
		return func(t *testing.T, img Image, opts ...Option) (*recordingServer, error) {
			c, rs := newC(t, opts...)
			req := testRequest()
			req.Images = []Image{pngImage, img}
			_, err := c.Complete(context.Background(), req)
			return rs, err
		}
	}
	chat := func(newC func(*testing.T, ...Option) (Completer, *recordingServer)) func(*testing.T, Image, ...Option) (*recordingServer, error) {
		return func(t *testing.T, img Image, opts ...Option) (*recordingServer, error) {
			c, rs := newC(t, opts...)
			req := imageConversation()
			req.Messages[2].Images = []Image{img}
			_, err := c.(Chatter).Chat(context.Background(), req)
			return rs, err
		}
	}
	ollama := func(t *testing.T, opts ...Option) (Completer, *recordingServer) { return ollamaImageServer(t, opts...) }
	openRouter := func(t *testing.T, opts ...Option) (Completer, *recordingServer) {
		return openRouterImageServer(t, opts...)
	}
	return []sender{
		{"ollama Complete", complete(ollama)},
		{"ollama Chat", chat(ollama)},
		{"openrouter Complete", complete(openRouter)},
		{"openrouter Chat", chat(openRouter)},
	}
}

func TestImages_RefusedBeforeAnythingIsSent(t *testing.T) {
	// secret stands in for what an image shows: no error may quote it.
	const secret = "card 4111 1111 1111 1111"
	pngWith := func(n int) []byte {
		return append([]byte("\x89PNG\r\n\x1a\n"+secret), bytes.Repeat([]byte{0}, n)...)
	}
	cases := []struct {
		name    string
		img     Image
		opts    []Option
		wantErr string
	}{
		{"a media type not on the list", Image{MediaType: "image/gif", Data: []byte("GIF89a" + secret)}, nil,
			`media type "image/gif" is not one of`},
		{"a media type written another way", Image{MediaType: "IMAGE/PNG", Data: pngWith(0)}, nil,
			`media type "IMAGE/PNG" is not one of`},
		{"no media type", Image{Data: pngWith(0)}, nil, `media type "" is not one of`},
		{"no data", Image{MediaType: "image/png"}, nil, "image/png image has no data"},
		{"data that isn't the media type", Image{MediaType: "image/jpeg", Data: pngWith(0)}, nil,
			"data is not image/jpeg (it reads as image/png)"},
		{"over the limit given", Image{MediaType: "image/png", Data: pngWith(100)}, []Option{WithMaxImageBytes(100)},
			"(image/png) is 132 bytes, over the 100 byte limit"},
		{"over the default limit", Image{MediaType: "image/png", Data: pngWith(DefaultMaxImageBytes)}, nil,
			"over the 10485760 byte limit"},
		{"over the default limit, a limit below 1 keeping it", Image{MediaType: "image/png", Data: pngWith(DefaultMaxImageBytes)},
			[]Option{WithMaxImageBytes(0)}, "over the 10485760 byte limit"},
	}
	for _, s := range imageSenders() {
		for _, tc := range cases {
			t.Run(s.name+": "+tc.name, func(t *testing.T) {
				rs, err := s.send(t, tc.img, tc.opts...)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.NotContains(t, err.Error(), secret)
				assert.Empty(t, rs.sent(), "nothing is sent")
			})
		}
	}
}

func TestImages_AtTheLimitAreSent(t *testing.T) {
	img := Image{MediaType: "image/png", Data: append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 92)...)}
	for _, s := range imageSenders() {
		t.Run(s.name, func(t *testing.T) {
			rs, err := s.send(t, img, WithMaxImageBytes(100))
			require.NoError(t, err)
			assert.Len(t, rs.sent(), 1)
		})
	}
}

func TestChatRequest_Validate_ImagesOnlyOnUserMessages(t *testing.T) {
	for _, role := range []Role{RoleAssistant, RoleTool} {
		t.Run(string(role), func(t *testing.T) {
			req := chatRequest()
			for i := range req.Messages {
				if req.Messages[i].Role == role {
					req.Messages[i].Images = []Image{pngImage}
				}
			}
			err := req.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "only a user message has images")
		})
	}
}

func TestRequest_Validate(t *testing.T) {
	assert.NoError(t, testRequest().Validate(), "no images")
	assert.NoError(t, imageRequest().Validate())

	req := imageRequest()
	req.Images = append(req.Images, Image{MediaType: "image/png"})
	err := req.Validate()
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "llmclient: image 2: "), err.Error())
}
