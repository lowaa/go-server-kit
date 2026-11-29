package deidentify

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// found runs d over text and returns what it found as "TYPE: value", in
// the order of the text.
func found(t *testing.T, d Detector, text string) []string {
	t.Helper()
	spans, err := d.Detect(context.Background(), text)
	require.NoError(t, err)
	// Detectors may return a span twice (two patterns, one number); the
	// session merges them, so only what was found matters here.
	slices.SortFunc(spans, func(a, b Span) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}
		return a.End - b.End
	})
	spans = slices.Compact(spans)
	out := []string{}
	for _, s := range spans {
		out = append(out, string(s.Type)+": "+text[s.Start:s.End])
	}
	return out
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return string(b)
}

func newRuleRedactor(t *testing.T) *Redactor {
	t.Helper()
	r, err := New(&Options{Detectors: RuleDetectors()})
	require.NoError(t, err)
	return r
}

func newSessionT(t *testing.T, known ...KnownValue) *Session {
	t.Helper()
	s, err := newRuleRedactor(t).NewSession(known...)
	require.NoError(t, err)
	return s
}

func strip(t *testing.T, s *Session, text string) string {
	t.Helper()
	out, err := s.Strip(context.Background(), text)
	require.NoError(t, err)
	return out
}
