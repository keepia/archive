package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/db"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// baseContentLexemesSQL is the oracle: the ContentLexemes statement as it
// was before #96 (a subscript into each array per row, sorted by ord). It
// computes the same seven to_tsvector terms per row; the statement the
// code sends must give every row exactly the same lexemes.
const baseContentLexemesSQL = `SELECT u.i::bigint AS ord,
       tsvector_to_array(
           to_tsvector('simple', u.subject) || to_tsvector('german', u.subject) || to_tsvector('english', u.subject) ||
           to_tsvector('simple', u.sender) ||
           to_tsvector('simple', u.body) || to_tsvector('german', u.body) || to_tsvector('english', u.body))::text[] AS lexemes
FROM (SELECT g.i, ($1::text[])[g.i] AS subject, ($2::text[])[g.i] AS sender, ($3::text[])[g.i] AS body
      FROM generate_subscripts($1::text[], 1) AS g(i)) u
ORDER BY u.i`

// lexemeTexts are the three parallel arrays of a ContentLexemes call.
type lexemeTexts struct{ subjects, senders, bodies []string }

func (l *lexemeTexts) add(subject, sender, body string) {
	l.subjects = append(l.subjects, subject)
	l.senders = append(l.senders, sender)
	l.bodies = append(l.bodies, body)
}

func (l lexemeTexts) head(n int) lexemeTexts {
	return lexemeTexts{l.subjects[:n], l.senders[:n], l.bodies[:n]}
}

// synthWords makes pronounceable synthetic words for the fixtures.
type synthWords struct {
	rng   *rand.Rand
	vocab []string
}

func newSynthWords(seed uint64, size int) *synthWords {
	rng := rand.New(rand.NewPCG(seed, 96)) //nolint:gosec // a fixed synthetic fixture
	syl := []string{"ka", "ber", "lin", "to", "mar", "sch", "ein", "ung", "rech", "nung", "an", "ge", "bot", "haus", "zahl", "frist", "ver", "trag", "post", "amt"}
	vocab := make([]string, size)
	for i := range vocab {
		var b strings.Builder
		for b.Len() < 4+i%7 {
			b.WriteString(syl[rng.IntN(len(syl))])
		}
		fmt.Fprintf(&b, "%d", i%89)
		vocab[i] = b.String()
	}
	return &synthWords{rng: rng, vocab: vocab}
}

