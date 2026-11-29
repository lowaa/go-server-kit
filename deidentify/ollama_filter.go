package deidentify

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// A small model tags the task as well as the names: a date, "last night",
// a test result's row, a condition. The prompt says not to, and gemma3:1b
// does it anyway, so its strings are held to rules it can't talk its way
// past. Each rule only ever rejects a string the model found; nothing here
// finds anything.
//
// The rules lean towards hiding: a string is rejected only when it has
// nothing that could be part of a name in it, or (for an organisation, a
// place or an address) nothing written like one. The cost is a name that
// is also one of the words below: someone called April, Sunday or Autumn
// is sent as written.

// occurrence is one place a model's string was found: text[start:end].
type occurrence struct {
	text string
	// index is which of the texts asked about text is.
	index      int
	start, end int
}

func (o *occurrence) value() string { return o.text[o.start:o.end] }

// rejection is why a model's string was rejected, for the log's counts.
type rejection string

const (
	accepted rejection = ""
	// noNameWord: every word is a number, a unit, a date or time word, or
	// a word like "the" or "for" -- "10 to 18 April 2025", "last night",
	// "128 g/L", "(115-165)".
	noNameWord rejection = "no_name_word"
	// notProperName: an organisation, place or address written nowhere
	// with capitals, so not a name: "shingles", "blood sugar", "metformin".
	notProperName rejection = "not_proper_name"
	// resultRow: found only as the label of a lab result's row, a test
	// name: "Haemoglobin" in "Haemoglobin 128 g/L (115-165)".
	resultRow rejection = "result_row"
)

// judge is which of occ, the places the model's string value of type typ
// was found, to hide: none, and why, if the string is rejected.
//
// Where the places disagree it leans to hiding, as the detector does with
// case: an organisation written as a name anywhere is hidden everywhere it
// is, lower case too. A result row's label is the one place left as it is,
// and only that place: text that puts a name at the start of a line that
// looks like a result must not get the name sent from everywhere else.
func judge(typ EntityType, value string, occ []occurrence) ([]occurrence, rejection) {
	if !hasNameWord(value) {
		return nil, noNameWord
	}
	// A person's name is taken as typed, lower case and all: people write
	// "saw dr smith". An organisation, place or address in lower case is
	// far more often a word the model mistook for one.
	if typ == Organisation || typ == Place || typ == Address {
		if !slices.ContainsFunc(occ, func(o occurrence) bool { return properName(typ, o.value()) }) {
			return nil, notProperName
		}
	}
	kept := slices.DeleteFunc(slices.Clone(occ), func(o occurrence) bool { return labelsResultRow(&o) })
	if len(kept) == 0 {
		return nil, resultRow
	}
	return kept, accepted
}

// words is s split at spaces, each word without the punctuation around it.
// A word keeps what is inside it: "O'Brien", "Specimen-Reyes", "g/L".
func words(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' }) {
		w := strings.TrimFunc(f, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '/' && r != '%'
		})
		if w != "" {
			out = append(out, w)
		}
	}
	return out
}

// hasNameWord is whether any word of s could be part of a name.
func hasNameWord(s string) bool {
	ws := words(s)
	// A month's or day's short form may be a name ("Jan"); in a string
	// with a number in it, it is taken for a date's.
	dated := false
	for _, w := range ws {
		if strings.ContainsFunc(w, unicode.IsDigit) {
			dated = true
		}
	}
	for _, w := range ws {
		if isNameWord(w, dated) {
			return true
		}
	}
	return false
}

func isNameWord(w string, dated bool) bool {
	letters := 0
	for _, r := range w {
		switch {
		case unicode.IsDigit(r):
			// A number, a date, an ordinal ("2nd"), a dose ("500mg").
			return false
		case r == '/':
			// A unit ("g/L", "mmol/mol").
			return false
		case unicode.IsLetter(r):
			letters++
		}
	}
	if letters < 2 {
		// No letter, or an initial or a flag ("H") on its own.
		return false
	}
	lower := strings.ToLower(w)
	if nonNameWords[lower] {
		return false
	}
	return !(dated && dateAbbreviations[lower])
}

// properName is whether value, as written in the text, is written like a
// name: each word that could be part of a name starts with a capital
// ("St Placeholder's Hospital", "EXAMPLE PATHOLOGY"), bar a particle ("Clinique
// de la Paix", "van der Berg Clinic"). An address may instead
// start with a street number ("14 example close").
func properName(typ EntityType, value string) bool {
	ws := words(value)
	if typ == Address && len(ws) > 0 && streetNumberRe.MatchString(ws[0]) {
		return hasNameWord(value)
	}
	named := false
	for _, w := range ws {
		if !isNameWord(w, false) {
			continue
		}
		named = true
		if first := []rune(w)[0]; !unicode.IsUpper(first) && !nameParticles[w] {
			return false
		}
	}
	return named
}

// nameParticles are the lower-case words inside names.
var nameParticles = set("de", "da", "di", "del", "della", "der", "den", "du", "des", "la", "le", "van", "von", "y", "bin", "binti", "al")

