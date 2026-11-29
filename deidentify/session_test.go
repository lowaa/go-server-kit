package deidentify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The identifiers the fixture reports print, none of which may survive a
// strip; and the health data, which all must.
var (
	columnsIdentifiers = []string{
		"CITIZEN", "Jane Maree", "03/07/1984", "42 Example Street", "Faketown", "2123 45670 1", "0098812",
		"Specimen", "Placeholder", "26-4471923", "5550 1234", "0491 570 006", "results@acmepath.example",
	}
	columnsHealthData = []string{
		"Acme Pathology Lab", "Full Blood Count", "Collected: 14/08/2026 08:15", "Reported: 15/08/2026",
		"White cell count   6.2   10^9/L   (4.0-11.0)", "Haemoglobin         145   g/L", "Platelets           250   10^9/L",
	}
)

func TestStripLabReport(t *testing.T) {
	cases := []struct {
		fixture     string
		identifiers []string
		healthData  []string
	}{
		{"lab_report_columns.txt", columnsIdentifiers, columnsHealthData},
		{
			"lab_report_ocr_noise.txt",
			[]string{"SMITH", "John Q", "1 2/1 1/1971", "A1234567", "77-120044", "8003 6000 0000 0007"},
			[]string{"Acme Pathology Lab", "Full Blood Count", "White cell count 5.9 10^9/L", "Haemoglobin 151 g/L", "Platelets 298 10^9/L"},
		},
		{
			"lab_report_misread_label.txt",
			[]string{"FAKENAME", "Testina V", "0 1/0 1/1950", "0012345", "00-123456"},
			[]string{"Example Diagnostics", "Pathology Report", "Test Name\nLIPID STUDIES", "Cholesterol       5.2 mmol/L", "HDL Cholesterol   1.6 mmol/L"},
		},
	}
	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			stripped := strip(t, newSessionT(t), readFixture(t, c.fixture))
			for _, id := range c.identifiers {
				assert.NotContains(t, stripped, id)
			}
			for _, h := range c.healthData {
				assert.Contains(t, stripped, h)
			}
		})
	}
}

func TestStripFreeText(t *testing.T) {
	s := newSessionT(t, KnownValue{Person, "Jane Citizen"}, KnownValue{Email, "jane@example.com"})
	stripped := strip(t, s, readFixture(t, "free_text.txt"))
	assert.Equal(t,
		"Started metformin 500mg twice daily since March.\n"+
			"[PERSON_1] called from [PHONE_1] to say the name of the test was HbA1c.\n"+
			"Episode of dizziness on 2 September, lasted about an hour.\n",
		stripped)
}

func TestSameValueSameToken(t *testing.T) {
	s := newSessionT(t, KnownValue{Person, "Jane Citizen"})
	// Across texts (user text and system prompt data), and across
	// spellings of one value.
	assert.Equal(t, "[PERSON_1] on [PHONE_1]", strip(t, s, "Jane Citizen on 0491 570 006"))
	assert.Equal(t, "[PHONE_1], [PERSON_1], [PHONE_2]", strip(t, s, "0491570006, JANE CITIZEN, 0491 570 156"))
	assert.Equal(t, map[EntityType]int{Person: 1, Phone: 2}, s.Counts())

	// The first spelling is what comes back.
	out, err := s.Rehydrate(json.RawMessage(`["[PHONE_1]","[PERSON_1]"]`))
	require.NoError(t, err)
	assert.JSONEq(t, `["0491 570 006","Jane Citizen"]`, string(out))
}

