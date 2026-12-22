package archive

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// splitCostSize reads a size from the environment, def without it.
func splitCostSize(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("%s: %q", name, v)
	}
	return n
}

// splitCostText makes the messages' text: words of a fixed vocabulary in a
// skewed order (a few words often, many rarely), from a fixed seed, so
// that the generated tsvector and its GIN index do the work real mail
// gives them.
type splitCostText struct {
	rng   *rand.Rand
	vocab []string
}

func newSplitCostText() *splitCostText {
	rng := rand.New(rand.NewPCG(47, 35))
	vocab := make([]string, 5000)
	for i := range vocab {
		w := make([]byte, 3+rng.IntN(8))
		for j := range w {
			w[j] = byte('a' + rng.IntN(26))
		}
		vocab[i] = string(w)
	}
	return &splitCostText{rng: rng, vocab: vocab}
}

// message is a plain-text message of about size bytes, number i.
func (g *splitCostText) message(i, size int) string {
	var b strings.Builder
	b.Grow(size + 200)
	fmt.Fprintf(&b, "Message-ID: <cost-%d@example.com>\r\nFrom: sender%d@example.com\r\nTo: owner@example.com\r\n"+
		"Subject: Cost message %d\r\nDate: Fri, 5 Mar 2010 10:00:00 +0000\r\nMIME-Version: 1.0\r\n"+
		"Content-Type: text/plain; charset=utf-8\r\n\r\n", i, i%1000, i)
	line := 0
	for b.Len() < size {
		f := g.rng.Float64()
		w := g.vocab[int(f*f*float64(len(g.vocab)))]
		if line+len(w) > 72 {
			b.WriteString("\r\n")
			line = 0
		}
		b.WriteString(w)
		b.WriteByte(' ')
		line += len(w) + 1
	}
	b.WriteString("\r\n")
	return b.String()
}

// saveCost archives the messages raw into the account's INBOX through the
// write path (PutFor, BuildMeta, SaveBatch), 200 per batch.
func (e *splitEnv) saveCost(account string, raw []string) {
	e.t.Helper()
	a, fo := e.acc[account], e.folder[account]
	var metas []store.MessageMeta
	var locs []store.Location
	flush := func() {
		if len(metas) == 0 {
			return
		}
		if _, err := e.st.SaveBatch(e.ctx, fo.ID, e.uid[account], metas, locs); err != nil {
			e.t.Fatal(err)
		}
		metas, locs = nil, nil
	}
	sent := time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)
	for _, r := range raw {
		stored, err := PutFor(e.ctx, e.blobs, strings.NewReader(r), e.st.NewLookup(a.ID))
		if err != nil {
			e.t.Fatal(err)
		}
		meta, err := BuildMeta(e.blobs, stored, false)
		if err != nil {
			e.t.Fatal(err)
		}
		e.uid[account]++
		metas = append(metas, meta)
		locs = append(locs, store.Location{FolderID: fo.ID, UID: e.uid[account], InternalDate: sent})
		if len(metas) == 200 {
			flush()
		}
	}
	flush()
}

