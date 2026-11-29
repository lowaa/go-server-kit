package deidentifying

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lowaa/go-server-kit/deidentify"
	"github.com/lowaa/go-server-kit/llmclient"
)

// Synthetic identifiers: invented people, ACMA's phone numbers for fiction.
const (
	firstName = "Rosalind"
	lastName  = "Fakename"
	email     = "rosalind.fakename@example.com"
	phone     = "0491 570 006"
	relative  = "Bob Example"
)

// fakeCompleter records what it is sent and answers with answer(req).
type fakeCompleter struct {
	mu     sync.Mutex
	sent   []*llmclient.Request
	answer func(req *llmclient.Request) (json.RawMessage, error)
}

func (f *fakeCompleter) Complete(_ context.Context, req *llmclient.Request) (json.RawMessage, error) {
	f.mu.Lock()
	cp := *req
	f.sent = append(f.sent, &cp)
	f.mu.Unlock()
	if f.answer == nil {
		return json.RawMessage(`{}`), nil
	}
	return f.answer(req)
}

func (f *fakeCompleter) Info() llmclient.Info {
	return llmclient.Info{Provider: "fake", Model: "fake-model"}
}

// everything is every text of a request a model would see, as it would see
// it.
func everything(t *testing.T, req *llmclient.Request) string {
	t.Helper()
	system, err := req.SystemPrompt()
	require.NoError(t, err)
	return system + "\n" + req.User + "\n" + string(req.Schema)
}

func withPerson(ctx context.Context) context.Context {
	return WithKnownValues(ctx,
		deidentify.KnownValue{Type: deidentify.Person, Value: firstName},
		deidentify.KnownValue{Type: deidentify.Person, Value: lastName},
		deidentify.KnownValue{Type: deidentify.Email, Value: email},
	)
}

func newT(t *testing.T, inner llmclient.Completer, opts ...Option) *Completer {
	t.Helper()
	c, err := New(inner, opts...)
	require.NoError(t, err)
	return c
}

// echoUser answers with the user message as "notes", the way a model
// copies the user's words into its answer.
func echoUser(req *llmclient.Request) (json.RawMessage, error) {
	return json.Marshal(map[string]string{"notes": req.User})
}

func TestComplete_StripsWhatTheModelSeesAndRestoresTheAnswer(t *testing.T) {
	inner := &fakeCompleter{answer: echoUser}
	c := newT(t, inner)

	user := firstName + " " + lastName + " booked the 9am ferry; call " + phone + " or " + email
	raw, err := c.Complete(withPerson(context.Background()), &llmclient.Request{
		System:     "Fill the form. Categories: {{categories}}. Never invent details.",
		SystemData: map[string]string{"categories": `["Travel","` + firstName + `'s garden"]`},
		User:       user,
		SchemaName: "form",
		Schema:     json.RawMessage(`{"type":"object","properties":{"category":{"enum":["Travel","` + firstName + `'s garden",null]},"notes":{"type":"string"}}}`),
	})
	require.NoError(t, err)

	require.Len(t, inner.sent, 1)
	seen := everything(t, inner.sent[0])
	for _, id := range []string{firstName, lastName, email, phone} {
		assert.NotContains(t, seen, id, "an identifier reached the model")
	}
	for _, kept := range []string{"Fill the form. Categories:", "Never invent details.", "Travel", "booked the 9am ferry"} {
		assert.Contains(t, seen, kept, "instructions and the rest of the text are sent as written")
	}
	sent := inner.sent[0]
	assert.Equal(t, `["Travel","[PERSON_1]'s garden"]`, sent.SystemData["categories"])
	assert.JSONEq(t, `{"type":"object","properties":{"category":{"enum":["Travel","[PERSON_1]'s garden",null]},"notes":{"type":"string"}}}`, string(sent.Schema),
		"the schema's enum names the category as the prompt does")
	assert.Equal(t, "[PERSON_1] [PERSON_2] booked the 9am ferry; call [PHONE_1] or [EMAIL_1]", sent.User)

	assert.JSONEq(t, `{"notes":`+mustJSON(t, user)+`}`, string(raw), "the answer comes back with the identifiers in it")
}

