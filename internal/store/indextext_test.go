package store_test

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/mime/mimetest"
	"github.com/pklnx/archivum/internal/store"
)

// What mime.IndexText means for PostgreSQL. No unprepared slow text over
// 4 kB is parsed here, so that a counter-proof cannot hang the server: a
// statement that parses one ends neither on a cancel nor at a timeout.

// indexed is the text mime.Index makes of a text body.
func indexed(body string) string {
	return mime.Index(strings.NewReader("Content-Type: text/plain; charset=utf-8\r\n\r\n" + body)).Text
}

func randomWord(r *rand.Rand, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + r.Intn(26))
	}
	return string(b)
}

// TestSaveHyphenChain: a mail of 256 kB of different words joined by
// hyphens is saved with its whole prepared text, and its last word finds
// it. Counter-proof: drop the place before a hyphenated word from
// mime.breakAt: the save fails with SQLSTATE 54000 (string is too long for
// tsvector).
func TestSaveHyphenChain(t *testing.T) {
	w := newAddrWorld(t)
	r := rand.New(rand.NewSource(3))
	var b strings.Builder
	for b.Len() < mime.MaxIndexText {
		b.WriteString(randomWord(r, 5) + []string{"ing", "ungen", "en", "ings", "ed", "es"}[r.Intn(6)] + "-")
	}
	body := indexed(b.String())
	if len(body) < mime.MaxIndexText-3 {
		t.Fatalf("only %d bytes to save", len(body))
	}
	words := strings.FieldsFunc(body, func(c rune) bool { return c == '-' || c == ' ' })
	last := words[len(words)-2] // the very last one may be cut

	fo, err := w.st.GetOrCreateFolder(w.ctx, w.mine.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("c", 64)
	meta := store.MessageMeta{SHA256: sha, Size: 1, StoredPath: "chain", Subject: "s", From: "f", IndexData: store.IndexData{BodyText: body}}
	if _, err := w.st.SaveBatch(w.ctx, fo.ID, 1, []store.MessageMeta{meta}, []store.Location{{FolderID: fo.ID, UIDValidity: 1, UID: 1}}); err != nil {
		t.Fatalf("save: %v", err)
	}
	var stored string
	if err := w.c.QueryRow(w.ctx, `SELECT body_text FROM messages WHERE sha256 = $1`, sha).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != body {
		t.Errorf("stored %d of %d bytes", len(stored), len(body))
	}
	rows, err := w.st.SearchMessages(w.ctx, store.SearchFilter{Scope: w.ownScope(t), Query: last, Limit: 10})
	if err != nil || len(rows) != 1 {
		t.Errorf("search for the last word %q: %d rows, %v", last, len(rows), err)
	}

	// An encrypted account keeps the whole text too.
	f := newWriteFixture(t)
	m := writeMeta(1)
	m.BodyText = body
	if err := f.save(t, f.encFolder, 1, m); err != nil {
		t.Fatalf("save sealed: %v", err)
	}
	if got := f.rowOf(t, f.enc, m.SHA256).Content.Body; got != body {
		t.Errorf("sealed: %d of %d bytes", len(got), len(body))
	}
}

func (w *addrWorld) ownScope(t *testing.T) store.Scope {
	t.Helper()
	sc, err := w.st.OwnerScope(w.ctx, w.o.ID)
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

// TestIndexTextCost: PostgreSQL's parser takes at most a third of the time
// for the prepared form of a slow text of 4 kB, both when it indexes and
// when it makes a preview (measured about a seventh and a fifth; the gap
// grows with the length). The two are compared with each other, never with a clock limit.
// Should a PostgreSQL version fix the parser, the raw text is no longer
// slow and the test is skipped.
//
// Counter-proof: IndexText returns the text unchanged: the ratio is 1.
func TestIndexTextCost(t *testing.T) {
	w := newAddrWorld(t)
	const size = 4000
	raw := strings.Repeat("a@1", size/3)
	prepared, _ := mime.IndexText(raw, mime.MaxIndexText)
	ordinary := strings.Repeat("Hallo Welt ", size/11)
	for _, q := range []struct{ name, sql string }{
		{"ts_parse", `SELECT count(*) FROM ts_parse('default', $1)`},
		{"ts_headline", `SELECT length(ts_headline('german', $1, websearch_to_tsquery('german', 'wort'), 'MaxFragments=1, MaxWords=30, MinWords=12'))`},
	} {
		t.Run(q.name, func(t *testing.T) {
			best := func(text string) time.Duration {
				d := time.Duration(1<<63 - 1)
				for range 3 {
					var n int
					start := time.Now()
					if err := w.c.QueryRow(w.ctx, q.sql, text).Scan(&n); err != nil {
						t.Fatal(err)
					}
					d = min(d, time.Since(start))
				}
				return d
			}
			best(ordinary) // prepares the statement
			o, r, p := best(ordinary), best(raw), best(prepared)
			t.Logf("ordinary %v, raw %v, prepared %v", o, r, p)
			if r < 5*o {
				t.Skip("the raw text is not slow on this PostgreSQL")
			}
			if p > r/3 {
				t.Errorf("prepared %v, raw %v: more than a third", p, r)
			}
		})
	}
}

// TestPreviewOfPreparedText: a mail whose body or attachment is a slow text
// is found by a word in it, with the word marked in the preview, in the
// list and in the threads, plaintext and sealed. It keeps the behaviour; it
// has no counter-proof.
func TestPreviewOfPreparedText(t *testing.T) {
	w := newAddrWorld(t)
	sc := w.ownScope(t)
	slow := strings.Repeat("a@1", 700)
	n := 0
	for _, a := range []struct {
		form string
		acc  *store.Account
	}{{"plaintext", w.j}, {"sealed", w.k}} {
		for _, inAttachment := range []bool{false, true} {
			n++
			word := fmt.Sprintf("zielwort%d", n)
			m := msg{name: fmt.Sprintf("p%d", n), from: "x@example.com", rcpt: []string{"r@example.com"}, received: "2026-01-02T00:00:00Z"}
			if text := indexed(slow + " " + word + " " + slow); inAttachment {
				m.body, m.attachment = indexed(slow), text
			} else {
				m.body = text
			}
			w.receive(t, a.acc, m)
			for name, search := range map[string]func(context.Context, store.SearchFilter) ([]store.MessageSummary, error){
				"list": w.st.SearchMessages, "threads": w.st.SearchThreads,
			} {
				rows, err := search(w.ctx, store.SearchFilter{Scope: sc, Query: word, Limit: 10})
				if err != nil || len(rows) != 1 {
					t.Errorf("%s, %s, attachment %v: %d rows, %v", a.form, name, inAttachment, len(rows), err)
					continue
				}
				if !strings.Contains(rows[0].Snippet, store.HighlightStart+word+store.HighlightEnd) || (rows[0].MatchedAttachment != nil) != inAttachment {
					t.Errorf("%s, %s, attachment %v: preview %q, matched attachment %+v", a.form, name, inAttachment, rows[0].Snippet, rows[0].MatchedAttachment)
				}
			}
		}
	}
}

// TestSearchWordsOfLongLine: every word of a CSV line of 3,000 words
// without a blank is found, with the query the product builds.
//
// Counter-proof: always cut at 510 characters in mime.breakAt: the words
// at the cuts are not found.
func TestSearchWordsOfLongLine(t *testing.T) {
	w := newAddrWorld(t)
	r := rand.New(rand.NewSource(7))
	words := make([]string, 3000)
	for i := range words {
		words[i] = randomWord(r, 7+r.Intn(5))
	}
	body := indexed(strings.Join(words, ","))
	if m := mimetest.Unsafe(body); m != "" {
		t.Fatalf("not prepared: %q", m)
	}
	w.receive(t, w.j, msg{name: "csv", from: "x@example.com", rcpt: []string{"r@example.com"}, received: "2026-01-02T00:00:00Z", body: body})
	rows, err := w.c.Query(w.ctx, `SELECT u.word FROM unnest($1::text[]) AS u (word) WHERE NOT EXISTS (
		SELECT 1 FROM messages m WHERE m.sha256 = $2 AND m.search @@ (websearch_to_tsquery('simple', u.word) ||
			websearch_to_tsquery('german', u.word) || websearch_to_tsquery('english', u.word)))`, words, w.sha["csv"])
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lost []string
	for rows.Next() {
		var word string
		if err := rows.Scan(&word); err != nil {
			t.Fatal(err)
		}
		lost = append(lost, word)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(lost) > 0 {
		slices.Sort(lost)
		t.Errorf("%d of %d words not found, for example %q", len(lost), len(words), lost[:min(3, len(lost))])
	}
}
