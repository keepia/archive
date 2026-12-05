package storetest

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/blobstore"
)

// Beginner starts a transaction: a *pgx.Conn, a pool, or
// BeginFunc(st.BeginForTest).
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// BeginFunc is a Beginner.
type BeginFunc func(ctx context.Context) (pgx.Tx, error)

// Begin calls f.
func (f BeginFunc) Begin(ctx context.Context) (pgx.Tx, error) { return f(ctx) }

// IntoLegacyStore puts every message row and every row keyed by a message
// into store 0, one row per hash (the lowest store's), as part 1 of #35
// kept them: so that a test can roll 00048_store_per_account back over a
// fixture made by the current code, or start from an archive as an
// upgrade from 1.8.0 leaves it (Upgraded). It bypasses the triggers
// (session_replication_role, which needs a superuser, as the test
// databases have) and keeps the references consistent by hand. The
// holdings are removed; message files stay where they are. Below
// 00048_store_per_account it does nothing.
func IntoLegacyStore(ctx context.Context, b Beginner) error {
	tx, err := b.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var applied bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('store_holdings') IS NOT NULL`).Scan(&applied); err != nil || !applied {
		return err
	}
	for _, q := range []string{
		`SET LOCAL session_replication_role = replica`,
		`DELETE FROM messages x USING messages y WHERE x.sha256 = y.sha256 AND y.store_id < x.store_id`,
		`DELETE FROM attachment_texts x USING attachment_texts y
			WHERE x.message_sha256 = y.message_sha256 AND x.part_index = y.part_index AND y.store_id < x.store_id`,
		`DELETE FROM attachment_index_state x USING attachment_index_state y
			WHERE x.message_sha256 = y.message_sha256 AND y.store_id < x.store_id`,
		`DELETE FROM deletion_candidates x USING deletion_candidates y
			WHERE x.run_id = y.run_id AND x.message_sha256 = y.message_sha256 AND y.store_id < x.store_id`,
		`DELETE FROM blob_removals x USING blob_removals y WHERE x.sha256 = y.sha256 AND y.store_id < x.store_id`,
		`DELETE FROM jobs x USING jobs y
			WHERE x.kind = y.kind AND x.message_sha256 = y.message_sha256 AND y.store_id < x.store_id`,
		`UPDATE jobs SET key = message_sha256 WHERE message_sha256 IS NOT NULL AND key = message_job_key(store_id, message_sha256)`,
		`DELETE FROM jobs x USING jobs y WHERE x.kind = y.kind AND x.key = y.key AND y.id < x.id`,
		`UPDATE messages SET store_id = 0, stored_path = regexp_replace(stored_path, '^messages/s[0-9]+/', 'messages/') WHERE store_id <> 0`,
		`UPDATE message_locations SET store_id = 0 WHERE store_id <> 0`,
		`UPDATE attachment_texts SET store_id = 0 WHERE store_id <> 0`,
		`UPDATE attachment_index_state SET store_id = 0 WHERE store_id <> 0`,
		`UPDATE jobs SET store_id = 0 WHERE store_id <> 0`,
		`UPDATE deletion_candidates SET store_id = 0 WHERE store_id <> 0`,
		`UPDATE blob_removals SET store_id = 0 WHERE store_id <> 0`,
		`UPDATE deleted_messages SET store_id = 0 WHERE store_id <> 0`,
		`UPDATE deletion_marks SET store_id = 0 WHERE store_id <> 0`,
		`DELETE FROM store_holdings`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return tx.Commit(ctx)
}

// Upgraded puts the archive into the state an upgrade from 1.8.0 leaves
// (#35): every row in store 0 (IntoLegacyStore), which every account's
// store holds through store_holdings, filled as 00048_store_per_account
// fills it. The message files stay where they are; tests with files keep
// them in store 0's tree.
func Upgraded(t testing.TB, dbURL string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if err := IntoLegacyStore(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO store_holdings (store_id, sha256, row_store_id, locations)
		SELECT a.store_id, l.message_sha256, l.store_id, count(*)
		FROM message_locations l
		JOIN folders f ON f.id = l.folder_id
		JOIN accounts a ON a.id = f.account_id
		WHERE l.store_id <> a.store_id
		GROUP BY a.store_id, l.message_sha256, l.store_id`); err != nil {
		t.Fatal(err)
	}
	// 00049_store_split queues the split when a store-0 row has more than
	// one holding.
	if _, err := conn.Exec(ctx, `
		INSERT INTO jobs (kind, key, priority, max_attempts)
		SELECT 'store_split', 'v1', 100, 100
		WHERE EXISTS (
			SELECT 1 FROM store_holdings a
			JOIN store_holdings b ON b.row_store_id = a.row_store_id AND b.sha256 = a.sha256 AND b.store_id > a.store_id
			WHERE a.row_store_id = 0)
		ON CONFLICT (kind, key) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
}

// UpgradedBlobs is Upgraded for a test with message files: before the
// rows go to store 0, each copy's file moves into store 0's tree (the
// lowest store's file, when two stores have one).
func UpgradedBlobs(t testing.TB, dbURL string, blobs *blobstore.Store) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := conn.Query(ctx, `SELECT store_id, sha256 FROM messages WHERE store_id <> 0 ORDER BY store_id, sha256`)
	if err != nil {
		t.Fatal(err)
	}
	type key struct {
		store int64
		sha   string
	}
	keys, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (key, error) {
		var k key
		err := r.Scan(&k.store, &k.sha)
		return k, err
	})
	_ = conn.Close(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if !blobs.ExistsIn(k.store, k.sha) {
			continue
		}
		if !blobs.Exists(k.sha) {
			m, err := blobs.OpenMessageIn(k.store, k.sha)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = blobs.Put(m)
			_ = m.Close()
			if err != nil {
				t.Fatalf("file of %s into store 0: %v", k.sha, err)
			}
		}
		if err := blobs.RemoveIn(k.store, k.sha); err != nil {
			t.Fatal(err)
		}
	}
	Upgraded(t, dbURL)
}
