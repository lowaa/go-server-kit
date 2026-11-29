package deidentify

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const knownDetectorID = "known/2"

// knownDetector finds the session's known values: case-insensitively, with
// any run of whitespace standing for any other (OCR and line wrapping
// change spacing), and only as whole words.
type knownDetector struct {
	values []knownPattern
	types  []EntityType
}

type knownPattern struct {
	re   *regexp.Regexp
	typ  EntityType
	rule knownWordRule
}

func newKnownDetector(known []KnownValue) *knownDetector {
	d := &knownDetector{}
	seen := map[valueKey]bool{}
	for _, k := range known {
		key := valueKey{typ: k.Type, value: normalize(k.Type, k.Value)}
		if utf8.RuneCountInString(key.value) < 2 || seen[key] {
			continue
		}
		seen[key] = true
		if !slices.Contains(d.types, k.Type) {
			d.types = append(d.types, k.Type)
		}
		d.values = append(d.values, knownPattern{
			re:   regexp.MustCompile(`(?i)` + spacingTolerant(k.Value)),
			typ:  k.Type,
			rule: knownWordRuleFor(k.Value),
		})
	}
	return d
}

func (d *knownDetector) ID() string { return knownDetectorID }

func (d *knownDetector) Types() []EntityType { return d.types }

func (d *knownDetector) Detect(_ context.Context, text string) ([]Span, error) {
	var spans []Span
	for _, k := range d.values {
		for _, m := range k.re.FindAllStringIndex(text, -1) {
			if wordBoundary(text, m[0], m[1]) && k.rule.allows(text, m[0], m[1]) {
				spans = append(spans, Span{Start: m[0], End: m[1], Type: k.typ})
			}
		}
	}
	return spans, nil
}

// spacingTolerant is a regexp matching value literally, except that any
// run of whitespace in it matches any other: OCR and line wrapping change
// spacing.
func spacingTolerant(value string) string {
	words := strings.Fields(value)
	for i, w := range words {
		words[i] = regexp.QuoteMeta(w)
	}
	return strings.Join(words, `\s+`)
}

// wordBoundary is whether text[start:end] is not part of a longer word.
// regexp's \b knows only ASCII letters, and names often aren't.
func wordBoundary(text string, start, end int) bool {
	if r, _ := utf8.DecodeLastRuneInString(text[:start]); start > 0 && isWordRune(r) {
		return false
	}
	if r, _ := utf8.DecodeRuneInString(text[end:]); end < len(text) && isWordRune(r) {
		return false
	}
	return true
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
