package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive/gobdtest"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/gobd"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// The storage split and the separation (#35, part 3) with message files:
// an archive as an upgrade from 1.8.0 leaves it (every row and file in
// store 0, storetest.UpgradedBlobs), whose rows several stores hold.

// splitEnv is an archive with users in two customer groups.
type splitEnv struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	url   string
	c     *pgx.Conn
	blobs *blobstore.Store
	log   *slog.Logger
	logs  *strings.Builder
	sp    *StoreSplitter
	// accounts by name, with their INBOX.
	acc    map[string]*store.Account
	folder map[string]*store.Folder
	// uid is the last UID per account. Helpers that may run concurrently
	// take mu (nextUID).
	mu   sync.Mutex
	uid  map[string]uint32
	shas map[string]string // by message name
}

func newSplitEnv(t *testing.T) *splitEnv {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	blobs, err := blobstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	logs := &strings.Builder{}
	log := slog.New(slog.NewTextHandler(&lockedWriter{w: logs}, nil))
	e := &splitEnv{t: t, ctx: ctx, st: st, url: url, c: c, blobs: blobs, log: log, logs: logs,
		acc: map[string]*store.Account{}, folder: map[string]*store.Folder{}, uid: map[string]uint32{}, shas: map[string]string{}}
	e.sp = &StoreSplitter{Store: st, Blobs: blobs, Logger: log, Grace: time.Hour}
	return e
}

