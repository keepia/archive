package store_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestContentSearchCost measures search and legal holds on sealed rows
// (#22, part 2) against the same mail in plaintext, for the figures in
// docs/development/architecture.md ("Search and holds on tokens") and
// docs/guide/operations.md ("Hardware and budgets"). Two accounts of one
// user hold MAIL_ARCHIVE_BENCH_MESSAGES messages each (default 100,000),
// written through SaveBatch: one with content encryption on (every row
// sealed), one without. The mail is synthetic: subject, sender, two
// recipients, an attachment name on a third, a body of 150 to 450 words
// drawn from a vocabulary of 20,000 words with Zipf frequencies (as words
// in mail are), and the attachment text of every thirtieth message. It
// reports the index sizes, a page (50 rows) of several searches in each
// account (the median of 15 runs after 3), and the matching of legal holds
// of several shapes, one, two and ten at a time, over each account, with
// the sealed pass alone. It asserts nothing about time and runs only with
// MAIL_ARCHIVE_BENCH=1, against a PostgreSQL limited to the target (2 cores,
// 4 GB):
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestContentSearchCost -v -timeout 2h ./internal/store/
func TestContentSearchCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_MESSAGES", 100000)
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	benchTablespace(t, c)
	st.SetContentKeys(storetest.ContentKeys(t))
	g, err := st.CreateGroupWith(ctx, "Bench", false)
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "owner", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	accs := map[bool]*store.Account{}
	for _, enc := range []bool{true, false} {
		a := &store.Account{Kind: store.KindImport, Name: fmt.Sprintf("enc%v", enc), OwnerID: &u.ID}
		if err := st.CreateAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		if enc {
			storetest.SetContentState(t, url, a.ID, store.ContentOn)
		}
		accs[enc] = a
	}

	// The vocabulary: pronounceable synthetic words of 4 to 12 letters.
	rng := rand.New(rand.NewPCG(22, 50)) //nolint:gosec // a fixed synthetic fixture
	vocab := make([]string, 20000)
	syl := []string{"ka", "ber", "lin", "to", "mar", "sch", "ein", "ung", "rech", "nung", "an", "ge", "bot", "haus", "zahl", "frist", "ver", "trag", "post", "amt"}
	for i := range vocab {
		var b strings.Builder
		for b.Len() < 4+i%9 {
			b.WriteString(syl[rng.IntN(len(syl))])
		}
		vocab[i] = fmt.Sprintf("%s%d", b.String(), i%97)
	}
	zipf := rand.NewZipf(rand.New(rand.NewPCG(5, 0)), 1.1, 1, uint64(len(vocab)-1)) //nolint:gosec // fixture
	words := func(k int) string {
		out := make([]string, k)
		for i := range out {
			out[i] = vocab[zipf.Uint64()]
		}
		return strings.Join(out, " ")
	}
	sent := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	metas := make([]store.MessageMeta, n)
	texts := map[int]string{}
	for i := range metas {
		s := sent.Add(time.Duration(i) * time.Minute)
		m := store.MessageMeta{
			SHA256: fmt.Sprintf("%064x", i+1), Size: 20000, StoredPath: fmt.Sprintf("p%d", i), SentAt: &s,
			MessageID: fmt.Sprintf("<%d@bench.example>", i), Subject: words(4 + i%5),
			From: fmt.Sprintf("%s <sender%d@firma%d.example>", words(1), i%1000, i%50),
		}
		m.BodyText = words(150 + rng.IntN(301))
		m.To = fmt.Sprintf("kunde%d@example.com, %s <rcpt%d@example.com>", i%300, words(1), i%700)
		m.Cc = fmt.Sprintf("kopie%d@example.com", i%100)
		m.ThreadID = fmt.Sprintf("<%d@bench.example>", i-i%4)
		if i%3 == 0 {
			m.AttachmentNames, m.HasAttachment = []string{fmt.Sprintf("%s-%d.pdf", vocab[zipf.Uint64()], i)}, true
		}
		if i%10 == 0 && m.HasAttachment {
			texts[i] = words(200)
		}
		metas[i] = m
	}

	seed := time.Now()
	for _, enc := range []bool{true, false} {
		a := accs[enc]
		fo, err := st.GetOrCreateFolder(ctx, a.ID, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.ResetFolder(ctx, fo.ID, 1); err != nil {
			t.Fatal(err)
		}
		sid, err := st.AccountStoreID(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		for b := 0; b < n; b += 100 {
			batch := metas[b:min(b+100, n)]
			locs := make([]store.Location, len(batch))
			for i := range batch {
				locs[i] = store.Location{FolderID: fo.ID, UIDValidity: 1, UID: uint32(b + i + 1), InternalDate: *batch[i].SentAt} //nolint:gosec // bench size
			}
			if _, err := st.SaveBatch(ctx, fo.ID, uint32(b+len(batch)), batch, locs); err != nil { //nolint:gosec // bench size
				t.Fatal(err)
			}
		}
		for i, text := range texts {
			k := store.MessageKey{Store: sid, SHA256: metas[i].SHA256}
			needed, err := st.AttachmentTextNeeded(ctx, k)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.SaveAttachmentTexts(ctx, k, []store.AttachmentText{{Part: 1, Filename: metas[i].AttachmentNames[0], Status: "ok", Text: text}}, needed, 0); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("wrote %d messages (sealed %v) in %v", n, enc, time.Since(start).Round(time.Second))
	}
	if _, err := c.Exec(ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded in %v", time.Since(seed).Round(time.Second))

	// Index sizes: the plaintext rows' search vector, its GIN index and the
	// trigram indexes of the short fields, against the sealed rows' tokens
	// and their GIN index. The sealed rows have an empty search vector and
	// no trigram entries, so each index is one form's.
	var plainCol, sealedCol, tokens float64
	if err := c.QueryRow(ctx, `SELECT sum(pg_column_size(search)) FILTER (WHERE crypt_version = 0) / 1048576.0,
		sum(pg_column_size(tokens)) FILTER (WHERE crypt_version > 0) / 1048576.0,
		avg(length(tokens)) FILTER (WHERE crypt_version > 0) FROM messages`).Scan(&plainCol, &sealedCol, &tokens); err != nil {
		t.Fatal(err)
	}
	idx := func(names ...string) float64 {
		var b int64
		for _, name := range names {
			var s int64
			if err := c.QueryRow(ctx, `SELECT pg_relation_size($1::regclass)`, name).Scan(&s); err != nil {
				t.Fatal(err)
			}
			b += s
		}
		return float64(b) / (1 << 20)
	}
	t.Logf("search column: plaintext %.0f MB, sealed %.0f MB (%.0f tokens a row)", plainCol, sealedCol, tokens)
	t.Logf("GIN full text: plaintext %.0f MB; trigram indexes %.0f MB; sealed tokens %.0f MB",
		idx("messages_search_idx"), idx("messages_subject_trgm_idx", "messages_from_trgm_idx", "messages_rcpt_trgm_idx", "messages_attachment_trgm_idx"),
		idx("messages_tokens_idx"))
	t.Logf("attachment texts: plaintext GIN %.1f MB, sealed tokens GIN %.1f MB", idx("attachment_texts_search_idx"), idx("attachment_texts_tokens_idx"))

	// A page of each search, in each account.
	common, rare := vocab[3], vocab[5000]
	searches := []struct {
		name string
		sf   store.SearchFilter
	}{
		{"list, no query", store.SearchFilter{}},
		{"q common word", store.SearchFilter{Query: common}},
		{"q rare word", store.SearchFilter{Query: rare}},
		{"q two words", store.SearchFilter{Query: common + " " + vocab[10]}},
		{"q negated", store.SearchFilter{Query: "-" + common}},
		{"from: prefix", store.SearchFilter{From: "sender42"}},
		{"to: word", store.SearchFilter{To: "kunde17"}},
		{"attachment: prefix", store.SearchFilter{Attachment: vocab[1][:4]}},
	}
	median := func(f func()) time.Duration {
		for range 3 {
			f()
		}
		var d []time.Duration
		for range 15 {
			start := time.Now()
			f()
			d = append(d, time.Since(start))
		}
		slices.Sort(d)
		return d[len(d)/2]
	}
	for _, s := range searches {
		var line []string
		for _, enc := range []bool{false, true} {
			sf := s.sf
			sf.Scope, sf.Limit = storetest.Viewer(t, st, u.ID).Only(accs[enc].ID), 50
			var rows int
			d := median(func() {
				r, err := st.SearchMessages(ctx, sf)
				if err != nil {
					t.Fatal(err)
				}
				rows = len(r)
			})
			line = append(line, fmt.Sprintf("%s %v (%d rows)", map[bool]string{false: "plaintext", true: "sealed"}[enc], d.Round(100*time.Microsecond), rows))
		}
		t.Logf("page, %s: %s", s.name, strings.Join(line, ", "))
	}

	// Legal holds over each account, in several shapes: a word and an
	// infix of the attachment names (attachment: leaves few rows for the
	// full text), a frequent word alone (in nearly every message), a rare
	// word alone, and a negated word (the one q the sealed pass evaluates
	// on each row's tokens); each as one hold (as the web matches a hold it
	// adds), and as 2 and 10 holds of different words in one matching.
	// Each matching runs over both forms; the sealed pass is then timed
	// alone again (its matches are stored already). A shape's matches must
	// be the same in both forms.
	shapes := []struct {
		name   string
		filter func(k int) store.HoldFilter
		counts []int
	}{
		{"q + attachment: infix", func(k int) store.HoldFilter {
			return store.HoldFilter{Query: vocab[10+k], Attachment: vocab[1][1:5]}
		}, []int{1, 2, 10}},
		{"q frequent word", func(k int) store.HoldFilter { return store.HoldFilter{Query: vocab[k]} }, []int{1, 2, 10}},
		{"q rare word", func(k int) store.HoldFilter { return store.HoldFilter{Query: vocab[5000+k]} }, []int{1, 2, 10}},
		{"q negated word", func(k int) store.HoldFilter { return store.HoldFilter{Query: "-" + vocab[30+k]} }, []int{1, 2}},
	}
	for _, sh := range shapes {
		for _, holds := range sh.counts {
			matched := map[bool]int64{}
			for _, enc := range []bool{false, true} {
				var ids []int64
				for h := range holds {
					f := sh.filter(h)
					id, err := st.AddLegalHold(ctx, store.NewLegalHold{
						Name: fmt.Sprintf("bench %s %v %d %d", sh.name, enc, holds, h), Reason: "r", AccountID: &accs[enc].ID, Filter: &f,
					})
					if err != nil {
						t.Fatal(err)
					}
					ids = append(ids, id)
				}
				start := time.Now()
				var added int64
				if holds == 1 {
					added, err = st.MatchLegalHold(ctx, ids[0])
				} else {
					added, err = st.MatchLegalHolds(ctx)
				}
				if err != nil {
					t.Fatal(err)
				}
				took := time.Since(start)
				matched[enc] = added
				line := fmt.Sprintf("hold matching, %s, %d hold(s), %s: %v, %d matches",
					sh.name, holds, map[bool]string{false: "plaintext", true: "sealed"}[enc], took.Round(time.Millisecond), added)
				if enc {
					start = time.Now()
					if _, err := st.SealedHoldPassForTest(ctx); err != nil {
						t.Fatal(err)
					}
					line += fmt.Sprintf("; the sealed pass alone %v", time.Since(start).Round(time.Millisecond))
				}
				t.Log(line)
				for _, id := range ids {
					if err := st.ReleaseLegalHold(ctx, id, nil, "bench"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if matched[false] != matched[true] {
				t.Errorf("%s, %d hold(s): plaintext %d matches, sealed %d", sh.name, holds, matched[false], matched[true])
			}
		}
	}
}
