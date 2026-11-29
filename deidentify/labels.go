package deidentify

import (
	"context"
	"regexp"
	"strings"
)

// LabelDetector finds the value after a label a lab report prints:
// "Patient: SMITH, Jane", "DOB 01/02/1980", "Ref Dr: A. Jones".
//
// OCR loses colons and adds or drops spaces, so a label needs no colon --
// but then it must start a line or follow a column gap, so that "the name
// of the test" in prose is left alone. A value runs to the end of the line,
// a column gap (two spaces or a tab) or the next label. A label alone on
// its line takes the next line, as a table read row by row prints it.
//
// OCR misreads labels as well as values. "Patient" is matched with the
// letters OCR confuses ("Patlent"), and a line of just "<word> Name" -- a
// misread word, then the label -- takes the next line as a name, unless
// the word names another field ("Lab Name", "Test Name").
//
// It prefers hiding too much to too little: "Patient Details" as a heading
// loses "Details".
type LabelDetector struct {
	label *regexp.Regexp
	// types is the type of each of label's capture groups, in order.
	types []EntityType
	// stop ends a value at a word that only starts another field.
	stop *regexp.Regexp
}

// patient is "patient" with the letters OCR swaps for i and n: "Patlent",
// "Pat1ent", "Patiemt".
const patient = `pat[il1|!]e[nm]t`

// labels, most specific first: at one position the first that matches
// wins, so "Patient ID" is an MRN and not a PERSON labelled "Patient".
// A space in a pattern stands for any run of spaces or tabs, none
// included.
var labels = []struct {
	typ      EntityType
	patterns []string
}{
	{MRN, []string{patient + ` id`, `medical record (?:no|number)\.?`, `hospital (?:no|number|id)\.?`, `u\.?r\.?n\.?`, `ur (?:no|number)\.?`, `mrn`, `ur`}},
	{Medicare, []string{`medicare(?: card)?(?: (?:no|number))?\.?`}},
	{IHI, []string{`ihi(?: (?:no|number))?\.?`}},
	{LabNo, []string{`lab\.? (?:no|number|ref|id)\.?`, `accession(?: (?:no|number))?\.?`, `episode (?:no|number)\.?`, `request (?:no|number)\.?`, `specimen (?:no|number|id)\.?`}},
	{DOB, []string{`date of birth`, `birth date`, `d\.? ?o\.? ?b\.?`}},
	{Address, []string{`address`, `addr\.?`}},
	{Person, []string{
		patient + ` name`, `full name`, `given names?`, `first name`, `last name`, `family name`, `surname`,
		`ref(?:erring)?\.? (?:dr|doctor)\.?`, `requesting (?:dr|doctor)\.?`, `referred by`, `copy to`,
		patient, `name`,
	}},
}

// stopWords are other fields a report prints on the same line as an
// identifier. Unlike a label, they end a value only with a colon after
// them, as they are ordinary words too.
const stopWords = `sex|gender|age|collected|received|reported|requested|date|time|phone|ph|tel|mobile|fax|page|provider|clinic|lab|laboratory|specimen|test|tests|ward|location`

// misreadNameRe is a line of one word and then "name", which
// LabelDetector.labels takes as a label alone on its line even though the
// word before it is no label: OCR misreads the word ("Pateint Name"), and
// a line that short is a heading, not prose. Group 1 is the word.
var misreadNameRe = regexp.MustCompile(`(?i)^[ \t]*([a-z0-9|!'.]+)[ \t]+name[ \t]*$`)

// otherFieldRe is a word that makes "<word> Name" the name of something
// other than a person. It is its own list rather than stopWords: a
// "Provider Name" or "Ward Name" may well be a person's.
var otherFieldRe = regexp.MustCompile(`(?i)^(?:lab|laboratory|test|tests|specimen|sample|panel|analyte|units?|file|product|drug|medication|brand|trade|generic|clinic|practice|hospital|location|street|suburb|town|city|company|business|organi[sz]ation)$`)

// valueSep is what may sit between a label and its value.
var valueSepRe = regexp.MustCompile(`^[ \t]*[:#=\-.]?[ \t]*`)

// dateRe is a date at the start of a value. OCR puts spaces inside the
// numbers as well as around the separators.
var dateRe = regexp.MustCompile(`(?i)^(?:\d(?: ?\d)? ?[/.\-] ?\d(?: ?\d)? ?[/.\-] ?\d(?: ?\d){1,3}|\d{4}-\d{1,2}-\d{1,2}|\d{1,2}[ \-]?[a-z]{3,9}\.?,?[ \-]?\d{2,4})`)

func NewLabelDetector() *LabelDetector {
	var groups []string
	var types []EntityType
	for _, l := range labels {
		for _, p := range l.patterns {
			groups = append(groups, "("+strings.ReplaceAll(p, " ", `[ \t]*`)+")")
			types = append(types, l.typ)
		}
	}
	return &LabelDetector{
		label: regexp.MustCompile(`(?i)` + strings.Join(groups, "|")),
		types: types,
		stop:  regexp.MustCompile(`(?i)(?:^|[ \t])(?:` + stopWords + `)[ \t]*:`),
	}
}

func (d *LabelDetector) ID() string { return "labels/2" }

func (d *LabelDetector) Types() []EntityType {
	return []EntityType{MRN, Medicare, IHI, LabNo, DOB, Address, Person}
}

func (d *LabelDetector) Detect(_ context.Context, text string) ([]Span, error) {
	var spans []Span
	ls := d.labels(text)
	for i, l := range ls {
		// A value ends where the next label starts, if not before.
		limit := len(text)
		if i+1 < len(ls) {
			limit = ls[i+1].start
		}
		if sp, ok := d.value(text, l, limit); ok {
			spans = append(spans, sp)
		}
	}
	return spans, nil
}

