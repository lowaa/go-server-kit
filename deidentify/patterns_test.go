package deidentify

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPatternDetector(t *testing.T) {
	// Phone numbers are ACMA's numbers for fiction. The Medicare and IHI
	// numbers are constructed to pass their checksums: a sequential Medicare
	// number, and an IHI that is the individual prefix followed by zeros, so
	// neither reads as anyone's.
	cases := []struct {
		name string
		text string
		want []string
	}{
		{"email", "write to jane.citizen+lab@example.com.au.", []string{"EMAIL: jane.citizen+lab@example.com.au"}},
		{"url drops sentence punctuation", "see https://portal.example/results?id=42.", []string{"URL: https://portal.example/results?id=42"}},
		{"www url", "(www.example.com)", []string{"URL: www.example.com"}},
		{"mobile spaced", "call 0491 570 006 now", []string{"PHONE: 0491 570 006"}},
		{"mobile run together", "m:0491570156", []string{"PHONE: 0491570156"}},
		{"mobile +61", "+61 491 570 006", []string{"PHONE: +61 491 570 006"}},
		{"landline in brackets", "Ph: (02) 5550 1234", []string{"PHONE: (02) 5550 1234"}},
		{"landline +61", "+61 2 5550 1234", []string{"PHONE: +61 2 5550 1234"}},
		{"1300", "1300 975 707", []string{"PHONE: 1300 975 707"}},
		{"international", "+44 20 7946 0958", []string{"PHONE: +44 20 7946 0958"}},
		{"medicare with issue number", "card 2123 45670 1", []string{"MEDICARE: 2123 45670 1"}},
		{"medicare run together", "2123456701", []string{"MEDICARE: 2123456701"}},
		{"medicare bad check digit", "2123 45679 1", []string{}},
		{"ihi", "IHI 8003 6000 0000 0007", []string{"IHI: 8003 6000 0000 0007"}},
		{"ihi bad luhn", "8003 6000 0000 0008", []string{}},
		{"part of a longer number", "20491570006", []string{}},
		{"lab results stay", "White cell count   6.2   10^9/L   (4.0-11.0)\nPlatelets 250 10^9/L", []string{}},
		{"dates stay", "Collected: 14/08/2026 08:15, since March 2026, 2026-08-14", []string{}},
		{"business number stays", "ABN 12 345 678 901", []string{}},
	}
	d := NewPatternDetector()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, found(t, d, c.text))
		})
	}
}
