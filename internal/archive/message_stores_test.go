package archive_test

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// Message stores (#35, part 1): the archive's walkers and jobs with a
// second copy of a message in another store, made by
// storetest.SplitToStore as the split of part 3 will.

// copyInSecondAccount saves the message sha into a second account of the
// owner, moves everything into store 0 as an upgraded archive holds it,
// and gives the second account's location a copy in the account's store,
// whose file has the content raw (the same hash names it, so readers that
// open the wrong store's file read the other content). It returns the
// store. e's group must not deduplicate: the split needs the account's
// own store.
func (e *reindexEnv) copyInSecondAccount(sha, raw string) int64 {
	e.t.Helper()
	acc := &store.Account{Name: "b", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}, OwnerID: &e.owner}
	if err := e.st.CreateAccount(e.ctx, acc); err != nil {
		e.t.Fatal(err)
	}
	folder, err := e.st.GetOrCreateFolder(e.ctx, acc.ID, "INBOX")
	if err != nil {
		e.t.Fatal(err)
	}
	m, err := e.st.GetMessage(e.ctx, storetest.KeyOf(e.t, e.st, sha))
	if err != nil {
		e.t.Fatal(err)
	}
	meta := store.MessageMeta{SHA256: sha, Size: m.Size, StoredPath: m.StoredPath}
	if _, err := e.st.SaveBatch(e.ctx, folder.ID, 1, []store.MessageMeta{meta}, []store.Location{{FolderID: folder.ID, UIDValidity: 1, UID: 1}}); err != nil {
		e.t.Fatal(err)
	}
	storetest.UpgradedBlobs(e.t, e.dbURL(), e.blobs)
	s := storetest.SplitToStore(e.t, e.dbURL(), acc.ID, sha)
	dst := filepath.Join(e.blobs.Root(), filepath.FromSlash(blobstore.RelPathIn(s, sha)))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte(raw), 0o600); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *reindexEnv) dbURL() string {
	return e.conn.Config().ConnString()
}

// TestTwoCopiesTwoExtractions: the copy of a message in a second store
// gets an extraction job of its own while the first copy's is still
// queued, and the jobs extract each copy from its own store's file into
// its own rows. Counter-proof: open the message in store 0 in
// extractMessage (x.Blobs.OpenMessage(m.SHA256)), and the copy in store s
// gets the text of the original.
func TestTwoCopiesTwoExtractions(t *testing.T) {
	e := newReindexEnvStores(t, false)
	sha := e.store(withPDF("Original", "x"))
	s := e.copyInSecondAccount(sha, withPDF("Kopie", "y"))
	if state, _, _ := e.job(sha); state != store.JobQueued {
		t.Fatalf("the first copy's job is %s", state)
	}
	// The backfill finds the second copy pending and queues it beside the
	// first copy's queued job.
	if n, _, err := e.st.EnqueueAttachmentBackfill(e.ctx, store.AttachmentCursor{}, 10); err != nil || n != 1 {
		t.Fatalf("backfill walked %d, %v", n, err)
	}
	inStore := func(id int64) (string, int, string) {
		return e.jobOf(`message_sha256 = $1 AND store_id = $2 AND key = $3`, sha, id, store.MessageJobKey(storetest.Key(id, sha)))
	}
	if state, _, _ := inStore(s); state != store.JobQueued {
		t.Fatalf("the second copy's job is %s", state)
	}

	x := e.indexer(&fakeExtractor{})
	e.work(x, 1)
	for _, id := range []int64{store.LegacyStore, s} {
		if state, _, lastErr := inStore(id); state != store.JobDone {
			t.Errorf("job in store %d: %s %s", id, state, lastErr)
		}
	}
	rows, err := e.conn.Query(e.ctx, `SELECT store_id::text || ':' || body_text FROM attachment_texts WHERE message_sha256 = $1 ORDER BY store_id`, sha)
	if err != nil {
		t.Fatal(err)
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	want := []string{"0:text of Original", strconv.FormatInt(s, 10) + ":text of Kopie"}
	if err != nil || !slices.Equal(texts, want) {
		t.Errorf("texts %v (%v), want %v", texts, err, want)
	}
	if x.Extracted() != 2 {
		t.Errorf("extracted %d", x.Extracted())
	}
	// Both copies are done: nothing is pending.
	if n, err := e.st.CountAttachmentPending(e.ctx); err != nil || n != 0 {
		t.Errorf("pending %d, %v", n, err)
	}
}