var streetNumberRe = regexp.MustCompile(`^(?:\d+[A-Za-z]?|\d+/\d+[A-Za-z]?)$`)

// resultRowRe is a lab report's result row: a label, a number (after a
// method in brackets, maybe: "HbA1c (IFCC) 43"), then the rest of the line,
// which must hold a unit or a reference range for it to be a result.
var resultRowRe = regexp.MustCompile(`(?m)^[ \t]*(\S.*?)[ \t]+(?:\([^)\n]*\)[ \t]+)?[<>≤≥]?\d[\d.,]*(?:[ \t]+|$)(.*)$`)

// referenceRangeRe is a reference range in brackets: "(115-165)",
// "(<5.5)", "( > 59 )". A phone's area code ("(02)") is not one.
var referenceRangeRe = regexp.MustCompile(`\(\s*(?:[<>≤≥]\s*\d[\d.]*|\d[\d.]*\s*[-–]\s*\d[\d.]*)\s*\)`)

// labelsResultRow is whether o starts inside the label of a result row.
func labelsResultRow(o *occurrence) bool {
	lineStart := strings.LastIndexByte(o.text[:o.start], '\n') + 1
	lineEnd := strings.IndexByte(o.text[o.start:], '\n')
	if lineEnd < 0 {
		lineEnd = len(o.text)
	} else {
		lineEnd += o.start
	}
	line := o.text[lineStart:lineEnd]
	m := resultRowRe.FindStringSubmatchIndex(line)
	if m == nil {
		return false
	}
	labelStart, labelEnd := lineStart+m[2], lineStart+m[3]
	if o.start < labelStart || o.start >= labelEnd {
		return false
	}
	rest := line[m[4]:]
	if referenceRangeRe.MatchString(rest) {
		return true
	}
	for _, w := range words(rest) {
		if isUnit(w) {
			return true
		}
	}
	return false
}

// isUnit is whether w is a result's unit: "g/L", "x10^9/L", "%", "fL".
func isUnit(w string) bool {
	if w == "%" {
		return true
	}
	if strings.Contains(w, "/") && strings.ContainsFunc(w, unicode.IsLetter) {
		return true
	}
	return resultUnits[strings.ToLower(w)]
}

func set(ws ...string) map[string]bool {
	m := make(map[string]bool, len(ws))
	for _, w := range ws {
		m[w] = true
	}
	return m
}

// resultUnits are units without a "/" in them, as a result row writes them.
var resultUnits = set("fl", "pg", "mg", "mcg", "ug", "µg", "ng", "g", "kg", "ml", "mmol", "umol", "µmol", "pmol", "nmol", "iu", "miu", "mu", "u", "mmhg", "sec", "secs", "ratio")

// dateAbbreviations are months' and days' short forms, which are also
// names ("Jan", "Sat" less so): words of a date only next to a number.
var dateAbbreviations = set(
	"jan", "feb", "mar", "apr", "jun", "jul", "aug", "sep", "sept", "oct", "nov", "dec",
	"mon", "tue", "tues", "wed", "thu", "thur", "thurs", "fri", "sat", "sun",
)

// nonNameWords are words that are no part of a name: months, days and
// seasons (a deliberate trade-off: a person called April or June is sent
// as written), other words of times and frequencies, numbers in words,
// units, and the little words a model takes in with them ("on Sunday",
// "for", "this").
var nonNameWords = set(slices.Concat(calendarWordList, []string{
	// times and frequencies
	"today", "tonight", "yesterday", "tomorrow", "morning", "mornings", "afternoon", "afternoons",
	"evening", "evenings", "night", "nights", "overnight", "noon", "midday", "midnight",
	"day", "days", "daily", "week", "weeks", "weekly", "weekend", "weekends", "fortnight", "fortnights", "fortnightly",
	"month", "months", "monthly", "year", "years", "yearly", "annual", "annually",
	"hour", "hours", "hourly", "minute", "minutes", "second", "seconds", "am", "pm", "date", "dated", "time", "times",
	"ago", "last", "next", "past", "previous", "following", "later", "earlier", "early", "late", "mid",
	"since", "until", "till", "now", "then", "recently", "lately", "once", "twice", "every", "each", "per",
	// numbers in words
	"one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten", "eleven", "twelve",
	"twenty", "thirty", "forty", "fifty", "hundred", "dozen", "half", "quarter", "few", "several", "couple",
	"first", "third", "fourth", "fifth", "sixth", "seventh", "eighth", "ninth", "tenth",
	// units without a number
	"mg", "mcg", "ug", "kg", "ml", "mmol", "umol", "pmol", "nmol", "iu", "fl", "pg", "mmhg", "bpm", "km", "cm", "mm",
	// titles: "Dr" on its own is no one
	"dr", "mr", "mrs", "ms", "miss", "mx", "prof",
	// little words
	"the", "a", "an", "and", "or", "of", "to", "from", "on", "in", "at", "by", "for", "with", "about", "around",
	"before", "after", "during", "between", "this", "that", "these", "those",
	"i", "me", "my", "you", "your", "he", "him", "his", "she", "her", "we", "us", "our", "they", "them", "their", "it", "its",
})...)