// text returns words drawn from the vocabulary until it reaches size bytes
// (at most size, never more).
func (w *synthWords) text(size int) string {
	var b strings.Builder
	for {
		v := w.vocab[w.rng.IntN(len(w.vocab))]
		if b.Len()+len(v)+1 > size {
			return b.String()
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(v)
	}
}

// words returns k words drawn from the vocabulary.
func (w *synthWords) words(k int) string {
	out := make([]string, k)
	for i := range out {
		out[i] = w.vocab[w.rng.IntN(len(w.vocab))]
	}
	return strings.Join(out, " ")
}

// fixedLexemes are rows whose lexemes are written here by hand, so the
// test does not rest on the oracle alone. Their ordinals in the fixture
// are their index + 1.
var fixedLexemes = []struct {
	subject, sender, body string
	want                  []string
}{
	{"Rechnung März", "anna@example.org", "", []string{"anna@example.org", "marz", "märz", "rechnung"}},
	{"", "", "Running runs quickly", []string{"quick", "quickly", "run", "running", "runs"}},
	{"Größe", "", "Straße Größe", []string{"gross", "größe", "strass", "straße"}},
	{"", "", "und the", []string{"the", "und"}},
	{"", "bob@example.net", "", []string{"bob@example.net"}},
}

// lexemeFixture builds the 200 texts of the oracle test: the fixed rows,
// every combination of empty and non-empty subject, sender and body,
// attachment-shaped rows (no subject or sender), umlauts and ß, English
// stems, a stop word alone, a 36-character word, whitespace only, one
// input twice at two ordinals, about 40 bodies of about 44 KB and one body
// just under mime.MaxIndexText; the rest ordinary mail.
func lexemeFixture() lexemeTexts {
	var l lexemeTexts
	for _, f := range fixedLexemes {
		l.add(f.subject, f.sender, f.body)
	}
	w := newSynthWords(96, 5000)
	for c := range 8 {
		var s, f, b string
		if c&1 != 0 {
			s = "Angebot " + w.words(4)
		}
		if c&2 != 0 {
			f = "Carla Weiß <carla@example.com>"
		}
		if c&4 != 0 {
			b = w.words(60)
		}
		l.add(s, f, b)
	}
	for range 10 {
		l.add("", "", "Anhang: "+w.words(200))
	}
	l.add("Übergröße", "Jörg Müller <joerg@example.de>", "Die Straße heißt Schloßallee, Größe XXL, Übung macht den Meister.")
	l.add("Running meetings", "", "The runners were running; she runs daily and ran yesterday.")
	l.add("", "", "und")
	l.add("", "", "the")
	l.add("", "", strings.Repeat("abcdefghi", 4)+" "+w.words(5))
	l.add(" ", "\t", " \n\t  ")
	l.add("Frist Vertrag", "", "Frist Vertrag Frist")
	twin := len(l.subjects)
	l.add("Twin "+w.words(3), "twin@example.org", w.words(80))
	for range 40 {
		l.add("Bericht "+w.words(5), "report@example.com", w.text(44_000))
	}
	l.add("Großer Anhang", "", w.text(mime.MaxIndexText-1))
	for len(l.subjects) < 199 {
		l.add(w.words(3+w.rng.IntN(8)), "sender"+w.words(1)+"@example.org", w.words(150+w.rng.IntN(300)))
	}
	l.add(l.subjects[twin], l.senders[twin], l.bodies[twin])
	return l
}

// oracleLexemes runs the base statement on c and returns the lexemes by ord.
func oracleLexemes(t *testing.T, c *pgx.Conn, l lexemeTexts) map[int64][]string {
	t.Helper()
	rows, err := c.Query(context.Background(), baseContentLexemesSQL, l.subjects, l.senders, l.bodies)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64][]string{}
	for rows.Next() {
		var ord int64
		var lex []string
		if err := rows.Scan(&ord, &lex); err != nil {
			t.Fatal(err)
		}
		out[ord] = lex
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestContentLexemesMatchBaseStatement checks that the statement the
// sealed write path runs gives every text exactly the lexemes of the base
// statement, in the right slot, at the real batch sizes (1 text, 20
// attachment texts, 200 rows of a converter or reindex batch), and the
// hand-written lexemes for the fixed rows.
func TestContentLexemesMatchBaseStatement(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	all := lexemeFixture()
	if len(all.subjects) != 200 {
		t.Fatalf("fixture has %d texts", len(all.subjects))
	}
	for _, n := range []int{1, 20, 200} {
		l := all.head(n)
		got, err := st.ContentLexemesForTest(ctx, l.subjects, l.senders, l.bodies)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		want := oracleLexemes(t, c, l)
		if len(got) != n || len(want) != n {
			t.Fatalf("n=%d: %d slots, %d oracle rows", n, len(got), len(want))
		}
		for i := range n {
			if !slices.Equal(got[i], want[int64(i+1)]) {
				t.Errorf("n=%d, ord %d: %d lexemes, oracle %d (first %q, oracle %q)",
					n, i+1, len(got[i]), len(want[int64(i+1)]), first(got[i]), first(want[int64(i+1)]))
			}
		}
		for i, f := range fixedLexemes {
			if i < n && !slices.Equal(got[i], f.want) {
				t.Errorf("n=%d, fixed row %d: %q, want %q", n, i+1, got[i], f.want)
			}
		}
	}
}

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// recordContentLexemesSQL returns the SQL of ContentLexemes as the store
// sends it: a second store on dbURL records every query whose text names
// it, and one call of ContentLexemesForTest must send it exactly once.
func recordContentLexemesSQL(t *testing.T, dbURL string) string {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	var seen []string
	st, err := store.Open(ctx, dbURL, store.WithQueryStartHook(func(sql string) {
		if strings.Contains(sql, "-- name: ContentLexemes ") {
			mu.Lock()
			seen = append(seen, sql)
			mu.Unlock()
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.ContentLexemesForTest(ctx, []string{"a"}, []string{"b"}, []string{"c"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("ContentLexemes sent %d times, want 1", len(seen))
	}
	return seen[0]
}

// planNode is a node of EXPLAIN (FORMAT JSON).
type planNode struct {
	NodeType          string      `json:"Node Type"`
	Output            []string    `json:"Output"`
	ActualRows        float64     `json:"Actual Rows"`
	TempWrittenBlocks int64       `json:"Temp Written Blocks"`
	Plans             []*planNode `json:"Plans"`
}

// explain runs EXPLAIN (opts, FORMAT JSON) of sql on q and returns the top
// node.
func explain(t *testing.T, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, opts, sql string, args ...any) *planNode {
	t.Helper()
	var raw []byte
	if err := q.QueryRow(context.Background(), "EXPLAIN ("+opts+", FORMAT JSON) "+sql, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var top []struct {
		Plan *planNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	if len(top) != 1 || top[0].Plan == nil {
		t.Fatalf("plan: %s", raw)
	}
	return top[0].Plan
}

func (n *planNode) walk(f func(*planNode)) {
	f(n)
	for _, c := range n.Plans {
		c.walk(f)
	}
}

// TestContentLexemesStreams checks that the ContentLexemes statement the
// store sends streams: no array subscript, no sort, no Function Scan, no
// Materialize, no CTE Scan and no join in its plan, a ProjectSet that runs the
// set-returning functions in lockstep, and no temporary file at the
// smallest work_mem with 200 rows of large bodies, so no plaintext of an
// encrypted account goes to pgsql_tmp.
func TestContentLexemesStreams(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	sql := recordContentLexemesSQL(t, url)

	t.Run("plan", func(t *testing.T) {
		// Plain letters as values, so the literals PostgreSQL shows for
		// bound parameters cannot form ")[".
		arr := []string{"a", "b"}
		top := explain(t, connect(t, url), "VERBOSE, COSTS OFF", sql, arr, arr, arr)
		projectSets := 0
		top.walk(func(n *planNode) {
			switch n.NodeType {
			case "Sort", "Incremental Sort", "Function Scan", "Materialize", "CTE Scan", "Hash", "Hash Join", "Merge Join", "Nested Loop":
				t.Errorf("plan has a %s node", n.NodeType)
			case "ProjectSet":
				projectSets++
			}
			for _, o := range n.Output {
				if strings.Contains(o, ")[") {
					t.Errorf("%s output subscripts an array: %s", n.NodeType, o)
				}
			}
		})
		if projectSets == 0 {
			t.Error("plan has no ProjectSet")
		}
	})

	t.Run("no temporary files", func(t *testing.T) {
		w := newSynthWords(7, 5000)
		var l lexemeTexts
		for range 200 {
			l.add("Bericht "+w.words(4), "report@example.com", w.text(44_000))
		}
		tx, err := st.BeginForTest(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL work_mem = '64kB'`); err != nil {
			t.Fatal(err)
		}
		top := explain(t, tx, "ANALYZE, BUFFERS, COSTS OFF, TIMING OFF", sql, l.subjects, l.senders, l.bodies)
		if top.ActualRows != 200 {
			t.Errorf("top node returned %v rows, want 200", top.ActualRows)
		}
		var temp int64
		top.walk(func(n *planNode) { temp += n.TempWrittenBlocks })
		if temp != 0 {
			t.Errorf("%d temporary blocks written, want 0", temp)
		}
	})
}

// TestPlaceLexemes checks that the rows of ContentLexemes are placed by
// ord whatever their order, and that a wrong count, an ord out of range
// and an ord twice are errors, so no slot is ever left without lexemes.
func TestPlaceLexemes(t *testing.T) {
	row := func(ord int64, lex ...string) db.ContentLexemesRow {
		return db.ContentLexemesRow{Ord: ord, Lexemes: lex}
	}
	got, err := store.PlaceLexemesForTest(3, []db.ContentLexemesRow{row(3, "c"), row(1, "a"), row(2, "b")})
	if err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"a"}, {"b"}, {"c"}}; !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("placed %q, want %q", got, want)
	}
	for name, rows := range map[string][]db.ContentLexemesRow{
		"too few":          {row(1, "a"), row(2, "b")},
		"too many":         {row(1, "a"), row(2, "b"), row(3, "c"), row(3, "c")},
		"ord 0":            {row(0, "a"), row(1, "b"), row(2, "c")},
		"ord n+1":          {row(1, "a"), row(2, "b"), row(4, "c")},
		"twice, 2 missing": {row(1, "a"), row(1, "b"), row(3, "c")},
	} {
		if got, err := store.PlaceLexemesForTest(3, rows); err == nil {
			t.Errorf("%s: no error, placed %q", name, got)
		}
	}
}