// TestStoreSplitCost measures the storage split (#35, part 3): the job
// that gives every further holder of a store-0 row a copy of its own, on
// MAIL_ARCHIVE_BENCH_MESSAGES messages (default 20,000) of
// MAIL_ARCHIVE_BENCH_MESSAGE_BYTES bytes (default 75,000, the size
// docs/development/architecture.md uses), each archived by two users in
// two groups through the write path and then put into store 0 as an
// upgrade from 1.8.0 leaves it, held twice, so the split makes one copy of
// each (row, attachment text of a tenth, 20 KB each, and file). It logs the
// time of the run, copies and MB written per second, the WAL per copy, the
// time for 1,000,000 copies (linear) and the Go heap's peak; the CPU the
// containers used is read outside the test from their cgroups (numbers in
// docs/guide/operations.md, "One-time steps"). The job runs in a pool of
// its own (Workers: 1, as ARCHIVUM_JOB_WORKERS defaults), bounded by
// the test's deadline and not by testwait.Limit, which would end it after a
// minute and silently (Pool.Run returns nil when its context ends); the
// test asserts that the split finished before it computes a rate. It
// asserts nothing about time and runs only with MAIL_ARCHIVE_BENCH=1, and
// with the timeout of the run, which the split needs:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestStoreSplitCost -v -timeout 2h ./internal/archive/
func TestStoreSplitCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := splitCostSize(t, "MAIL_ARCHIVE_BENCH_MESSAGES", 20000)
	size := splitCostSize(t, "MAIL_ARCHIVE_BENCH_MESSAGE_BYTES", 75000)
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.st.CreateGroupWith(e.ctx, "B", false)
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	e.account("bob", b)

	seedStart := time.Now()
	gen := newSplitCostText()
	const chunk = 1000
	for from := 1; from <= n; from += chunk {
		var raw []string
		for i := from; i < from+chunk && i <= n; i++ {
			raw = append(raw, gen.message(i, size))
		}
		e.saveCost("alice", raw)
		e.saveCost("bob", raw)
	}
	// The attachment text of a tenth of the messages, in both stores.
	e.exec(`INSERT INTO attachment_index_state (store_id, message_sha256, version)
		SELECT store_id, sha256, $1 FROM messages WHERE split_part(subject, ' ', 3)::int % 10 = 0`, store.AttachmentIndexVersion)
	e.exec(`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text)
		SELECT store_id, sha256, 1, 'a.pdf', 'ok', repeat('attachment text ', 1250) FROM messages WHERE split_part(subject, ' ', 3)::int % 10 = 0`)
	storetest.UpgradedBlobs(t, e.url, e.blobs)
	e.exec(`UPDATE jobs SET run_after = now() WHERE kind = 'store_split'`)
	e.exec(`VACUUM ANALYZE`)
	e.exec(`CHECKPOINT`)
	if rows := e.int(`SELECT count(*) FROM messages`); rows != int64(n) {
		t.Fatalf("%d rows in store 0, want %d", rows, n)
	}
	if got := e.sharing(); len(got) == 0 {
		t.Fatal("no row shared before the split")
	}
	var dbBytes int64
	if err := e.c.QueryRow(e.ctx, `SELECT pg_database_size(current_database())`).Scan(&dbBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d messages of about %d bytes for two users in %v; database %.0f MB",
		n, size, time.Since(seedStart).Round(time.Second), float64(dbBytes)/(1<<20))

	reg := &jobs.Registry{}
	if err := e.sp.Register(reg); err != nil {
		t.Fatal(err)
	}
	// Until shortly before the test's deadline, 2 h without one.
	limit := 2 * time.Hour
	if d, ok := t.Deadline(); ok {
		limit = time.Until(d) - 5*time.Minute
		if limit <= 0 {
			t.Fatal("the test's deadline leaves no time for the split; run with -timeout 2h")
		}
	}
	ctx, cancel := context.WithTimeout(e.ctx, limit)
	defer cancel()

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			peak.Store(max(peak.Load(), m.HeapInuse))
			select {
			case <-stop:
				return
			// A sample rate, not a wait: the sampler waits for no state,
			// and the result does not depend on it.
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	wal := e.walLSN()
	start := time.Now()
	err = (&jobs.Pool{Store: e.st, Kinds: reg, Workers: 1, Logger: e.log, UntilIdle: true}).Run(ctx)
	elapsed := time.Since(start)
	walBytes := e.int(`SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal)
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}

	// The run must have finished: Pool.Run returns nil when its context
	// ends, so a split that was cut off would otherwise report a rate.
	if finished := e.int(`SELECT count(*) FROM store_split_state WHERE finished_at IS NOT NULL`); finished != 1 {
		t.Fatalf("the split did not finish within %v\n%s", limit, splitCostTail(e.logs.String()))
	}
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "done" {
		t.Fatalf("split job: %s\n%s", s, splitCostTail(e.logs.String()))
	}
	stat, err := e.st.SplitStatus(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Copies != int64(n) || stat.Skipped != 0 || stat.Deferred != 0 {
		t.Fatalf("progress: %+v, want %d copies\n%s", stat, n, splitCostTail(e.logs.String()))
	}
	if got := e.sharing(); len(got) != 0 {
		t.Fatalf("still shared: %v", got)
	}
	if m := e.holdingsMismatch(); len(m) != 0 {
		t.Fatalf("holdings: %v", m[:min(len(m), 10)])
	}
	samples := e.strings(`SELECT store_id || ' ' || sha256 FROM messages WHERE store_id <> 0 AND split_from_seq IS NOT NULL ORDER BY sha256 LIMIT 20`)
	if len(samples) != min(20, n) {
		t.Fatalf("%d copies to sample, want %d", len(samples), min(20, n))
	}
	for _, s := range samples {
		storeID, sha, _ := strings.Cut(s, " ")
		id, err := strconv.ParseInt(storeID, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.fileOK(id, sha); err != nil {
			t.Errorf("file of %s in store %d: %v", sha, id, err)
		}
	}

	// For a sampler of the containers' CPU (cgroup cpu.stat), which keeps its own clock.
	t.Logf("the split ran from %s to %s (UTC)", start.UTC().Format("15:04:05"), start.Add(elapsed).UTC().Format("15:04:05"))
	secs := elapsed.Seconds()
	t.Logf("split of %d messages (%d copies, %.0f MB written): %v; %.1f copies/s, %.1f MB/s written; WAL %.0f MB, %.0f KB per copy; "+
		"1,000,000 copies would take %.1f h (linear); Go heap peak %.0f MB above the %.0f MB before (GOMAXPROCS %d, %d CPUs seen)",
		n, stat.Copies, float64(stat.BytesWritten)/(1<<20), elapsed.Round(time.Second), float64(stat.Copies)/secs,
		float64(stat.BytesWritten)/(1<<20)/secs, float64(walBytes)/(1<<20), float64(walBytes)/1024/float64(stat.Copies),
		secs/float64(stat.Copies)*1e6/3600, float64(peak.Load()-min(peak.Load(), base.HeapInuse))/(1<<20),
		float64(base.HeapInuse)/(1<<20), runtime.GOMAXPROCS(0), runtime.NumCPU())
}

// splitCostTail is the end of a log, for a failure message.
func splitCostTail(s string) string {
	const keep = 4000
	if len(s) > keep {
		return "..." + s[len(s)-keep:]
	}
	return s
}

// walLSN is the server's current WAL position.
func (e *splitEnv) walLSN() string {
	e.t.Helper()
	var s string
	if err := e.c.QueryRow(e.ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}
