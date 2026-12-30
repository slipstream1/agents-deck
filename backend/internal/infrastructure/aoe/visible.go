package aoe

import (
	"fmt"
	"strings"
	"unicode"
)

// joined are the scripts whose spelling needs the zero-width joiners.
var joined = []*unicode.RangeTable{
	unicode.Arabic, unicode.Bengali, unicode.Devanagari, unicode.Gujarati, unicode.Gurmukhi, unicode.Kannada,
	unicode.Malayalam, unicode.Oriya, unicode.Sinhala, unicode.Tamil, unicode.Telugu,
}

// hidden are the characters that draw nothing or turn the text around.
var hidden = []*unicode.RangeTable{
	unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point,
}

// visible is s with each hidden character written as its number
// ("<U+202E>"), so nobody approves other text than what runs. Those that
// emoji and scripts are spelled with stay.
func visible(s string) string {
	var out strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		if r == '\n' || r == '\t' || !unicode.In(r, hidden...) || spells(rs, i) {
			out.WriteRune(r)
		} else {
			fmt.Fprintf(&out, "<U+%04X>", r)
		}
	}
	return out.String()
}

// spells: the hidden character at i is part of an emoji or of a word in a
// script that needs it.
func spells(rs []rune, i int) bool {
	if i == 0 {
		return false
	}
	prev, next := rs[i-1], rune(0)
	if i+1 < len(rs) {
		next = rs[i+1]
	}
	switch rs[i] {
	case '\ufe0e', '\ufe0f': // text or emoji style
		return unicode.Is(unicode.So, prev) || next == '\u20e3' // a keycap
	case '\u200d':
		emoji := unicode.In(prev, unicode.So, unicode.Sk) || prev == '\ufe0f'
		return emoji && unicode.Is(unicode.So, next) || unicode.In(prev, joined...) && unicode.In(next, joined...)
	case '\u200c':
		return unicode.In(prev, joined...) && unicode.In(next, joined...)
	}
	return false
}
