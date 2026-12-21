package authntest

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTamperSignatureMovesItsFirstCharacterOn(t *testing.T) {
	for token, want := range map[string]string{
		"h.c.Axyz": "h.c.Bxyz",
		"h.c.zxyz": "h.c.0xyz",
		"h.c._xyz": "h.c.Axyz",
	} {
		assert.Equal(t, want, tamperSignature(token))
	}
}

func TestMinterKeepsTheFirstError(t *testing.T) {
	first := errors.New("first")
	m := &minter{}
	m.keep(nil)
	assert.NoError(t, m.err)
	m.keep(first)
	m.keep(nil)
	m.keep(errors.New("second"))
	assert.ErrorIs(t, m.err, first)
}
