package deidentify

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// A known value that is one word may also be an ordinary word: a person
// called Will, May, Grace or Green. Stripping it wherever the word appears
// takes "I will", "green stool" and "since June" from the model too, which
// is the task. So such a value is matched with care:
//   - one that is a common word counts only capitalised or in capitals
//     ("Will said", "WILL"), not as "will";
//   - one that is a month, day or season does not count in a date ("since
//     June", "3 June", "June 2025").
//
// That is a deliberate trade-off, as for the Ollama filter's month words.
// What it lets through: the name in a date's place ("since June moved
// out") and a common-word name typed in lower case ("saw will today"). A
// full name, or a single name that is not a word, is matched wherever it is.

// knownWordRule is how carefully a one-word known value is matched.
type knownWordRule struct {
	// cased: only capitalised or in capitals.
	cased bool
	// calendar: not in a date.
	calendar bool
}

func knownWordRuleFor(value string) knownWordRule {
	if len(strings.Fields(value)) != 1 {
		return knownWordRule{}
	}
	w := strings.ToLower(strings.TrimSpace(value))
	return knownWordRule{cased: commonWordNames[w], calendar: calendarWords[w]}
}

// allows is whether text[start:end], a match of the value, counts.
func (r knownWordRule) allows(text string, start, end int) bool {
	if r.cased && !capitalised(text[start:end]) {
		return false
	}
	if r.calendar && inDate(text, start, end) {
		return false
	}
	return true
}

// capitalised is whether w starts with a capital: "Will", "WILL", not
// "will" or "wILL".
func capitalised(w string) bool {
	r, _ := utf8.DecodeRuneInString(w)
	return unicode.IsUpper(r)
}

// inDate is whether text[start:end] is a word of a date: next to a number
// ("3 June", "June 3rd", "June 2025", "3rd of June"), after a word that
// leads into a date ("since June", "mid-June", "the end of June", "on
// Monday"), or either end of a range ("May to June").
func inDate(text string, start, end int) bool {
	next, at := wordAfter(text, end)
	switch {
	case isNumberWord(next):
		return true
	case rangeJoins[strings.ToLower(next)]:
		if after, _ := wordAfter(text, at); calendarWords[strings.ToLower(after)] {
			return true
		}
	}
	prev, at := wordBefore(text, start)
	prev = strings.ToLower(prev)
	switch {
	case isNumberWord(prev), dateLeads[prev]:
		return true
	case prev == "of":
		before, _ := wordBefore(text, at)
		return isNumberWord(before) || periodParts[strings.ToLower(before)]
	case rangeJoins[prev]:
		before, _ := wordBefore(text, at)
		return calendarWords[strings.ToLower(before)]
	}
	return false
}

// dateSeparator is what may stand between a date's words: "3 June", "June,
// 2025", "mid-June".
func dateSeparator(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == '-' || r == '–' }

// wordBefore is the word ending before i, past any date separators, and
// where it starts. Anything else in between -- a full stop, a bracket --
// means there is none.
func wordBefore(text string, i int) (string, int) {
	for i > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:i])
		if !dateSeparator(r) {
			break
		}
		i -= size
	}
	end := i
	for i > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:i])
		if !isWordRune(r) {
			break
		}
		i -= size
	}
	return text[i:end], i
}

// wordAfter is the word starting after i, past any date separators, and
// where it ends.
func wordAfter(text string, i int) (string, int) {
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		if !dateSeparator(r) {
			break
		}
		i += size
	}
	start := i
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		if !isWordRune(r) {
			break
		}
		i += size
	}
	return text[start:i], i
}

// isNumberWord is whether w is a day or a year: "3", "2025", "3rd".
func isNumberWord(w string) bool {
	digits := strings.TrimRightFunc(w, unicode.IsLetter)
	if digits == "" || strings.ContainsFunc(digits, func(r rune) bool { return !unicode.IsDigit(r) }) {
		return false
	}
	switch strings.ToLower(w[len(digits):]) {
	case "", "st", "nd", "rd", "th":
		return true
	}
	return false
}

// calendarWordList are the months, days and seasons; the Ollama detector's
// filter takes them for no part of a name too.
var calendarWordList = []string{
	"january", "february", "march", "april", "may", "june", "july", "august", "september", "october", "november", "december",
	"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday",
	"mondays", "tuesdays", "wednesdays", "thursdays", "fridays", "saturdays", "sundays",
	"spring", "summer", "autumn", "fall", "winter",
}

var calendarWords = set(calendarWordList...)

// dateLeads are the words that lead into a date: "since June", "on
// Monday", "early autumn".
var dateLeads = set(
	"since", "in", "until", "till", "from", "by", "before", "after", "during", "through", "throughout",
	"early", "mid", "late", "last", "next", "this", "every", "on",
)

// periodParts lead into a date with "of": "the end of June".
var periodParts = set("start", "beginning", "middle", "end")

// rangeJoins join the two ends of a range: "May to June", "Monday and
// Tuesday".
var rangeJoins = set("to", "and", "or")

// commonWordNames are first names and surnames that are also common English
// words, as the user writes them in lower case: "I will", "may be",
// "green stool", "white patches". Not every such name is here; one that
// isn't is stripped wherever the word appears, which costs the task but
// sends no name.
var commonWordNames = set(
	// first names
	"will", "may", "grace", "hope", "faith", "joy", "mercy", "patience", "prudence", "charity", "honor", "honour",
	"mark", "rose", "iris", "ivy", "lily", "daisy", "holly", "heather", "hazel", "olive", "violet", "poppy",
	"pearl", "ruby", "amber", "jade", "crystal", "dawn", "eve", "sandy", "penny", "ginger", "sage", "basil",
	"bill", "bob", "jack", "frank", "guy", "ray", "rob", "sue", "pat", "rich", "drew", "chase", "art", "bud",
	"cliff", "dean", "glen", "gale", "miles", "earl", "sunny", "star", "storm", "rain", "river", "sky",
	"summer", "autumn", "winter", "spring", "fall", "melody", "harmony", "destiny", "bliss", "angel", "major",
	// surnames
	"green", "brown", "white", "black", "gray", "grey", "young", "long", "short", "small", "little", "hill",
	"wood", "woods", "king", "bell", "bush", "hall", "wall", "field", "fields", "rice", "price", "cook",
	"baker", "turner", "carter", "mason", "hunter", "fisher", "parker", "porter", "ward", "wells", "banks",
	"burns", "bond", "lord", "day", "read", "reed", "sharp", "strong", "swift", "bright", "fox", "wolf",
	"bird", "crane", "drake", "lamb", "cross", "church", "chambers", "park", "marsh", "moss", "lake", "pool",
	"ford", "fry", "page", "stone", "waters", "rivers", "brooks", "bishop", "knight", "pope", "love", "power",
	"powers", "booth", "hood", "head", "hand", "bone", "blood", "best", "good", "heart",
	"lane", "street", "nurse", "case", "cash", "free", "gold", "silver", "steel",
)
