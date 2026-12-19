package store_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Words the hold bench searches for. Neither is in the vocabulary (every
// vocabulary word ends in digits), and each has letters (j, q, w, y) that
// no vocabulary syllable, subject or sender template has, so the substring
// arm of a hold's q (subject and sender ILIKE) cannot match them either.
const (
	holdBenchFrequent   = "quorwyk"  // in the body of every message but every fiftieth
	holdBenchAttachment = "jaqbeleg" // only in the attachment texts
)

// TestHoldMatchCost measures the matching of one legal hold over
// plaintext rows (keepia/archive#95), for the figures in
// docs/development/architecture.md ("Search and holds on tokens") and
// docs/guide/operations.md ("Hardware and budgets"). One import account
// holds MAIL_ARCHIVE_BENCH_MESSAGES messages (default 1,000,000), built in
// Go with the mail model of TestContentSearchCost (a vocabulary of 20,000
// synthetic words with Zipf frequencies, bodies of 150 to 450 words, an
// attachment name on every third message and an attachment text of 200
// words on every thirtieth) and loaded with COPY into the account's own
// store, with attachment_text_ok on the locations of the extracted ones.
// Two words come on top: one in the body of every message but every
// fiftieth, one only in the attachment texts. For each, 3 runs of a fresh
// account hold through MatchLegalHold report the wall time, the held
// count (it must be what the generator counted) and the time split by the
// statement that ends it. It asserts nothing about time and runs only with
// MAIL_ARCHIVE_BENCH=1, against a PostgreSQL limited to the target (2
// cores, 4 GB). It uses only API that exists before #95, so the same file
// measures the code before and after:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestHoldMatchCost -v -timeout 3h ./internal/store/
func TestHoldMatchCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_MESSAGES", 1000000)
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	benchTablespace(t, c)
	g, err := st.CreateGroupWith(ctx, "Bench", false)
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "owner", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	a := &store.Account{Kind: store.KindImport, Name: "plain", OwnerID: &u.ID}
	if err := st.CreateAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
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

	// The vocabulary and its frequencies, as in TestContentSearchCost.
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
	words := func(k int, extra string) string {
		out := make([]string, k)
		for i := range out {
			out[i] = vocab[zipf.Uint64()]
		}
		if extra != "" {
			out[rng.IntN(k)] = extra
		}
		return strings.Join(out, " ")
	}
	sha := func(i int) string { return fmt.Sprintf("%064x", i+1) }
	hasAttachment := func(i int) bool { return i%3 == 0 }
	hasText := func(i int) bool { return i%30 == 0 }
	attName := func(i int) string { return fmt.Sprintf("anlage-%d.pdf", i) }

	// The expected held counts, counted as the rows are built.
	var wantFrequent, wantAttachment int64
	sent := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	seed := time.Now()
	i := 0
	copied, err := c.CopyFrom(ctx, pgx.Identifier{"messages"},
		[]string{"store_id", "sha256", "size", "message_id", "subject", "from_addr", "sent_at", "stored_path", "body_text",
			"to_addr", "cc_addr", "attachment_names", "has_attachment", "thread_id", "index_version"},
		pgx.CopyFromFunc(func() ([]any, error) {
			if i == n {
				return nil, nil
			}
			extra := ""
			if i%50 != 0 {
				extra = holdBenchFrequent
				wantFrequent++
			}
			var names any
			if hasAttachment(i) {
				names = attName(i)
			}
			s := sent.Add(time.Duration(i) * time.Minute)
			row := []any{
				sid, sha(i), int64(20000), fmt.Sprintf("<%d@bench.example>", i), words(4+i%5, ""),
				fmt.Sprintf("%s <sender%d@firma%d.example>", words(1, ""), i%1000, i%50), s, fmt.Sprintf("p%d", i),
				words(150+rng.IntN(301), extra),
				fmt.Sprintf("kunde%d@example.com, %s <rcpt%d@example.com>", i%300, words(1, ""), i%700), fmt.Sprintf("kopie%d@example.com", i%100),
				names, hasAttachment(i), fmt.Sprintf("<%d@bench.example>", i-i%4), int16(store.IndexVersion),
			}
			i++
			return row, nil
		}))
	if err != nil || copied != int64(n) {
		t.Fatalf("messages: %d, %v", copied, err)
	}
	i = 0
	if copied, err = c.CopyFrom(ctx, pgx.Identifier{"message_locations"},
		[]string{"store_id", "message_sha256", "folder_id", "uidvalidity", "uid", "internal_date", "attachment_text_ok"},
		pgx.CopyFromFunc(func() ([]any, error) {
			if i == n {
				return nil, nil
			}
			// Done: no attachment, or its text extracted.
			row := []any{sid, sha(i), fo.ID, int64(1), int64(i + 1), sent.Add(time.Duration(i) * time.Minute), !hasAttachment(i) || hasText(i)}
			i++
			return row, nil
		})); err != nil || copied != int64(n) {
		t.Fatalf("locations: %d, %v", copied, err)
	}
	i = 0
	if _, err = c.CopyFrom(ctx, pgx.Identifier{"attachment_texts"},
		[]string{"store_id", "message_sha256", "part_index", "filename", "status", "body_text"},
		pgx.CopyFromFunc(func() ([]any, error) {
			for i < n && !hasText(i) {
				i++
			}
			if i == n {
				return nil, nil
			}
			wantAttachment++
			row := []any{sid, sha(i), int32(1), attName(i), "ok", words(200, holdBenchAttachment)}
			i++
			return row, nil
		})); err != nil {
		t.Fatalf("attachment texts: %v", err)
	}
	if _, err := c.Exec(ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d messages (%d attachment texts) in %v", n, wantAttachment, time.Since(seed).Round(time.Second))
	t.Logf("expected held: %q %d, %q %d", holdBenchFrequent, wantFrequent, holdBenchAttachment, wantAttachment)
	// maxAttachmentMatches (attachments.go) is 5000: above it, the search
	// checks the attachments of each row it walks (att_walk).
	for _, w := range []struct {
		word string
		n    int64
	}{{holdBenchFrequent, 0}, {holdBenchAttachment, wantAttachment}} {
		t.Logf("%q: %d attachment matches, att_walk %v", w.word, w.n, w.n > 5000)
	}

	// The split: the time from the previous statement's end (or the start
	// of the matching) to each statement's end, summed by the sqlc name of
	// the statement that ends. The matching runs its statements one after
	// another, so the parts add up to the wall time; each part also holds
	// the Go time since the previous statement ended.
	var mu sync.Mutex
	var prev time.Time
	split := map[string]time.Duration{}
	count := map[string]int{}
	traced, err := store.Open(ctx, url, store.WithQueryEndHook(func(sql string, _ int64) {
		now := time.Now()
		name := "other"
		if rest, ok := strings.CutPrefix(strings.TrimSpace(sql), "-- name: "); ok {
			name, _, _ = strings.Cut(rest, " ")
		}
		mu.Lock()
		defer mu.Unlock()
		split[name] += now.Sub(prev)
		count[name]++
		prev = now
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)

	for _, shape := range []struct {
		name, word string
		want       int64
	}{
		{"frequent word", holdBenchFrequent, wantFrequent},
		{"attachment-only word", holdBenchAttachment, wantAttachment},
	} {
		var walls []time.Duration
		for run := range 3 {
			id, err := st.AddLegalHold(ctx, store.NewLegalHold{Name: fmt.Sprintf("%s %d", shape.name, run), Reason: "bench",
				AccountID: &a.ID, Filter: &store.HoldFilter{Query: shape.word}})
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			clear(split)
			clear(count)
			start := time.Now()
			prev = start
			mu.Unlock()
			added, err := traced.MatchLegalHold(ctx, id)
			end := time.Now()
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			split["(after the last statement)"] += end.Sub(prev)
			parts := make([]string, 0, len(split))
			for name, d := range split {
				parts = append(parts, fmt.Sprintf("%s %v (%d)", name, d.Round(time.Millisecond), count[name]))
			}
			mu.Unlock()
			slices.Sort(parts)
			held, err := st.LegalHoldMatched(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if held != shape.want || added != shape.want {
				t.Fatalf("%s: added %d, held %d, want %d", shape.name, added, held, shape.want)
			}
			wall := end.Sub(start)
			walls = append(walls, wall)
			t.Logf("%s run %d: %v, held %d; by statement (count; each span also holds the Go time up to the next statement): %s", shape.name, run+1, wall.Round(time.Millisecond), held, strings.Join(parts, ", "))
		}
		all := slices.Clone(walls)
		slices.Sort(walls)
		t.Logf("%s: median %v over %d rows (runs %v)", shape.name, walls[1].Round(time.Millisecond), n, roundAll(all))
	}
}

func roundAll(ds []time.Duration) []time.Duration {
	out := make([]time.Duration, len(ds))
	for i, d := range ds {
		out[i] = d.Round(time.Millisecond)
	}
	return out
}
