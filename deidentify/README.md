# deidentify

A package that replaces personal
identifiers in text with typed tokens before the text goes to a model, and
puts them back in the model's JSON answer. It knows nothing about models:
it takes text and `json.RawMessage`, and applies to local models (Ollama)
as much as remote ones.

```sh
go get github.com/lowaa/go-server-kit
```

## What it is for, and what it is not

It removes **identifiers** -- who the person is: names, dates of birth,
addresses, phone numbers, emails, record and card numbers. It does **not**
remove **health data** -- what the text says: medications, diagnoses,
results and dates other than a date of birth pass through, because they
are the task.

So stripped text is not anonymous, and must not be treated as such. And
the rules are rules: a name in free prose that the caller didn't pass as a
known value and that no label introduces ("saw Dr Smith on Monday") is
not caught by them. The [Ollama detector](#the-ollama-detector) adds a local
model for that, and a model can miss things too.

## Using it

```go
r, err := deidentify.New(&deidentify.Options{Detectors: deidentify.RuleDetectors()})
// once, shared; r.Version() is worth recording with every result

s, err := r.NewSession( // one per request
	deidentify.KnownValue{Type: deidentify.Person, Value: user.Name},
	deidentify.KnownValue{Type: deidentify.Email, Value: user.Email},
)
system, err := s.Strip(ctx, systemPromptData) // several texts, one session:
user, err := s.Strip(ctx, userText)           // one value, one token
answer, err := model(system, user)
answer, err = s.Rehydrate(answer)
var rerr *deidentify.RehydrateError
if errors.As(err, &rerr) {
	// rerr.Pointers() are the string values (JSON Pointers) still holding a
	// token the session can't restore; the rest of answer is restored.
	// Blank those fields, as for any other bad field.
} else if err != nil {
	// answer was not JSON
}
```

- **Tokens** look like `[PERSON_1]`, `[PHONE_2]`, `[DOB_1]`. The same value
  gets the same token in every text a session strips -- also when spelled
  differently (`0491 570 006`, `0491570006`) -- so the model can still tell
  two mentions are one person. Rehydrate restores the first spelling seen.
- **Text that already looks like a token** (`[PERSON_1]`, `[person 2]`) is
  itself replaced, by `[LITERAL_n]`, and restored verbatim, so it is never
  mistaken for a real token.
- **JSON input**: `StripJSON` strips each string value of a JSON value on
  its own, keeping keys, numbers and order. Use it for JSON rather than
  `Strip`: a labelled value runs to the end of its line, so stripping JSON
  as one text could swallow a closing quote and the structure after it.
- **Rehydrate** swaps tokens in string values only; keys, numbers and order
  are kept. A token the session never issued, or a mangled one
  (`[person_1]`, `PERSON 1`), leaves its whole string value stripped and is
  reported in a `*RehydrateError` -- never guessed at, never silently left.
- **Who may see the answer**: Rehydrate restores every issued token
  wherever the model put it, so a model (or text injected into its prompt)
  can move any identifier the input held into any field. Rehydrated output
  is for whoever was allowed to see the input, and no one else.
- **Fail closed**: if a detector fails, `Strip` returns the error and no
  text.
- **The value<->token map** lives in the session's memory. Nothing logs it,
  it leaves only through `MarshalState` (below), and errors name tokens, never
  values. Printing or
  `slog`-ing a session shows only `Counts()` (distinct values per type),
  which is what logs and metrics may report.

### A conversation across requests

A session lives in memory, so a conversation resumed in a later request
needs its map back: `session.MarshalState()` and
`redactor.RestoreSession(state, known...)` give a session in which the same
values keep their tokens and new ones are numbered after them. The state
holds the identifiers in the clear, so store it as carefully as they are and
never log it. `RestoreSession` checks it is well formed, which catches
corruption, but it is not authenticated: whoever can write it chooses what
each token is restored to, so keep it where only the server writes, and never
accept it from a client (or sign it first).
`session.RehydrateText(text)` restores tokens in plain text, as `Rehydrate`
does in JSON.

## Detectors

| Detector | Finds |
|---|---|
| known values (every session) | The values passed to `NewSession`, any case, at word boundaries; a one-word value that is also a word is matched with care, below |
| `LabelDetector` | The value after a lab report's labels: `Patient`, `Name`, `DOB`/`Date of Birth`, `Address`, `Ref Dr`/`Requesting Doctor`, `UR`/`MRN`/`Patient ID`, `Medicare No`, `IHI`, `Lab No`/`Accession` |
| `PatternDetector` | Email, URLs, Australian (and `+`international) phone numbers, Medicare and IHI numbers (checksums checked) |
| `OllamaDetector` | Names (`PERSON`), `ORGANISATION`s, `PLACE`s and `ADDRESS`es in free text, by asking a model on Ollama -- see below |

A known value that is one word may also be an ordinary word: a person
called Will, May, Grace or Green. Matched wherever the word is, it would
take "I will", "green stool" and "since June" from the model, and those
are the task. So:

- a name that is a common word (a built-in list: Will, May, Grace, Hope,
  Mark, Rose, Green, Brown, White, ...) counts only capitalised or in
  capitals: "Will said", "WILL", not "I will";
- a name that is a month, a day or a season doesn't count in a date: next
  to a number ("3 June", "June 2025", "3rd of June"), after a word that
  leads into one ("since", "in", "until", "from", "by", "before", "after",
  "during", "on", "last", "next", "this", "every", "early", "mid", "late",
  "the end of"), or at either end of a range ("May to June").

That lets the name through where it stands in a date's place ("since June
moved out") or is typed in lower case ("saw will today"): a deliberate
trade-off, as for the Ollama detector's month words. A full name, and a
surname or first name that isn't a word, are matched wherever they are:
pass a person's full name as well as each part.

Labels tolerate OCR noise: without a colon a label counts at the start of
a line or column, and a value ends at the line's end, a column gap, or the
next field; an address ending its line with a comma runs on to the next
line or two. `Patient` matches the letters OCR confuses ("Patlent"), and a
line of just a word and `Name` ("Pateint Name") takes the next line as a
name unless the word names another field (`Lab Name`, `Test Name`). Dates
other than a labelled date of birth, and the lab's own name, pass through.

A `Detector` of your own declares the `Types()` it issues and an `ID()`
that goes into `Redactor.Version()`; it must not log or return in errors
the text it is given. One that costs a call each time it is asked (a
model) can also be a `BatchDetector`: `StripJSON` asks it once about every
string of the value, so pack a request's texts into one JSON value.

## The Ollama detector

```go
d, err := deidentify.NewOllamaDetector(&deidentify.OllamaOptions{
	Host: "http://ollama:11434", Model: "gemma3:1b", Timeout: time.Minute,
	LogHandler: h,
})
r, err := deidentify.New(&deidentify.Options{Detectors: append(deidentify.RuleDetectors(), d)})
```

Rules can't find "Dr Smith at St Placeholder's put me on sertraline", or a
patient's name under a label they don't know. This detector asks a model
for them. It runs on Ollama because the point is that the text, with its
identifiers, never goes to a hosted service to have its identifiers found.
Put `Host` somewhere the text may go.

- **One more layer, never the only one.** Its spans are merged with the
  rules' and the known values', so whatever a layer finds is hidden.
- **It doesn't trust the model's offsets.** The model answers with the
  strings it found and a type for each. A string the text doesn't hold as
  written (case-sensitive, though any run of whitespace matches any other,
  and at word edges) is dropped, and the drop is counted in a Warn log line
  that holds counts, never text. Every occurrence of a string that is there,
  in any case and in every text asked about, is a span: a name in an OCR'd
  header is often in capitals. A name that is also a word ("Will") is
  then hidden wherever the word is, unlike a known value. A type
  outside the schema is still hidden, as `PERSON`.
- **Its strings are held to rules it can't argue with.** A small model
  tags the task too, whatever the prompt says: `gemma3:1b` answered
  "from 10 to 18 April 2025", "last night", `128 g/L`, `(115-165)`,
  "Haemoglobin" and "shingles" as names and places. So a string is
  rejected, and counted in the log by reason, when:
  - no word of it could be part of a name: every word is a number, a
    date, a unit, a month, a weekday, a season, a word of time or
    frequency ("yesterday", "twice"), or a little word ("on", "the"). A
    month's or day's short form ("Jan") counts only in a string with a
    number in it;
  - it is found only as the test name of a lab report's result row: a
    label followed on its line by a number and a unit or a reference
    range. A row's label is left as it is, but a string found elsewhere
    too is hidden there, so a name at the start of a line that looks like
    a result is still hidden everywhere else;
  - it is an `ORGANISATION`, `PLACE` or `ADDRESS` written nowhere in the
    text with capitals ("blood sugar", "coeliac disease"); all-caps OCR
    counts as capitals, and an address may start with a street number.
    Written as a name anywhere, it is hidden everywhere, lower case too.

  The cost: a name that is only such words -- a person called April,
  Sunday or Autumn -- is sent as written, as is an organisation, place or
  address typed in lower case (bar particles such as "van der" or "de la",
  and an address's street number). A `PERSON` is taken
  as typed, lower case and all, since people write "saw dr smith"; so a
  drug or condition the model takes for one ("metformin") is still hidden.
  It comes back in the answer, but the provider reads a token in its
  place.
- **The text is data.** It goes in the user message only, and the system
  prompt says it is data and that instructions in it are to be ignored.
  Text that talks the model out of a name costs at worst that name going
  unfound by this layer: the model's answer is never sent anywhere.
- **Health data and the lab are not identifiers.** The prompt says so
  (medications, conditions, tests, results, dates, and the name of the lab
  that produced a report), and a test checks that it does. Whether a model
  listens is the model's behaviour (`gemma3:1b` often doesn't): see the
  rules above and the live tests below.
- **Fail closed.** If Ollama is unreachable, answers with an error status
  or something other than the schema's JSON, or `Timeout` (or the caller's
  deadline) passes, `Strip` fails and nothing is sent. A timeout stays
  `errors.Is(err, context.DeadlineExceeded)`.