// labelAt is a label found in text: text[start:end], and the type of the
// value after it.
type labelAt struct {
	start, end int
	typ        EntityType
	// separated is whether a ':' or the like follows it.
	separated bool
}

// labels finds every label in text that stands as a label: a whole word,
// with a separator after it or at the start of a line or column.
func (d *LabelDetector) labels(text string) []labelAt {
	var found []labelAt
	for _, m := range d.label.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[0], m[1]
		if !wordBoundary(text, start, end) {
			continue
		}
		typ := d.groupType(m)
		sep := valueSepRe.FindString(text[end:])
		separated := strings.ContainsAny(sep, ":#=-.")
		if !separated && !startsField(text, start) && !misreadNameLine(text, start, end) {
			continue
		}
		found = append(found, labelAt{start: start, end: end, typ: typ, separated: separated})
	}
	return found
}

func (d *LabelDetector) groupType(m []int) EntityType {
	for g := range d.types {
		if m[2+2*g] >= 0 {
			return d.types[g]
		}
	}
	return ""
}

// startsField is whether text[i:] starts a line, or a column after a gap of
// two spaces or a tab.
func startsField(text string, i int) bool {
	before := text[:i]
	trimmed := strings.TrimRight(before, " \t")
	if trimmed == "" || strings.HasSuffix(trimmed, "\n") || strings.HasSuffix(trimmed, "\r") {
		return true
	}
	gap := before[len(trimmed):]
	return strings.Contains(gap, "\t") || len(gap) >= 2
}

// misreadNameLine is whether the label text[start:end] is "name" at the
// end of a line of "<word> name", the word not another field's.
func misreadNameLine(text string, start, end int) bool {
	if !strings.EqualFold(text[start:end], "name") {
		return false
	}
	lineStart := strings.LastIndexAny(text[:start], "\r\n") + 1
	m := misreadNameRe.FindStringSubmatch(text[lineStart:lineEnd(text, start)])
	return m != nil && !otherFieldRe.MatchString(strings.Trim(m[1], "'."))
}

// value is the span of the value after label l, if it has one.
func (d *LabelDetector) value(text string, l labelAt, limit int) (Span, bool) {
	start := l.end + len(valueSepRe.FindString(text[l.end:]))
	end := lineEnd(text, start)
	if strings.TrimSpace(text[start:end]) == "" {
		// Alone on its line: the value is on the next one, if that isn't
		// blank.
		next := strings.TrimPrefix(text[end:], "\r")
		if !strings.HasPrefix(next, "\n") {
			return Span{}, false
		}
		start = len(text) - len(strings.TrimLeft(next[1:], " \t"))
		end = lineEnd(text, start)
	}
	if start >= limit {
		return Span{}, false
	}
	end = d.cut(text, start, min(end, limit))
	if l.typ == Address {
		end = d.continueAddress(text, end, limit)
	}
	start, end = trimValue(text, start, end)
	value := text[start:end]
	if l.typ == DOB {
		// Only the date, so a field run on after it stays in the clear. A
		// value that isn't one counts only after a colon: OCR garbles
		// dates, but "Do B vitamins help?" starting a line is not a DOB.
		if dm := dateRe.FindString(value); dm != "" {
			end = start + len(dm)
			value = dm
		} else if !l.separated {
			return Span{}, false
		}
	}
	if !hasAlnum(value) {
		return Span{}, false
	}
	// An identifier number has digits; without one, a label at the start of
	// a line in prose ("Episode of dizziness") is a word, not a label.
	if isNumberType(l.typ) && !strings.ContainsAny(value, "0123456789") {
		return Span{}, false
	}
	return Span{Start: start, End: end, Type: l.typ}, true
}

// cut ends a value at a column gap or a stop word.
func (d *LabelDetector) cut(text string, start, end int) int {
	v := text[start:end]
	if i := strings.Index(v, "\t"); i >= 0 {
		v = v[:i]
	}
	if i := strings.Index(v, "  "); i >= 0 {
		v = v[:i]
	}
	if loc := d.stop.FindStringIndex(v); loc != nil && loc[0] > 0 {
		v = v[:loc[0]]
	}
	return start + len(v)
}

// continueAddress takes an address that ends its line with a comma on
// to the next line ("42 Example Street,\nFaketown NSW 2999"), and the one
// after, as reports wrap them.
func (d *LabelDetector) continueAddress(text string, end, limit int) int {
	for range 2 {
		if !strings.HasSuffix(strings.TrimRight(text[:end], " \t"), ",") {
			break
		}
		next := strings.TrimPrefix(strings.TrimLeft(text[end:], " \t"), "\r")
		if !strings.HasPrefix(next, "\n") {
			break
		}
		start := len(text) - len(strings.TrimLeft(next[1:], " \t"))
		stop := min(lineEnd(text, start), limit)
		if start >= stop {
			break
		}
		end = d.cut(text, start, stop)
	}
	return end
}

func lineEnd(text string, start int) int {
	if i := strings.IndexAny(text[start:], "\r\n"); i >= 0 {
		return start + i
	}
	return len(text)
}

// trimValue drops spaces and punctuation from both ends of a value.
func trimValue(text string, start, end int) (int, int) {
	const cut = " \t,;:.-#="
	v := text[start:end]
	trimmedLeft := strings.TrimLeft(v, cut)
	start += len(v) - len(trimmedLeft)
	end = start + len(strings.TrimRight(trimmedLeft, cut))
	return start, end
}

func hasAlnum(s string) bool {
	return strings.IndexFunc(s, isWordRune) >= 0
}

func isNumberType(t EntityType) bool {
	switch t {
	case MRN, Medicare, IHI, LabNo:
		return true
	}
	return false
}
