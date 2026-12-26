package mime

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/mime/mimetest"
)

// TestIndexText checks where the blanks go, both cuts at the limit, and on
// random texts that nothing unsafe is left, only blanks are added and
// preparing twice changes nothing more.
//
// Counter-proofs: return the text of each step unchanged (no cut first, no
// "<! --", no breakRuns, no cut last), and drop each place of breakAt: the
// case that names it fails.
func TestIndexText(t *testing.T) {
	x := func(n int) string { return strings.Repeat("x", n) }
	for _, c := range []struct{ name, in, want string }{
		{"empty", "", ""},
		{"ordinary text", "Grüße aus Köln,\r\nRE-2025-90401 a@example.com", "Grüße aus Köln,\r\nRE-2025-90401 a@example.com"},
		{"510 stay", x(510), x(510)},
		{"511 without a place", x(511), x(510) + " x"},
		{"two pieces", x(1021), x(510) + " " + x(510) + " x"},
		{"blanks and line ends start a new run", x(400) + " " + x(400) + "\n" + x(400), x(400) + " " + x(400) + "\n" + x(400)},
		{"other scripts end a run", strings.Repeat(x(300)+"ä", 4), strings.Repeat(x(300)+"ä", 4)},
		{"no ASCII", strings.Repeat("漢字ü", 1000), strings.Repeat("漢字ü", 1000)},
		{"comment", "a <!-- b --> <!--<!--", "a <! -- b --> <! --<! --"},
		{"place 1, list separators before the others", x(100) + "," + x(100) + "&" + x(400), x(100) + ", " + x(100) + "&" + x(400)},
		{"place 2, form separators before the dashes", x(100) + "&" + x(100) + "--" + x(400), x(100) + "& " + x(100) + "--" + x(400)},
		{"place 3, after the last two dashes", "ab-cd--ef" + x(505), "ab-cd-- ef" + x(505)},
		{"place 4, first hyphen before a letter", "RE-2025-90401-ab-cd-" + x(495), "RE-2025-90401- ab-cd-" + x(495)},
		{"place 5, last other separator", x(50) + "-y" + x(50) + "/" + x(50) + "." + x(450), x(50) + "-y" + x(50) + "/" + x(50) + ". " + x(450)},
		{"place 5, hyphens before digits only", "1-2-" + strings.Repeat("3", 510), "1-2- " + strings.Repeat("3", 510)},
	} {
		if got, cut := IndexText(c.in, 1<<20); got != c.want || cut {
			t.Errorf("%s: cut %v\n got %q\nwant %q", c.name, cut, got, c.want)
		}
	}
	for _, c := range []struct {
		name, in string
		limit    int
		want     string
		cut      bool
	}{
		{"fits exactly", "abc", 3, "abc", false},
		{"too long", "abcd", 3, "abc", true},
		{"character boundary", "aüü", 4, "aü", true},
		{"only the blank is too much", x(511), 511, x(510) + " ", true},
		{"nothing looked at past the limit", x(100) + "," + x(500), 510, x(100) + "," + x(409), true},
	} {
		if got, cut := IndexText(c.in, c.limit); got != c.want || cut != c.cut {
			t.Errorf("%s: %q, cut %v", c.name, got, cut)
		}
	}

	atoms := []string{"a", "b1", "-", "-", ",", "&", "=", ".", "@", "_", "/", "ä", "漢", "\n", "<!--", "<", "!", strings.Repeat("a", 51), " "}
	r := rand.New(rand.NewSource(11))
	noBlanks := func(s string) string { return strings.ReplaceAll(s, " ", "") }
	for range 3000 {
		set := make([]string, 1+r.Intn(4))
		for i := range set {
			set[i] = atoms[r.Intn(len(atoms))]
		}
		var b strings.Builder
		for b.Len() < 3000 {
			b.WriteString(set[r.Intn(len(set))])
		}
		in := b.String()
		for _, limit := range []int{1 << 20, 2000} {
			got, cut := IndexText(in, limit)
			if mimetest.Unsafe(got) != "" || len(got) > limit || !utf8.ValidString(got) {
				t.Fatalf("limit %d: %q gives %q", limit, in, got)
			}
			if again, cut := IndexText(got, limit); again != got || cut {
				t.Fatalf("limit %d, twice: %q gives %q, then %q", limit, in, got, again)
			}
			if a, b := noBlanks(got), noBlanks(in); !strings.HasPrefix(b, a) || !cut && a != b {
				t.Fatalf("limit %d: %q gives %q: not only blanks were added", limit, in, got)
			}
		}
	}
}

