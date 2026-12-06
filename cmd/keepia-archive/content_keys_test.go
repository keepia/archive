package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"

	"github.com/keepia/archive/internal/archive"
	"github.com/keepia/archive/internal/blobcrypt"
	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/config"
	"github.com/keepia/archive/internal/store"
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
	t.Setenv(config.EnvOperator, "patrick")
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
		{"hold add", newHoldCmd, []string{"add", "Fall", "--reason", "r", "--query", "rechnung"}},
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
