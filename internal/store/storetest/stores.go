package storetest

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/store"
)

// SplitToStore gives the copies of the messages in store 0 that an
// account's own store holds (store_holdings) a row in that store, as the
// split of part 3 of #35 will: each message gets a second copy, with its
// row, attachment text and extraction state copied from store 0, and the
// account's locations point at the copy (the location trigger releases
// the holding). The copy in store 0 keeps every other location. Start
// from Upgraded. It returns the store's id. The message files are the
// caller's (CopyBlobs).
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
	err = tx.QueryRow(ctx, `SELECT s.id FROM accounts a JOIN message_stores s ON s.id = a.store_id AND s.account_id = a.id
		WHERE a.id = $1`, accountID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("account %d writes into its group's store", accountID)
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
	// A copy keeps the attestation leaf of the row it was split from, as
	// the split's copies do (split_from_seq, #35 part 3).
	if _, err := tx.Exec(ctx, `
		UPDATE messages c SET split_from_seq = (SELECT coalesce(o.split_from_seq, o.seq) FROM messages o
		                                        WHERE o.store_id = 0 AND o.sha256 = c.sha256)
		WHERE c.store_id = $1 AND c.sha256 = ANY ($2::bpchar[])`, id, shas); err != nil {
		t.Fatalf("split_from_seq of store %d: %v", id, err)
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

// KeyOf is the key of the only copy of a hash; the test fails if it has
// none or more than one.
func KeyOf(t testing.TB, st *store.Store, sha string) store.MessageKey {
	t.Helper()
	keys, err := st.MessageCopies(context.Background(), sha)
	if err != nil || len(keys) != 1 {
		t.Fatalf("copies of %s: %v %v, want one", sha, keys, err)
	}
	return keys[0]
}

// Deduplicate makes the Default group deduplicate (#35), before its
// first account: its accounts then write into one group store, as every
// account did before stores per account. For tests of a group's
// deduplication.
func Deduplicate(t testing.TB, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	g, err := st.GetGroupByName(ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetGroupDeduplicate(ctx, g.ID, true); err != nil {
		t.Fatal(err)
	}
}