func TestComplete_JSONUserMessageKeepsItsStructure(t *testing.T) {
	inner := &fakeCompleter{answer: func(req *llmclient.Request) (json.RawMessage, error) {
		require.True(t, json.Valid([]byte(req.User)), "the user message is still JSON: %s", req.User)
		return json.RawMessage(req.User), nil
	}}
	c := newT(t, inner)

	// "Name: ..." is a labelled value, which runs to the end of its line:
	// stripped as one text it would swallow the rest of the JSON.
	user := `{"event":{"notes":"Name: ` + relative + `","ongoing":true},"change":"` + firstName + ` stopped on 20 March"}`
	raw, err := c.Complete(withPerson(context.Background()), &llmclient.Request{User: user})
	require.NoError(t, err)

	assert.Equal(t, `{"event":{"notes":"Name: [PERSON_1]","ongoing":true},"change":"[PERSON_2] stopped on 20 March"}`, inner.sent[0].User)
	assert.JSONEq(t, user, string(raw))
}

func TestComplete_TextThatOnlyLooksLikeJSONIsStrippedAsText(t *testing.T) {
	inner := &fakeCompleter{}
	c := newT(t, inner)
	_, err := c.Complete(withPerson(context.Background()), &llmclient.Request{User: "[note] " + firstName + " {fell over"})
	require.NoError(t, err)
	assert.Equal(t, "[note] [PERSON_1] {fell over", inner.sent[0].User)
}

func TestComplete_Schema(t *testing.T) {
	t.Run("unchanged byte for byte when nothing in it is stripped", func(t *testing.T) {
		inner := &fakeCompleter{}
		schema := json.RawMessage(`{"type": "object", "properties": {"kind": {"enum": ["instant", "period", null]}, "n": {"const": 1}}}`)
		_, err := newT(t, inner).Complete(withPerson(context.Background()), &llmclient.Request{Schema: schema})
		require.NoError(t, err)
		assert.Equal(t, string(schema), string(inner.sent[0].Schema))
	})

	t.Run("const strings and enums at any depth; members that strip alike kept once", func(t *testing.T) {
		inner := &fakeCompleter{}
		schema := json.RawMessage(`{"anyOf":[{"const":"` + email + `"},{"properties":{"c":{"enum":["` + firstName + `","` + strings.ToUpper(firstName) + `",3,"Sport"]}}}],"description":"` + firstName + ` in a description is instructions"}`)
		_, err := newT(t, inner).Complete(withPerson(context.Background()), &llmclient.Request{Schema: schema})
		require.NoError(t, err)
		assert.JSONEq(t, `{"anyOf":[{"const":"[EMAIL_1]"},{"properties":{"c":{"enum":["[PERSON_1]",3,"Sport"]}}}],"description":"`+firstName+` in a description is instructions"}`, string(inner.sent[0].Schema))
	})

	for _, schema := range []string{`{`, `{"enum":["` + firstName + `"]} trailing`} {
		t.Run("not one JSON value: nothing sent: "+schema, func(t *testing.T) {
			inner := &fakeCompleter{}
			_, err := newT(t, inner).Complete(withPerson(context.Background()), &llmclient.Request{Schema: json.RawMessage(schema)})
			require.Error(t, err)
			assert.Empty(t, inner.sent)
		})
	}
}

