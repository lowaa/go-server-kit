package deidentify

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// stateFormat is the version of the serialized session, so a state written
// by a later format is refused rather than misread.
const stateFormat = 1

type sessionState struct {
	Format  int          `json:"format"`
	Entries []stateEntry `json:"entries"`
	// Passthrough is the token-like text the session let through.
	Passthrough []string `json:"passthrough,omitempty"`
}

type stateEntry struct {
	Type EntityType `json:"type"`
	// Key is the value as normalized, which decides whether a later
	// spelling of it shares the token.
	Key   string `json:"key"`
	Token string `json:"token"`
	// Value is the first spelling seen, which the token is restored to.
	Value string `json:"value"`
}

// MarshalState is the session's value<->token map, so a conversation
// continued in a later request (a different process, even) restores
// every token to the value it stood for, and issues new tokens after the
// old ones. See Redactor.RestoreSession.
//
// The state holds the identifiers themselves, in the clear. Store it as
// carefully as the identifiers' source (encrypted, with the conversation it
// belongs to), never in a log. It is the one place the session's map leaves
// memory, and only on this call.
func (s *Session) MarshalState() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := sessionState{Format: stateFormat}
	for key, tok := range s.tokens {
		st.Entries = append(st.Entries, stateEntry{Type: key.typ, Key: key.value, Token: tok, Value: s.values[tok]})
	}
	// An order of its own, so the same session always serializes the same.
	slices.SortFunc(st.Entries, func(a, b stateEntry) int {
		return strings.Compare(a.Token, b.Token)
	})
	for tok := range s.passthrough {
		st.Passthrough = append(st.Passthrough, tok)
	}
	slices.Sort(st.Passthrough)
	return json.Marshal(&st)
}

// RestoreSession is a session holding what state (from Session.MarshalState)
// did: the same values get the same tokens, and tokens in an answer are
// restored as before. Known values are not part of the state: pass them
// again, as for NewSession.
//
// The state is trusted: it is checked to be well formed (token syntax, types
// the Redactor issues, values matching their keys, nothing repeated), which
// catches corruption and a mix-up of formats, but it carries no signature,
// so whoever can write it chooses what each token is restored to. Keep it in
// storage only the server writes, and never accept it from the client; if it
// must travel through one, authenticate it first (an HMAC under a key the
// server holds, say).
func (r *Redactor) RestoreSession(state []byte, known ...KnownValue) (*Session, error) {
	var st sessionState
	if err := json.Unmarshal(state, &st); err != nil {
		return nil, errors.New("deidentify: session state is not JSON of the expected shape")
	}
	if st.Format != stateFormat {
		return nil, fmt.Errorf("deidentify: session state has format %d, want %d", st.Format, stateFormat)
	}
	s, err := r.NewSession(known...)
	if err != nil {
		return nil, err
	}
	for i, e := range st.Entries {
		n, ok := tokenNumber(e.Type, e.Token)
		switch {
		case !r.types[e.Type]:
			return nil, fmt.Errorf("deidentify: session state entry %d has a type no detector issues", i)
		case !ok:
			return nil, fmt.Errorf("deidentify: session state entry %d has a malformed token", i)
		case e.Key == "" || e.Value == "" || normalize(e.Type, e.Value) != e.Key:
			return nil, fmt.Errorf("deidentify: session state entry %d has a value that does not match its key", i)
		}
		key := valueKey{typ: e.Type, value: e.Key}
		if _, dup := s.tokens[key]; dup {
			return nil, fmt.Errorf("deidentify: session state entry %d repeats a value", i)
		}
		if _, dup := s.values[e.Token]; dup {
			return nil, fmt.Errorf("deidentify: session state entry %d repeats a token", i)
		}
		s.tokens[key] = e.Token
		s.values[e.Token] = e.Value
		s.issued[e.Type] = max(s.issued[e.Type], n)
	}
	for _, tok := range st.Passthrough {
		s.passthrough[tok] = true
	}
	return s, nil
}

// tokenNumber is the N of token "[TYPE_N]" if it is exactly that.
func tokenNumber(t EntityType, token string) (int, bool) {
	prefix := "[" + string(t) + "_"
	rest, ok := strings.CutPrefix(token, prefix)
	if !ok || !strings.HasSuffix(rest, "]") {
		return 0, false
	}
	var n int
	if _, err := fmt.Sscanf(strings.TrimSuffix(rest, "]"), "%d", &n); err != nil || n <= 0 || formatToken(t, n) != token {
		return 0, false
	}
	return n, true
}
