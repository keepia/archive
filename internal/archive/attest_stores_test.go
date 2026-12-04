package archive

import (
	"context"
	"strings"
	"testing"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// A chain attested before the upgrade to per-store storage (#35, part 2)
// still verifies after it, and the copies new mail writes per store are
// attested as messages of their own: the attestation format and its
// leaves (seq and sha256) stay as they are. Counter-proof: let migration
// 00048 renumber the rows it keeps (UPDATE messages SET seq =
// DEFAULT), and the check notes each attested message as re-archived
// under a new number: the test fails at "the check after the upgrade".
func TestAttestAcrossStoreUpgrade(t *testing.T) {
	s := newAttestSetup(t)
	ctx := context.Background()
	s.save(t, 1, 2)
	c := s.conn(t)
	// The database as 1.8.0 left it: every row in store 0.
	if err := storetest.IntoLegacyStore(ctx, c); err != nil {
		t.Fatal(err)
	}
	storetest.DownStoreSplit(t, s.st)
	if m, err := s.st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00048") {
		t.Fatalf("down: %s %v", m, err)
	}
	first := s.attest(t)
	if first.Entry.MessagesCount != 2 {
		t.Fatalf("the first attestation: %+v", first.Entry)
	}
	if _, err := s.st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if found, res := s.check(t, s.st, AttestCheckOptions{KeyExists: true}); len(found) != 0 || res.Problems() != 0 || len(res.Notes) != 0 {
		t.Fatalf("the check after the upgrade: %v %+v", found, res)
	}

	// New mail: message 1 again into a group without deduplication (a
	// copy in that account's own store), and message 3 into the first
	// account.
	g, err := s.st.CreateGroupWith(ctx, "Aus", false)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.st.CreateUserInGroup(ctx, store.NewUser{Name: "ute", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Kind: store.KindImport, Name: "b", OwnerID: &u.ID}
	if err := s.st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	f, err := s.st.GetOrCreateFolder(ctx, acc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.st.SaveBatch(ctx, f.ID, 1, []store.MessageMeta{{SHA256: attestSHA(1), Size: 1, StoredPath: "x"}},
		[]store.Location{{FolderID: f.ID, UID: 1}}); err != nil {
		t.Fatal(err)
	}
	s.save(t, 3)
	var rows int
	if err := c.QueryRow(ctx, `SELECT count(*) FROM messages WHERE sha256 = $1`, attestSHA(1)).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("copies of message 1: %d %v", rows, err)
	}
	second := s.attest(t)
	if second.Entry.MessagesCount != 2 || second.Entry.Total != 4 {
		t.Fatalf("the attestation after the upgrade: %+v", second.Entry)
	}
	if found, res := s.check(t, s.st, AttestCheckOptions{KeyExists: true}); len(found) != 0 || res.Problems() != 0 || len(res.Notes) != 0 {
		t.Fatalf("the check after new mail: %v %+v", found, res)
	}
	s.checkFileMatchesDB(t)
}