func TestTokenShapedInput(t *testing.T) {
	s := newSessionT(t, KnownValue{Person, "Jane Citizen"})
	in := "Jane Citizen wrote [PERSON_1] and [person 2] and PERSON 3 and [REF_1]"
	stripped := strip(t, s, in)
	// The text's own [PERSON_1] can't be confused with the token for Jane.
	assert.Equal(t, "[PERSON_1] wrote [LITERAL_1] and [LITERAL_2] and PERSON 3 and [REF_1]", stripped)

	out, err := s.Rehydrate(json.RawMessage(`{"echo":` + mustJSON(t, stripped) + `}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"echo":`+mustJSON(t, in)+`}`, string(out))
}

func TestKnownValueTypes(t *testing.T) {
	r := newRuleRedactor(t)
	_, err := r.NewSession(KnownValue{"NOT_ISSUED", "x"})
	assert.Error(t, err)
	_, err = r.NewSession(KnownValue{Literal, "x"})
	assert.Error(t, err)
}

// fakeDetector returns fixed spans, or an error.
type fakeDetector struct {
	id    string
	types []EntityType
	spans []Span
	err   error
}

func (f *fakeDetector) ID() string          { return f.id }
func (f *fakeDetector) Types() []EntityType { return f.types }
func (f *fakeDetector) Detect(context.Context, string) ([]Span, error) {
	return f.spans, f.err
}

func TestOverlapsMerge(t *testing.T) {
	text := "abc Jane Maree Citizen xyz"
	r, err := New(&Options{Detectors: []Detector{
		&fakeDetector{id: "a", types: []EntityType{Person}, spans: []Span{{4, 14, Person}}},      // Jane Maree
		&fakeDetector{id: "b", types: []EntityType{Address}, spans: []Span{{9, 22, Address}}},    // Maree Citizen
		&fakeDetector{id: "c", types: []EntityType{"CUSTOM"}, spans: []Span{{23, 26, "CUSTOM"}}}, // xyz
	}})
	require.NoError(t, err)
	s, err := r.NewSession()
	require.NoError(t, err)
	// The union is hidden, under the longest span's type.
	assert.Equal(t, "abc [ADDRESS_1] [CUSTOM_1]", strip(t, s, text))
}

func TestStripFailsClosed(t *testing.T) {
	const text = "Jane Citizen 0491 570 006"
	cases := []struct {
		name string
		d    *fakeDetector
	}{
		{"detector error", &fakeDetector{err: errors.New("model unavailable")}},
		{"span past the end", &fakeDetector{spans: []Span{{0, 100, Person}}}},
		{"empty span", &fakeDetector{spans: []Span{{3, 3, Person}}}},
		{"type no detector declares", &fakeDetector{types: []EntityType{Person}, spans: []Span{{0, 4, "UNDECLARED"}}}},
		{"type another detector declares", &fakeDetector{types: []EntityType{Person}, spans: []Span{{0, 4, Email}}}},
		{"literal", &fakeDetector{spans: []Span{{0, 4, Literal}}}},
		{"splits a character", &fakeDetector{spans: []Span{{1, 3, Person}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.d.id = "fake"
			r, err := New(&Options{Detectors: append(RuleDetectors(), c.d)})
			require.NoError(t, err)
			s, err := r.NewSession(KnownValue{Person, "Jane Citizen"})
			require.NoError(t, err)
			in := text
			if c.name == "splits a character" {
				in = "Zoë Citizen"
			}
			out, err := s.Strip(context.Background(), in)
			require.Error(t, err)
			assert.Empty(t, out)
			assert.NotContains(t, err.Error(), "Jane")
			assert.NotContains(t, err.Error(), "0491")
			// Nothing was issued on the way to failing.
			assert.Empty(t, s.Counts())
		})
	}
}

func TestNewChecksDetectors(t *testing.T) {
	cases := map[string][]Detector{
		"nil":          {nil},
		"empty ID":     {&fakeDetector{}},
		"repeated ID":  {&fakeDetector{id: "x"}, &fakeDetector{id: "x"}},
		"reserved ID":  {&fakeDetector{id: knownDetectorID}},
		"bad type":     {&fakeDetector{id: "x", types: []EntityType{"lower"}}},
		"bad type sep": {&fakeDetector{id: "x", types: []EntityType{"A__B"}}},
		"literal":      {&fakeDetector{id: "x", types: []EntityType{Literal}}},
	}
	for name, ds := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := New(&Options{Detectors: ds})
			assert.Error(t, err)
		})
	}
	_, err := New(nil)
	assert.Error(t, err)
}

func TestVersion(t *testing.T) {
	a := newRuleRedactor(t)
	assert.Equal(t, a.Version(), newRuleRedactor(t).Version())
	assert.True(t, strings.HasPrefix(a.Version(), Version+"+"))

	b, err := New(&Options{Detectors: []Detector{NewPatternDetector()}})
	require.NoError(t, err)
	assert.NotEqual(t, a.Version(), b.Version())
}

func TestSessionPrintsOnlyCounts(t *testing.T) {
	s := newSessionT(t, KnownValue{Person, "Jane Citizen"})
	strip(t, s, "Jane Citizen, 0491 570 006")

	var logged bytes.Buffer
	// No timestamp: its digits could contain a fragment the test checks for.
	noTime := &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}
	slog.New(slog.NewJSONHandler(&logged, noTime)).Info("strip", "session", s)
	shown := fmt.Sprintf("%v %+v %#v %s %d", s, s, s, s, s) + logged.String()
	for _, value := range []string{"Jane", "Citizen", "0491", "570"} {
		assert.NotContains(t, shown, value)
	}
	assert.Contains(t, shown, "PERSON=1")
	assert.Contains(t, logged.String(), `"session":{"PERSON":1,"PHONE":1}`)

	//lint:ignore SA9005 the point is that a session marshals to nothing
	b, err := json.Marshal(s)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(b))
}

// barrierDetector holds every caller in Detect until n are inside, so the
// strips that follow it overlap.
type barrierDetector struct {
	arrived sync.WaitGroup
}

