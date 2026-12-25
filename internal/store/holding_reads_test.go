package store_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pklnx/archivum/internal/store/db"
)

// The holdings of a store (store_holdings) and the locations of an account
// (LostMessages) are found by the store or the account, not through the
// message row or the hash alone (pklnx/archivum#266).

// sharedRow gives own1's store a holding of the row of message 'shared' in
// store 0, with the location of uid 1 in own1's f1 and one more counted, and
// 500 other stores one each; 20,000 holdings of other rows belong to other
// stores. analyzed: the statistics are from before the shared row.
func (w *folderWorld) sharedRow(analyzed bool) {
	w.t.Helper()
	w.exec(`SET session_replication_role = replica`)
	w.exec(`INSERT INTO message_stores (id, account_id) SELECT i, 100000 + i FROM generate_series(1000000, 1000600) i`)
	w.exec(`INSERT INTO store_holdings SELECT 1000000 + i % 600, encode(sha256(('held' || i)::bytea), 'hex'), 0, 1 FROM generate_series(1, 20000) i`)
	if analyzed {
		w.exec(`ANALYZE store_holdings`)
	}
	w.exec(`INSERT INTO messages (sha256, store_id, size, stored_path, created_at) VALUES ($1, 0, 1, 'x', '2001-01-01')`, namedHash("shared"))
	// Its retention is over, so that its locations can be removed.
	w.exec(`INSERT INTO retention_rules (account_id, years) VALUES ($1, 1)`, w.ids["own1"])
	w.exec(`INSERT INTO store_holdings SELECT 1000000 + i, $1, 0, 5 FROM generate_series(1, 500) i`, namedHash("shared"))
	w.exec(`INSERT INTO store_holdings VALUES ($1, $2, 0, 2)`, w.stores["own1"], namedHash("shared"))
	w.exec(`INSERT INTO message_locations (message_sha256, store_id, folder_id, uidvalidity, uid) VALUES ($1, 0, $2, 99, 1)`, namedHash("shared"), w.folder)
	w.exec(`RESET session_replication_role`)
}

// TestLocationReadsOwnHolding: a location added to a message that the store
// holds through a shared row, and one removed, read the store's own holding
// only, once per statement, however many other stores hold the row. Counted
// by PostgreSQL through the trigger, with outdated statistics and without
// any, in both plan modes. A location on a row of another store than the
// holding's is refused with KA001, as before.
//
// Counter-proofs, each fails: location_hold as in 00048; location_release as
// in 00048; location_hold without the check of the row's store.
func TestLocationReadsOwnHolding(t *testing.T) {
	for _, analyzed := range []bool{true, false} {
		for _, mode := range planModes {
			t.Run(fmt.Sprintf("statistics %v, %s", analyzed, mode), func(t *testing.T) {
				w := newFolderWorld(t, folderSetups[3])
				w.sharedRow(analyzed)
				w.exec(`SET plan_cache_mode = ` + mode)
				held := func() string {
					return w.str(`SELECT coalesce((SELECT locations FROM store_holdings WHERE store_id = $1 AND sha256 = $2), 0)`, w.stores["own1"], namedHash("shared"))
				}
				// The rows a removal reads: the DELETE looks at the holding,
				// and the UPDATE again unless it was the last location.
				const add = `INSERT INTO message_locations (message_sha256, store_id, folder_id, uidvalidity, uid) SELECT sha, 0, folder, 99, 2 FROM (VALUES ($1::text, $2::bigint)) x (sha, folder)`
				const remove = `DELETE FROM message_locations WHERE message_sha256 = $1 AND folder_id = $2 AND uidvalidity = 99 AND uid = `
				for _, step := range []struct {
					sql   string
					reads int64
					held  string
				}{{add, 1, "3"}, {remove + `2`, 2, "2"}, {remove + `1`, 2, "1"}} {
					tx, err := w.c.Begin(w.ctx)
					w.must(err)
					before := w.counters(tx)
					tag, err := tx.Exec(w.ctx, step.sql, namedHash("shared"), w.folder)
					w.must(err)
					after := w.counters(tx)
					w.must(tx.Commit(w.ctx))
					if tag.RowsAffected() != 1 {
						t.Fatalf("%s: %s", step.sql, tag)
					}
					// The index entries include those of the key's older
					// versions of the same holding.
					rows, entries := after["store_holdings"]-before["store_holdings"], after["store_holdings index entries"]-before["store_holdings index entries"]
					if rows != step.reads || entries > 2*step.reads+2 {
						t.Errorf("%s: read %d holdings and %d index entries, want %d of its own", step.sql, rows, entries, step.reads)
					}
					if got := held(); got != step.held {
						t.Errorf("%s: %s locations counted, want %s", step.sql, got, step.held)
					}
				}
				// The row exists in another store too, which own1's store does
				// not hold.
				w.exec(`SET session_replication_role = replica`)
				w.exec(`INSERT INTO messages (sha256, store_id, size, stored_path) VALUES ($1, 1000001, 1, 'x')`, namedHash("shared"))
				w.exec(`RESET session_replication_role`)
				_, err := w.c.Exec(w.ctx, `INSERT INTO message_locations (message_sha256, store_id, folder_id, uidvalidity, uid) VALUES ($1, 1000001, $2, 99, 3)`,
					namedHash("shared"), w.folder)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "KA001" {
					t.Errorf("a location on another store's row: %v, want KA001", err)
				}
				// The last location takes the holding with it.
				w.exec(`UPDATE store_holdings SET locations = 1 WHERE store_id = $1 AND sha256 = $2`, w.stores["own1"], namedHash("shared"))
				w.exec(`INSERT INTO message_locations (message_sha256, store_id, folder_id, uidvalidity, uid) VALUES ($1, 0, $2, 99, 4)`, namedHash("shared"), w.folder)
				w.exec(remove+`4`, namedHash("shared"), w.folder)
				w.exec(`INSERT INTO message_locations (message_sha256, store_id, folder_id, uidvalidity, uid) VALUES ($1, 0, $2, 99, 5)`, namedHash("shared"), w.folder)
				w.exec(`UPDATE store_holdings SET locations = 1 WHERE store_id = $1 AND sha256 = $2`, w.stores["own1"], namedHash("shared"))
				w.exec(remove+`5`, namedHash("shared"), w.folder)
				if got := held(); got != "0" {
					t.Errorf("%s locations counted after the last one went", got)
				}
			})
		}
	}
}

