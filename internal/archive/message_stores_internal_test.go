package archive

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/archive/gobdtest"
	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/gobd"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// Message stores (#35, part 1): deletion, the file sweep, verify and
// reindex with a second copy of a message in another store. The tests
// start from an archive as an upgrade from 1.8.0 leaves it, every row and
// file in store 0 (storetest.UpgradedBlobs); storetest.SplitToStore makes
// the second copy, as the split of part 3 will.

// copyToBob archives the message sha in bob's account "home" too, which
// has no retention rule, and gives bob's location a copy in the account's
// store with its file. It returns the store.
func (s *retentionSetup) copyToBob(t *testing.T, sha string) int64 {
	t.Helper()
	acc := s.addBob(t, sha)
	id := storetest.SplitToStore(t, s.url, acc.ID, sha)
	storetest.CopyBlobs(t, s.blobs, id, sha)
	return id
}

// addBob archives the message sha in bob's account "home" too, which has
// no retention rule, and puts the archive into the state after the
// upgrade: every row and file in store 0, which the accounts' stores hold.
func (s *retentionSetup) addBob(t *testing.T, sha string) *store.Account {
	t.Helper()
	ctx := context.Background()
	bob, err := s.st.CreateUser(ctx, "bob", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Name: "home", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}, OwnerID: &bob.ID}
	if err := s.st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	f, err := s.st.GetOrCreateFolder(ctx, acc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.st.GetMessage(ctx, storetest.KeyOf(t, s.st, sha))
	if err != nil {
		t.Fatal(err)
	}
	sent := time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)
	meta := store.MessageMeta{SHA256: sha, Size: m.Size, StoredPath: m.StoredPath, SentAt: &sent}
	if _, err := s.st.SaveBatch(ctx, f.ID, 1, []store.MessageMeta{meta}, []store.Location{{FolderID: f.ID, UID: 1, InternalDate: sent}}); err != nil {
		t.Fatal(err)
	}
	storetest.UpgradedBlobs(t, s.url, s.blobs)
	return acc
}

func (s *retentionSetup) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, s.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	if _, err := c.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

// TestDeleteOneStoresCopy: retention deletes the copy of a message in
// alice's store, whose locations expired, row and file, and leaves the
// copy in store 0, which bob's account (no rule) holds, with its row and
// file; the other message, only alice's, goes from store 0. Counter-
// proofs: remove the file in store 0 in the sweep (blobs.RemoveIn(0, ...)
// in SweepBlobs), and bob's file is gone; drop the store from the key of
// DeleteMessagesOf (deletion.sql), and the run fails on bob's row, which
// has no tombstone.
func TestDeleteOneStoresCopy(t *testing.T) {
	ctx := context.Background()
	s := newRetentionSetup(t, 2)
	shared := s.shas[0]
	s.addBob(t, shared)
	alices := storetest.SplitToStore(t, s.url, s.acc.ID, shared)
	storetest.CopyBlobs(t, s.blobs, alices, shared)

	run, err := ExecuteDeletionRun(ctx, s.st, s.confirmedRun(t), DeletionOptions{})
	if err != nil || run.Deleted != 2 || run.Kept != 0 {
		t.Fatalf("run %+v %v", run, err)
	}
	if n, err := SweepBlobs(ctx, s.st, s.blobs, SweepOptions{}); err != nil || n != 2 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	if s.blobs.ExistsIn(alices, shared) || s.blobs.Exists(s.shas[1]) {
		t.Error("a file of a deleted copy is left")
	}
	if !s.blobs.Exists(shared) {
		t.Error("the file of bob's copy is gone")
	}
	if _, err := s.st.GetMessage(ctx, store.LegacyKey(shared)); err != nil {
		t.Errorf("bob's copy: %v", err)
	}
	if _, err := s.st.GetMessage(ctx, storetest.Key(alices, shared)); err == nil {
		t.Error("alice's copy is left")
	}
	// Nothing is missing, nothing an orphan.
	res, err := Verify(ctx, s.st, s.blobs, VerifyOptions{LockTimeout: time.Second})
	if err != nil || res.Problems() != 0 || res.Checked != 1 {
		t.Errorf("verify: %+v %v", res, err)
	}
}

