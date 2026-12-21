package llmclient

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequest_SystemPrompt(t *testing.T) {
	tests := []struct {
		name    string
		req     Request
		want    string
		wantErr string
	}{
		{
			name: "no data: System as it is, slot-like text included",
			req:  Request{System: "keep {{this}} and {{that}}"},
			want: "keep {{this}} and {{that}}",
		},
		{
			name: "fills every slot, the same one twice",
			req:  Request{System: "choose from {{cats}}; again {{cats}}; at {{place_2}}", SystemData: map[string]string{"cats": `["a","b"]`, "place_2": "home"}},
			want: `choose from ["a","b"]; again ["a","b"]; at home`,
		},
		{
			name: "a value holding a slot is not filled in turn",
			req:  Request{System: "{{a}} {{b}}", SystemData: map[string]string{"a": "{{b}}", "b": "x"}},
			want: "{{b}} x",
		},
		{
			name: "single braces and other text are left alone",
			req:  Request{System: `{value, precision} {{Upper}} {{a}}`, SystemData: map[string]string{"a": "1"}},
			want: `{value, precision} {{Upper}} 1`,
		},
		{
			name:    "a slot with no data",
			req:     Request{System: "{{a}} {{b}}", SystemData: map[string]string{"a": "1"}},
			wantErr: "slots with no data: b",
		},
		{
			name:    "data with no slot",
			req:     Request{System: "{{a}}", SystemData: map[string]string{"a": "1", "z": "2", "y": "3"}},
			wantErr: "no slot in the system prompt: y, z",
		},
		{
			name:    "empty but non-nil data and a slot",
			req:     Request{System: "{{a}}", SystemData: map[string]string{}},
			wantErr: "slots with no data: a",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.req.SystemPrompt()
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestUnrestoredError_Blanked(t *testing.T) {
	tests := []struct {
		name     string
		answer   string
		pointers []string
		want     string
		// contains is text the output must hold as it is.
		contains string
		wantErr  bool
	}{
		{
			name:     "top-level members",
			answer:   `{"category":"[PERSON_9]'s notes","notes":"ok","n":1.50}`,
			pointers: []string{"/category"},
			want:     `{"category":null,"notes":"ok","n":1.50}`,
			contains: "1.50",
		},
		{
			name:     "nested in arrays and objects",
			answer:   `{"groups":[{"items":[{"name":"a"},{"name":"[PHONE_7]"}]}],"venue":"[URL_3]"}`,
			pointers: []string{"/groups/0/items/1/name", "/venue"},
			want:     `{"groups":[{"items":[{"name":"a"},{"name":null}]}],"venue":null}`,
		},
		{
			name:     "escaped member names",
			answer:   `{"a/b":"x","c~d":"y"}`,
			pointers: []string{"/a~1b", "/c~0d"},
			want:     `{"a/b":null,"c~d":null}`,
		},
		{
			name:     "the whole answer",
			answer:   `"[PERSON_4]"`,
			pointers: []string{""},
			want:     `null`,
		},
		{name: "a missing member", answer: `{"a":"x"}`, pointers: []string{"/b"}, wantErr: true},
		{name: "an index out of range", answer: `["x"]`, pointers: []string{"/1"}, wantErr: true},
		{name: "a leading zero index", answer: `["x","y"]`, pointers: []string{"/01"}, wantErr: true},
		{name: "through a string", answer: `{"a":"x"}`, pointers: []string{"/a/b"}, wantErr: true},
		{name: "not JSON", answer: `{`, pointers: []string{"/a"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &UnrestoredError{Answer: json.RawMessage(tt.answer), Pointers: tt.pointers}
			got, err := e.Blanked()
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))
			assert.Contains(t, string(got), tt.contains)
		})
	}
}

func TestUnrestoredError_Error_NamesPathsOnly(t *testing.T) {
	e := &UnrestoredError{Answer: json.RawMessage(`{"a":"Jane [PERSON_9]"}`), Pointers: []string{"/a"}}
	assert.Equal(t, "llmclient: answer values still hold tokens: /a", e.Error())
}

func TestArrayIndex(t *testing.T) {
	got, err := arrayIndex("2", 3)
	assert.NoError(t, err)
	assert.Equal(t, 2, got)
	for _, key := range []string{"3", "-1", "01", "+1", "x", ""} {
		_, err := arrayIndex(key, 3)
		assert.Error(t, err, "%q", key)
	}
}
