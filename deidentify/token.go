package deidentify

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A token is "[TYPE_N]": the entity type, '_', and a number from 1 with no
// leading zeros. Anything near that shape is "token-like": a model may
// mangle a token it was given, and text may already hold one before it is
// stripped.
var (
	// Bracketed, in any case, with any of ' ', '_' or '-' (or nothing)
	// between the words and the number: [person_1], [PERSON 1], [Lab-Number-2].
	bracketedRe = regexp.MustCompile(`\[\s*([A-Za-z]+(?:[\s_\-]+[A-Za-z]+)*)[\s_\-]*([0-9]+)\s*\]`)
	// Unbracketed, upper case only: PERSON_1, PERSON 1. Lower case without
	// brackets ("person 1") is too common in prose to call a token.
	unbracketedRe = regexp.MustCompile(`\b([A-Z]+(?:_[A-Z]+)*)[ _]([0-9]+)\b`)
	typeSepRe     = regexp.MustCompile(`[\s_\-]+`)
)

func formatToken(t EntityType, n int) string {
	return "[" + string(t) + "_" + strconv.Itoa(n) + "]"
}

// tokenLike is one token-like stretch of text, text[start:end].
type tokenLike struct {
	start, end int
	bracketed  bool
	// exact is whether the text is a well-formed token, "[TYPE_N]".
	exact bool
}

// findTokenLike returns the token-like stretches of text whose type is one
// of types, in order. Unbracketed ones inside a bracketed one are not
// returned again.
func findTokenLike(text string, types map[EntityType]bool) []tokenLike {
	var found []tokenLike
	var bracketed [][2]int
	for _, m := range bracketedRe.FindAllStringSubmatchIndex(text, -1) {
		typ := EntityType(strings.ToUpper(typeSepRe.ReplaceAllString(text[m[2]:m[3]], "_")))
		if !types[typ] {
			continue
		}
		n, err := strconv.Atoi(text[m[4]:m[5]])
		exact := err == nil && n > 0 && text[m[0]:m[1]] == formatToken(typ, n)
		found = append(found, tokenLike{start: m[0], end: m[1], bracketed: true, exact: exact})
		bracketed = append(bracketed, [2]int{m[0], m[1]})
	}
	// Both lists are in order of the text, so one pass over the bracketed
	// ones serves every unbracketed one.
	b := 0
	for _, m := range unbracketedRe.FindAllStringSubmatchIndex(text, -1) {
		for b < len(bracketed) && bracketed[b][1] <= m[0] {
			b++
		}
		inBracket := b < len(bracketed) && bracketed[b][0] <= m[0] && m[1] <= bracketed[b][1]
		if !types[EntityType(text[m[2]:m[3]])] || inBracket {
			continue
		}
		found = append(found, tokenLike{start: m[0], end: m[1]})
	}
	slices.SortFunc(found, func(a, b tokenLike) int { return a.start - b.start })
	return found
}