func (b *barrierDetector) ID() string          { return "barrier" }
func (b *barrierDetector) Types() []EntityType { return nil }
func (b *barrierDetector) Detect(context.Context, string) ([]Span, error) {
	b.arrived.Done()
	b.arrived.Wait()
	return nil, nil
}

func TestConcurrentStrips(t *testing.T) {
	const n = 20
	barrier := &barrierDetector{}
	barrier.arrived.Add(n)
	r, err := New(&Options{Detectors: append(RuleDetectors(), barrier)})
	require.NoError(t, err)
	s, err := r.NewSession(KnownValue{Person, "Jane Citizen"})
	require.NoError(t, err)

	inputs := make([]string, n)
	stripped := make([]string, n)
	var wg sync.WaitGroup
	for i := range inputs {
		// A value of its own each, and one they all share.
		inputs[i] = fmt.Sprintf("Jane Citizen, user%d@example.com", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := s.Strip(context.Background(), inputs[i])
			assert.NoError(t, err)
			stripped[i] = out
		}()
	}
	wg.Wait()

	assert.Equal(t, map[EntityType]int{Person: 1, Email: n}, s.Counts())
	seen := map[string]bool{}
	for i := range inputs {
		require.Regexp(t, `^\[PERSON_1\], \[EMAIL_\d+\]$`, stripped[i])
		email := strings.TrimPrefix(stripped[i], "[PERSON_1], ")
		assert.False(t, seen[email], "token %s issued twice", email)
		seen[email] = true
		out, err := s.Rehydrate(json.RawMessage(mustJSON(t, stripped[i])))
		require.NoError(t, err)
		assert.Equal(t, mustJSON(t, inputs[i]), string(out))
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestStripJSON(t *testing.T) {
	s := newSessionT(t, KnownValue{Person, "Jane Citizen"})
	// A labelled value runs to the end of its line: stripped as one text,
	// "Name: x" would swallow the rest of this JSON.
	in := `{"event":{"notes":"Name: Bob Example","n":1.50,"tags":["Jane Citizen",true,null]},"change":"Jane Citizen <ok> & 0491 570 006"}`
	out, err := s.StripJSON(context.Background(), json.RawMessage(in))
	require.NoError(t, err)
	assert.Equal(t,
		`{"event":{"notes":"Name: [PERSON_1]","n":1.50,"tags":["[PERSON_2]",true,null]},"change":"[PERSON_2] <ok> & [PHONE_1]"}`,
		string(out), "values stripped one by one; keys, numbers, order and HTML characters kept")

	back, err := s.Rehydrate(out)
	require.NoError(t, err)
	assert.Equal(t, in, string(back))
}

func TestStripJSONKeysAreLeftAlone(t *testing.T) {
	s := newSessionT(t, KnownValue{Person, "Jane Citizen"})
	out, err := s.StripJSON(context.Background(), json.RawMessage(`{"Jane Citizen":"x"}`))
	require.NoError(t, err)
	assert.Equal(t, `{"Jane Citizen":"x"}`, string(out))
}

func TestStripJSONFailsClosed(t *testing.T) {
	// The detector fails only on the second value: the first, which a rule
	// strips, must not have been issued a token either.
	r, err := New(&Options{Detectors: append(RuleDetectors(), &failOnDetector{id: "fake", on: "second"})})
	require.NoError(t, err)
	s, err := r.NewSession(KnownValue{Person, "Jane Citizen"})
	require.NoError(t, err)
	out, err := s.StripJSON(context.Background(), json.RawMessage(`{"a":"Jane Citizen","b":"the second one"}`))
	require.Error(t, err)
	assert.Nil(t, out)
	assert.Contains(t, err.Error(), "model unavailable")
	assert.NotContains(t, err.Error(), "Jane")
	assert.Empty(t, s.Counts(), "nothing issued on the way to failing")
}

// failOnDetector fails on text containing on, and finds nothing otherwise.
type failOnDetector struct {
	id string
	on string
}

func (f *failOnDetector) ID() string          { return f.id }
func (f *failOnDetector) Types() []EntityType { return nil }
func (f *failOnDetector) Detect(_ context.Context, text string) ([]Span, error) {
	if strings.Contains(text, f.on) {
		return nil, errors.New("model unavailable")
	}
	return nil, nil
}

func TestStripJSONInvalid(t *testing.T) {
	for _, in := range []string{``, `{`, `{"a":"Jane Citizen"} x`, `{"a":"Jane Citizen","b":}`} {
		s := newSessionT(t, KnownValue{Person, "Jane Citizen"})
		out, err := s.StripJSON(context.Background(), json.RawMessage(in))
		assert.Error(t, err, in)
		assert.Nil(t, out, in)
		assert.Empty(t, s.Counts(), "nothing issued for %s", in)
	}
}