func TestComplete_KnownValuesAccumulateAndStayPerCall(t *testing.T) {
	inner := &fakeCompleter{}
	c := newT(t, inner)
	ctx := WithKnownValues(context.Background(), deidentify.KnownValue{Type: deidentify.Person, Value: firstName})
	ctx = WithKnownValues(ctx, deidentify.KnownValue{Type: deidentify.Person, Value: relative})

	_, err := c.Complete(ctx, &llmclient.Request{User: firstName + " and " + relative})
	require.NoError(t, err)
	_, err = c.Complete(context.Background(), &llmclient.Request{User: firstName + " and " + relative})
	require.NoError(t, err)

	assert.Equal(t, "[PERSON_1] and [PERSON_2]", inner.sent[0].User)
	assert.Equal(t, firstName+" and "+relative, inner.sent[1].User, "another call's known values are not this one's")
}

func TestComplete_FailsClosed(t *testing.T) {
	t.Run("a detector error: nothing is sent", func(t *testing.T) {
		inner := &fakeCompleter{}
		c := newT(t, inner, WithDetectors(append(deidentify.RuleDetectors(), &failingDetector{})...))
		_, err := c.Complete(withPerson(context.Background()), &llmclient.Request{User: firstName + " fell"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "request not sent")
		assert.NotContains(t, err.Error(), firstName)
		assert.Empty(t, inner.sent)
	})

	t.Run("a known value of a type no detector issues: nothing is sent", func(t *testing.T) {
		inner := &fakeCompleter{}
		ctx := WithKnownValues(context.Background(), deidentify.KnownValue{Type: "NOT_A_TYPE", Value: firstName})
		_, err := newT(t, inner).Complete(ctx, &llmclient.Request{User: firstName})
		require.Error(t, err)
		assert.Empty(t, inner.sent)
	})

	t.Run("a slot without data in the stripped request is the inner completer's error", func(t *testing.T) {
		_, err := newT(t, llmclientOpenRouter(t)).Complete(context.Background(), &llmclient.Request{System: "{{a}}", SystemData: map[string]string{}})
		assert.ErrorContains(t, err, "slots with no data")
	})
}

func TestComplete_AnUnrestorableTokenBlanksOnlyItsValue(t *testing.T) {
	inner := &fakeCompleter{answer: func(req *llmclient.Request) (json.RawMessage, error) {
		// One real token, one the model made up, one it mangled.
		return json.RawMessage(`{"notes":"[PERSON_1] fell","category":"[PERSON_7]'s notes","description":"[person_1]"}`), nil
	}}
	_, err := newT(t, inner).Complete(withPerson(context.Background()), &llmclient.Request{User: firstName + " fell"})

	var uerr *llmclient.UnrestoredError
	require.ErrorAs(t, err, &uerr)
	assert.ElementsMatch(t, []string{"/category", "/description"}, uerr.Pointers)
	blanked, err := uerr.Blanked()
	require.NoError(t, err)
	assert.JSONEq(t, `{"notes":"`+firstName+` fell","category":null,"description":null}`, string(blanked))
}

func TestComplete_InnerErrorsPassThrough(t *testing.T) {
	inner := &fakeCompleter{answer: func(*llmclient.Request) (json.RawMessage, error) { return nil, assert.AnError }}
	_, err := newT(t, inner).Complete(context.Background(), &llmclient.Request{User: "x"})
	assert.ErrorIs(t, err, assert.AnError)
}

func TestComplete_AnswerNotJSON(t *testing.T) {
	inner := &fakeCompleter{answer: func(*llmclient.Request) (json.RawMessage, error) { return json.RawMessage(`{`), nil }}
	_, err := newT(t, inner).Complete(context.Background(), &llmclient.Request{User: "x"})
	require.Error(t, err)
	var uerr *llmclient.UnrestoredError
	assert.False(t, errors.As(err, &uerr))
}

func TestOnByDefault(t *testing.T) {
	inner := &fakeCompleter{}
	var logs bytes.Buffer
	c := newT(t, inner, WithLogHandler(slog.NewTextHandler(&logs, nil)))

	info := c.Info()
	assert.Equal(t, "fake", info.Provider)
	assert.Equal(t, "fake-model", info.Model)
	assert.True(t, info.Deidentified)
	assert.NotEmpty(t, info.Redactor)
	assert.NotContains(t, logs.String(), "WARN")

	_, err := c.Complete(withPerson(context.Background()), &llmclient.Request{User: firstName})
	require.NoError(t, err)
	assert.Equal(t, "[PERSON_1]", inner.sent[0].User)
}

func TestWithoutDeidentification(t *testing.T) {
	inner := &fakeCompleter{answer: echoUser}
	var logs bytes.Buffer
	c := newT(t, inner, WithoutDeidentification(), WithLogHandler(slog.NewTextHandler(&logs, nil)))

	assert.Contains(t, logs.String(), "level=WARN", "turning it off is warned about at construction")
	assert.Contains(t, logs.String(), "not de-identified")
	assert.Equal(t, llmclient.Info{Provider: "fake", Model: "fake-model", Deidentified: false, Redactor: ""}, c.Info())

	req := &llmclient.Request{System: "{{d}}", SystemData: map[string]string{"d": firstName}, User: firstName + " " + phone}
	raw, err := c.Complete(withPerson(context.Background()), req)
	require.NoError(t, err)
	assert.Equal(t, req, inner.sent[0], "the request is sent as it is")
	assert.JSONEq(t, `{"notes":`+mustJSON(t, req.User)+`}`, string(raw))
}

func TestLogsCountsNeverValues(t *testing.T) {
	var logs bytes.Buffer
	c := newT(t, &fakeCompleter{answer: echoUser}, WithLogHandler(slog.NewJSONHandler(&logs, nil)))
	_, err := c.Complete(withPerson(context.Background()), &llmclient.Request{User: firstName + " " + lastName + " " + phone + " " + email})
	require.NoError(t, err)

	out := logs.String()
	assert.Contains(t, out, `"entities":{"EMAIL":1,"PERSON":2,"PHONE":1}`)
	assert.Contains(t, out, `"model":"fake-model"`)
	for _, id := range []string{firstName, lastName, phone, email, "[PERSON_1]"} {
		assert.NotContains(t, out, id)
	}
}

func TestNewRejectsNilInner(t *testing.T) {
	_, err := New(nil)
	assert.Error(t, err)
}

func TestConcurrentCallsKeepTheirOwnSessions(t *testing.T) {
	names := []string{"Rosalind Fakename", "Bob Example", "Zara Madeup", "Ian Notreal"}
	// Every call has stripped its request and is inside the inner
	// completer before any answers, so the four sessions are all live at
	// once.
	var entered sync.WaitGroup
	entered.Add(len(names))
	inner := &fakeCompleter{answer: func(req *llmclient.Request) (json.RawMessage, error) {
		entered.Done()
		entered.Wait()
		return echoUser(req)
	}}
	c := newT(t, inner)
	var wg sync.WaitGroup
	results := make([]string, len(names))
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := WithKnownValues(context.Background(), deidentify.KnownValue{Type: deidentify.Person, Value: name})
			raw, err := c.Complete(ctx, &llmclient.Request{User: name + " fell"})
			assert.NoError(t, err)
			results[i] = string(raw)
		}()
	}
	wg.Wait()
	for i, name := range names {
		assert.JSONEq(t, `{"notes":"`+name+` fell"}`, results[i])
	}
	for _, sent := range inner.sent {
		assert.Equal(t, "[PERSON_1] fell", sent.User)
	}
}