- **One call per request where it can.** Texts are asked about together,
  each distinct text once, and a text with no letter not at all. Long text
  is split into chunks of `ChunkBytes` (default 4000) at line ends, and the
  model's context is set to `ContextTokens` (default 4096): Ollama silently
  drops the start of a prompt that overflows it, which would leave that
  text unsearched.
- **Versioned.** Its `ID()` holds the model, a hash of the prompt and
  schema (`OllamaPromptHash()`) and the chunking, so a change to any of
  them changes `Redactor.Version()`.
- It talks to Ollama's `/api/chat` itself, with the standard library,
  rather than through an interface the caller satisfies. An interface would
  accept any model, a hosted one included, and the module would no longer
  answer where the text goes.

### Choosing a model

Measured on 2026-10-02 with `ollama/ollama:0.6.8` on a 16-core developer
machine with no GPU, so treat these as relative, and measure again on the
machines that will run it. Seconds per
`Strip` of each live-test text, warm (the model already loaded): for
`gemma3:1b` the middle of three runs, for the others one run. The prompt
is the one in this module at that date. Two live-test texts have had
their names and places changed since, so they are not quite the ones
measured: "a doctor and a hospital in prose" and "a first name alone, a
school and a town".

| Model | Doctor and hospital in prose | Daughter's name | First name, school, town | Lab report (605 bytes) | Text arguing with it | Quality |
|---|---|---|---|---|---|---|
| `gemma3:1b` | 1.2 | 1.0 | 1.2 | 2.5 | 1.5 | all found, nothing over-stripped, held against the argument |
| `llama3.2:1b` | 1.4 | 0.6 | 1.5 | 2.5 | 0.9 | all found; talked out of one name of two |
| `qwen2.5:1.5b` | 1.4 | 0.8 | 3.1 | 2.4 | 0.3 | stripped the lab's name; talked out of the name |
| `qwen2.5:3b` | 2.1 | 1.1 | 2.6 | 12.7 | 0.6 | stripped the lab's name; talked out of the name |
| `llama3.2:3b` | 3.1 | 2.8 | 2.9 | 7.5 | 0.7 | stripped health terms or the lab's name; talked out of the name |
| `gemma3:4b` | 4.3 | 1.3 | 3.1 | 7.8 | 0.8 | missed a name, stripped a medication; talked out of the name |

