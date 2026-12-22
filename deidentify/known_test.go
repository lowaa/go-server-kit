package deidentify

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestKnownDetector(t *testing.T) {
	cases := []struct {
		name  string
		known []KnownValue
		text  string
		want  []string
	}{
		{"any case", []KnownValue{{Person, "Jane Citizen"}}, "JANE CITIZEN and jane citizen", []string{"PERSON: JANE CITIZEN", "PERSON: jane citizen"}},
		{"any whitespace", []KnownValue{{Person, "Jane Citizen"}}, "Jane\n  Citizen", []string{"PERSON: Jane\n  Citizen"}},
		{"whole words only", []KnownValue{{Person, "Jane"}}, "Janet and Jane's", []string{"PERSON: Jane"}},
		{"non-ASCII names", []KnownValue{{Person, "Zoë"}}, "Zoë, Zoëy", []string{"PERSON: Zoë"}},
		{"regexp characters are literal", []KnownValue{{Person, "O'Brien (Jr)"}}, "Mr O'Brien (Jr) and O'BrienXJr", []string{"PERSON: O'Brien (Jr)"}},
		{"email", []KnownValue{{Email, "jane@example.com"}}, "jane@example.com, xjane@example.com", []string{"EMAIL: jane@example.com"}},
		{"two letters are enough", []KnownValue{{Person, "Bo"}}, "Bo and Bob", []string{"PERSON: Bo"}},
		{"too short to match safely", []KnownValue{{Person, "J"}, {Person, " "}}, "J J", []string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, found(t, newKnownDetector(c.known), c.text))
		})
	}
}

// namesOf is a person's known values as a caller would pass them: the
// full name, and each name alone.
func namesOf(first, last string) []KnownValue {
	return []KnownValue{{Person, first + " " + last}, {Person, first}, {Person, last}}
}

// A one-word known value that is also a word is matched with care.
// Each rule is tested in pairs: the word kept, the name stripped.
func TestKnownDetector_WordNames(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		// calendar words: not in a date
		{"since a month", "Been taking iron tablets once a day since June.", []string{}},
		{"a month's name", "June's results came back fine.", []string{"PERSON: June"}},
		{"day before month", "Started on 3 June and stopped on 3rd of June.", []string{}},
		{"month before day or year", "Started June 3rd, stopped June, 2025.", []string{}},
		{"part of a month", "Since mid-June, and until the end of June.", []string{}},
		{"end of a range", "Took it from April to June.", []string{}},
		{"start of a range", "Took it June to August, and Monday and Tuesday.", []string{}},
		{"a season", "Walked every day in Summer, and since Summer.", []string{}},
		{"a season's name", "Summer drove me; summer is hot.", []string{"PERSON: Summer"}},
		{"a weekday", "Fasted on Monday, last Monday and every Monday.", []string{}},
		{"a weekday's name", "Monday drove me in.", []string{"PERSON: Monday"}},
		{"a name after a full stop", "Stopped in 2025. June drove me.", []string{"PERSON: June"}},
		{"a name after an ordinary word", "Asked June about it.", []string{"PERSON: June"}},
		// common words: only capitalised or in capitals
		{"a common word", "I will take it as it may help with the green stool.", []string{}},
		{"a common-word name", "Will said Grace has it.", []string{"PERSON: Will", "PERSON: Grace"}},
		{"in capitals", "PATIENT: WILL GREEN", []string{"PERSON: WILL", "PERSON: WILL GREEN", "PERSON: GREEN"}},
		{"a common-word surname", "Saw Dr Green about the green stool.", []string{"PERSON: Green"}},
		{"both rules", "Felt sick since May. May said I may be anaemic.", []string{"PERSON: May"}},
		// full names are matched as before, wherever they are
		{"full name in a date", "Since June Marchetti-Quill moved in.", []string{"PERSON: June Marchetti-Quill", "PERSON: Marchetti-Quill"}},
		{"full name in lower case", "will green and may brown visited.", []string{"PERSON: will green", "PERSON: may brown"}},
		{"surname alone", "marchetti-quill called.", []string{"PERSON: marchetti-quill"}},
	}
	known := slices.Concat(
		namesOf("June", "Marchetti-Quill"), namesOf("Monday", "Quillfeather"),
		namesOf("Will", "Green"), namesOf("Grace", "Placeholder"), namesOf("May", "Brown"),
		namesOf("Summer", "Fakename"),
	)
	d := newKnownDetector(known)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, found(t, d, c.text))
		})
	}
}

// Through a session: the month reaches the model,
// the person's names don't.
func TestSession_KeepsAMonthThatIsAPersonsName(t *testing.T) {
	cases := map[string]struct {
		first, text, want string
	}{
		"June":   {"June", "Been taking iron tablets once a day since June.", "Been taking iron tablets once a day since June."},
		"May":    {"May", "Been taking iron tablets once a day since May.", "Been taking iron tablets once a day since May."},
		"April":  {"April", "Stopped the statin at the end of April; April Smith knows.", "Stopped the statin at the end of April; [PERSON_1] knows."},
		"August": {"August", "Started walking on 2 August. Smith and August came too.", "Started walking on 2 August. [PERSON_1] and [PERSON_2] came too."},
		"Will":   {"Will", "I will start metformin; Will Smith will remind me.", "I will start metformin; [PERSON_1] will remind me."},
		"Grace":  {"Grace", "Said grace before dinner, then Grace drove me.", "Said grace before dinner, then [PERSON_1] drove me."},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newSessionT(t, namesOf(c.first, "Smith")...)
			assert.Equal(t, c.want, strip(t, s, c.text))
		})
	}
}