// lockedWriter serializes writes of the job's goroutine and the test.
type lockedWriter struct {
	w  io.Writer
	mu sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// account creates an import account of a new user in group g.
func (e *splitEnv) account(name string, g *store.Group) *store.Account {
	e.t.Helper()
	u, err := e.st.CreateUserInGroup(e.ctx, store.NewUser{Name: name, PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		e.t.Fatal(err)
	}
	a := &store.Account{Kind: store.KindImport, Name: name, OwnerID: &u.ID}
	if err := e.st.CreateAccount(e.ctx, a); err != nil {
		e.t.Fatal(err)
	}
	fo, err := e.st.GetOrCreateFolder(e.ctx, a.ID, "INBOX")
	if err != nil {
		e.t.Fatal(err)
	}
	e.acc[name], e.folder[name] = a, fo
	return a
}

// nextUID returns the account's next UID. The goroutines of the races
// tests (saveRedo) call it at once; the lock is held for the map access
// only, never across a database call.
func (e *splitEnv) nextUID(account string) uint32 {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.uid[account]++
	return e.uid[account]
}

func splitRaw(name string) string {
	return fmt.Sprintf("Message-ID: <%s@example.com>\r\nFrom: a@example.com\r\nSubject: %s\r\n"+
		"Date: Fri, 5 Mar 2010 10:00:00 +0000\r\n\r\nBody of %s\r\n", name, name, name)
}

// save archives message msg into the account's INBOX, as a write path does.
func (e *splitEnv) save(account, msg string) store.MessageKey {
	e.t.Helper()
	a := e.acc[account]
	stored, err := PutFor(e.ctx, e.blobs, strings.NewReader(splitRaw(msg)), e.st.NewLookup(a.ID))
	if err != nil {
		e.t.Fatal(err)
	}
	meta, err := BuildMeta(e.blobs, stored, false)
	if err != nil {
		e.t.Fatal(err)
	}
	uid := e.nextUID(account)
	fo := e.folder[account]
	sent := time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)
	if _, err := e.st.SaveBatch(e.ctx, fo.ID, uid, []store.MessageMeta{meta},
		[]store.Location{{FolderID: fo.ID, UID: uid, InternalDate: sent}}); err != nil {
		e.t.Fatal(err)
	}
	e.shas[msg] = stored.Blob.SHA256
	return store.MessageKey{Store: stored.Blob.Store, SHA256: stored.Blob.SHA256}
}

func (e *splitEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.c.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *splitEnv) int(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	if err := e.c.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *splitEnv) strings(sql string, args ...any) []string {
	e.t.Helper()
	rows, err := e.c.Query(e.ctx, sql, args...)
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

// storeOf is the store an account writes into.
func (e *splitEnv) storeOf(account string) int64 {
	e.t.Helper()
	return e.int(`SELECT store_id FROM accounts WHERE id = $1`, e.acc[account].ID)
}

// view is what every account sees, independent of where the rows are: per
// location its folder, UID, hash, flags and dates, and the row's index
// fields, created_at and attestation leaf (coalesce(split_from_seq, seq)).
func (e *splitEnv) view() []string {
	e.t.Helper()
	return e.strings(`
		SELECT format('%s/%s/%s %s %s %s %s %s %s leaf=%s', a.name, f.name, l.uid, left(l.message_sha256, 8), l.flags,
		       l.internal_date, m.subject, m.size, m.created_at, coalesce(m.split_from_seq, m.seq))
		FROM message_locations l
		JOIN folders f ON f.id = l.folder_id
		JOIN accounts a ON a.id = f.account_id
		JOIN messages m ON m.store_id = l.store_id AND m.sha256 = l.message_sha256
		ORDER BY 1`)
}

// holdingsMismatch lists the differences between store_holdings and the
// locations on other stores' rows.
func (e *splitEnv) holdingsMismatch() []string {
	e.t.Helper()
	return e.strings(`
		WITH agg AS (
		    SELECT a.store_id, l.message_sha256 AS sha256, l.store_id AS row_store_id, count(*)::int AS n
		    FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN accounts a ON a.id = f.account_id
		    WHERE l.store_id <> a.store_id
		    GROUP BY 1, 2, 3)
		SELECT format('%s holds (%s, %s): %s, locations %s', coalesce(h.store_id, g.store_id),
		       coalesce(h.row_store_id, g.row_store_id), left(coalesce(h.sha256, g.sha256), 4), h.locations, g.n)
		FROM store_holdings h FULL JOIN agg g USING (store_id, sha256, row_store_id)
		WHERE h.locations IS DISTINCT FROM g.n ORDER BY 1`)
}

// sharing lists StoreSharing as kind/reason.
func (e *splitEnv) sharing() []string {
	e.t.Helper()
	es, err := e.st.StoreSharing(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, s := range es {
		out = append(out, s.Kind+"/"+s.Reason)
	}
	slices.Sort(out)
	return out
}

// runJobs runs the queue of the split's kinds until nothing is due.
func (e *splitEnv) runJobs() {
	e.t.Helper()
	e.runJobsReaping(nil)
}

// runJobsReaping is runJobs with reap-only kinds (jobs.Pool.ReapOnly).
func (e *splitEnv) runJobsReaping(reapOnly *jobs.Registry) {
	e.t.Helper()
	reg := &jobs.Registry{}
	if err := e.sp.Register(reg); err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, testwait.Limit(e.t))
	defer cancel()
	if err := (&jobs.Pool{Store: e.st, Kinds: reg, ReapOnly: reapOnly, Workers: 1, Logger: e.log, UntilIdle: true}).Run(ctx); err != nil {
		e.t.Fatal(err)
	}
}

// jobState is a job's state and last error.
func (e *splitEnv) jobState(kind, key string) string {
	e.t.Helper()
	var state, last string
	err := e.c.QueryRow(e.ctx, `SELECT state, coalesce(last_error, '') FROM jobs WHERE kind = $1 AND key = $2`, kind, key).Scan(&state, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return "none"
	}
	if err != nil {
		e.t.Fatal(err)
	}
	if last != "" {
		return state + " " + last
	}
	return state
}

// fileOK checks that store s has the file of sha and that it hashes to it.
func (e *splitEnv) fileOK(s int64, sha string) error {
	f, err := e.blobs.OpenMessageIn(s, sha)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	b, err := blobstore.New(e.t.TempDir())
	if err != nil {
		return err
	}
	got, _, err := b.Put(f)
	if err != nil {
		return err
	}
	if got.SHA256 != sha {
		return fmt.Errorf("store %d: the file of %s reads as %s", s, sha, got.SHA256)
	}
	return nil
}

// legacyThree is the common fixture: alice and carol in Default (which
// does not deduplicate, so each has a store of its own), bob in group B;
// m1 archived by all three, m2 by alice and bob, m3 only by alice; then
// the upgrade puts every row and file into store 0.
func legacyThree(t *testing.T) *splitEnv {
	t.Helper()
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
	e.account("carol", def)
	for _, s := range [][2]string{{"alice", "m1"}, {"bob", "m1"}, {"carol", "m1"}, {"alice", "m2"}, {"bob", "m2"}, {"alice", "m3"}} {
		e.save(s[0], s[1])
	}
	storetest.UpgradedBlobs(t, e.url, e.blobs)
	e.exec(`UPDATE jobs SET run_after = now() WHERE kind = 'store_split'`)
	return e
}

// TestSplitCopiesSharedRows: the split gives every further holder of a
// store-0 row a copy of its own, with its file, its locations, the
// origin's created_at and attestation leaf (split_from_seq), and leaves
// the keeper (the holder of the lowest location) on the store-0 row.
// Nothing any account sees changes; StoreSharing is empty; the holdings
// match the locations; verify finds no problem; the progress and the
// audit entries per group are written. Counter-proofs: let
// InsertSplitCopy write split_from_seq NULL, and the views differ at
// "leaf"; drop MoveHolderLocations from copyDependants, and StoreSharing still
// lists the rows ("pending/holders"); give the copy the row's path in
// store 0 (paths[t] = RelPath), and verify reports bad paths.
func TestSplitCopiesSharedRows(t *testing.T) {
	e := legacyThree(t)
	before := e.view()
	if got := e.sharing(); len(got) == 0 {
		t.Fatal("no row shared before the split")
	}
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "done" {
		t.Fatalf("split job: %s\n%s", s, e.logs.String())
	}
	if got := e.view(); !slices.Equal(got, before) {
		t.Fatalf("views changed:\nbefore %q\nafter  %q", before, got)
	}
	if got := e.sharing(); len(got) != 0 {
		t.Fatalf("still shared: %v", got)
	}
	if m := e.holdingsMismatch(); len(m) != 0 {
		t.Fatalf("holdings: %v", m)
	}
	// m1: alice keeps the store-0 row, bob and carol have copies; m2: bob
	// has a copy; m3 stays.
	alice, bob, carol := e.storeOf("alice"), e.storeOf("bob"), e.storeOf("carol")
	want := []string{
		fmt.Sprintf("0 %s", e.shas["m1"][:8]), fmt.Sprintf("0 %s", e.shas["m2"][:8]), fmt.Sprintf("0 %s", e.shas["m3"][:8]),
		fmt.Sprintf("%d %s", bob, e.shas["m1"][:8]), fmt.Sprintf("%d %s", bob, e.shas["m2"][:8]),
		fmt.Sprintf("%d %s", carol, e.shas["m1"][:8]),
	}
	slices.Sort(want)
	got := e.strings(`SELECT store_id || ' ' || left(sha256, 8) FROM messages ORDER BY 1`)
	if !slices.Equal(got, want) {
		t.Fatalf("rows: %v, want %v", got, want)
	}
	if n := e.int(`SELECT count(*) FROM message_locations l JOIN folders f ON f.id = l.folder_id
		WHERE f.account_id = $1 AND l.store_id <> 0`, e.acc["alice"].ID); n != 0 || alice == 0 {
		t.Fatalf("alice's locations moved: %d", n)
	}
	for _, k := range []struct {
		s   int64
		msg string
	}{{bob, "m1"}, {bob, "m2"}, {carol, "m1"}, {0, "m1"}, {0, "m2"}, {0, "m3"}} {
		if err := e.fileOK(k.s, e.shas[k.msg]); err != nil {
			t.Errorf("file of %s in store %d: %v", k.msg, k.s, err)
		}
	}
	res, err := Verify(e.ctx, e.st, e.blobs, VerifyOptions{LockTimeout: time.Second})
	if err != nil || res.Problems() != 0 {
		t.Fatalf("verify: %+v %v", res, err)
	}
	st, err := e.st.SplitStatus(e.ctx)
	if err != nil || st.FinishedAt == nil || st.Copies != 3 || st.RowsTotal != 3 || st.RowsExamined != 3 || st.Skipped != 0 {
		t.Fatalf("progress: %+v %v", st, err)
	}
	if st.BytesWritten != int64(len(splitRaw("m1"))*2+len(splitRaw("m2"))) {
		t.Fatalf("bytes written: %d", st.BytesWritten)
	}
	entries := e.strings(`SELECT format('%s %s %s %s', action, group_id, details->>'copies', details->>'bytes')
		FROM audit_log WHERE action = 'storage.split' ORDER BY group_id`)
	if len(entries) != 2 {
		t.Fatalf("audit: %v", entries)
	}
	// A second run finds nothing to do.
	if pending, err := e.st.SplitPending(e.ctx); err != nil || pending {
		t.Fatalf("pending after the run: %v %v", pending, err)
	}
}

// TestSplitKeepsGoBDExports: on an archive as 1.8.0 leaves it, with an
// attestation chain, every group's GoBD export of its old mail is the
// same after the split (messages.csv with archive_seq, archived_at and
// attestation, locations.csv, the message files), export verify passes
// with the trusted key, and the attestation check of the archive passes:
// the chain of 1.8.0 verifies unchanged, and the next attestation covers
// the copies. Counter-proof: page GoBDMessages by m.seq and show m.seq
// (the copy's own seq), and Kim's messages.csv differs.
func TestSplitKeepsGoBDExports(t *testing.T) {
	f := gobdtest.NewStores(t, false)
	key := keygen(t, f)
	home := f.Account(t, f.Anna, "home")
	f.Add(t, "anna/home/INBOX", "Rechnung 2024-17", time.Date(2024, 3, 5, 9, 0, 0, 0, time.UTC))
	// The chain of 1.8.0: an attestation over every row, before the
	// upgrade's move into store 0 (which keeps seq and hash).
	if _, err := Attest(f.Ctx, f.St, filepath.Join(f.DataDir, "attest"), key); err != nil {
		t.Fatal(err)
	}
	storetest.UpgradedBlobs(t, f.URL, f.Blobs)
	dir := t.TempDir()
	export := func(name string, us ...*store.User) string {
		t.Helper()
		r := newGoBDRun(f, filepath.Join(dir, name)).users(us...)
		r.opts.Signer = key
		res := r.mustRun(t)
		if !res.Statement.Complete || len(res.Missing) != 0 {
			t.Fatalf("%s: complete %v, missing %v", name, res.Statement.Complete, res.Missing)
		}
		verifyExport(t, r.opts.Out, trustKey(key))
		return r.opts.Out
	}
	groupA, kim := export("a", f.Anna, f.Ben), export("kim", f.Kim)

	sp := &StoreSplitter{Store: f.St, Blobs: f.Blobs, Grace: time.Hour, Logger: slog.New(slog.DiscardHandler)}
	reg := &jobs.Registry{}
	if err := sp.Register(reg); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Conn.Exec(f.Ctx, `UPDATE jobs SET run_after = now() WHERE kind = 'store_split'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.Ctx, testwait.Limit(t))
	defer cancel()
	if err := (&jobs.Pool{Store: f.St, Kinds: reg, Workers: 1, UntilIdle: true, Logger: sp.Logger}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	var copies int
	if err := f.Conn.QueryRow(f.Ctx, `SELECT count(*) FROM messages WHERE split_from_seq IS NOT NULL`).Scan(&copies); err != nil || copies != 2 {
		t.Fatalf("copies: %d %v", copies, err)
	}
	_ = home
	for _, c := range []struct {
		name, before string
		us           []*store.User
	}{{"a2", groupA, []*store.User{f.Anna, f.Ben}}, {"kim2", kim, []*store.User{f.Kim}}} {
		after := export(c.name, c.us...)
		for _, table := range []string{gobd.MessagesFile, gobd.LocationsFile} {
			if got, want := csvRows(t, after, table), csvRows(t, c.before, table); !slices.Equal(got, want) {
				t.Errorf("%s %s:\n%s\nwant\n%s", c.name, table, strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		}
		if got, want := emls(t, after), emls(t, c.before); !slices.Equal(got, want) {
			t.Errorf("%s files: %v, want %v", c.name, got, want)
		}
	}
	res, err := CheckAttestations(f.Ctx, f.St, AttestCheckOptions{Dir: filepath.Join(f.DataDir, "attest"), KeyExists: true})
	if err != nil || res.Problems() != 0 {
		t.Fatalf("attestations: %+v %v", res, err)
	}
	vr, err := Verify(f.Ctx, f.St, f.Blobs, VerifyOptions{LockTimeout: time.Second})
	if err != nil || vr.Problems() != 0 {
		t.Fatalf("verify: %+v %v", vr, err)
	}
}

// waitingTwo is a waiting group (Default after the upgrade) with alice's
// and ben's accounts on its store G: m1 archived by both (one G row), m2
// only by alice; and group B for the move.
func waitingTwo(t *testing.T) (*splitEnv, *store.Group) {
	t.Helper()
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	e.account("ben", def)
	storetest.Waiting(t, e.st, e.url)
	b, err := e.st.CreateGroupWith(e.ctx, "B", false)
	if err != nil {
		t.Fatal(err)
	}
	e.save("alice", "m1")
	e.save("ben", "m1")
	e.save("alice", "m2")
	if e.storeOf("alice") != e.storeOf("ben") {
		t.Fatal("alice and ben are not on the group store")
	}
	return e, b
}

// TestSeparateThenMove: alice's account leaves the group store: the
// switch gives it store A, and the separation job moves m2 (only alice's)
// to A, keeping its seq, with its file written into A and G's file queued
// for removal after the grace period, and gives A a copy of m1 (ben's
// too), keeping split_from_seq; ben keeps G's m1. No row is deleted, and
// no tombstone or deletion mark is written; m2's failed message job
// follows the row, re-keyed (#43, follow-up of the #44 review). Every
// view is the same, the
// holdings match, StoreSharing is empty, verify is clean, the separation
// ends with an audit entry, and then the move to group B succeeds where it
// was refused before. Counter-proofs: write the move's blob removal due
// at once (grace 0), and the removal is not after the grace period
// ("removal due"); copy instead of moving (copies = [Separate] for every
// row), and m2 gets a new seq ("m2 seq"); leave out RekeyMessageJobs,
// and m2's failed job keeps the key of G's copy ("m2's job"); count
// only deleted messages in DeletedFiles, and verify reports G's old m2
// file as an orphan.
func TestSeparateThenMove(t *testing.T) {
	e, b := waitingTwo(t)
	g := e.storeOf("alice")
	before := e.view()
	m2seq := e.int(`SELECT seq FROM messages WHERE sha256 = $1`, e.shas["m2"])
	m1seq := e.int(`SELECT seq FROM messages WHERE sha256 = $1`, e.shas["m1"])
	user := *e.acc["alice"].OwnerID
	if _, err := e.st.SetUserGroup(e.ctx, user, b.ID); !errors.Is(err, store.ErrSeparateStorage) {
		t.Fatalf("move before the separation: %v", err)
	}
	// A failed message job of m2 (only queued and running ones defer a
	// row): it follows the row to A, key included.
	m2key := store.MessageKey{Store: g, SHA256: e.shas["m2"]}
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{{Kind: store.JobAttachmentText, Key: store.MessageJobKey(m2key),
		MessageSHA256: m2key.SHA256, StoreID: g, Priority: 1, MaxAttempts: 5}}, true); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE jobs SET state = 'failed', finished_at = now() WHERE kind = $1`, store.JobAttachmentText)
	ctx := store.WithAudit(e.ctx, store.TargetedEntry(store.ActorCLI, "account.storage_separate"))
	sw, err := e.st.SwitchStore(ctx, e.acc["alice"].ID, store.SwitchSeparate)
	if err != nil {
		t.Fatal(err)
	}
	e.runJobs()
	key := store.SeparateAccountJob(e.acc["alice"].ID, sw.To).Key
	if s := e.jobState(store.JobStoreSeparate, key); s != "done" {
		t.Fatalf("separation job: %s\n%s", s, e.logs.String())
	}
	a := sw.To
	got := e.strings(`SELECT format('%s %s %s %s', store_id, left(sha256, 8), seq, coalesce(split_from_seq, 0)) FROM messages ORDER BY seq`)
	want := []string{
		fmt.Sprintf("%d %s %d 0", g, e.shas["m1"][:8], m1seq),
		fmt.Sprintf("%d %s %d 0", a, e.shas["m2"][:8], m2seq),
	}
	if len(got) != 3 || !slices.Equal(got[:2], want) || !strings.HasPrefix(got[2], fmt.Sprintf("%d %s ", a, e.shas["m1"][:8])) ||
		!strings.HasSuffix(got[2], fmt.Sprintf(" %d", m1seq)) {
		t.Fatalf("rows (m2 seq, m1 copy):\n%v\nwant %v and A's copy of m1", got, want)
	}
	for _, k := range []struct {
		s   int64
		msg string
	}{{a, "m1"}, {a, "m2"}, {g, "m1"}} {
		if err := e.fileOK(k.s, e.shas[k.msg]); err != nil {
			t.Errorf("file of %s in store %d: %v", k.msg, k.s, err)
		}
	}
	if got := e.strings(`SELECT format('%s %s', key, store_id) FROM jobs WHERE kind = $1`, store.JobAttachmentText); !slices.Equal(got,
		[]string{fmt.Sprintf("%s %d", store.MessageJobKey(store.MessageKey{Store: a, SHA256: e.shas["m2"]}), a)}) {
		t.Fatalf("m2's job after the move: %v", got)
	}
	if n := e.int(`SELECT count(*) FROM blob_removals WHERE store_id = $1 AND sha256 = $2 AND due_at > now() + interval '50 minutes'`, g, e.shas["m2"]); n != 1 {
		t.Fatalf("removal due of G's m2: %d", n)
	}
	if n := e.int(`SELECT (SELECT count(*) FROM deleted_messages) + (SELECT count(*) FROM deletion_marks) + (SELECT count(*) FROM message_deletions)`); n != 0 {
		t.Fatalf("deletion records: %d", n)
	}
	if got := e.view(); !slices.Equal(got, before) {
		t.Fatalf("views changed:\nbefore %q\nafter  %q", before, got)
	}
	if m := e.holdingsMismatch(); len(m) != 0 {
		t.Fatalf("holdings: %v", m)
	}
	if got := e.sharing(); len(got) != 0 {
		t.Fatalf("still shared: %v", got)
	}
	res, err := Verify(e.ctx, e.st, e.blobs, VerifyOptions{LockTimeout: time.Second})
	if err != nil || res.Problems() != 0 {
		t.Fatalf("verify: %+v %v", res, err)
	}
	sep, err := e.st.SeparationOf(e.ctx, a)
	if err != nil || sep.FinishedAt == nil || sep.Moves != 1 || sep.Copies != 1 || sep.Examined != 2 {
		t.Fatalf("separation: %+v %v", sep, err)
	}
	phases := e.strings(`SELECT details->>'phase' FROM audit_log WHERE action = 'account.storage_separate' ORDER BY id`)
	if !slices.Equal(phases, []string{"start", "end"}) {
		t.Fatalf("audit: %v", phases)
	}
	if _, err := e.st.SetUserGroup(e.ctx, user, b.ID); err != nil {
		t.Fatalf("move after the separation: %v", err)
	}
}

// due makes the queued and retrying jobs of the split's kinds due now.
func (e *splitEnv) due() {
	e.t.Helper()
	e.exec(`UPDATE jobs SET run_after = now() WHERE kind IN ('store_split', 'store_separate') AND state = 'queued'`)
}

// finalSplit checks the state after a complete split of legacyThree.
func (e *splitEnv) finalSplit(before []string) {
	e.t.Helper()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "done" {
		e.t.Fatalf("split job: %s\n%s", s, e.logs.String())
	}
	if got := e.view(); !slices.Equal(got, before) {
		e.t.Fatalf("views changed:\nbefore %q\nafter  %q", before, got)
	}
	if got := e.sharing(); len(got) != 0 {
		e.t.Fatalf("still shared: %v", got)
	}
	if m := e.holdingsMismatch(); len(m) != 0 {
		e.t.Fatalf("holdings: %v", m)
	}
	if n := e.int(`SELECT count(*) FROM messages`); n != 6 {
		e.t.Fatalf("rows: %d, want 6", n)
	}
	res, err := Verify(e.ctx, e.st, e.blobs, VerifyOptions{LockTimeout: time.Second})
	if err != nil || res.Problems() != 0 {
		e.t.Fatalf("verify: %+v %v", res, err)
	}
}

// TestSplitResumesAfterCrash: the split stops after its first batch (one
// row per batch here) and crashes on the next row after its file was
// written and before the row's transaction: the file is there without a
// row, nothing else changed. The retry finds the file, makes the copy,
// and the run ends as an uninterrupted one would: no row or file lost,
// none twice, verify clean. Counter-proof: have copyFile refuse a file
// that exists already (return an error when created is false), and the
// retry fails ("split job").
func TestSplitResumesAfterCrash(t *testing.T) {
	e := legacyThree(t)
	before := e.view()
	e.sp.batch = 1
	settled := 0
	e.sp.beforeSettle = func(store.MessageKey) {
		settled++
		if settled == 2 {
			panic("crash between the file and the row's transaction")
		}
	}
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "queued panic" {
		t.Fatalf("after the crash: %s", s)
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE split_from_seq IS NOT NULL`); n != 2 {
		t.Fatalf("copies after the first row: %d, want 2", n)
	}
	// The second row's file is written, its copy is not.
	m2 := e.shas["m2"]
	if !e.blobs.ExistsIn(e.storeOf("bob"), m2) {
		t.Fatal("the crashed row's file is missing")
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE sha256 = $1`, m2); n != 1 {
		t.Fatalf("m2 rows after the crash: %d", n)
	}
	e.due()
	e.runJobs()
	e.finalSplit(before)
	st, err := e.st.SplitStatus(e.ctx)
	if err != nil || st.Copies != 3 {
		t.Fatalf("progress: %+v %v", st, err)
	}
}

// TestSplitDefersAndPauses: a row with a queued message job is deferred
// (the job ends the pass with "deferred" and looks again after a pause),
// and the split pauses at the disk reserve ("disk_low") without copying;
// once the job is done and space is free, the run completes. A pass
// after a pause counts no row twice, and the n-th wait takes n attempts
// (a growing pause). Counter-proofs: drop the jobs branch of
// SplitRowDeferred, and m1 is copied while its job is queued
// ("deferred"); return nil from diskLow, and copies are made below the
// reserve ("disk_low"); count the rows of every pass (no Again), and the
// second pass counts 6 of 3 rows ("second pass"); let every wait take one
// attempt, and the run ends at the first attempt of the second wait
// ("second wait").
func TestSplitDefersAndPauses(t *testing.T) {
	e := legacyThree(t)
	before := e.view()
	free := uint64(0)
	e.sp.MinFree, e.sp.freeDisk = 1<<20, func() (uint64, error) { return free, nil }
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "queued disk_low" {
		t.Fatalf("below the reserve: %s", s)
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE split_from_seq IS NOT NULL`); n != 0 {
		t.Fatalf("copies below the reserve: %d", n)
	}
	free = 1 << 30
	m1 := store.MessageKey{Store: 0, SHA256: e.shas["m1"]}
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{{Kind: store.JobAttachmentText, Key: store.MessageJobKey(m1),
		MessageSHA256: m1.SHA256, StoreID: 0, Priority: 1, MaxAttempts: 5}}, true); err != nil {
		t.Fatal(err)
	}
	e.due()
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "queued deferred" {
		t.Fatalf("with m1's job queued: %s", s)
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE sha256 = $1`, m1.SHA256); n != 1 {
		t.Fatalf("m1 rows while deferred: %d", n)
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE split_from_seq IS NOT NULL`); n != 1 {
		t.Fatalf("copies besides the deferred row: %d, want m2's", n)
	}
	// The pass after the pause defers m1 again: the rows it examines
	// again are not counted twice, and its wait takes two attempts.
	e.due()
	e.runJobs()
	st, err := e.st.SplitStatus(e.ctx)
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "queued deferred" || err != nil ||
		st.RowsExamined != st.RowsTotal || st.Deferred != 1 {
		t.Fatalf("second pass with m1's job queued: %s, %+v %v", s, st, err)
	}
	e.exec(`UPDATE jobs SET state = 'done', finished_at = now() WHERE kind = $1`, store.JobAttachmentText)
	e.due()
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "queued deferred" {
		t.Fatalf("second wait, first attempt: %s", s)
	}
	e.due()
	e.runJobs()
	e.finalSplit(before)
	if st, err := e.st.SplitStatus(e.ctx); err != nil || st.RowsExamined != st.RowsTotal || st.Deferred != 1 || st.Copies != 3 {
		t.Fatalf("progress: %+v %v", st, err)
	}
}

// TestSplitSkipsDamagedFile: a row whose file is damaged is skipped and
// counted; the run ends, logs it, and verify reports both the damaged
// file and the row that is still shared (shared-row), while the other
// rows are split. Counter-proof: copy without the hash check (StoreFor
// returning the target store for any hash), and the damaged bytes become
// bob's copy (verify finds no shared-row, and "skipped" is 0).
func TestSplitSkipsDamagedFile(t *testing.T) {
	e := legacyThree(t)
	m2 := e.shas["m2"]
	f, err := e.blobs.OpenMessageIn(0, m2)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.blobs.Root(), f.Path())
	_ = f.Close()
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "done" {
		t.Fatalf("split job: %s", s)
	}
	st, err := e.st.SplitStatus(e.ctx)
	if err != nil || st.Skipped != 1 || st.Copies != 2 || st.FinishedAt == nil {
		t.Fatalf("progress: %+v %v", st, err)
	}
	if !strings.Contains(e.logs.String(), "the row is skipped") {
		t.Fatalf("log: %s", e.logs.String())
	}
	var found []string
	res, err := Verify(e.ctx, e.st, e.blobs, VerifyOptions{LockTimeout: time.Second, OnFinding: func(f Finding) {
		found = append(found, f.Kind+" "+f.SHA256[:8])
	}})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	if want := []string{"corrupt " + m2[:8], "shared-row " + m2[:8]}; !slices.Equal(found, want) {
		t.Fatalf("verify: %v, want %v (%+v)", found, want, res)
	}
}

// waitLocks returns once n statements of the test's database wait for a
// lock; it fails if one of done delivers first.
func (e *splitEnv) waitLocks(n int, done ...<-chan error) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, testwait.Limit(e.t))
	defer cancel()
	// A connection of its own: pg_stat_activity is a snapshot per
	// transaction, and e.c may be in one.
	watch, err := pgx.Connect(ctx, e.url)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = watch.Close(context.Background()) }()
	for {
		var got int
		if err := watch.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got); err != nil {
			e.t.Fatalf("waiting for %d lock waits: %v", n, err)
		}
		if got >= n {
			return
		}
		for _, d := range done {
			select {
			case err := <-d:
				e.t.Fatalf("finished before %d lock waits: %v", n, err)
			default:
			}
		}
	}
}

// saveRedo archives msg into the account as a write path does, redoing
// the work when the account's store changed (saveRedoing).
func (e *splitEnv) saveRedo(account, msg string) error {
	a := e.acc[account]
	lookup := e.st.NewLookup(a.ID)
	stored, err := PutFor(e.ctx, e.blobs, strings.NewReader(splitRaw(msg)), lookup)
	if err != nil {
		return err
	}
	meta, err := BuildMeta(e.blobs, stored, false)
	if err != nil {
		return err
	}
	uid, fo := e.nextUID(account), e.folder[account]
	metas := []store.MessageMeta{meta}
	return saveRedoing(e.ctx, e.blobs, lookup, metas, func() error {
		_, err := e.st.SaveBatch(e.ctx, fo.ID, uid, metas, []store.Location{{FolderID: fo.ID, UID: uid}})
		return err
	})
}

// TestSaveRacesSplit: a save of m1 into bob's account while the split
// holds m1's row: the split's transaction has the row FOR UPDATE and waits
// for m1's locations (which the test holds); bob's save, which reuses the
// row through bob's holding, waits for the row. When both go on, the split
// moves bob's locations to bob's copy and releases the holding, the save
// is refused (store changed) and redone for bob's store, and its location
// lands on bob's copy: no location is lost, nothing is shared afterwards.
// Counter-proof: take the row FOR SHARE instead of FOR UPDATE in
// LockSplitRow, and the save does not wait ("finished before").
func TestSaveRacesSplit(t *testing.T) {
	e := legacyThree(t)
	m1 := e.shas["m1"]
	tx, err := e.c.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(e.ctx) }()
	if _, err := tx.Exec(e.ctx, `SELECT 1 FROM message_locations WHERE store_id = 0 AND message_sha256 = $1 FOR UPDATE`, m1); err != nil {
		t.Fatal(err)
	}
	split := make(chan error, 1)
	go func() {
		reg := &jobs.Registry{}
		if err := e.sp.Register(reg); err != nil {
			split <- err
			return
		}
		ctx, cancel := context.WithTimeout(e.ctx, testwait.Limit(t))
		defer cancel()
		split <- (&jobs.Pool{Store: e.st, Kinds: reg, Workers: 1, Logger: e.log, UntilIdle: true}).Run(ctx)
	}()
	e.waitLocks(1, split)
	saved := make(chan error, 1)
	// A second connection of the test's own runs the save.
	go func() { saved <- e.saveRedo("bob", "m1") }()
	e.waitLocks(2, split, saved)
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-split; err != nil {
		t.Fatal(err)
	}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	bob := e.storeOf("bob")
	if got := e.strings(`SELECT l.store_id || '' FROM message_locations l JOIN folders f ON f.id = l.folder_id
		WHERE f.account_id = $1 AND l.message_sha256 = $2 ORDER BY l.id`, e.acc["bob"].ID, m1); !slices.Equal(got, []string{fmt.Sprint(bob), fmt.Sprint(bob)}) {
		t.Fatalf("bob's locations of m1: %v", got)
	}
	if got := e.sharing(); len(got) != 0 {
		t.Fatalf("still shared: %v", got)
	}
	if m := e.holdingsMismatch(); len(m) != 0 {
		t.Fatalf("holdings: %v", m)
	}
}

// TestChoiceOffSplits: "off" for a waiting group switches every account
// on the group store to a store of its own (the group job), retires the
// group store and splits what the accounts shared: m1 (alice's and ben's)
// stays on the retired store for alice, its keeper, and ben gets a copy;
// m2, only alice's, is untouched. Every view is the same, nothing is
// shared, verify is clean, both switches end with their audit entries,
// and no account is left on the retired store. Counter-proof: leave out
// RetireGroupStore's split job, and m1 stays shared ("still shared").
func TestChoiceOffSplits(t *testing.T) {
	e, _ := waitingTwo(t)
	g := e.storeOf("alice")
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	before := e.view()
	m2 := e.strings(`SELECT format('%s %s %s', store_id, seq, stored_path) FROM messages WHERE sha256 = $1`, e.shas["m2"])
	e.exec(`UPDATE jobs SET state = 'done', finished_at = now() WHERE kind = 'store_split'`)
	if err := e.st.ChooseGroupDeduplicate(store.WithAudit(e.ctx, store.TargetedEntry(store.ActorCLI, "group.deduplicate")), def.ID, false); err != nil {
		t.Fatal(err)
	}
	e.runJobs()
	if s := e.jobState(store.JobStoreSeparate, store.SeparateGroupJob(def.ID).Key); s != "done" {
		t.Fatalf("group job: %s\n%s", s, e.logs.String())
	}
	if _, retired, err := e.st.GroupStore(e.ctx, def.ID); err != nil || !retired {
		t.Fatalf("group store retired: %v %v", retired, err)
	}
	alice, ben := e.storeOf("alice"), e.storeOf("ben")
	if alice == g || ben == g || alice == ben {
		t.Fatalf("stores: alice %d ben %d group %d", alice, ben, g)
	}
	if got := e.view(); !slices.Equal(got, before) {
		t.Fatalf("views changed:\nbefore %q\nafter  %q", before, got)
	}
	if got := e.sharing(); len(got) != 0 {
		t.Fatalf("still shared: %v", got)
	}
	if got := e.strings(`SELECT format('%s %s %s', store_id, seq, stored_path) FROM messages WHERE sha256 = $1`, e.shas["m2"]); !slices.Equal(got, m2) {
		t.Fatalf("m2 changed: %v, was %v", got, m2)
	}
	if got := e.strings(`SELECT store_id || '' FROM messages WHERE sha256 = $1 ORDER BY seq`, e.shas["m1"]); !slices.Equal(got, []string{fmt.Sprint(g), fmt.Sprint(ben)}) {
		t.Fatalf("m1 rows: %v", got)
	}
	res, err := Verify(e.ctx, e.st, e.blobs, VerifyOptions{LockTimeout: time.Second})
	if err != nil || res.Problems() != 0 {
		t.Fatalf("verify: %+v %v", res, err)
	}
	phases := e.strings(`SELECT details->>'phase' FROM audit_log WHERE action = 'account.storage_separate' ORDER BY id`)
	if !slices.Equal(phases, []string{"start", "start", "end", "end"}) {
		t.Fatalf("audit: %v", phases)
	}
	if seps, err := e.st.OpenSeparations(e.ctx); err != nil || len(seps) != 0 {
		t.Fatalf("open separations: %v %v", seps, err)
	}
}

// guideEstimate is the estimate query of the operations guide (the SQL
// block after "<!-- split-estimate -->").
func guideEstimate(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "guide", "operations.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "<!-- split-estimate -->\n```sql\n")
	q, _, ok2 := strings.Cut(rest, "```")
	if !ok || !ok2 {
		t.Fatal("no estimate query in the operations guide")
	}
	return q
}

// TestSplitEstimateQuery: the operations guide's estimate query, run on
// legacyThree before the split, gives the messages several groups hold
// (m1 and m2, held by Default and B: 2 messages, 2 copies); with
// count(DISTINCT a.id), as the guide says for "off" everywhere (here
// every account has its own store), it gives what the split then copies:
// 2 messages, 3 copies, their bytes. Counter-proof: count a copy per
// store instead of per further store (sum(stores) instead of
// sum(stores - 1) in the guide), and the copies are 5 ("guide's query").
func TestSplitEstimateQuery(t *testing.T) {
	e := legacyThree(t)
	q := guideEstimate(t)
	const groups = "count(DISTINCT coalesce(u.group_id, -a.id))"
	if !strings.Contains(q, groups) {
		t.Fatalf("query without %s:\n%s", groups, q)
	}
	run := func(q string) (messages, copies int64, files string) {
		t.Helper()
		var database string
		if err := e.c.QueryRow(e.ctx, q).Scan(&messages, &copies, &files, &database); err != nil || database == "" {
			t.Fatalf("%v %q", err, database)
		}
		return messages, copies, files
	}
	if m, c, _ := run(q); m != 2 || c != 2 {
		t.Fatalf("guide's query: %d messages, %d copies; want 2, 2", m, c)
	}
	m, c, files := run(strings.Replace(q, groups, "count(DISTINCT a.id)", 1))
	e.runJobs()
	sp, err := e.st.SplitStatus(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var want string
	if err := e.c.QueryRow(e.ctx, `SELECT pg_size_pretty($1::bigint)`, sp.BytesWritten).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if m != 2 || c != 3 || c != sp.Copies || files != want {
		t.Fatalf("guide's query for off: %d messages, %d copies, %s; the split: %d copies, %s", m, c, files, sp.Copies, want)
	}
}

// runJobsAsync runs the split's job kinds until idle in the background.
func (e *splitEnv) runJobsAsync() <-chan error {
	done := make(chan error, 1)
	go func() {
		reg := &jobs.Registry{}
		if err := e.sp.Register(reg); err != nil {
			done <- err
			return
		}
		ctx, cancel := context.WithTimeout(e.ctx, testwait.Limit(e.t))
		defer cancel()
		done <- (&jobs.Pool{Store: e.st, Kinds: reg, Workers: 1, Logger: e.log, UntilIdle: true}).Run(ctx)
	}()
	return done
}

// TestSeparationDefersAndRaces (#43, Done-when: deferral, saves racing a
// move, no deletion by a separation): alice's account leaves the group
// store while m2 (only alice's) is a pending candidate of an open
// deletion run: the separation defers it, moves nothing and writes no
// file for it, and its second wait takes two attempts, so the pause
// grows. After the run
// ends, the separation takes m2's row FOR UPDATE and waits for its
// locations (which the test holds); meanwhile alice receives m2 again
// (through her holding of G's row) and ben, on the group store, receives
// m2 too: both saves wait for the row. When all go on, the row moves to
// alice's store with its seq, alice's save is redone into her store and
// ben's into a new row of the group store. No location is lost, nothing
// is shared, the holdings match, and no tombstone, deletion record or
// deletion mark is written. Counter-proofs: drop the deletion-run branch
// of SplitRowDeferred, and m2 moves during the open run ("deferred");
// take the row FOR SHARE in LockSplitRow, and the saves do not wait
// ("finished before"); drop the RowDeferred check in settle, and m2's
// copy is written and queued for removal ("deferred: 1 copies"); let
// every wait take one attempt (waitOver: attempt > 1), and the second
// wait ends at once ("second wait").
func TestSeparationDefersAndRaces(t *testing.T) {
	e, _ := waitingTwo(t)
	g := e.storeOf("alice")
	m2 := e.shas["m2"]
	m2seq := e.int(`SELECT seq FROM messages WHERE store_id = $1 AND sha256 = $2`, g, m2)
	records := func() int64 {
		return e.int(`SELECT (SELECT count(*) FROM message_deletions) + (SELECT count(*) FROM deleted_messages) + (SELECT count(*) FROM deletion_marks)`)
	}
	recordsBefore := records()
	run := e.int(`INSERT INTO deletion_runs DEFAULT VALUES RETURNING id`)
	e.exec(`INSERT INTO deletion_candidates (run_id, message_sha256, store_id, size, retain_until) VALUES ($1, $2, $3, 1, now())`, run, m2, g)
	ctx := store.WithAudit(e.ctx, store.TargetedEntry(store.ActorCLI, "account.storage_separate"))
	sw, err := e.st.SwitchStore(ctx, e.acc["alice"].ID, store.SwitchSeparate)
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("a%d", e.acc["alice"].ID)
	e.runJobs()
	e.due() // the walk that ended with a deferred row looks again after a pause
	e.runJobs()
	if s := e.jobState(store.JobStoreSeparate, key); s != "queued deferred" {
		t.Fatalf("deferred: separation %s", s)
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE store_id = $1 AND sha256 = $2`, g, m2); n != 1 {
		t.Fatalf("deferred: m2 rows on the group store: %d", n)
	}

	if n := e.int(`SELECT count(*) FROM blob_removals WHERE sha256 = $1`, m2); n != 0 {
		t.Fatalf("deferred: %d copies of m2 written and queued for removal", n)
	}

	e.exec(`UPDATE deletion_runs SET state = 'cancelled', finished_at = now() WHERE id = $1`, run)
	// The second wait of the walk takes two attempts (a longer pause).
	e.due()
	e.runJobs()
	if s, n := e.jobState(store.JobStoreSeparate, key), e.int(`SELECT attempts FROM jobs WHERE key = $1`, key); s != "queued deferred" || n != 2 {
		t.Fatalf("second wait: separation %s after %d attempts", s, n)
	}
	e.due()
	tx, err := e.c.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(e.ctx) }()
	if _, err := tx.Exec(e.ctx, `SELECT 1 FROM message_locations WHERE store_id = $1 AND message_sha256 = $2 FOR UPDATE`, g, m2); err != nil {
		t.Fatal(err)
	}
	sep := e.runJobsAsync()
	e.waitLocks(1, sep)
	savedA, savedB := make(chan error, 1), make(chan error, 1)
	go func() { savedA <- e.saveRedo("alice", "m2") }()
	go func() { savedB <- e.saveRedo("ben", "m2") }()
	e.waitLocks(3, sep, savedA, savedB)
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []<-chan error{sep, savedA, savedB} {
		if err := <-ch; err != nil {
			t.Fatal(err)
		}
	}
	if s := e.jobState(store.JobStoreSeparate, key); s != "done" {
		t.Fatalf("separation: %s\n%s", s, e.logs.String())
	}
	locs := func(account string) []string {
		return e.strings(`SELECT l.store_id || '' FROM message_locations l JOIN folders f ON f.id = l.folder_id
			WHERE f.account_id = $1 AND l.message_sha256 = $2 ORDER BY l.id`, e.acc[account].ID, m2)
	}
	a := fmt.Sprint(sw.To)
	if got := locs("alice"); !slices.Equal(got, []string{a, a}) {
		t.Fatalf("alice's locations of m2: %v, want two on %s", got, a)
	}
	if got := locs("ben"); !slices.Equal(got, []string{fmt.Sprint(g)}) {
		t.Fatalf("ben's locations of m2: %v, want one on %d", got, g)
	}
	if got := e.int(`SELECT seq FROM messages WHERE store_id = $1 AND sha256 = $2`, sw.To, m2); got != m2seq {
		t.Fatalf("moved m2 seq %d, want %d", got, m2seq)
	}
	if got := e.int(`SELECT seq FROM messages WHERE store_id = $1 AND sha256 = $2`, g, m2); got == m2seq {
		t.Fatal("ben's m2 row has the moved row's seq")
	}
	if n := records(); n != recordsBefore {
		t.Fatalf("deletion records: %d, before %d", n, recordsBefore)
	}
	if got := e.sharing(); len(got) != 0 {
		t.Fatalf("still shared: %v", got)
	}
	if m := e.holdingsMismatch(); len(m) != 0 {
		t.Fatalf("holdings: %v", m)
	}
}

// TestSeparationCrashAndBackup (#43, Done-when: a crash between file and
// commit, a backup taken during a separation): alice's separation crashes
// on m2 after writing m2's file into her store and before the row's
// transaction: the file is there, the row is still the group store's.
// A backup then reads every row's path in a repeatable-read snapshot (as
// pg_dump does) while the rerun moves m2 and the file sweep runs: every
// path the snapshot names is still on disk, since the group store's old
// file is removed only after the grace period. The end state is that of
// an uninterrupted separation: m2 in alice's store with its seq, every
// view the same, nothing shared, verify clean. Counter-proof: a grace
// period of 0 (the old file removed at the first sweep after the
// commit), and the snapshot's path of m2 is gone ("backup").
func TestSeparationCrashAndBackup(t *testing.T) {
	e, _ := waitingTwo(t)
	g := e.storeOf("alice")
	m2 := e.shas["m2"]
	m2seq := e.int(`SELECT seq FROM messages WHERE store_id = $1 AND sha256 = $2`, g, m2)
	before := e.view()
	crashed := false
	e.sp.beforeSettle = func(k store.MessageKey) {
		if k.SHA256 == m2 && !crashed {
			crashed = true
			panic("crash between the file and the row's transaction")
		}
	}
	ctx := store.WithAudit(e.ctx, store.TargetedEntry(store.ActorCLI, "account.storage_separate"))
	sw, err := e.st.SwitchStore(ctx, e.acc["alice"].ID, store.SwitchSeparate)
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("a%d", e.acc["alice"].ID)
	e.runJobs()
	if s := e.jobState(store.JobStoreSeparate, key); s != "queued panic" {
		t.Fatalf("after the crash: %s", s)
	}
	if !e.blobs.ExistsIn(sw.To, m2) {
		t.Fatal("the crashed row's file is missing")
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE store_id = $1 AND sha256 = $2`, g, m2); n != 1 {
		t.Fatalf("m2 on the group store after the crash: %d", n)
	}

	// The backup's snapshot, on its own connection.
	dump, err := pgx.Connect(e.ctx, e.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dump.Close(e.ctx) }()
	snap, err := dump.BeginTx(e.ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = snap.Rollback(e.ctx) }()
	rows, err := snap.Query(e.ctx, `SELECT stored_path FROM messages ORDER BY stored_path`)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	e.due()
	e.runJobs()
	if _, err := SweepBlobs(e.ctx, e.st, e.blobs, SweepOptions{LockTimeout: time.Second, Logger: e.log}); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if _, err := os.Stat(filepath.Join(e.blobs.Root(), p)); err != nil {
			t.Fatalf("backup: %s from the snapshot: %v", p, err)
		}
	}
	if s := e.jobState(store.JobStoreSeparate, key); s != "done" {
		t.Fatalf("separation: %s\n%s", s, e.logs.String())
	}
	if got := e.int(`SELECT seq FROM messages WHERE store_id = $1 AND sha256 = $2`, sw.To, m2); got != m2seq {
		t.Fatalf("moved m2 seq %d, want %d", got, m2seq)
	}
	if got := e.view(); !slices.Equal(got, before) {
		t.Fatalf("views changed:\nbefore %q\nafter  %q", before, got)
	}
	if got := e.sharing(); len(got) != 0 {
		t.Fatalf("still shared: %v", got)
	}
	res, err := Verify(e.ctx, e.st, e.blobs, VerifyOptions{LockTimeout: time.Second})
	if err != nil || res.Problems() != 0 {
		t.Fatalf("verify: %+v %v", res, err)
	}
}

// TestSplitEnvNextUIDConcurrent: two goroutines take UIDs of different
// accounts from one splitEnv at once, as the goroutines of
// TestSeparationDefersAndRaces do through saveRedo. The UID map is one Go
// map, so unguarded access to it is a data race even for different keys
// (pklnx/archivum#120). Each goroutine's UIDs run 1..n without gaps.
// Needs no database. Counter-proof: delete the Lock and Unlock in nextUID;
// under -race every run reports the race (a run without -race usually dies
// with "concurrent map writes").
func TestSplitEnvNextUIDConcurrent(t *testing.T) {
	const n = 500
	e := &splitEnv{uid: map[string]uint32{}}
	start := make(chan struct{})
	var wg sync.WaitGroup
	got := map[string][]uint32{}
	var ready []chan struct{}
	var mu sync.Mutex
	for _, account := range []string{"alice", "ben"} {
		r := make(chan struct{})
		ready = append(ready, r)
		wg.Add(1)
		go func() {
			defer wg.Done()
			uids := make([]uint32, 0, n)
			close(r)
			<-start
			for range n {
				uids = append(uids, e.nextUID(account))
			}
			mu.Lock()
			got[account] = uids
			mu.Unlock()
		}()
	}
	for _, r := range ready {
		<-r
	}
	close(start)
	wg.Wait()
	for _, account := range []string{"alice", "ben"} {
		if e.uid[account] != n {
			t.Errorf("%s: uid %d, want %d", account, e.uid[account], n)
		}
		for i, u := range got[account] {
			if u != uint32(i+1) {
				t.Fatalf("%s: UID %d at position %d, want %d", account, u, i, i+1)
			}
		}
	}
}

// TestSplitCopiesOCRVersion (pklnx/archivum#23): a copy the split makes
// keeps the OCR state of each attachment text: text OCR wrote stays
// marked, and a scan still waiting for OCR waits in the copy too.
// Counter-proof: drop ocr_version from CopyAttachmentTexts (queries/split.sql,
// then make generate): the copies get 0 for the recognised text and the
// test fails.
func TestSplitCopiesOCRVersion(t *testing.T) {
	e := legacyThree(t)
	e.exec(`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text, ocr_version)
		VALUES (0, $1, 1, 'scan.pdf', 'ok', 'Erkannt', 1), (0, $1, 2, 'neu.pdf', 'no_text', NULL, 0)`, e.shas["m1"])
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "done" {
		t.Fatalf("split job: %s", s)
	}
	got := e.strings(`SELECT format('%s %s %s %s', store_id, part_index, status, ocr_version) FROM attachment_texts
		WHERE message_sha256 = $1 ORDER BY store_id, part_index`, e.shas["m1"])
	bob, carol := e.storeOf("bob"), e.storeOf("carol")
	want := []string{"0 1 ok 1", "0 2 no_text 0"}
	for _, s := range []int64{bob, carol} {
		want = append(want, fmt.Sprintf("%d 1 ok 1", s), fmt.Sprintf("%d 2 no_text 0", s))
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("attachment texts %q, want %q", got, want)
	}
}

// TestSplitPassesQueuedOCRJob (pklnx/archivum#163): a queued
// attachment_ocr job does not hold a row back (such jobs can wait for
// days behind the OCR backlog, or for good with OCR off, as here: no pool
// runs them). The split copies m1 while its OCR job is queued; each copy
// that inherits a waiting scan gets an OCR job of its own (backfill
// priority), and the original keeps its job. A running OCR job still
// defers the row. Counter-proofs: drop the attachment_ocr exception from
// SplitRowDeferred: the split stays "queued deferred" ("queued OCR
// job"); drop queueMovedOCR from copyDependants: the copies have no job
// ("OCR jobs").
func TestSplitPassesQueuedOCRJob(t *testing.T) {
	e := legacyThree(t)
	m1 := store.MessageKey{Store: 0, SHA256: e.shas["m1"]}
	e.exec(`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, ocr_version)
		VALUES (0, $1, 1, 'scan.pdf', 'no_text', 0)`, m1.SHA256)
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{{Kind: store.JobAttachmentOCR, Key: store.MessageJobKey(m1),
		MessageSHA256: m1.SHA256, StoreID: 0, Priority: store.PriorityOCRNew, MaxAttempts: store.AttachmentOCRMaxAttempts}}, false); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE jobs SET state = 'running', lease_token = '\x01', lease_until = now() + interval '1 hour', attempts = 1
		WHERE kind = $1`, store.JobAttachmentOCR)
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "queued deferred" {
		t.Fatalf("running OCR job: split %s", s)
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE sha256 = $1`, m1.SHA256); n != 1 {
		t.Fatalf("running OCR job: m1 rows %d", n)
	}
	e.exec(`UPDATE jobs SET state = 'queued', lease_token = NULL, lease_until = NULL, attempts = 0 WHERE kind = $1`, store.JobAttachmentOCR)
	e.due()
	e.runJobs()
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "done" {
		t.Fatalf("queued OCR job: split %s\n%s", s, e.logs.String())
	}
	bob, carol := e.storeOf("bob"), e.storeOf("carol")
	got := e.strings(`SELECT format('%s %s %s %s', store_id, key = message_job_key(store_id, message_sha256), state, priority)
		FROM jobs WHERE kind = $1 ORDER BY store_id`, store.JobAttachmentOCR)
	want := []string{fmt.Sprintf("0 t queued %d", store.PriorityOCRNew)}
	for _, s := range []int64{bob, carol} {
		want = append(want, fmt.Sprintf("%d t queued %d", s, store.PriorityBackfill))
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("OCR jobs %q, want %q", got, want)
	}
	// m2 has no waiting scan: its copy gets no OCR job.
	if n := e.int(`SELECT count(*) FROM jobs WHERE kind = $1 AND message_sha256 = $2`, store.JobAttachmentOCR, e.shas["m2"]); n != 0 {
		t.Errorf("OCR jobs of m2: %d", n)
	}
}

// TestSplitPassesReapedOCRJob (pklnx/archivum#193): m1's OCR job was left
// running by an OCR pool whose process died, and OCR is now off: no OCR
// pool runs. The split's pool reaps the OCR kinds (ReapOnly, as the main
// pool of a process with OCR off does), so the expired lease goes back to
// the queue (the attempt counts) and the split copies m1 instead of
// deferring it for good. The original keeps its job; each copy gets its
// own. Counter-proof: run the split pool without ReapOnly (plain
// runJobs): the split stays "queued deferred".
func TestSplitPassesReapedOCRJob(t *testing.T) {
	e := legacyThree(t)
	m1 := store.MessageKey{Store: 0, SHA256: e.shas["m1"]}
	e.exec(`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, ocr_version)
		VALUES (0, $1, 1, 'scan.pdf', 'no_text', 0)`, m1.SHA256)
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{{Kind: store.JobAttachmentOCR, Key: store.MessageJobKey(m1),
		MessageSHA256: m1.SHA256, StoreID: 0, Priority: store.PriorityOCRNew, MaxAttempts: store.AttachmentOCRMaxAttempts}}, false); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE jobs SET state = 'running', lease_token = '\x01', lease_until = now() - interval '1 second', attempts = 1
		WHERE kind = $1`, store.JobAttachmentOCR)
	reap := &jobs.Registry{}
	for _, k := range (&AttachmentIndexer{Store: e.st}).OCRKinds() {
		if err := reap.Register(k); err != nil {
			t.Fatal(err)
		}
	}
	e.runJobsReaping(reap)
	if s := e.jobState(store.JobStoreSplit, store.StoreSplitKey); s != "done" {
		t.Fatalf("expired OCR lease: split %s\n%s", s, e.logs.String())
	}
	bob, carol := e.storeOf("bob"), e.storeOf("carol")
	got := e.strings(`SELECT format('%s %s %s %s %s %s', store_id, key = message_job_key(store_id, message_sha256), state, attempts,
		priority, coalesce(last_error, '-'))
		FROM jobs WHERE kind = $1 ORDER BY store_id`, store.JobAttachmentOCR)
	want := []string{fmt.Sprintf("0 t queued 1 %d %s", store.PriorityOCRNew, jobs.CodeLeaseExpired)}
	for _, s := range []int64{bob, carol} {
		want = append(want, fmt.Sprintf("%d t queued 0 %d -", s, store.PriorityBackfill))
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("OCR jobs %q, want %q", got, want)
	}
	if n := e.int(`SELECT count(*) FROM jobs WHERE kind = $1 AND message_sha256 = $2`, store.JobAttachmentOCR, e.shas["m2"]); n != 0 {
		t.Errorf("OCR jobs of m2: %d", n)
	}
}

// TestSeparationMovesQueuedOCRJob (pklnx/archivum#163): alice's account
// leaves the group store while m2 (only alice's) has a queued OCR job: the
// separation is not deferred, the row moves and its job follows it,
// re-keyed, still queued, with its priority; no second job. While the
// row's transaction runs (here it waits for m2's locations, which the
// test holds), a pool's claim passes over the job, so that no handler
// gets it under the key of the row that moves. Counter-proofs: drop the
// attachment_ocr exception from SplitRowDeferred: the separation stays
// "queued deferred"; drop LockQueuedOCRJobs from SettleRow: the claim
// takes the job ("claim during the move").
func TestSeparationMovesQueuedOCRJob(t *testing.T) {
	e, _ := waitingTwo(t)
	g := e.storeOf("alice")
	m2 := store.MessageKey{Store: g, SHA256: e.shas["m2"]}
	e.exec(`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, ocr_version)
		VALUES ($1, $2, 1, 'scan.pdf', 'no_text', 0)`, g, m2.SHA256)
	if _, err := e.st.EnqueueJobs(e.ctx, []store.NewJob{{Kind: store.JobAttachmentOCR, Key: store.MessageJobKey(m2),
		MessageSHA256: m2.SHA256, StoreID: g, Priority: store.PriorityOCRNew, MaxAttempts: store.AttachmentOCRMaxAttempts}}, false); err != nil {
		t.Fatal(err)
	}
	ctx := store.WithAudit(e.ctx, store.TargetedEntry(store.ActorCLI, "account.storage_separate"))
	sw, err := e.st.SwitchStore(ctx, e.acc["alice"].ID, store.SwitchSeparate)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := e.c.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(e.ctx) }()
	if _, err := tx.Exec(e.ctx, `SELECT 1 FROM message_locations WHERE store_id = $1 AND message_sha256 = $2 FOR UPDATE`, g, m2.SHA256); err != nil {
		t.Fatal(err)
	}
	sep := e.runJobsAsync()
	e.waitLocks(1, sep)
	claimed, err := e.st.ClaimJobs(e.ctx, []string{store.JobAttachmentOCR}, []byte{1}, time.Minute, 1)
	if err != nil || len(claimed) != 0 {
		t.Fatalf("claim during the move: %+v %v", claimed, err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-sep; err != nil {
		t.Fatal(err)
	}
	if s := e.jobState(store.JobStoreSeparate, store.SeparateAccountJob(e.acc["alice"].ID, sw.To).Key); s != "done" {
		t.Fatalf("separation job: %s\n%s", s, e.logs.String())
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE store_id = $1 AND sha256 = $2`, sw.To, m2.SHA256); n != 1 {
		t.Fatalf("m2 not moved: %d rows in store %d", n, sw.To)
	}
	got := e.strings(`SELECT format('%s %s %s %s', store_id, key, state, priority) FROM jobs WHERE kind = $1`, store.JobAttachmentOCR)
	want := []string{fmt.Sprintf("%d %s queued %d", sw.To, store.MessageJobKey(store.MessageKey{Store: sw.To, SHA256: m2.SHA256}), store.PriorityOCRNew)}
	if !slices.Equal(got, want) {
		t.Errorf("OCR jobs %q, want %q", got, want)
	}
}

