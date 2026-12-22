package deidentify

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resume(t *testing.T, s *Session, known ...KnownValue) *Session {
	t.Helper()
	state, err := s.MarshalState()
	require.NoError(t, err)
	restored, err := newRuleRedactor(t).RestoreSession(state, known...)
	require.NoError(t, err)
	return restored
}

func TestRestoreSession(t *testing.T) {
	known := KnownValue{Person, "Jane Citizen"}

	t.Run("the same values keep their tokens", func(t *testing.T) {
		s := resume(t, janeSession(t), known)
		assert.Equal(t, "[PHONE_1] then [PERSON_1]", strip(t, s, "0491 570 006 then Jane Citizen"))
	})

	t.Run("a spelling of a value shares its token", func(t *testing.T) {
		s := resume(t, janeSession(t), known)
		assert.Equal(t, "[PHONE_1]", strip(t, s, "0491570006"))
	})

	t.Run("new values are numbered after the restored ones", func(t *testing.T) {
		s := resume(t, janeSession(t), known)
		assert.Equal(t, "[PHONE_2]", strip(t, s, "0491 570 157"))
	})

	t.Run("tokens are restored to the first spelling", func(t *testing.T) {
		s := resume(t, janeSession(t), known)
		out, err := s.RehydrateText("call [PHONE_1] and ask for [PERSON_1]")
		require.NoError(t, err)
		assert.Equal(t, "call 0491 570 006 and ask for Jane Citizen", out)
	})

	t.Run("an unissued token is still unknown", func(t *testing.T) {
		s := resume(t, janeSession(t), known)
		_, err := s.RehydrateText("[PERSON_2]")
		var rerr *RehydrateError
		require.ErrorAs(t, err, &rerr)
		assert.Equal(t, ReasonUnknown, rerr.Problems[0].Reason)
	})

	t.Run("token-like text that passed through still does", func(t *testing.T) {
		s := newSessionT(t)
		strip(t, s, "see PERSON 1 in the report")
		out, err := resume(t, s).RehydrateText("PERSON 1 again")
		require.NoError(t, err)
		assert.Equal(t, "PERSON 1 again", out)
	})

	t.Run("serializes the same each time", func(t *testing.T) {
		s := janeSession(t)
		a, err := s.MarshalState()
		require.NoError(t, err)
		for range 5 {
			b, err := s.MarshalState()
			require.NoError(t, err)
			assert.Equal(t, string(a), string(b))
		}
	})

	t.Run("a session restored from nothing issued is empty", func(t *testing.T) {
		s := resume(t, newSessionT(t))
		assert.Equal(t, "[PHONE_1]", strip(t, s, "0491 570 006"))
	})
}

func TestRestoreSessionRefuses(t *testing.T) {
	r := newRuleRedactor(t)
	good := func() map[string]any {
		return map[string]any{"format": 1, "entries": []map[string]any{
			{"type": "PERSON", "key": "janecitizen", "token": "[PERSON_1]", "value": "Jane Citizen"},
		}}
	}
	entry := func(m map[string]any) map[string]any { return m["entries"].([]map[string]any)[0] }
	for name, mutate := range map[string]func(map[string]any){
		"another format":                  func(m map[string]any) { m["format"] = 2 },
		"a type nobody issues":            func(m map[string]any) { entry(m)["type"] = "ROBOT"; entry(m)["token"] = "[ROBOT_1]" },
		"a malformed token":               func(m map[string]any) { entry(m)["token"] = "[PERSON_01]" },
		"a token numbered zero":           func(m map[string]any) { entry(m)["token"] = "[PERSON_0]" },
		"a token of another type":         func(m map[string]any) { entry(m)["token"] = "[PHONE_1]" },
		"a key not of the value":          func(m map[string]any) { entry(m)["key"] = "someoneelse" },
		"an empty value":                  func(m map[string]any) { entry(m)["value"] = ""; entry(m)["key"] = "" },
		"a value with no letter or digit": func(m map[string]any) { entry(m)["value"] = "--"; entry(m)["key"] = "" },
		"a repeated token": func(m map[string]any) {
			m["entries"] = append(m["entries"].([]map[string]any),
				map[string]any{"type": "PERSON", "key": "bobby", "token": "[PERSON_1]", "value": "Bobby"})
		},
		"a repeated value": func(m map[string]any) {
			m["entries"] = append(m["entries"].([]map[string]any),
				map[string]any{"type": "PERSON", "key": "janecitizen", "token": "[PERSON_2]", "value": "JANE CITIZEN"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := good()
			mutate(m)
			raw, err := json.Marshal(m)
			require.NoError(t, err)
			_, err = r.RestoreSession(raw)
			assert.Error(t, err)
		})
	}
	t.Run("the good one restores", func(t *testing.T) {
		raw, err := json.Marshal(good())
		require.NoError(t, err)
		_, err = r.RestoreSession(raw)
		require.NoError(t, err)
	})
	t.Run("not JSON, without echoing it", func(t *testing.T) {
		_, err := r.RestoreSession([]byte(`SECRET`))
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "SECRET")
	})
}

func TestRehydrateText(t *testing.T) {
	s := janeSession(t)
	t.Run("restores tokens", func(t *testing.T) {
		out, err := s.RehydrateText("[PERSON_1] said <b>hi</b> & left [PHONE_1]")
		require.NoError(t, err)
		assert.Equal(t, "Jane Citizen said <b>hi</b> & left 0491 570 006", out)
	})
	t.Run("leaves text with an unrestorable token as it was, and reports it", func(t *testing.T) {
		in := "[PERSON_1] and [PERSON_9] and [phone_1]"
		out, err := s.RehydrateText(in)
		assert.Equal(t, in, out)
		var rerr *RehydrateError
		require.True(t, errors.As(err, &rerr))
		assert.Equal(t, []Reason{ReasonUnknown, ReasonMangled}, []Reason{rerr.Problems[0].Reason, rerr.Problems[1].Reason})
	})
	t.Run("reports problems in the order of the text, bracketed or not", func(t *testing.T) {
		_, err := s.RehydrateText("PERSON 7 and [PERSON_8] and PERSON 9")
		var rerr *RehydrateError
		require.ErrorAs(t, err, &rerr)
		assert.Equal(t, []Problem{
			{Token: "PERSON 7", Reason: ReasonMangled},
			{Token: "[PERSON_8]", Reason: ReasonUnknown},
			{Token: "PERSON 9", Reason: ReasonMangled},
		}, rerr.Problems)
	})
	t.Run("text without tokens is unchanged", func(t *testing.T) {
		out, err := s.RehydrateText("nothing here")
		require.NoError(t, err)
		assert.Equal(t, "nothing here", out)
	})
}
