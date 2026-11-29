package deidentify

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Session strips the texts of one request and rehydrates the model's
// answer to them. The same value gets the same token in every text the
// session strips, so the caller can strip the user's text and the data it
// puts in the system prompt through one session.
//
// The value<->token map lives in the session's memory. Nothing here logs
// or returns it in an error; printing or logging a Session shows only
// Counts. The one way it leaves is MarshalState, for a conversation that
// outlives the request. It is safe for concurrent use.
type Session struct {
	r     *Redactor
	known *declared

	mu sync.Mutex
	// tokens is the token issued for each value, by valueKey.
	tokens map[valueKey]string
	// values is the value each issued token stands for: the first spelling
	// of it seen.
	values map[string]string
	issued map[EntityType]int
	// passthrough is unbracketed token-like text (PERSON 1) that was already
	// in a stripped text, so the model repeating it is not a mangled token.
	// It was sent to the model, so it holds nothing the map hides.
	passthrough map[string]bool
}

type valueKey struct {
	typ   EntityType
	value string
}

func newSession(r *Redactor, known *declared) *Session {
	return &Session{
		r:           r,
		known:       known,
		tokens:      map[valueKey]string{},
		values:      map[string]string{},
		issued:      map[EntityType]int{},
		passthrough: map[string]bool{},
	}
}

// Strip returns text with each identifier replaced by its token. If any
// detector fails, it returns the error and no text: nothing partly
// stripped is ever handed back.
//
// Strip already-stripped text only through the session that stripped it,
// and not twice: a token in the input is token-like text, which is kept as
// it is, not swapped back for the value.
func (s *Session) Strip(ctx context.Context, text string) (string, error) {
	groups, err := s.find(ctx, []string{text})
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replace(text, groups[0])
}

// StripJSON is Strip for a JSON value: each string value in it (not the
// object keys) is stripped on its own, and keys, numbers and the order of
// everything are kept. Stripping JSON as one text could let a detector's
// span run across a value's closing quote -- a labelled value runs to the
// end of its line -- and break the JSON or strip its structure. As with
// Strip, an error comes with no JSON, and the detectors run over every
// value before any token is issued, so one failing on a later value
// leaves nothing issued for an earlier one.
//
// A BatchDetector is asked once for all the values, so a caller with
// several texts to strip for one request -- a model detector costs a call
// each time it is asked -- can pack them into one JSON value.
func (s *Session) StripJSON(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var texts []string
	if _, err := walkStrings(raw, func(v, _ string) (string, error) {
		texts = append(texts, v)
		return v, nil
	}); err != nil {
		return nil, fmt.Errorf("deidentify: strip JSON: %w", err)
	}
	groups, err := s.find(ctx, texts)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	i := 0
	out, err := walkStrings(raw, func(v, _ string) (string, error) {
		stripped, err := s.replace(v, groups[i])
		i++
		return stripped, err
	})
	if err != nil {
		return nil, fmt.Errorf("deidentify: strip JSON: %w", err)
	}
	return out, nil
}

// find is the identifiers in each of texts, merged: what Strip replaces.
func (s *Session) find(ctx context.Context, texts []string) ([][]Span, error) {
	spans, err := s.detect(ctx, texts)
	if err != nil {
		return nil, err
	}
	groups := make([][]Span, len(spans))
	for i := range spans {
		groups[i] = merge(spans[i])
	}
	return groups, nil
}

// replace is text with each of groups replaced by its token. The caller
// holds s.mu.
func (s *Session) replace(text string, groups []Span) (string, error) {
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, g := range groups {
		value := text[g.Start:g.End]
		key := valueKey{typ: g.Type, value: normalize(g.Type, value)}
		if key.value == "" {
			// No letter or digit: nothing in it identifies anyone.
			continue
		}
		b.WriteString(text[last:g.Start])
		b.WriteString(s.tokenFor(key, value))
		last = g.End
	}
	b.WriteString(text[last:])
	stripped := b.String()

	for _, t := range findTokenLike(stripped, s.r.types) {
		tok := stripped[t.start:t.end]
		if !t.bracketed {
			s.passthrough[tok] = true
			continue
		}
		// Every bracketed token-like stretch of the input became a Literal,
		// so one here that isn't issued would be a bug in the merge, and
		// would make the answer ambiguous: fail closed.
		if _, ok := s.values[tok]; !ok || !t.exact {
			return "", fmt.Errorf("deidentify: stripped text holds token-like text at byte %d that the session did not issue", t.start)
		}
	}
	return stripped, nil
}

func (s *Session) tokenFor(key valueKey, value string) string {
	if tok, ok := s.tokens[key]; ok {
		return tok
	}
	s.issued[key.typ]++
	tok := formatToken(key.typ, s.issued[key.typ])
	s.tokens[key] = tok
	s.values[tok] = value
	return tok
}

// detected is a span with the rank of whoever found it: a lower rank wins
// a tie in merge.
type detected struct {
	Span
	rank int
}

