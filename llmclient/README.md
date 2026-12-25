# llmclient

Package `llmclient` asks an LLM for structured JSON -- a system prompt and
the user's text (and images, if any) go in with a JSON Schema, and
schema-constrained JSON comes back -- and runs one turn at a time of a tool-calling conversation (see Chat
below).

```sh
go get github.com/lowaa/go-server-kit
```

What the JSON means is the caller's business -- an invoice's line items, a
support ticket's fields -- so a new provider is one more `Completer` rather
than a change to every caller.

## API

| Name | What it is |
|---|---|
| `Request` | One completion: `System` (with `{{name}}` slots filled from `SystemData`), `User`, `Images`, `SchemaName`, `Schema`; `Validate()` checks its images |
| `Image` | An image shown to the model with the user's text: `MediaType` (`image/jpeg`, `image/png` or `image/webp`) and `Data` (see Images below) |
| `Completer` | `Complete(ctx, *Request) (json.RawMessage, error)` and `Info()` |
| `Info` | The provider and model a `Completer` sends every request to, and whether requests are de-identified (`Deidentified`, `Redactor`) -- record it with each result |
| `UnrestoredError` | A de-identified answer with values still holding tokens; `Blanked()` is the answer with those values null |
| `ProviderError` | A provider refusing or failing a request: `Provider`, `Status`, `Code` only -- never its message or body, which can echo the request |
| `NewOpenRouterCompleter(baseURL, apiKey, model, opts...)` | OpenRouter's strict structured outputs; `DefaultOpenRouterBaseURL` for OpenRouter itself, another base URL for a stand-in speaking the same API (a mock in an e2e stack, say) |
| `NewOllamaCompleter(host, model, opts...)` | A self-hosted Ollama server's structured outputs (see Ollama below) |
| `Chatter` | `Chat(ctx, *ChatRequest) (*ChatResponse, error)` and `Info()`: one turn of a conversation, with tools. Both completers implement it |
| `ChatRequest`, `Message`, `Tool`, `ToolCall` | The conversation so far (user messages, which may carry `Images`, assistant and tool-result messages), the tools on offer (name, description, JSON Schema parameters), and what the assistant asked for (id, name, JSON arguments) |
| `ChatResponse` | The assistant's `Message` (text, tool calls, or both), `Usage`, the `Model` the provider reports, `FinishReason`, and `Unrestored` (de-identification, below) |
| `WithLogHandler(h)` | Where a provider's error responses go, body and all (capped at 4 KiB), at warn level; discarded unless given |
| `WithDataPolicy(p)`, `DataPolicy`, `StrictDataPolicy(providers...)` | Which of OpenRouter's providers every request may reach: zero data retention, no data collection, an allow-list (see below). The Ollama completer refuses it |
| `WithMaxImageBytes(n)`, `DefaultMaxImageBytes` | The largest image a request may carry, in bytes before encoding; 10 MiB unless given |
| `WithHTTPClient(c)` | The `*http.Client` both completers send through; `http.DefaultClient` unless given |
| `WithoutThinking()` | Tells Ollama's model not to think before it answers (see Ollama below). The OpenRouter completer ignores it |
| `ErrNoProviderForDataPolicy`, `DataPolicyError` | OpenRouter finding no provider that serves the model under the policy |

```go
completer := llmclient.NewOpenRouterCompleter(llmclient.DefaultOpenRouterBaseURL, apiKey, model)
raw, err := completer.Complete(ctx, &llmclient.Request{
	System:     "Extract the invoice's line items from the user's text.",
	User:       userText, // anything a user typed goes here, never in System
	SchemaName: "invoice",
	Schema:     schema, // written for strict mode
})
```

Data of the user's that the instructions need goes in `SystemData`, at a
`{{name}}` slot in `System`, rather than written into `System`: then it
can be de-identified without touching the instructions.

```go
req := &llmclient.Request{
	System:     "Choose one of these categories: {{categories}}.",
	SystemData: map[string]string{"categories": categoriesJSON},
	User:       userText,
	...
}
```

Schemas must be written for strict mode: every object lists all of its
properties in `required` and sets `"additionalProperties": false`.
`Complete` only checks the response is JSON; callers decode it into their
own types and validate what they act on.