func TestWithDetectorsReplacesTheRules(t *testing.T) {
	inner := &fakeCompleter{answer: echoUser}
	custom := &fixedDetector{word: "Zorblax"}
	c := newT(t, inner, WithDetectors(custom))
	raw, err := c.Complete(withPerson(context.Background()), &llmclient.Request{User: "Zorblax rang " + phone + ", " + firstName + " answered"})
	require.NoError(t, err)

	// The phone number is one only the rules would find; known values are
	// always stripped.
	assert.Equal(t, "[CODENAME_1] rang "+phone+", [PERSON_1] answered", inner.sent[0].User)
	assert.JSONEq(t, `{"notes":"Zorblax rang `+phone+`, `+firstName+` answered"}`, string(raw))
}

// fixedDetector finds word, as a CODENAME.
type fixedDetector struct{ word string }

func (d *fixedDetector) ID() string                     { return "fixed/1" }
func (d *fixedDetector) Types() []deidentify.EntityType { return []deidentify.EntityType{"CODENAME"} }
func (d *fixedDetector) Detect(_ context.Context, text string) ([]deidentify.Span, error) {
	var spans []deidentify.Span
	for i := 0; ; {
		j := strings.Index(text[i:], d.word)
		if j < 0 {
			return spans, nil
		}
		spans = append(spans, deidentify.Span{Start: i + j, End: i + j + len(d.word), Type: "CODENAME"})
		i += j + len(d.word)
	}
}