// TestStoreHoldingsReadOwnOnly: StoreHoldingsOf reads only the holdings of
// the store it is asked for and answers with each of them, for 1, 100 and
// 1,000 messages, with and without statistics, in both plan modes.
//
// Counter-proof: = ANY (hashes) on store_holdings, as before: fails for
// 1,000 messages without statistics.
func TestStoreHoldingsReadOwnOnly(t *testing.T) {
	for _, c := range folderSetups[:2] {
		t.Run(c.name, func(t *testing.T) {
			w := newFolderWorld(t, c)
			w.exec(`SET session_replication_role = replica`)
			w.exec(`INSERT INTO store_holdings SELECT i, encode(sha256(('held' || n)::bytea), 'hex'), 0, 1 FROM generate_series(1000001, 1000040) i, generate_series(1, 1000) n`)
			w.exec(`INSERT INTO store_holdings SELECT $1, encode(sha256(('held' || n)::bytea), 'hex'), 0, 1 FROM generate_series(1, 20) n`, w.stores["own1"])
			w.exec(`RESET session_replication_role`)
			if c.analyzed {
				w.exec(`ANALYZE store_holdings`)
			}
			for _, n := range []int{1, 100, 1000} {
				shas := make([]string, n)
				for i := range shas {
					shas[i] = namedHash(fmt.Sprintf("held%d", i+1))
				}
				arg := db.StoreHoldingsOfParams{StoreID: w.stores["own1"], Shas: shas}
				want := int64(min(n, 20))
				got, err := db.New(w.c).StoreHoldingsOf(w.ctx, arg)
				w.must(err)
				if int64(len(got)) != want || slices.ContainsFunc(got, func(r db.StoreHoldingsOfRow) bool {
					return r.RowStoreID != 0 || !slices.Contains(shas[:want], r.Sha256)
				}) {
					t.Errorf("%d messages: %v, want %d holdings of store 0", n, got, want)
				}
				s := statement(t, func(q *db.Queries) error { _, err := q.StoreHoldingsOf(w.ctx, arg); return err })
				for _, mode := range planModes {
					var run lookupRun
					w.inTx(mode, false, func(tx pgx.Tx) { run = w.measureOne(tx, s, mode) })
					if run.counts["store_holdings"] != want || run.counts["store_holdings index entries"] != want {
						t.Errorf("%d messages, %s: read %v, want the store's %d holdings\n%s", n, mode, run.counts, want, run.text)
					}
				}
			}
		})
	}
}

// plainLost is LostMessages written plainly, for the account $1, the run $2
// and the baseline folders $3.
const plainLost = `WITH lost AS (
	SELECT l.message_sha256, f.name AS folder FROM message_locations l JOIN folders f ON f.id = l.folder_id
	WHERE f.account_id = $1 AND l.gone_at IS NOT NULL
	  AND l.gone_at >= (SELECT r.started_at FROM sync_runs r WHERE r.id = $2)
	  AND NOT (l.folder_id = ANY ($3::bigint[]))
	  AND NOT EXISTS (SELECT 1 FROM message_locations p JOIN folders pf ON pf.id = p.folder_id
	      WHERE p.message_sha256 = l.message_sha256 AND pf.account_id = $1 AND p.gone_at IS NULL)
)
SELECT coalesce(folder, '')::text, (GROUPING(folder) = 1)::boolean, count(DISTINCT message_sha256)::bigint
FROM lost GROUP BY ROLLUP (folder) ORDER BY GROUPING(folder), 3 DESC, folder`

