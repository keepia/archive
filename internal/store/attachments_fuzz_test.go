package store

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzTruncateUTF8: the cut of the add path (#127, part 2) is a prefix of
// at most n bytes that ends at a rune boundary, so valid text stays valid,
// and the whole text when it fits. Counter-proof: drop the RuneStart loop
// (cut at n bytes): the seed with ü at the edge gives invalid UTF-8.
func FuzzTruncateUTF8(f *testing.F) {
	f.Add("abcdefghiüjklmnopqr", 10)
	f.Add("中文", 2)
	f.Add("中文", 3)
	f.Add("", 0)
	f.Add("x", 5)
	f.Fuzz(func(t *testing.T, s string, n int) {
		if n < 0 || n > 1<<20 {
			t.Skip()
		}
		got := truncateUTF8(s, n)
		if len(got) > n || !strings.HasPrefix(s, got) {
			t.Fatalf("truncateUTF8(%q, %d) = %q", s, n, got)
		}
		if len(s) <= n && got != s {
			t.Fatalf("truncateUTF8(%q, %d) = %q, want all", s, n, got)
		}
		if utf8.ValidString(s) && !utf8.ValidString(got) {
			t.Fatalf("truncateUTF8(%q, %d) = %q: invalid UTF-8", s, n, got)
		}
		if len(s) > n && len(got) < n-utf8.UTFMax+1 && utf8.ValidString(s) {
			t.Fatalf("truncateUTF8(%q, %d) = %q: cut more than one rune", s, n, got)
		}
	})
}
