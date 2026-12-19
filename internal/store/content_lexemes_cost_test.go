package store_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestContentLexemesCost measures the ContentLexemes statement of the
// sealed write path (#96) against the base statement it replaced
// (baseContentLexemesSQL), for the figures of its pull request. Series A
// grows the texts per statement (100 and 200 are the real batch sizes:
// SaveBatch, the content converter and the reindex), series B the length
// of one message, series C the body size of a batch of 200 up to
// mime.MaxIndexText. Each case logs the median of 3 runs of each form,
// the ratio to the case before, and for series C the temporary blocks the
// top plan node wrote at the default work_mem. The mail is synthetic. It
// asserts nothing about time and runs only with MAIL_ARCHIVE_BENCH=1,
// against a PostgreSQL limited to the target (2 cores, 4 GB):
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestContentLexemesCost -v -timeout 1h ./internal/store/
func TestContentLexemesCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	sql := recordContentLexemesSQL(t, url)
	w := newSynthWords(96, 20000)

	median := func(f func()) time.Duration {
		d := make([]time.Duration, 3)
		for i := range d {
			start := time.Now()
			f()
			d[i] = time.Since(start)
		}
		slices.Sort(d)
		return d[1]
	}
	run := func(l lexemeTexts) (cur, base time.Duration) {
		n := len(l.subjects)
		cur = median(func() {
			got, err := st.ContentLexemesForTest(ctx, l.subjects, l.senders, l.bodies)
			if err != nil || len(got) != n {
				t.Fatalf("%d texts: %d slots, %v", n, len(got), err)
			}
		})
		base = median(func() {
			if got := oracleLexemes(t, c, l); len(got) != n {
				t.Fatalf("%d texts: %d oracle rows", n, len(got))
			}
		})
		return cur, base
	}
	ratio := func(d, prev time.Duration) string {
		if prev == 0 {
			return "    -"
		}
		return fmt.Sprintf("%5.2f", float64(d)/float64(prev))
	}
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	tempBlocks := func(stmt string, l lexemeTexts) int64 {
		top := explain(t, c, "ANALYZE, BUFFERS, COSTS OFF, TIMING OFF", stmt, l.subjects, l.senders, l.bodies)
		return top.TempWrittenBlocks
	}

	t.Log("series A: texts per statement, 150 to 450 words each")
	t.Log("     texts      new ms  ratio     base ms  ratio")
	var pc, pb time.Duration
	for _, n := range []int{100, 200, 400, 800, 1600, 3200, 6400, 12800} {
		var l lexemeTexts
		for range n {
			l.add(w.words(3+w.rng.IntN(8)), "sender@example.org", w.words(150+w.rng.IntN(300)))
		}
		cur, base := run(l)
		t.Logf("%10d %11.1f  %s %11.1f  %s", n, ms(cur), ratio(cur, pc), ms(base), ratio(base, pb))
		pc, pb = cur, base
	}

	t.Log("series B: one message of growing length (short words, so 32,000 fit into mime.MaxIndexText)")
	t.Log("     words      bytes      new ms  ratio     base ms  ratio")
	short := &synthWords{rng: w.rng, vocab: make([]string, 20000)}
	for i := range short.vocab {
		short.vocab[i] = "k" + strconv.FormatInt(int64(i), 36)
	}
	pc, pb = 0, 0
	for _, k := range []int{2000, 4000, 8000, 16000, 32000} {
		body := short.words(k)
		if len(body) >= mime.MaxIndexText {
			t.Fatalf("%d words are %d bytes, over %d", k, len(body), mime.MaxIndexText)
		}
		var l lexemeTexts
		l.add("Langer Bericht", "report@example.com", body)
		cur, base := run(l)
		t.Logf("%10d %10d %11.1f  %s %11.1f  %s", k, len(body), ms(cur), ratio(cur, pc), ms(base), ratio(base, pb))
		pc, pb = cur, base
	}

	t.Log("series C: 200 rows of large bodies; temporary blocks written by the top plan node at the default work_mem")
	t.Log("  body KiB      new ms  temp blocks     base ms  temp blocks")
	for _, kib := range []int{8, 32, 128, 256} {
		size := min(kib<<10, mime.MaxIndexText-1)
		var l lexemeTexts
		for range 200 {
			l.add("Bericht "+w.words(5), "report@example.com", w.text(size))
		}
		cur, base := run(l)
		t.Logf("%10d %11.1f  %11d %11.1f  %11d", kib, ms(cur), tempBlocks(sql, l), ms(base), tempBlocks(baseContentLexemesSQL, l))
	}
}