// TestIndexTextKeepsTerms: in long lines without a blank, every number,
// address and word stands whole in the result, whatever the line joins them
// with. Formats whose separator also belongs to the terms are not listed:
// numbers and addresses joined by ':' or '_', and codes such as DE-BY-1234
// joined only by hyphens, can lose the term at a blank.
//
// Counter-proofs: drop the form separators from breakAt (form data, "+",
// "'", "#"); drop the place after "--" (codes between dashes); drop "that a
// letter follows" (numbers joined by hyphens).
func TestIndexTextKeepsTerms(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	number := func() string { return fmt.Sprintf("RE-%d-%05d", 2020+r.Intn(7), r.Intn(100000)) }
	address := func() string { return fmt.Sprintf("k%d.muster@firma%d.de", r.Intn(1000), r.Intn(1000)) }
	code := func() string { return fmt.Sprintf("DE-BY-%04d", r.Intn(10000)) }
	word := func() string {
		b := make([]byte, 8)
		for i := range b {
			b[i] = byte('a' + r.Intn(26))
		}
		return string(b)
	}
	for _, k := range []struct {
		name, format string
		term         func() string
	}{
		{"form data, numbers", "nr=%s&text=Rechnung+7&", number},
		{"form data, addresses", "mail=%s&ok=1&", address},
		{"numbers and +", "%s+", number},
		{"numbers in quotes", "'%s'", number},
		{"numbers and commas", "%s,", number},
		{"numbers and pipes", "%s|", number},
		{"numbers in JSON", `{"n":"%s"},`, number},
		{"numbers in XML", "<n>%s</n>", number},
		{"addresses and semicolons", "%s;", address},
		{"numbers and #", "%s#", number},
		{"numbers and hyphens", "%s-", number},
		{"numbers in URL parameters", "/x?p=%s&q=1", number},
		{"numbers between dashes", strings.Repeat("-", 300) + "%s" + strings.Repeat("-", 300), number},
		{"codes between dashes", strings.Repeat("-", 340) + "%s" + strings.Repeat("-", 340), code},
		{"words between dashes", strings.Repeat("-", 340) + "%s" + strings.Repeat("-", 340), func() string { return word() + "-wort" }},
		{"words and commas", "%s,", word},
		{"words and _", "%s_", word},
		{"words and hyphens", "%s-", word},
		{"words in URL parameters", "&p=%s", word},
	} {
		lost, all := 0, 0
		for range 100 {
			line := strings.Repeat("x", r.Intn(60)) + "="
			var terms []string
			for len(line) < 1500 {
				term := k.term()
				terms = append(terms, term)
				line += fmt.Sprintf(k.format, term)
			}
			got, _ := IndexText(line, 1<<20)
			for _, term := range terms {
				if all++; !strings.Contains(got, term) {
					lost++
				}
			}
		}
		if lost > 0 {
			t.Errorf("%s: %d of %d terms are split", k.name, lost, all)
		}
	}
}

// TestIndexTextSlowPatterns: the short patterns PostgreSQL's parser is slow
// on, repeated to 256 kB, leave no run it is slow on. Counter-proof: return
// the text unchanged.
func TestIndexTextSlowPatterns(t *testing.T) {
	for _, p := range []string{
		"a@1", "@1a", "1a@", "@a1", "1@a", "a1@", "@1e",
		"/~", "~/", "./", "/.", "_a", "a_", "_1", "1_", "a_a", "_aa", "aa_",
		"1_a", "_1a", "_a1", "a1_", "a_1", "1a_", "1_1", "_11", "11_",
		"<!--", "<!-- ", "><!-- ", "-@1<!-- ", "a@1-", "a-", "-", "a@1,", "a@1&", "a",
	} {
		got, _ := IndexText(strings.Repeat(p, MaxIndexText/len(p)+1), MaxIndexText)
		if m := mimetest.Unsafe(got); m != "" || len(got) > MaxIndexText {
			t.Errorf("%q: %d bytes, still has %q", p, len(got), m)
		}
	}
}

// TestIndexBreaksRuns: Index prepares a text body and an HTML body.
// Counter-proof: truncate only, without IndexText.
func TestIndexBreaksRuns(t *testing.T) {
	run := strings.Repeat("a@1", 700)
	for _, c := range []struct{ ctype, body string }{
		{"text/plain", "Anfang " + run + " <!-- Ende"},
		{"text/html", "<p>Anfang " + run + " &lt;!-- Ende</p>"},
	} {
		got := Index(strings.NewReader("Content-Type: " + c.ctype + "; charset=utf-8\r\n\r\n" + c.body)).Text
		if mimetest.Unsafe(got) != "" {
			t.Errorf("%s: not prepared: %q", c.ctype, got)
		}
		if strings.ReplaceAll(got, " ", "") != "Anfang"+run+"<!--Ende" {
			t.Errorf("%s: text changed: %q", c.ctype, got)
		}
	}
}