func (s *Session) detect(ctx context.Context, texts []string) ([][]detected, error) {
	spans := make([][]detected, len(texts))
	for i, text := range texts {
		for _, t := range findTokenLike(text, s.r.types) {
			if t.bracketed {
				spans[i] = append(spans[i], detected{Span: Span{Start: t.start, End: t.end, Type: Literal}})
			}
		}
	}
	detectors := append([]*declared{s.known}, s.r.detectors...)
	for rank, d := range detectors {
		found, err := detectAll(ctx, d, texts)
		if err != nil {
			return nil, fmt.Errorf("deidentify: detector %q: %w", d.ID(), err)
		}
		for i, text := range texts {
			for _, sp := range found[i] {
				if err := check(d, text, sp); err != nil {
					return nil, fmt.Errorf("deidentify: detector %q: %w", d.ID(), err)
				}
				spans[i] = append(spans[i], detected{Span: sp, rank: rank + 1})
			}
		}
	}
	return spans, nil
}

// detectAll is d's spans in each of texts: from one DetectBatch call if d
// is a BatchDetector, else from a Detect call per text.
func detectAll(ctx context.Context, d *declared, texts []string) ([][]Span, error) {
	if b, ok := d.Detector.(BatchDetector); ok {
		found, err := b.DetectBatch(ctx, texts)
		if err != nil {
			return nil, err
		}
		if len(found) != len(texts) {
			return nil, fmt.Errorf("DetectBatch returned spans for %d texts, given %d", len(found), len(texts))
		}
		return found, nil
	}
	found := make([][]Span, len(texts))
	for i, text := range texts {
		var err error
		if found[i], err = d.Detect(ctx, text); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// check holds a detector's span to what Strip can replace. The error says
// where, never what.
func check(d *declared, text string, sp Span) error {
	switch {
	case sp.Start < 0 || sp.End > len(text) || sp.Start >= sp.End:
		return fmt.Errorf("span [%d, %d) is outside the text or empty", sp.Start, sp.End)
	case !utf8.RuneStart(text[sp.Start]) || (sp.End < len(text) && !utf8.RuneStart(text[sp.End])):
		return fmt.Errorf("span [%d, %d) splits a character", sp.Start, sp.End)
	case !d.types[sp.Type]:
		return fmt.Errorf("span type %q is not one of its Types", string(sp.Type))
	}
	return nil
}

// merge joins overlapping spans into their union, so a merge can only hide
// more text, never less. The union takes Literal's type if a Literal is in
// it (it must come back verbatim), else the longest span's, a tie going to
// the lower rank.
func merge(spans []detected) []Span {
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].Start < spans[j].Start })
	var out []Span
	for i := 0; i < len(spans); {
		g := Span{Start: spans[i].Start, End: spans[i].End}
		best := spans[i]
		literal := false
		for ; i < len(spans) && spans[i].Start < g.End; i++ {
			sp := spans[i]
			g.End = max(g.End, sp.End)
			literal = literal || sp.Type == Literal
			if l, bl := sp.End-sp.Start, best.End-best.Start; l > bl || (l == bl && sp.rank < best.rank) {
				best = sp
			}
		}
		g.Type = best.Type
		if literal {
			g.Type = Literal
		}
		out = append(out, g)
	}
	return out
}

// normalize is the form two spellings of one value share, so they get one
// token: case and everything but letters and digits are dropped
// ("0491 570 006" is "0491570006"). A Literal is kept exact, since it must
// come back as it was.
func normalize(t EntityType, value string) string {
	if t == Literal {
		return value
	}
	var b strings.Builder
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// Counts is how many distinct values of each type the session has
// replaced: safe to log or export, unlike the values themselves.
func (s *Session) Counts() map[EntityType]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := make(map[EntityType]int, len(s.issued))
	for t, n := range s.issued {
		counts[t] = n
	}
	return counts
}

// String shows only Counts, as Format and LogValue do, so a session that
// ends up in a log line or an error by mistake does not take the map with
// it.
func (s *Session) String() string {
	counts := s.Counts()
	types := make([]string, 0, len(counts))
	for t := range counts {
		types = append(types, string(t))
	}
	slices.Sort(types)
	parts := make([]string, len(types))
	for i, t := range types {
		parts[i] = fmt.Sprintf("%s=%d", t, counts[EntityType(t)])
	}
	return "deidentify.Session{" + strings.Join(parts, " ") + "}"
}

func (s *Session) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(s.String()))
}

func (s *Session) LogValue() slog.Value {
	counts := s.Counts()
	attrs := make([]slog.Attr, 0, len(counts))
	for t, n := range counts {
		attrs = append(attrs, slog.Int(string(t), n))
	}
	slices.SortFunc(attrs, func(a, b slog.Attr) int { return strings.Compare(a.Key, b.Key) })
	return slog.GroupValue(attrs...)
}
