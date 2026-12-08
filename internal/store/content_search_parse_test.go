package store_test

import (
	"context"
	"slices"
	"testing"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// TestTokenQuery (#22, part 2): the tsquery texts of websearch_to_tsquery
// become queries over words. A phrase means all its words; in a hold, a
// negated phrase is true, folded away under AND and taking an OR with it.
// Counter-proofs, each applied and run: read ” in a lexeme as the end of
// the lexeme ("quote in a lexeme" fails to parse); parse the right side of
// a phrase with and() instead of not(), so & binds tighter than <->
// ("phrase and word" and "negated phrase" change shape).
func TestTokenQuery(t *testing.T) {
	cases := []struct {
		name         string
		in           string
		search, hold string
	}{
		{"word", `'rechnung'`, `'rechnung'`, `'rechnung'`},
		{"phrase and word", `'big' <-> 'dog' & !'cat' | 'bird'`,
			`((('big' & 'dog') & !'cat') | 'bird')`, `((('big' & 'dog') & !'cat') | 'bird')`},
		{"negated phrase", `'a' <-> 'b' & !( 'c' <-> 'd' ) & !'e' & 'f' | 'g'`,
			`((((('a' & 'b') & !('c' & 'd')) & !'e') & 'f') | 'g')`, `(((('a' & 'b') & !'e') & 'f') | 'g')`},
		{"negated phrase alone", `!( 'c' <-> 'd' )`, `!('c' & 'd')`, "true"},
		{"negated phrase in an OR", `'a' | !( 'c' <2> 'd' )`, `('a' | !('c' & 'd'))`, "true"},
		{"phrase with a gap", `'a' <2> 'b'`, `('a' & 'b')`, `('a' & 'b')`},
		{"quote in a lexeme", `'o''brien' & 'x\\y'`, `('o''brien' & 'x\\y')`, `('o''brien' & 'x\\y')`},
		{"no lexemes", ``, ``, ``},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, hold := range []bool{false, true} {
				want := map[bool]string{false: c.search, true: c.hold}[hold]
				// Two of the three configurations empty: the third alone.
				if got, err := store.TokenQueryForTest([]string{"", c.in, ""}, hold); err != nil || got != want {
					t.Errorf("hold %v: %q %v, want %q", hold, got, err, want)
				}
			}
		})
	}
	for _, bad := range []string{`'a':*`, `'a`, `'a' &`, `'a' <x> 'b'`, `('a'`} {
		if q, err := store.TokenQueryForTest([]string{bad}, false); err == nil {
			t.Errorf("%q parsed: %q", bad, q)
		}
	}
	// The configurations are joined by OR, true taking it.
	if got, err := store.TokenQueryForTest([]string{`'a'`, `'b'`}, false); err != nil || got != `('a' | 'b')` {
		t.Errorf("two configurations: %q %v", got, err)
	}
	if got, err := store.TokenQueryForTest([]string{`'a'`, `!( 'c' <-> 'd' )`}, true); err != nil || got != "true" {
		t.Errorf("a configuration true: %q %v", got, err)
	}
	// Short-field words: split as the writers split, cut to 24 characters.
	if got := store.QueryWordsForTest("Personalabteilungsleitungsbüro, o'brien x@y.de x"); !slices.Equal(got,
		[]string{"personalabteilungsleitun", "o", "brien", "x", "y", "de"}) {
		t.Errorf("words %q", got)
	}
}

// TestTokenQueryPostgres: every query PostgreSQL's websearch_to_tsquery
// writes in the three configurations parses, and without phrases the
// query over words is the same tsquery (PostgreSQL compares them). The
// inputs include the characters tsquery escapes and the forms of mail.
func TestTokenQueryPostgres(t *testing.T) {
	_, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	for _, in := range []string{
		"Rechnung", "-foo bar", "a or b -c", `"x y" z`, "O'Brien", `back\slash`, "zoe@example.com",
		"https://example.com/a?b=c", "foo-bar", "Grüße aus Köln", "it's", `'quoted'`, "a & b | !c", "(a b)",
		"<-> x", ":*abc", "abc:*", `-"big dog" -cat`, `""`, "or", "-", "der die das",
	} {
		for _, config := range []string{"simple", "german", "english"} {
			var text string
			if err := c.QueryRow(ctx, `SELECT websearch_to_tsquery($1::regconfig, $2)::text`, config, in).Scan(&text); err != nil {
				t.Fatal(err)
			}
			got, err := store.TokenQueryForTest([]string{text}, false)
			if err != nil {
				t.Errorf("%s %q: %q does not parse: %v", config, in, text, err)
				continue
			}
			if got == "" {
				if text != "" {
					t.Errorf("%s %q: %q is empty", config, in, text)
				}
				continue
			}
			var same bool
			if err := c.QueryRow(ctx, `SELECT $1::tsquery = websearch_to_tsquery($2::regconfig, $3) OR position('<' IN $4) > 0`,
				got, config, in, text).Scan(&same); err != nil {
				t.Fatalf("%s %q: %q: %v", config, in, got, err)
			}
			if !same {
				t.Errorf("%s %q: %q, PostgreSQL %q", config, in, got, text)
			}
		}
	}
}
