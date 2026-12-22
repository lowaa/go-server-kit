package deidentify

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// janeSession has stripped "Jane Citizen" to [PERSON_1] and "0491 570 006"
// to [PHONE_1].
func janeSession(t *testing.T) *Session {
	t.Helper()
	s := newSessionT(t, KnownValue{Person, "Jane Citizen"})
	require.Equal(t, "[PERSON_1] on [PHONE_1]", strip(t, s, "Jane Citizen on 0491 570 006"))
	return s
}

func TestRehydrateNested(t *testing.T) {
	s := janeSession(t)
	out, err := s.Rehydrate(json.RawMessage(`{
		"z_first": "[PERSON_1]",
		"list": ["call [PHONE_1]", 1.50, 1e3, true, null, {"deep": ["[PERSON_1] & <[PHONE_1]>"]}],
		"plain": "no tokens"
	}`))
	require.NoError(t, err)
	// Key order and numbers as the answer wrote them; '&' and '<' not
	// escaped.
	assert.Equal(t,
		`{"z_first":"Jane Citizen","list":["call 0491 570 006",1.50,1e3,true,null,{"deep":["Jane Citizen & <0491 570 006>"]}],"plain":"no tokens"}`,
		string(out))
}

func TestRehydrateScalars(t *testing.T) {
	s := janeSession(t)
	for in, want := range map[string]string{
		`"[PERSON_1]"`: `"Jane Citizen"`,
		`42`:           `42`,
		`null`:         `null`,
		`[]`:           `[]`,
		`{}`:           `{}`,
	} {
		out, err := s.Rehydrate(json.RawMessage(in))
		require.NoError(t, err, in)
		assert.Equal(t, want, string(out))
	}
}

func TestRehydrateKeysAreLeftAlone(t *testing.T) {
	s := janeSession(t)
	out, err := s.Rehydrate(json.RawMessage(`{"[PERSON_1]":"[PERSON_1]"}`))
	require.NoError(t, err)
	assert.Equal(t, `{"[PERSON_1]":"Jane Citizen"}`, string(out))
}

func TestRehydrateBadTokens(t *testing.T) {
	cases := []struct {
		token  string
		reason Reason
	}{
		{"[PERSON_9]", ReasonUnknown},
		{"[EMAIL_1]", ReasonUnknown},
		{"[person_1]", ReasonMangled},
		{"[PERSON 1]", ReasonMangled},
		{"[ PERSON_1 ]", ReasonMangled},
		{"[PERSON1]", ReasonMangled},
		{"[PERSON_01]", ReasonMangled},
		{"[PERSON_0]", ReasonMangled},
		{"PERSON 1", ReasonMangled},
		{"PERSON_1", ReasonMangled},
		{"[Lab-Number-1]", ReasonMangled},
		{"[PERSON\n1]", ReasonMangled},
	}
	for _, c := range cases {
		t.Run(c.token, func(t *testing.T) {
			s := janeSession(t)
			// One bad token spoils its own string, tokens and all, and no
			// other.
			notes := mustJSON(t, "[PERSON_1] said "+c.token)
			out, err := s.Rehydrate(json.RawMessage(`{"notes":[` + notes + `],"name":"[PERSON_1]"}`))
			var rerr *RehydrateError
			require.True(t, errors.As(err, &rerr), "error %v", err)
			assert.Equal(t, []Problem{{Pointer: "/notes/0", Token: c.token, Reason: c.reason}}, rerr.Problems)
			assert.Equal(t, []string{"/notes/0"}, rerr.Pointers())
			assert.Equal(t, `{"notes":[`+notes+`],"name":"Jane Citizen"}`, string(out))
			assert.NotContains(t, err.Error(), "Jane")
			assert.Contains(t, err.Error(), strconv.Quote(c.token))
		})
	}
}

func TestRehydrateLeavesProseAlone(t *testing.T) {
	s := janeSession(t)
	// Lower case without brackets, and types no detector issues, are words.
	answer := `"person 1 and [Ref 2] and Person 3 and ABC_1"`
	out, err := s.Rehydrate(json.RawMessage(answer))
	require.NoError(t, err)
	assert.Equal(t, answer, string(out))
}

func TestRehydratePointerEscaping(t *testing.T) {
	s := janeSession(t)
	_, err := s.Rehydrate(json.RawMessage(`{"a/b":{"c~d":"[PERSON_2]"}}`))
	var rerr *RehydrateError
	require.True(t, errors.As(err, &rerr))
	assert.Equal(t, "/a~1b/c~0d", rerr.Problems[0].Pointer)
}

func TestRehydrateInvalidJSON(t *testing.T) {
	s := janeSession(t)
	for _, in := range []string{``, `{`, `{"a":}`, `[1,]`, `"a" "b"`, `{"a":1}x`, `{1:2}`, strings.Repeat("[", maxDepth+2) + strings.Repeat("]", maxDepth+2)} {
		out, err := s.Rehydrate(json.RawMessage(in))
		assert.Error(t, err, in)
		assert.Nil(t, out, in)
		var rerr *RehydrateError
		assert.False(t, errors.As(err, &rerr), in)
	}
}

// TestRoundTripFixtures strips each fixture, has the model echo the
// stripped text, and gets back exactly the original, so every type of token
// in them is restored to its own value.
func TestRoundTripFixtures(t *testing.T) {
	for _, f := range []string{"lab_report_columns.txt", "lab_report_ocr_noise.txt", "lab_report_misread_label.txt", "free_text.txt"} {
		t.Run(f, func(t *testing.T) {
			s := newSessionT(t, KnownValue{Person, "Jane Citizen"})
			text := readFixture(t, f)
			stripped := strip(t, s, text)
			require.NotEqual(t, text, stripped)
			out, err := s.Rehydrate(json.RawMessage(`{"echo":` + mustJSON(t, stripped) + `}`))
			require.NoError(t, err)
			assert.Equal(t, `{"echo":`+mustJSON(t, text)+`}`, string(out))
		})
	}
}

// TestRoundTripLabReport answers as an extraction model would, with each
// token in a field of its own, and gets each value back.
func TestRoundTripLabReport(t *testing.T) {
	s := newSessionT(t)
	stripped := strip(t, s, readFixture(t, "lab_report_columns.txt"))
	want := map[string]string{
		"[PHONE_1]":      "(02) 5550 1234",
		"[PERSON_1]":     "CITIZEN, Jane Maree",
		"[DOB_1]":        "03/07/1984",
		"[ADDRESS_1]":    "42 Example Street, Faketown NSW 2999",
		"[MEDICARE_1]":   "2123 45670 1",
		"[MRN_1]":        "0098812",
		"[PERSON_2]":     "Dr A. Specimen",
		"[PERSON_3]":     "Dr B. Placeholder",
		"[LAB_NUMBER_1]": "26-4471923",
		"[PHONE_2]":      "0491 570 006",
		"[EMAIL_1]":      "results@acmepath.example",
	}
	answer := map[string]string{"lab_name": "Acme Pathology Lab", "collected": "14/08/2026 08:15"}
	expected := map[string]string{"lab_name": "Acme Pathology Lab", "collected": "14/08/2026 08:15"}
	for tok, value := range want {
		require.Contains(t, stripped, tok)
		answer[tok] = tok
		expected[tok] = value
	}
	out, err := s.Rehydrate(json.RawMessage(mustJSON(t, answer)))
	require.NoError(t, err)
	assert.JSONEq(t, mustJSON(t, expected), string(out))
}