// TestSeparationMoveQueuesOCR (pklnx/archivum#163): m2 (only alice's)
// has a scan that waits for OCR but no OCR job (its job was lost, or the
// backfill has not reached it): when the separation moves the row, the
// moved row gets its OCR job (backfill priority, under its new key).
// Counter-proof: drop queueMovedOCR from moveRow: no job ("OCR jobs").
func TestSeparationMoveQueuesOCR(t *testing.T) {
	e, _ := waitingTwo(t)
	g := e.storeOf("alice")
	m2 := e.shas["m2"]
	e.exec(`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, ocr_version)
		VALUES ($1, $2, 1, 'scan.pdf', 'no_text', 0)`, g, m2)
	ctx := store.WithAudit(e.ctx, store.TargetedEntry(store.ActorCLI, "account.storage_separate"))
	sw, err := e.st.SwitchStore(ctx, e.acc["alice"].ID, store.SwitchSeparate)
	if err != nil {
		t.Fatal(err)
	}
	e.runJobs()
	if s := e.jobState(store.JobStoreSeparate, store.SeparateAccountJob(e.acc["alice"].ID, sw.To).Key); s != "done" {
		t.Fatalf("separation job: %s\n%s", s, e.logs.String())
	}
	if n := e.int(`SELECT count(*) FROM messages WHERE store_id = $1 AND sha256 = $2`, sw.To, m2); n != 1 {
		t.Fatalf("m2 not moved: %d rows in store %d", n, sw.To)
	}
	got := e.strings(`SELECT format('%s %s %s %s', store_id, key, state, priority) FROM jobs WHERE kind = $1`, store.JobAttachmentOCR)
	want := []string{fmt.Sprintf("%d %s queued %d", sw.To, store.MessageJobKey(store.MessageKey{Store: sw.To, SHA256: m2}), store.PriorityBackfill)}
	if !slices.Equal(got, want) {
		t.Errorf("OCR jobs %q, want %q", got, want)
	}
}
