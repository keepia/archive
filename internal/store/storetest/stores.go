package storetest

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/store"
)

// SplitToStore gives an account a message store of its own (#35), the
// one it has if it has one, and moves the account's locations of the
// messages there, as the split of a later part will: each message gets a
// second copy in that store, with its row, attachment text and
// extraction state copied from store 0, and the account's locations
// point at the copy. The copy in store 0 keeps every other location. It
// returns the store's id. The message files are the caller's (CopyBlobs).
func SplitToStore(t testing.TB, dbURL string, accountID int64, shas ...string) int64 {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id int64
	err = tx.QueryRow(ctx, `SELECT id FROM message_stores WHERE account_id = $1`, accountID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `INSERT INTO message_stores (account_id) VALUES ($1) RETURNING id`, accountID).Scan(&id)
	}
	if err != nil {
		t.Fatalf("store of account %d: %v", accountID, err)
	}
	for _, table := range []struct{ name, key string }{
		{"messages", "sha256"}, {"attachment_index_state", "message_sha256"}, {"attachment_texts", "message_sha256"},
	} {
		var cols string
		// Every column the table stores but the store and the seq,
		// which the copy gets anew (a new leaf of the attestation chain).
		if err := tx.QueryRow(ctx, `
			SELECT string_agg(quote_ident(column_name), ', ' ORDER BY ordinal_position)
			FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = $1
			  AND column_name NOT IN ('store_id', 'seq') AND is_generated = 'NEVER'`, table.name).Scan(&cols); err != nil {
			t.Fatal(err)
		}
		q := `INSERT INTO ` + table.name + ` (store_id, ` + cols + `) SELECT $1, ` + cols +
			` FROM ` + table.name + ` WHERE ` + table.key + ` = ANY ($2::bpchar[]) AND store_id = 0 ON CONFLICT DO NOTHING`
		if _, err := tx.Exec(ctx, q, id, shas); err != nil {
			t.Fatalf("copy %s into store %d: %v", table.name, id, err)
		}
	}
	// The copy's file is in the store's tree.
	if _, err := tx.Exec(ctx, `
		UPDATE messages SET stored_path = replace(stored_path, 'messages/', 'messages/s' || $1::text || '/')
		WHERE store_id = $1 AND sha256 = ANY ($2::bpchar[]) AND stored_path LIKE 'messages/__/%'`, id, shas); err != nil {
		t.Fatalf("stored paths of store %d: %v", id, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE message_locations l SET store_id = $1
		FROM folders f
		WHERE f.id = l.folder_id AND f.account_id = $2 AND l.message_sha256 = ANY ($3::bpchar[]) AND l.store_id = 0`,
		id, accountID, shas); err != nil {
		t.Fatalf("move locations of account %d: %v", accountID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return id
}

// CopyBlobs writes the files of the messages, read from store 0, into the
// tree of a message store (messages/s<id>/...), as the copies SplitToStore
// made need them.
func CopyBlobs(t testing.TB, blobs *blobstore.Store, storeID int64, shas ...string) {
	t.Helper()
	for _, sha := range shas {
		f, err := blobs.OpenMessage(sha)
		if err != nil {
			t.Fatalf("open %s: %v", sha, err)
		}
		b, _, err := blobs.Put(f, blobstore.IntoStore(storeID))
		_ = f.Close()
		if err != nil || b.SHA256 != sha || b.Store != storeID {
			t.Fatalf("copy %s into store %d: %+v %v", sha, storeID, b, err)
		}
	}
}

// Key is the key of a copy, for tests.
func Key(storeID int64, sha string) store.MessageKey {
	return store.MessageKey{Store: storeID, SHA256: sha}
}