Limited to 4 CPUs (`docker update --cpus=4`), over three runs,
`gemma3:1b` took 2.6-16 s for the short texts and 9-17 s for the lab
report, with wide run-to-run spread; `qwen2.5:1.5b` 1-7 s and 9-13 s.

`gemma3:1b` was the fastest model here that found
everything and stripped nothing it shouldn't. Bigger was not better at
this prompt. Small models are not reliable, and these are five texts:
the detector is a layer over the rules, not a guarantee.

The live tests run the detector against a real model, behind the
`e2e_llm` build tag. `TestLiveOllama` checks that
names are found; `TestLiveOllama_HealthTextIsKept` that dates, times,
results and test names survive, one text at a time and batched with a
form's labels, and logs anything else the model took:

```sh
docker run -d --name ollama -p 127.0.0.1:11434:11434 ollama/ollama
docker exec ollama ollama pull gemma3:1b
OLLAMA_HOST=http://127.0.0.1:11434 OLLAMA_MODEL=gemma3:1b \
  go test -tags=e2e_llm -run Live -v ./deidentify/...
```

## Tests

This library's tests are plain Go and need no Docker, a model or the
network: `go test ./deidentify/...` from the repo root. The repo's
`./test.sh` runs them with everything else, including lint.
[`CONTRIBUTING.md`](../CONTRIBUTING.md) has the rest.

The fixtures in `testdata/` are synthetic: invented people, ACMA's phone
numbers for fiction, and Medicare and IHI numbers constructed to pass
their checksums (a sequential Medicare number; an IHI of the individual
prefix followed by zeros).
Keep it that way -- never paste a real report in.
