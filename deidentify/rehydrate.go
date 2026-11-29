package deidentify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// maxDepth bounds the nesting Rehydrate walks, so a hostile answer can't
// exhaust the stack.
const maxDepth = 1000

// Reason is why a token in an answer could not be restored.
type Reason string

const (
	// ReasonUnknown is a well-formed token the session never issued.
	ReasonUnknown Reason = "unknown token"
	// ReasonMangled is token-like text that is not a token as issued:
	// "[person_1]", "PERSON 1", "[PERSON_01]".
	ReasonMangled Reason = "mangled token"
)

// Problem is one token Rehydrate could not restore.
type Problem struct {
	// Pointer is the JSON Pointer (RFC 6901) of the string value it is in.
	Pointer string
	// Token is the token-like text as the answer had it. It came from the
	// answer, not the session, so it holds no restored value.
	Token  string
	Reason Reason
}

// RehydrateError lists the tokens Rehydrate could not restore. Each string
// value they are in is left as the answer had it, still stripped, for the
// caller to blank or keep.
type RehydrateError struct {
	Problems []Problem
}

func (e *RehydrateError) Error() string {
	parts := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		parts[i] = fmt.Sprintf("%s: %s %q", p.Pointer, p.Reason, p.Token)
	}
	return "deidentify: tokens not restored: " + strings.Join(parts, "; ")
}

// Pointers are the JSON Pointers of the string values that kept their
// tokens, each once.
func (e *RehydrateError) Pointers() []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range e.Problems {
		if !seen[p.Pointer] {
			seen[p.Pointer] = true
			out = append(out, p.Pointer)
		}
	}
	return out
}

// Rehydrate swaps the session's tokens in the string values of answer back
// for the values they stand for. Object keys, numbers and the order of
// everything are kept.
//
// A string value holding a token the session never issued, or a mangled
// one, is left wholly as it was (no token in it is restored), and the
// returned error is a *RehydrateError naming it; the rest of the answer is
// still rehydrated. Any other error is answer not being one JSON value, and
// comes with no answer.
func (s *Session) Rehydrate(answer json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var problems []Problem
	out, err := walkStrings(answer, func(v, pointer string) (string, error) {
		restored, p := s.rehydrateString(v, pointer)
		problems = append(problems, p...)
		return restored, nil
	})
	if err != nil {
		return nil, fmt.Errorf("deidentify: rehydrate: %w", err)
	}
	if len(problems) > 0 {
		return out, &RehydrateError{Problems: problems}
	}
	return out, nil
}

// RehydrateText is Rehydrate for a plain text rather than JSON: the
// session's tokens in text swapped back for the values they stand for. If
// any token-like text in it can't be restored, text is returned as it was
// (none of its tokens restored) with a *RehydrateError, whose problems have
// the empty Pointer.
func (s *Session) RehydrateText(text string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	restored, problems := s.rehydrateString(text, "")
	if len(problems) > 0 {
		return restored, &RehydrateError{Problems: problems}
	}
	return restored, nil
}

// walkStrings re-encodes the JSON value raw with each string value (not
// object keys) replaced by fn's answer for it, given its JSON Pointer.
// Keys, numbers and the order of everything are kept.
func walkStrings(raw json.RawMessage, fn func(v, pointer string) (string, error)) (json.RawMessage, error) {
	w := &jsonWalker{fn: fn, dec: json.NewDecoder(bytes.NewReader(raw))}
	w.dec.UseNumber()
	tok, err := w.dec.Token()
	if err != nil {
		return nil, err
	}
	if err := w.value(tok, "", 0); err != nil {
		return nil, err
	}
	if _, err := w.dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data after the JSON value")
	}
	return json.RawMessage(w.out.Bytes()), nil
}

type jsonWalker struct {
	fn  func(v, pointer string) (string, error)
	dec *json.Decoder
	out bytes.Buffer
}

func (w *jsonWalker) value(tok json.Token, pointer string, depth int) error {
	if depth > maxDepth {
		return fmt.Errorf("nested deeper than %d", maxDepth)
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			return w.object(pointer, depth)
		case '[':
			return w.array(pointer, depth)
		}
		return fmt.Errorf("unexpected %q", rune(v))
	case string:
		replaced, err := w.fn(v, pointer)
		if err != nil {
			return err
		}
		return w.writeString(replaced)
	case json.Number:
		w.out.WriteString(v.String())
	case bool:
		fmt.Fprint(&w.out, v)
	case nil:
		w.out.WriteString("null")
	default:
		return fmt.Errorf("unexpected token of type %T", tok)
	}
	return nil
}

func (w *jsonWalker) object(pointer string, depth int) error {
	w.out.WriteByte('{')
	for i := 0; w.dec.More(); i++ {
		if i > 0 {
			w.out.WriteByte(',')
		}
		k, err := w.dec.Token()
		if err != nil {
			return err
		}
		key, ok := k.(string)
		if !ok {
			return fmt.Errorf("object key of type %T", k)
		}
		if err := w.writeString(key); err != nil {
			return err
		}
		w.out.WriteByte(':')
		if err := w.next(pointer+"/"+escapePointer(key), depth+1); err != nil {
			return err
		}
	}
	return w.close('}')
}

func (w *jsonWalker) array(pointer string, depth int) error {
	w.out.WriteByte('[')
	for i := 0; w.dec.More(); i++ {
		if i > 0 {
			w.out.WriteByte(',')
		}
		if err := w.next(fmt.Sprintf("%s/%d", pointer, i), depth+1); err != nil {
			return err
		}
	}
	return w.close(']')
}

func (w *jsonWalker) next(pointer string, depth int) error {
	tok, err := w.dec.Token()
	if err != nil {
		return err
	}
	return w.value(tok, pointer, depth)
}

func (w *jsonWalker) close(want json.Delim) error {
	tok, err := w.dec.Token()
	if err != nil {
		return err
	}
	if tok != want {
		return fmt.Errorf("expected %q", rune(want))
	}
	w.out.WriteRune(rune(want))
	return nil
}

func (w *jsonWalker) writeString(v string) error {
	enc := json.NewEncoder(&w.out)
	// The text as it was, not HTML: keep "<" and "&" as they are.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	// Encode ends with a newline; a value inside an object must not.
	w.out.Truncate(w.out.Len() - 1)
	return nil
}

func escapePointer(key string) string {
	return strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

// rehydrateString restores the tokens in v, or, if any token-like text in
// it can't be, returns v unchanged with the problems. The caller holds s.mu.
func (s *Session) rehydrateString(v, pointer string) (string, []Problem) {
	var b strings.Builder
	var problems []Problem
	last := 0
	for _, t := range findTokenLike(v, s.r.types) {
		tok := v[t.start:t.end]
		if !t.bracketed {
			if !s.passthrough[tok] {
				problems = append(problems, Problem{Pointer: pointer, Token: tok, Reason: ReasonMangled})
			}
			continue
		}
		value, issued := s.values[tok]
		switch {
		case !t.exact:
			problems = append(problems, Problem{Pointer: pointer, Token: tok, Reason: ReasonMangled})
		case !issued:
			problems = append(problems, Problem{Pointer: pointer, Token: tok, Reason: ReasonUnknown})
		default:
			b.WriteString(v[last:t.start])
			b.WriteString(value)
			last = t.end
		}
	}
	if problems != nil {
		return v, problems
	}
	b.WriteString(v[last:])
	return b.String(), nil
}