// TestVerifyCopies: verify walks every copy, with a page of 1, and checks
// each against its own store's tree: a copy's row with store 0's path is a
// bad path of that copy; a file in a store that has no row of the hash is
// an orphan of that store, which --fix-orphans moves aside, leaving the
// other stores' files of the hash. Counter-proof: check every row against
// store 0's paths in checkRow (RelPath and EncPath for RelPathIn and
// EncPathIn), and the good copy in store s is a bad path; or key the
// orphan check by hash alone (entryKey with store 0), and store 7's file
// is no orphan.
func TestVerifyCopies(t *testing.T) {
	ctx := context.Background()
	defer func(n int32) { verifyPage = n }(verifyPage)
	verifyPage = 1
	s := newRetentionSetup(t, 2)
	shared := s.shas[0]
	bobs := s.copyToBob(t, shared)

	var found []Finding
	opts := VerifyOptions{LockTimeout: time.Second, OnFinding: func(f Finding) { found = append(found, f) }}
	res, err := Verify(ctx, s.st, s.blobs, opts)
	if err != nil || res.Problems() != 0 || res.Checked != 3 {
		t.Fatalf("verify: %+v %+v %v", res, found, err)
	}

	// Bob's row names store 0's file.
	s.exec(t, `UPDATE messages SET stored_path = $1 WHERE sha256 = $2 AND store_id = $3`, blobstore.RelPath(shared), shared, bobs)
	// Store 7 has the file but no row.
	storetest.CopyBlobs(t, s.blobs, 7, shared)
	found = nil
	res, err = Verify(ctx, s.st, s.blobs, opts)
	if err != nil || res.Checked != 3 || len(found) != 2 {
		t.Fatalf("verify: %+v %+v %v", res, found, err)
	}
	slices.SortFunc(found, func(a, b Finding) int { return int(a.Store - b.Store) })
	if f := found[0]; f.Kind != FindingBadPath || f.Store != bobs || f.SHA256 != shared {
		t.Errorf("bad path %+v", f)
	}
	if f := found[1]; f.Kind != FindingOrphan || f.Store != 7 || f.Path != blobstore.RelPathIn(7, shared) {
		t.Errorf("orphan %+v", f)
	}

	opts.FixOrphans = true
	res, err = Verify(ctx, s.st, s.blobs, opts)
	if err != nil || res.Moved != 1 {
		t.Fatalf("fix: %+v %v", res, err)
	}
	if s.blobs.ExistsIn(7, shared) || !s.blobs.ExistsIn(0, shared) || !s.blobs.ExistsIn(bobs, shared) {
		t.Errorf("after the fix: store 7 %v, store 0 %v, store %d %v",
			s.blobs.ExistsIn(7, shared), s.blobs.ExistsIn(0, shared), bobs, s.blobs.ExistsIn(bobs, shared))
	}
	if _, err := os.Stat(filepath.Join(s.blobs.Root(), filepath.FromSlash(res.MovedTo), filepath.FromSlash(blobstore.RelPathIn(7, shared)))); err != nil {
		t.Errorf("moved file: %v", err)
	}
}