A provider's error response can quote the request back, so its body is
kept out of the error (whose text often outlives logs, stored with a job's
record, say)
and logged instead, to the handler `WithLogHandler` gives, under the
caller's context so a trace-aware handler joins it to the caller's log.
Give it a handler whose records may hold request text: logs that rotate
away, not a durable store.

A call lasts as long as its context: neither completer sets a timeout, as
a generation can take minutes, so pass a context with a deadline (or a
client with a timeout, through `WithHTTPClient`). An answer over 8 MiB is
refused as an error rather than held in memory, from either completer.

## Images

A request can show the model images with the user's text -- a photo of a
receipt, a scanned form -- and still get schema-constrained JSON back. The
model must be one that takes images: one that doesn't fails as a
`ProviderError`.

```go
completer := llmclient.NewOpenRouterCompleter(llmclient.DefaultOpenRouterBaseURL, apiKey, visionModel,
	llmclient.WithMaxImageBytes(5<<20)) // optional; 10 MiB by default
raw, err := completer.Complete(ctx, &llmclient.Request{
	System:     "Extract the receipt's merchant, date and total from the image.",
	User:       "Here is my receipt.",
	Images:     []llmclient.Image{{MediaType: "image/jpeg", Data: photo}},
	SchemaName: "receipt",
	Schema:     schema,
})
```

In a conversation, a user `Message` carries `Images` the same way; no
other message may.

- **Checked before anything is sent**: the media type is exactly
  `image/jpeg`, `image/png` or `image/webp`; the data is not empty, reads
  as that type (its magic bytes, since Ollama is sent no media type), and
  is no larger than the completer's limit. Errors name the image and its
  media type, never its bytes.
- **OpenRouter**: the user message's content becomes parts, the text first
  and then an `image_url` part per image with a base64 `data:` URL.
  Structured outputs and the data policy are sent as without images; a
  message without images keeps its content a plain string.
- **Ollama**: images go base64 in the request's `images` (`Complete`, on
  `/api/generate`) or the user message's `images` (`Chat`).
- **De-identification refuses images**: an image can't be stripped of the
  identifiers in it, so `deidentifying`'s completer and chatter return
  `deidentifying.ErrImagesNotDeidentified` and send nothing (see below).
- Preparing an image (resizing, rotating, rendering a PDF page) is the
  caller's: it is sent as given.

## Chat

`Chat` is one turn: the client sends the conversation and returns the
assistant's next message. Running the tools it asks for and asking again
with their results is the caller's loop, so the caller decides which tools
run, how many rounds are allowed and what a tool result may hold.

```go
chatter := llmclient.NewOpenRouterCompleter(baseURL, apiKey, "openai/gpt-6-luna",
	llmclient.WithDataPolicy(llmclient.StrictDataPolicy("azure")))
req := &llmclient.ChatRequest{
	System:   "Answer from the user's own data.",
	Messages: history, // ends with a user message or tool results
	Tools: []llmclient.Tool{{Name: "find_events", Description: "...", Parameters: schema}},
}
for range maxRounds {
	resp, err := chatter.Chat(ctx, req)
	if err != nil { ... }
	req.Messages = append(req.Messages, resp.Message)
	if len(resp.Message.ToolCalls) == 0 {
		break // resp.Message.Content is the answer
	}
	for _, call := range resp.Message.ToolCalls {
		result := runTool(call) // validate call.Arguments: they are the model's
		req.Messages = append(req.Messages, llmclient.Message{
			Role: llmclient.RoleTool, ToolCallID: call.ID, Content: result})
	}
}
```

- `System` and `SystemData` are as for `Request`. A request is checked
  before anything is sent (`ChatRequest.Validate`): roles, a tool result
  answering an earlier call, tool names, parameters being a schema object.
- `ToolCall.Arguments` is checked to be a JSON object, not against the
  tool's schema: validate them before acting. An answer with neither text
  nor tool calls, or tool arguments that are not a JSON object, is an
  error that quotes none of the model's text.