type failingDetector struct{}

func (failingDetector) ID() string { return "failing/1" }
func (failingDetector) Types() []deidentify.EntityType {
	return []deidentify.EntityType{deidentify.Person}
}
func (failingDetector) Detect(context.Context, string) ([]deidentify.Span, error) {
	return nil, errors.New("detector unavailable")
}

// llmclientOpenRouter is a real provider Completer that would fail if it
// were ever reached over the network: the slot check comes first.
func llmclientOpenRouter(t *testing.T) llmclient.Completer {
	t.Helper()
	return llmclient.NewOpenRouterCompleter("http://127.0.0.1:0", "key", "model")
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// batchDetector is fixedDetector as a deidentify.BatchDetector: it records
// the texts of each batch it is asked about.
type batchDetector struct {
	fixedDetector
	mu      sync.Mutex
	batches [][]string
}

func (d *batchDetector) DetectBatch(ctx context.Context, texts []string) ([][]deidentify.Span, error) {
	d.mu.Lock()
	d.batches = append(d.batches, append([]string(nil), texts...))
	d.mu.Unlock()
	out := make([][]deidentify.Span, len(texts))
	for i, text := range texts {
		out[i], _ = d.Detect(ctx, text)
	}
	return out, nil
}

// A detector that is a model costs a call each time it is asked, so it is
// asked once per request, about every part that is stripped.
func TestComplete_ABatchDetectorIsAskedOncePerRequest(t *testing.T) {
	inner := &fakeCompleter{answer: echoUser}
	d := &batchDetector{fixedDetector: fixedDetector{word: "Zorblax"}}
	c := newT(t, inner, WithDetectors(d))
	req := &llmclient.Request{
		System:     "Categories: {{cats}}. Context: {{ctx}}",
		SystemData: map[string]string{"cats": `["Zorblax club","Sport"]`, "ctx": "with Zorblax"},
		User:       `{"change":"Zorblax said stop","n":2}`,
		Schema:     json.RawMessage(`{"properties":{"category":{"enum":["Zorblax club","Sport",null]},"kind":{"const":"Zorblax"}}}`),
	}
	_, err := c.Complete(context.Background(), req)
	require.NoError(t, err)

	require.Len(t, d.batches, 1)
	assert.Equal(t, []string{"Zorblax club", "Sport", "with Zorblax", "Zorblax said stop", "Zorblax club", "Sport", "Zorblax"}, d.batches[0])
	sent := inner.sent[0]
	assert.Equal(t, map[string]string{"cats": `["[CODENAME_1] club","Sport"]`, "ctx": "with [CODENAME_1]"}, sent.SystemData)
	assert.Equal(t, `{"change":"[CODENAME_1] said stop","n":2}`, sent.User)
	assert.JSONEq(t, `{"properties":{"category":{"enum":["[CODENAME_1] club","Sport",null]},"kind":{"const":"[CODENAME_1]"}}}`, string(sent.Schema))
}