// TestLostMessagesReadsOwnLocations: LostMessages reads only locations in
// the account's folders, however many copies others have, and answers as its
// plain form: with messages that moved to another folder of the account or
// have several copies there, some still present, with losses from before the
// run and with and without baseline folders; also for an account that lost
// nothing. With statistics, without any and with outdated ones, in both plan
// modes.
//
// Counter-proofs, each fails: the query as before (plainLost), with
// folderLookup and without; the lookup of the gone locations without its
// OFFSET 0; drop the condition that the message is still present
// (p.gone_at IS NULL); leave out the baseline folders.
func TestLostMessagesReadsOwnLocations(t *testing.T) {
	for _, c := range folderSetups[:3] {
		t.Run(c.name, func(t *testing.T) {
			w := newFolderWorld(t, c)
			// own1 loses 600 messages in f1, which 40 others lose too; every
			// second one has a copy in f2 and every third one in f3, of which
			// some went too.
			w.store(`SELECT 'lost' || n, a, 'f1' FROM generate_series(1, 600) n, (SELECT 'own1' AS a UNION ALL SELECT 'other' || i FROM generate_series(1, 40) i) x
				UNION ALL SELECT 'lost' || n, 'own1', 'f2' FROM generate_series(2, 600, 2) n
				UNION ALL SELECT 'lost' || n, 'own1', 'f3' FROM generate_series(3, 600, 3) n`)
			w.exec(`SET session_replication_role = replica`)
			w.exec(`INSERT INTO sync_runs (id, account_id, started_at, status) SELECT 77 + (name = 'own2')::int, id, now() - interval '1 hour', 'running' FROM accounts WHERE name IN ('own1', 'own2')`)
			w.exec(`UPDATE message_locations l SET gone_at = CASE WHEN g.n % 10 = 0 THEN now() - interval '1 day' ELSE now() END
				FROM (SELECT n, encode(sha256(('lost' || n)::bytea), 'hex') AS sha FROM generate_series(1, 600) n) g, folders f, accounts a
				WHERE l.message_sha256 = g.sha AND f.id = l.folder_id AND a.id = f.account_id AND a.name = 'own1'
				  AND (f.name = 'f1' OR f.name = 'f2' AND g.n % 4 = 0 OR f.name = 'f3' AND g.n % 5 = 0)`)
			w.exec(`UPDATE message_locations l SET gone_at = now() FROM folders f, accounts a
				WHERE f.id = l.folder_id AND a.id = f.account_id AND a.name LIKE 'other%' AND l.message_sha256 IN (SELECT encode(sha256(('lost' || n)::bytea), 'hex') FROM generate_series(1, 600) n)`)
			w.exec(`RESET session_replication_role`)
			var f3 int64
			w.must(w.c.QueryRow(w.ctx, `SELECT id FROM folders WHERE account_id = $1 AND name = 'f3'`, w.ids["own1"]).Scan(&f3))
			for what, arg := range map[string]db.LostMessagesParams{
				"no baseline":  {AccountID: w.ids["own1"], RunID: 77, Baseline: []int64{}},
				"baseline":     {AccountID: w.ids["own1"], RunID: 77, Baseline: []int64{f3}},
				"nothing lost": {AccountID: w.ids["own2"], RunID: 78, Baseline: []int64{}},
			} {
				got, err := askFolders(w.ctx, w.c, func(q *db.Queries) ([]db.LostMessagesRow, error) { return q.LostMessages(w.ctx, arg) })
				w.must(err)
				rows, err := w.c.Query(w.ctx, plainLost, arg.AccountID, arg.RunID, arg.Baseline)
				w.must(err)
				want, err := pgx.CollectRows(rows, pgx.RowToStructByPos[db.LostMessagesRow])
				w.must(err)
				if !slices.Equal(got, want) || (what == "nothing lost") != (len(want) == 1 && want[0].Lost == 0) {
					t.Errorf("%s: %v, want %v", what, got, want)
				}
				// Read twice at most: as gone, and among the copies of the
				// messages that are gone.
				var gone, held int64
				w.must(w.c.QueryRow(w.ctx, `WITH own AS (SELECT l.* FROM message_locations l JOIN folders f ON f.id = l.folder_id WHERE f.account_id = $1)
					SELECT count(*) FILTER (WHERE gone_at IS NOT NULL),
					       count(*) FILTER (WHERE message_sha256 IN (SELECT message_sha256 FROM own WHERE gone_at IS NOT NULL)) FROM own`, arg.AccountID).Scan(&gone, &held))
				s := statement(t, func(q *db.Queries) error { _, err := q.LostMessages(w.ctx, arg); return err })
				for _, mode := range planModes {
					var run lookupRun
					w.inTx(mode, true, func(tx pgx.Tx) { run = w.measureOne(tx, s, mode) })
					n, entries := run.counts["message_locations"], run.counts["message_locations index entries"]
					// An index still names the older versions of the rows that
					// went gone.
					if n > gone+held || entries > 2*(gone+held) || run.counts["messages"] != 0 || what != "nothing lost" && n == 0 {
						t.Errorf("%s, %s: read %v, want at most the account's %d locations\n%s", what, mode, run.counts, gone+held, run.text)
					}
				}
			}
		})
	}
}
