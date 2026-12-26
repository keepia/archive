package archive_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/store"
)

// TestLargeHeaderStored: a mail whose part header is beyond the limits is
// stored whole and found by its subject and the text before the limit, is
// shown as truncated, and does not hold up the next mail of the batch.
func TestLargeHeaderStored(t *testing.T) {
	f := newFixture(t)
	acc := &store.Account{Kind: store.KindImport, Name: "large"}
	if err := f.store.CreateAccount(f.ctx, acc); err != nil {
		t.Fatal(err)
	}
	inbox, err := f.store.GetOrCreateFolder(f.ctx, acc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	large := "Message-ID: <large@x>\r\nSubject: large\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nbefore\r\n--b\r\n" + strings.Repeat("a:\n", 300000) + "\r\nafter\r\n--b--\r\n"
	var (
		metas []store.MessageMeta
		locs  []store.Location
	)
	for i, raw := range []string{large, "Message-ID: <next@x>\r\nSubject: next\r\n\r\nnext body\r\n"} {
		meta, err := archive.PutMeta(f.ctx, f.store, f.blobs, strings.NewReader(raw), acc.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		metas = append(metas, meta)
		locs = append(locs, store.Location{FolderID: inbox.ID, UID: uint32(i + 1)})
	}
	if metas[0].Subject != "large" || metas[0].MessageID != "large@x" || metas[0].BodyText != "before" || metas[1].BodyText != "next body\r\n" {
		t.Errorf("subject %q, ID %q, text %.40q, next %q", metas[0].Subject, metas[0].MessageID, metas[0].BodyText, metas[1].BodyText)
	}
	res, err := f.store.SaveBatch(f.ctx, inbox.ID, 2, metas, locs)
	if err != nil || res.Added != 2 {
		t.Fatalf("save: %+v %v", res, err)
	}

	var key store.MessageKey
	if metas[0].Lookup != nil {
		key.Store = metas[0].Lookup.Row
	}
	sum := sha256.Sum256([]byte(large))
	key.SHA256 = hex.EncodeToString(sum[:])
	file, err := f.blobs.OpenMessageIn(key.Store, key.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	stored, err := io.ReadAll(file)
	if err != nil || string(stored) != large {
		t.Errorf("stored %d bytes, want %d: %v", len(stored), len(large), err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if m := mime.Parse(file); !m.Truncated || m.Subject != "large" || len(m.Parts) != 1 {
		t.Errorf("opened: truncated %v, subject %q, %d parts", m.Truncated, m.Subject, len(m.Parts))
	}
}