- `ChatResponse.Model` is what the provider reports answered, which can
  differ from the model asked for; `Usage` is zero if it reported none, and
  its `CostMicros` is what OpenRouter says it charged (nil when it doesn't).
- Errors are `ProviderError` and `DataPolicyError`, as for `Complete`.
- Ollama: tool parameters are typed, as by Ollama's own client, so a
  schema keeps only the keywords it models (types, descriptions, enums,
  `anyOf`, `required`, nested `properties` and `items`); a call without
  an id gets a random `ollama_call_<hex>`.
- Streaming is not supported.

### Tools under a data policy

With tools, an OpenRouter request also sends `provider.require_parameters:
true`, so OpenRouter routes only to a provider that supports `tools`;
without it a provider that ignores them could be picked and the model would
answer without calling anything. When none of the policy's providers can
(or none serves the model), OpenRouter answers 404 and `Chat` returns a
`*DataPolicyError`, as for `Complete`.

Checked against OpenRouter on 2026-10-04: `openai/gpt-6-luna` under
`StrictDataPolicy("azure")` (`zdr`, `data_collection: deny`, `only:
["azure"]`, `require_parameters`) is served by Azure and accepts tool
requests -- it returned a tool call for a first turn and a text answer once
given the tool result, with usage and the model reported. OpenRouter's
`/models` lists `tools` among its supported parameters, and
`/endpoints/zdr` lists Azure endpoints for it (`azure`, `azure/eu`,
`azure/us`). Re-check with those two endpoints before choosing another
model; support for tools is per model.

## Ollama

`NewOllamaCompleter` talks to an Ollama server over its HTTP API
(`/api/generate`, `/api/chat`) with a small client of its own, not
`github.com/ollama/ollama/api`: that module is the whole Ollama server,
and its advisories came with it. Requests carry what Ollama's client sent
for the same calls.

It is for a self-hosted server, at the host it is given. Requests are
never signed: `OLLAMA_AUTH` and `~/.ollama/id_ed25519` are not read, and
`https://ollama.com` is not supported as a direct host. Point the client at
a local Ollama, which reaches ollama.com's cloud models itself.

Some models that can think (Qwen3.5, for one) do so by default, for
minutes even on a small question. `WithoutThinking()` sends `"think":
false` with every `Complete` and `Chat`; without it the field is not sent,
and the server decides.

```go
completer, err := llmclient.NewOllamaCompleter("http://localhost:11434", "qwen3.5:4b",
	llmclient.WithoutThinking())
```

## Data policy

OpenRouter forwards each request to one of the providers hosting the
model. `WithDataPolicy` sends a policy in every request's `provider`
preferences, so OpenRouter only routes to providers that meet it:

```go
completer := llmclient.NewOpenRouterCompleter(baseURL, apiKey, model,
	llmclient.WithDataPolicy(llmclient.StrictDataPolicy("azure")))
// sends "provider": {"zdr": true, "data_collection": "deny", "only": ["azure"]}
```

When no allowed provider serves the model OpenRouter answers 404, and
`Complete` returns a `*DataPolicyError` (`errors.Is(err,
ErrNoProviderForDataPolicy)`) naming the model and policy. It never retries
without the policy. `Info().DataPolicy` names the policy for logs. See
OpenRouter's [provider routing](https://openrouter.ai/docs/guides/routing/provider-selection)
and [zero data retention](https://openrouter.ai/docs/guides/features/zdr)
docs; `https://openrouter.ai/api/v1/endpoints/zdr` lists which providers
serve a model with zero retention.

## De-identification

Package `deidentifying` (`github.com/lowaa/go-server-kit/llmclient/deidentifying`)
wraps any `Completer` so that personal identifiers are stripped from every
request, through [deidentify](../deidentify/README.md), and put back in the
answer. Callers should use it; read deidentify's README for what it does
and does not remove (identifiers, not the content around them, such as
health data).

```go
completer, err := deidentifying.New(llmclient.NewOpenRouterCompleter(...),
	deidentifying.WithLogHandler(logHandler))

// Per call: identifiers the caller already knows, such as the user's name.
ctx = deidentifying.WithKnownValues(ctx,
	deidentify.KnownValue{Type: deidentify.Person, Value: user.FirstName},
	deidentify.KnownValue{Type: deidentify.Email, Value: user.Email})

raw, err := completer.Complete(ctx, req)
var unrestored *llmclient.UnrestoredError
if errors.As(err, &unrestored) {
	// Some values hold a token the model made up or mangled: blank them.
	raw, err = unrestored.Blanked()
}
```

- **On by default.** Only `deidentifying.WithoutDeidentification()` turns
  it off, for local debugging; `New` then logs a warning, and `Info()`
  reports `Deidentified: false`.
- **What is stripped**: `User`, each `SystemData` value, and the string
  members of every `enum` and `const` in `Schema` (they repeat data the
  model answers with, such as a tenant's category names). The rest of
  `System` is instructions and is sent as written. A `User` or
  `SystemData` value that is a JSON object or array is stripped value by
  value, so it stays JSON. All of it is stripped in one go, so a detector
  that is a model (deidentify's `OllamaDetector`, given with
  `WithDetectors`) is asked once per request, not once per part.
- **Known values** ride on the context, not the `Request`: code that builds
  requests need not know about users,
  and a known value can never be sent as part of one.
- **Fail closed**: if stripping fails (a detector errors), nothing is sent.
- **No images**: a request with images (anywhere in a conversation, for
  `Chat`) is refused with `deidentifying.ErrImagesNotDeidentified`, and
  nothing is sent: text in an image can't be stripped, so sending it
  would make `Deidentified: true` untrue. An image the provider may see
  goes through an unwrapped completer, by the caller's own decision. With
  `WithoutDeidentification()` images are sent, as everything else is.
- **Chat** is `deidentifying.NewChat(chatter, opts...)`; see below.
- **Logs** get one line per request with the number of identifiers of
  each type stripped, never the identifiers.

### De-identifying a conversation

`deidentifying.NewChat` wraps any `llmclient.Chatter`. The model is sent
the whole conversation every turn, so every turn strips all of it again:
user messages, tool results, the assistant's earlier text and tool call
arguments (which the caller holds restored), the `SystemData` values and
the `enum`/`const` strings of the tools' parameter schemas. `System` and
the tools' names and descriptions are instructions and go as written. JSON
tool results and arguments are stripped value by value, so they stay JSON.

A value must have the same token in every turn, so a conversation has one
session, a `Conversation`, which can be persisted and resumed in a later
request:

```go
chatter, err := deidentifying.NewChat(openRouterCompleter)

conv := deidentifying.RestoreConversation(stored) // or NewConversation()
ctx = deidentifying.WithConversation(ctx, conv)
ctx = deidentifying.WithKnownValues(ctx, known...) // the same on every turn
resp, err := chatter.Chat(ctx, req)
stored, err = conv.State() // after each turn; write it with the conversation
```

- `State` holds the identifiers in the clear (it is the token map). Store it
  as carefully as the identifiers' source -- encrypted, with the conversation
  -- and never log it. It is checked to be well formed (a bad one is refused
  without being echoed), not authenticated: keep it where only the server
  writes, and never accept it from a client.
- Without a `Conversation`, each `Chat` uses a session of its own, which
  numbers tokens in order of appearance in the whole conversation. That is
  stable only while the detectors find the same identifiers every turn
  (the rule detectors do; a model detector is not promised to), so keep the
  state for a conversation that is resumed.
- The assistant's text and tool call arguments are restored. A token the
  session never issued, or a mangled one, does not fail the turn: that text
  (or tool argument value) is left as the model wrote it, and
  `ChatResponse.Unrestored` lists where (`/content`,
  `/tool_calls/0/arguments/note`) -- paths, never values. Show it to the user
  as is or blank it, as for `UnrestoredError.Blanked`.
- A tool call's arguments are restored like the text, so, as deidentify's
  README says of any answer, they are for whoever may see the input: a tool
  result carrying injected instructions can make the model write any token
  it knows into an argument, and the tool then runs with the real value.
  Run tools only with the authority of the user the conversation is of.
- `Info().Deidentified` and `Redactor` are reported as for `Complete`.
- As for `Complete`, nothing is sent if stripping fails.

## Tests

The repo's `./test.sh` runs lint and the tests. The providers are faked
with httptest servers and test doubles, so the tests need no model, API
key or network. [`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.
