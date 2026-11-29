package deidentify

import (
	"context"
	"regexp"
	"strings"
)

// RuleDetectors is the rule-based set: labelled fields of lab reports, and
// identifiers with a recognisable shape (email, phone, Medicare, IHI, URL).
func RuleDetectors() []Detector {
	return []Detector{NewLabelDetector(), NewPatternDetector()}
}

// PatternDetector finds identifiers by their shape alone. Dates are left
// alone: the tasks need them, and a date of birth is caught by its label.
type PatternDetector struct {
	patterns []pattern
}

type pattern struct {
	typ EntityType
	re  *regexp.Regexp
	// digits: the match must not run on into further digits, which would
	// make it part of a longer number.
	digits bool
	// valid, if set, is a checksum or length check that keeps a number of
	// the right shape that isn't one (a lab value, a reference) in the
	// clear.
	valid func(digits string) bool
	// trim drops these from the end of a match: punctuation that ends the
	// sentence rather than the URL.
	trim string
}

func NewPatternDetector() *PatternDetector {
	const sep = `[ \-]?`
	return &PatternDetector{patterns: []pattern{
		{typ: Email, re: regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)*\.[A-Za-z]{2,}`)},
		{typ: URL, re: regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s<>"'\x60]+`), trim: `.,;:!?)]}'"`},
		// IHI before Medicare and phone: it is longer, and a run of its
		// digits could pass for either.
		{typ: IHI, re: regexp.MustCompile(`8003` + sep + `60\d{2}` + sep + `\d{4}` + sep + `\d{4}`), digits: true, valid: luhn},
		{typ: Medicare, re: regexp.MustCompile(`[2-6]\d{3}` + sep + `\d{5}` + sep + `\d(?:[ \-/]?[1-9])?`), digits: true, valid: medicareCheck},
		// Australian mobiles and landlines, local or +61, and 1300/1800.
		{typ: Phone, re: regexp.MustCompile(`(?:\+?61` + sep + `|0)4` + sep + `\d{2}` + sep + `\d{3}` + sep + `\d{3}`), digits: true},
		{typ: Phone, re: regexp.MustCompile(`(?:\+?61` + sep + `\(?0?\)?|\(?0)[2378]\)?` + sep + `\d{4}` + sep + `\d{4}`), digits: true},
		{typ: Phone, re: regexp.MustCompile(`1[38]00` + sep + `\d{3}` + sep + `\d{3}`), digits: true},
		// Anything else written internationally.
		{typ: Phone, re: regexp.MustCompile(`\+[1-9][\d \-()]{6,18}\d`), digits: true, valid: func(d string) bool { return len(d) >= 8 && len(d) <= 15 }},
	}}
}

func (d *PatternDetector) ID() string { return "patterns/1" }

func (d *PatternDetector) Types() []EntityType {
	return []EntityType{Email, URL, IHI, Medicare, Phone}
}

func (d *PatternDetector) Detect(_ context.Context, text string) ([]Span, error) {
	var spans []Span
	for _, p := range d.patterns {
		for _, m := range p.re.FindAllStringIndex(text, -1) {
			start, end := m[0], m[1]
			if p.trim != "" {
				end = start + len(strings.TrimRight(text[start:end], p.trim))
			}
			if p.digits && (isDigitAt(text, start-1) || isDigitAt(text, end)) {
				continue
			}
			if p.valid != nil && !p.valid(onlyDigits(text[start:end])) {
				continue
			}
			spans = append(spans, Span{Start: start, End: end, Type: p.typ})
		}
	}
	return spans, nil
}

func isDigitAt(text string, i int) bool {
	return i >= 0 && i < len(text) && text[i] >= '0' && text[i] <= '9'
}

func onlyDigits(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// medicareCheck is the Medicare card number's check digit: the first eight
// digits weighted 1,3,7,9,1,3,7,9, summed, mod 10, is the ninth. The tenth
// (the issue number) and an eleventh (the person's number on the card) are
// not part of it.
func medicareCheck(d string) bool {
	if len(d) < 10 {
		return false
	}
	weights := [8]int{1, 3, 7, 9, 1, 3, 7, 9}
	sum := 0
	for i, w := range weights {
		sum += int(d[i]-'0') * w
	}
	return sum%10 == int(d[8]-'0')
}

// luhn is the IHI's check: the Luhn algorithm over all sixteen digits.
func luhn(d string) bool {
	if len(d) != 16 {
		return false
	}
	sum := 0
	for i := len(d) - 1; i >= 0; i-- {
		n := int(d[i] - '0')
		if (len(d)-1-i)%2 == 1 {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
	}
	return sum%10 == 0
}
