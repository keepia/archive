package archive_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/archive"
	"github.com/keepia/archive/internal/store"
)

// TestVanishedRowRedone: a save whose message the account's store held
// at the lookup (Known, nothing parsed), but whose row is deleted before
// the save's transaction, is refused (store.ErrStoreChanged) and redone
// with the work of a new message: the stored row has its parsed fields
// (#35, part 2). Counter-proof: let saveRedoing keep the metadata of the
// first try (drop "metas[i] = m"), and every redo is refused again: the
// test fails at "after the redo".
func TestVanishedRowRedone(t *testing.T) {
	f := newFixture(t)
	g, err := f.store.CreateGroupWith(f.ctx, "G", true)
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.store.CreateUserInGroup(f.ctx, store.NewUser{Name: "gina", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	account := func(name string) (*store.Account, *store.Folder) {
		t.Helper()
		acc := &store.Account{Kind: store.KindImport, Name: name, OwnerID: &u.ID}
		if err := f.store.CreateAccount(f.ctx, acc); err != nil {
			t.Fatal(err)
		}
		fo, err := f.store.GetOrCreateFolder(f.ctx, acc.ID, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		return acc, fo
	}
	first, firstInbox := account("first")
	second, secondInbox := account("second")
	meta, err := archive.PutMeta(f.ctx, f.store, f.blobs, strings.NewReader(groupRaw), first.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SaveBatch(f.ctx, firstInbox.ID, 1, []store.MessageMeta{meta}, []store.Location{{FolderID: firstInbox.ID, UID: 1}}); err != nil {
		t.Fatal(err)
	}

	// The second account's lookup: the group's store holds M.
	lookup := f.store.NewLookup(second.ID)
	stored, err := archive.PutFor(f.ctx, f.blobs, strings.NewReader(groupRaw), lookup)
	if err != nil {
		t.Fatal(err)
	}
	known, err := archive.BuildMeta(f.blobs, stored, false)
	if err != nil || !known.Known || known.Subject != "" {
		t.Fatalf("the lookup: %+v %v", known, err)
	}
	// The row goes (as by a retention run of the first account), the
	// file stays.
	c, err := pgx.Connect(f.ctx, f.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(f.ctx) }()
	for _, sql := range []string{
		`SET session_replication_role = replica`,
		`DELETE FROM message_locations WHERE message_sha256 = $1`,
		`DELETE FROM messages WHERE sha256 = $1`,
	} {
		var args []any
		if strings.Contains(sql, "$1") {
			args = append(args, meta.SHA256)
		}
		if _, err := c.Exec(f.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	metas := []store.MessageMeta{known}
	saves := 0
	err = archive.SaveRedoingForTest(f.ctx, f.blobs, lookup, metas, func() error {
		saves++
		_, err := f.store.SaveBatch(f.ctx, secondInbox.ID, 1, metas, []store.Location{{FolderID: secondInbox.ID, UID: 1}})
		return err
	})
	if err != nil || saves != 2 {
		t.Fatalf("after the redo: %v, %d saves", err, saves)
	}
	var (
		subject string
		attach  bool
		body    string
	)
	if err := c.QueryRow(f.ctx, `SELECT coalesce(subject, ''), has_attachment, coalesce(body_text, '') FROM messages WHERE store_id = $1 AND sha256 = $2`,
		known.Lookup.Row, meta.SHA256).Scan(&subject, &attach, &body); err != nil || subject != "Foerderbescheid" || !attach || !strings.Contains(body, "Bescheid liegt bei") {
		t.Errorf("after the redo: row %q %v %q %v, want the parsed fields", subject, attach, body, err)
	}
}
