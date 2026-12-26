package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/blobcrypt"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// The commands that read mail content or match legal holds open the
// keyring and the content keys (#22, part 1a) before they change
// anything: a content key that the keyring cannot unwrap refuses their
// start with exit code 4, naming the key's id, and leaves everything as
// it was; with the key they run. hold add, retention preview, show and
// confirm, account purge and fill NAME take the reader role; export (as
// every command that opens the message files) opens them too.
// Counter-proof: leave retention confirm on openApp alone (drop its
// openContentKeys), and the run is confirmed and executed: the test fails
// at "retention confirm".
func TestCommandsOpenContentKeys(t *testing.T) {
	s := newArchiveSetup(t)
	ctx := context.Background()
	t.Setenv(config.EnvOperator, "alex")
	anna := s.accs["anna"].OwnerID
	old := &store.Account{Kind: store.KindImport, Name: "old", OwnerID: anna}
	for _, acc := range []*store.Account{{Kind: store.KindSMTP, Name: "journal", OwnerID: anna}, old} {
		if err := s.st.CreateAccount(ctx, acc); err != nil {
			t.Fatal(err)
		}
	}
	// "old" keeps a message, so that its removal leaves it to purge.
	f, err := s.st.GetOrCreateFolder(ctx, old.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	sid, err := s.st.AccountStoreID(ctx, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.blobs.Put(strings.NewReader("Subject: old\r\n\r\nbye\r\n"), blobstore.IntoStore(sid))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.st.SaveBatch(ctx, f.ID, 1, []store.MessageMeta{{SHA256: b.SHA256, Size: b.Size, StoredPath: b.Path}},
		[]store.Location{{FolderID: f.ID, UID: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := runCmd(t, newAccountCmd(), "", "remove", "old"); err != nil {
		t.Fatal(err)
	}
	run, err := s.st.ProposeDeletion(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	kek := enableForTest(t, s.st, store.BlobOn)
	c, err := pgx.Connect(ctx, s.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	// A content key wrapped under a data key the keyring does not hold.
	if _, err := c.Exec(ctx, `INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (1, 7, $1)`, make([]byte, 60)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(kek))
	out := filepath.Join(t.TempDir(), "export")
	id := strconv.FormatInt(run.ID, 10)
	cmds := []struct {
		name string
		root func() *cobra.Command
		args []string
	}{
		{"hold add", newHoldCmd, []string{"add", "Fall", "--reason", "r", "--query", "rechnung", "--user", "anna", "--account", "journal"}},
		{"retention show", newRetentionCmd, []string{"show", id}},
		{"retention confirm", newRetentionCmd, []string{"confirm", id, "--yes"}},
		{"retention preview", newRetentionCmd, []string{"preview"}},
		{"account purge", newAccountCmd, []string{"purge", "old", "--dry-run"}},
		{"fill NAME", newAccountCmd, []string{"fill", "journal", "--user", "anna"}},
		{"export", newExportCmd, []string{"--format", "mbox", "--out", out, "--user", "anna"}},
	}
	for _, cmd := range cmds {
		err := runCmd(t, cmd.root(), "", cmd.args...)
		var ck *archive.ContentKeyError
		code, msg := exitStatus(ctx, err)
		if !errors.As(err, &ck) || ck.ID != 1 || code != exitStartRefused ||
			!strings.Contains(msg, "content key 1 cannot be opened") || !strings.Contains(msg, "data key 00000007") {
			t.Errorf("%s: exit %d, %v", cmd.name, code, err)
		}
	}
	// Nothing changed.
	holds, err := s.st.LegalHolds(ctx, true)
	if err != nil || len(holds) != 0 {
		t.Errorf("holds %+v %v", holds, err)
	}
	runs, err := s.st.DeletionRuns(ctx, 10)
	if err != nil || len(runs) != 1 || runs[0].State != store.RunProposed {
		t.Errorf("retention confirm: runs %+v %v", runs, err)
	}
	if p, err := s.st.OpenAccountPurge(ctx); err != nil || p != nil {
		t.Errorf("purge %+v %v", p, err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("export wrote %s: %v", out, err)
	}

	// Without the archive key they refuse too, while encryption at rest
	// is on.
	t.Setenv(config.EnvArchiveKey, "")
	if err := runCmd(t, newRetentionCmd(), "", "show", id); !errors.Is(err, archive.ErrNoArchiveKey) {
		t.Errorf("without the archive key: %v", err)
	}

	// With a content key the keyring opens, they run.
	t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(kek))
	if _, err := c.Exec(ctx, `SET session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `DELETE FROM content_keys`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `SET session_replication_role = DEFAULT`); err != nil {
		t.Fatal(err)
	}
	ring := openTestKeyring(t, s.dataDir)
	if err := ring.Open(kek); err != nil {
		t.Fatal(err)
	}
	if id, err := archive.EnsureContentKey(ctx, s.st, ring); err != nil || id != 1 {
		t.Fatalf("content key: %d %v", id, err)
	}
	for _, cmd := range cmds {
		var b strings.Builder
		root := cmd.root()
		root.SetOut(&b)
		root.SetErr(&b)
		if err := runCmd(t, root, "", cmd.args...); err != nil {
			t.Errorf("%s with the content key: %v\n%s", cmd.name, err, b.String())
		}
	}
}

// TestHoldsOverSealedRows (#22, part 2): hold add and retention confirm
// match legal holds over an account with content encryption. Without the
// archive key they fail at their start: no hold and no match is stored,
// and the run stays proposed with no message deleted. With it, hold add
// holds what the web's matching holds (attachment: rechnung holds
// Stromrechnung.pdf, an infix), and retention confirm executes the run and
// keeps the whole account, also the message the filter does not find.
// Counter-proofs, each applied and run: leave hold
// add on openApp alone (drop its openContentKeys): without the key the
// hold is stored before its matching fails, and the test fails at "no
// hold"; the same for retention confirm: the run is confirmed before the
// matcher fails, and the test fails at "stays proposed".
func TestHoldsOverSealedRows(t *testing.T) {
	s := newArchiveSetup(t)
	ctx := context.Background()
	t.Setenv(config.EnvOperator, "alex")
	kek := enableForTest(t, s.st, store.BlobOn)
	t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(kek))
	ring := openTestKeyring(t, s.dataDir)
	if _, err := archive.EnsureContentKey(ctx, s.st, ring); err != nil {
		t.Fatal(err)
	}
	keys, err := archive.OpenContentKeys(ctx, s.st, ring)
	if err != nil {
		t.Fatal(err)
	}
	s.st.SetContentKeys(keys)
	anna := s.accs["anna"].OwnerID
	enc := &store.Account{Kind: store.KindImport, Name: "enc", OwnerID: anna}
	if err := s.st.CreateAccount(ctx, enc); err != nil {
		t.Fatal(err)
	}
	storetest.SetContentState(t, s.url, enc.ID, store.ContentOn)
	f, err := s.st.GetOrCreateFolder(ctx, enc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	sid, err := s.st.AccountStoreID(ctx, enc.ID)
	if err != nil {
		t.Fatal(err)
	}
	sent := time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)
	var shas []string
	for i, name := range []string{"Stromrechnung.pdf", "Angebot.pdf"} {
		b, _, err := s.blobs.Put(strings.NewReader(fmt.Sprintf("Subject: %d\r\n\r\nhi\r\n", i)), blobstore.IntoStore(sid))
		if err != nil {
			t.Fatal(err)
		}
		meta := store.MessageMeta{SHA256: b.SHA256, Size: b.Size, StoredPath: b.Path, SentAt: &sent, Subject: name,
			IndexData: store.IndexData{AttachmentNames: []string{name}, HasAttachment: true}}
		if _, err := s.st.SaveBatch(ctx, f.ID, uint32(i+1), []store.MessageMeta{meta}, //nolint:gosec // small
			[]store.Location{{FolderID: f.ID, UID: uint32(i + 1)}}); err != nil { //nolint:gosec // small
			t.Fatal(err)
		}
		shas = append(shas, b.SHA256)
	}
	c, err := pgx.Connect(ctx, s.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	var sealed int
	if err := c.QueryRow(ctx, `SELECT count(*) FROM messages WHERE store_id = $1 AND crypt_version > 0`, sid).Scan(&sealed); err != nil || sealed != 2 {
		t.Fatalf("%d sealed rows: %v", sealed, err)
	}
	if _, err := s.st.AddRetentionRule(ctx, store.NewRetentionRule{AccountID: enc.ID, Years: 1}); err != nil {
		t.Fatal(err)
	}
	run, err := s.st.ProposeDeletion(ctx, nil)
	if err != nil || run.Candidates != 2 {
		t.Fatalf("run %+v %v", run, err)
	}
	id := strconv.FormatInt(run.ID, 10)
	present := func() []string {
		t.Helper()
		var out []string
		for _, sha := range shas {
			var n int
			if err := c.QueryRow(ctx, `SELECT count(*) FROM messages WHERE sha256 = $1`, sha).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				out = append(out, sha)
			}
		}
		return out
	}
	holdArgs := []string{"add", "Fall", "--reason", "r", "--user", "anna", "--account", "enc", "--attachment", "rechnung"}

	// hold add without the archive key, then with it.
	t.Setenv(config.EnvArchiveKey, "")
	if err := runCmd(t, newHoldCmd(), "", holdArgs...); !errors.Is(err, archive.ErrNoArchiveKey) {
		t.Fatalf("hold add without the archive key: %v", err)
	}
	if holds, err := s.st.LegalHolds(ctx, true); err != nil || len(holds) != 0 {
		t.Fatalf("no hold: %+v %v", holds, err)
	}
	t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(kek))
	var out strings.Builder
	root := newHoldCmd()
	root.SetOut(&out)
	if err := runCmd(t, root, "", holdArgs...); err != nil || !strings.Contains(out.String(), "search found 1 message(s); the hold keeps all mail in its scope, not only these") {
		t.Fatalf("hold add: %v\n%s", err, out.String())
	}
	holds, err := s.st.LegalHolds(ctx, false)
	if err != nil || len(holds) != 1 {
		t.Fatalf("holds %+v %v", holds, err)
	}
	// The web's matching of the same hold finds nothing more.
	if n, err := s.st.MatchLegalHold(ctx, holds[0].ID); err != nil || n != 0 {
		t.Fatalf("web matching: %d new, %v", n, err)
	}
	var held []string
	rows, err := c.Query(ctx, `SELECT message_sha256::text FROM legal_hold_messages WHERE hold_id = $1`, holds[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if held, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || !slices.Equal(held, shas[:1]) {
		t.Fatalf("held %v %v", held, err)
	}

	// retention confirm without the archive key, with the filter hold in
	// its scope, then with it.
	t.Setenv(config.EnvArchiveKey, "")
	if err := runCmd(t, newRetentionCmd(), "", "confirm", id, "--yes"); !errors.Is(err, archive.ErrNoArchiveKey) {
		t.Fatalf("retention confirm without the archive key: %v", err)
	}
	if r, err := s.st.DeletionRun(ctx, run.ID); err != nil || r.State != store.RunProposed {
		t.Fatalf("the run stays proposed: %+v %v", r, err)
	}
	if got := present(); len(got) != 2 {
		t.Fatalf("messages left: %d", len(got))
	}
	t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(kek))
	if err := runCmd(t, newRetentionCmd(), "", "confirm", id, "--yes"); err != nil {
		t.Fatalf("retention confirm: %v", err)
	}
	if r, err := s.st.DeletionRun(ctx, run.ID); err != nil || r.State != store.RunDone {
		t.Fatalf("run %+v %v", r, err)
	}
	if r, err := s.st.DeletionRun(ctx, run.ID); err != nil || r.Deleted != 0 || r.Kept != 2 {
		t.Fatalf("run %+v %v", r, err)
	}
	if got := present(); !slices.Equal(got, shas) {
		t.Fatalf("left %v, want both messages of the hold's account", got)
	}
}
