package mimetest

import (
	"math/rand/v2"
	"strings"
)

// TooLong is about n bytes of different hyphenated words with German and
// English endings, with blanks and lines as usual and always the same for
// n. The endings make the three search configurations give three stems, so
// PostgreSQL cannot index the text whole from about 210 kB (string is too
// long for tsvector).
func TooLong(n int) string {
	r := rand.New(rand.NewPCG(7, 1)) //nolint:gosec // a fixed synthetic text
	ends := []string{"en", "ung", "ungen", "ing", "ings", "ed", "es", "er", "lich", "ation", "ations"}
	var b strings.Builder
	word := func() {
		letters(r, &b, 5)
		b.WriteString(ends[r.IntN(len(ends))])
	}
	for i := 1; b.Len() < n; i++ {
		word()
		b.WriteByte('-')
		word()
		b.WriteByte(separator(i, 6))
	}
	return b.String()
}

// ManyCodes is the number of Codes whose terms are too many for the index of
// a sealed row (over 80,659), in a text the archive still takes whole.
const ManyCodes = 26_180

// Codes is a list of n codes such as abcd-efgh, always the same ones, 10
// bytes each. Each gives up to three terms: itself and its two halves.
func Codes(n int) string {
	r := rand.New(rand.NewPCG(9, 9)) //nolint:gosec // a fixed synthetic text
	var b strings.Builder
	for i := 1; i <= n; i++ {
		letters(r, &b, 4)
		b.WriteByte('-')
		letters(r, &b, 4)
		b.WriteByte(separator(i, 100))
	}
	return b.String()
}

func letters(r *rand.Rand, b *strings.Builder, n int) {
	for range n {
		b.WriteByte("abcdefghijklmnopqrstuvwxyz"[r.IntN(26)])
	}
}

// separator ends word i of a text with perLine words in a line.
func separator(i, perLine int) byte {
	if i%perLine == 0 {
		return '\n'
	}
	return ' '
}