// TestReindexCopies: reindex, with a batch of 1, indexes every copy from
// its own store's file. Bob's copy has a file of its own content (the hash
// names it either way) to tell them apart. Counter-proof: compare the
// cursor of ListUnindexed by the hash alone (messages.sql, "sha256 >
// @after"), and bob's copy stays unindexed; or extract from store 0 in
// Reindex (extract(blobs, store.LegacyKey(m.SHA256))), and bob's copy gets
// store 0's text.
func TestReindexCopies(t *testing.T) {
	ctx := context.Background()
	defer func(n int) { reindexBatch = n }(reindexBatch)
	reindexBatch = 1
	s := newRetentionSetup(t, 1)
	sha := s.shas[0]
	bobs := s.copyToBob(t, sha)
	if err := os.WriteFile(filepath.Join(s.blobs.Root(), filepath.FromSlash(blobstore.RelPathIn(bobs, sha))),
		[]byte("Subject: copy\r\n\r\nKopie im Laden\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.exec(t, `UPDATE messages SET index_version = 0, body_text = NULL`)
	n, err := Reindex(ctx, s.st, s.blobs, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil || n != 2 {
		t.Fatalf("reindex: %d %v", n, err)
	}
	c, err := pgx.Connect(ctx, s.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	rows, err := c.Query(ctx, `SELECT store_id, index_version, coalesce(body_text, '') FROM messages WHERE sha256 = $1 ORDER BY store_id`, sha)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		store   int64
		version int
		body    string
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.store, &x.version, &x.body)
		x.body = strings.TrimSpace(x.body)
		return x, err
	})
	if err != nil || len(got) != 2 || got[0].version != store.IndexVersion || got[1].version != store.IndexVersion ||
		got[0].body != "hi" || got[1].store != bobs || got[1].body != "Kopie im Laden" {
		t.Errorf("rows %+v %v", got, err)
	}
}

// TestGoBDWithCopies: a GoBD export is the same after the messages got
// copies in other stores: Kim's (outside Anna's and Ben's selection) and
// Anna's second account's (inside it, beside Anna's copy in store 0); each
// location's message is read from its own copy, and a message is exported
// once. Anna's and Ben's export is the same byte for byte: it takes the
// archive number of the copy with the lowest seq, store 0's. Kim's export
// has the same files and rows, but its messages carry the archive numbers
// (seq) of Kim's copies, new rows: the number of the row a copy was split
// from comes with part 2 (split_from_seq, #35). Store 0's file of Kim's own
// message is gone after the split, so a read from store 0 misses it.
// Counter-proof: open every message in store 0 (GoBDExport's default Open
// as func(_ int64, sha string) { return blobs.OpenMessageIn(0, sha) }), and
// Kim's export lists Kim's message as missing.
func TestGoBDWithCopies(t *testing.T) {
	// Every account with a store of its own, then as after the upgrade.
	f := gobdtest.NewStores(t, false)
	f.Account(t, f.Anna, "home")
	f.Add(t, "anna/home/INBOX", "Rechnung 2024-17", time.Date(2024, 3, 5, 9, 0, 0, 0, time.UTC))
	storetest.UpgradedBlobs(t, f.URL, f.Blobs)
	dir := t.TempDir()
	export := func(name string, us ...*store.User) string {
		t.Helper()
		r := newGoBDRun(f, filepath.Join(dir, name)).users(us...)
		res := r.mustRun(t)
		if !res.Statement.Complete || len(res.Missing) != 0 {
			t.Errorf("%s: complete %v, missing %v", name, res.Statement.Complete, res.Missing)
		}
		return r.opts.Out
	}
	group, kim := export("group-a", f.Anna, f.Ben), export("kim", f.Kim)
	if st := readFile(t, filepath.Join(group, gobd.StatementFile)); !strings.Contains(st, "messages 3\n") || !strings.Contains(st, "locations 5\n") {
		t.Fatalf("fixture:\n%s", st)
	}

	ks := storetest.SplitToStore(t, f.URL, f.KimMail.ID, f.Shared, f.KimMsg)
	storetest.CopyBlobs(t, f.Blobs, ks, f.Shared, f.KimMsg)
	if err := f.Blobs.Remove(f.KimMsg); err != nil {
		t.Fatal(err)
	}
	home := f.Folder(t, "anna/home/INBOX")
	var homeAcc int64
	if err := f.Conn.QueryRow(f.Ctx, `SELECT account_id FROM folders WHERE id = $1`, home).Scan(&homeAcc); err != nil {
		t.Fatal(err)
	}
	as := storetest.SplitToStore(t, f.URL, homeAcc, f.Shared)
	storetest.CopyBlobs(t, f.Blobs, as, f.Shared)

	if diff := treeDiff(t, group, export("group-a-copies", f.Anna, f.Ben)); diff != "" {
		t.Errorf("Anna and Ben: %s", diff)
	}
	kimCopies := export("kim-copies", f.Kim)
	for _, name := range []string{gobd.LocationsFile, "mail/2024/03/" + f.Shared + ".eml", "mail/2025/02/" + f.KimMsg + ".eml"} {
		if readFile(t, filepath.Join(kim, name)) != readFile(t, filepath.Join(kimCopies, name)) {
			t.Errorf("Kim: %s differs", name)
		}
	}
	// The messages without their archive number, the next to last field.
	seq := regexp.MustCompile(`;[0-9]+;$`)
	rows := func(dir string) []string {
		var out []string
		for _, r := range csvRows(t, dir, gobd.MessagesFile) {
			out = append(out, seq.ReplaceAllString(r, ";;"))
		}
		slices.Sort(out)
		return out
	}
	if got, want := rows(kimCopies), rows(kim); !slices.Equal(got, want) || len(got) != 2 {
		t.Errorf("Kim's messages\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestMboxExportWithCopies: the mbox export reads each location's message
// from its own copy: with the message in Anna's account "mail" (store 0)
// and "home" (Anna's store), and store 0's file gone, "mail" skips it and
// "home" exports it. Counter-proof: open the message in store 0 in the
// exporter (e.blobs.OpenMessageIn(0, ...) in exporter.message), and "home"
// skips it too.
func TestMboxExportWithCopies(t *testing.T) {
	s := newRetentionSetup(t, 1)
	sha := s.shas[0]
	ctx := context.Background()
	acc := &store.Account{Name: "home", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}, OwnerID: &s.user.ID}
	if err := s.st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	f, err := s.st.GetOrCreateFolder(ctx, acc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.st.GetMessage(ctx, storetest.KeyOf(t, s.st, sha))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.st.SaveBatch(ctx, f.ID, 1, []store.MessageMeta{{SHA256: sha, Size: m.Size, StoredPath: m.StoredPath}},
		[]store.Location{{FolderID: f.ID, UID: 1}}); err != nil {
		t.Fatal(err)
	}
	storetest.UpgradedBlobs(t, s.url, s.blobs)
	id := storetest.SplitToStore(t, s.url, acc.ID, sha)
	storetest.CopyBlobs(t, s.blobs, id, sha)
	export := func(name string) *ExportResult {
		t.Helper()
		res, err := Export(ctx, s.st, s.blobs, ExportOptions{Format: FormatMbox, Out: filepath.Join(t.TempDir(), name),
			Owner: &s.user.ID, AccountIDs: []int64{s.acc.ID, acc.ID}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := export("both"); res.Messages != 2 || len(res.Skipped) != 0 {
		t.Errorf("with both files: %+v", res)
	}
	if err := s.blobs.Remove(sha); err != nil {
		t.Fatal(err)
	}
	res := export("copy")
	if res.Messages != 1 || len(res.Skipped) != 1 || res.Skipped[0].Account != "work" {
		t.Errorf("with the copy's file only: %+v", res)
	}
}
