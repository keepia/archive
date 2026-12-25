package store_test

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store/db"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// The deletion records of a save by account and group (deletion_mark_keys,
// pklnx/archivum#266): DeletionMarksOf reads only those of its account, of
// its group and those that count for every group, and answers as the plain
// query over deletion_marks and deleted_messages does, whoever wrote them
// and when.

// plainMarks is DeletionMarksOf written plainly over the two tables of
// record, for the hashes $1, the account $2, the group $3 and the store $4.
const plainMarks = `WITH hit AS (
	SELECT k.sha256, k.archived_at FROM deletion_marks k
	WHERE k.sha256 = ANY ($1::bpchar[]) AND ($2::bigint = ANY (k.account_ids) OR $3::bigint = ANY (k.group_ids))
	UNION ALL
	SELECT d.sha256, d.archived_at FROM deleted_messages d
	WHERE d.sha256 = ANY ($1::bpchar[]) AND NOT EXISTS (SELECT 1 FROM deletion_marks k WHERE k.tombstone_id = d.id)
)
SELECT h.sha256::text, min(h.archived_at)::timestamptz, EXISTS (SELECT 1 FROM messages m WHERE m.sha256 = h.sha256 AND m.store_id = $4::bigint)
FROM hit h GROUP BY h.sha256`

// insertMarked records a deletion per row (name, accounts, groups, at) of
// rows, with its tombstone, as a retention run does.
const insertMarked = `WITH r AS MATERIALIZED (SELECT encode(sha256(name::bytea), 'hex') AS sha, accounts, groups, at, row_number() OVER () AS n
		FROM (%s) x (name, accounts, groups, at)),
	t AS (INSERT INTO deleted_messages (sha256, size, message_seq, archived_at, retain_until, locations, run_id)
		SELECT sha, 1, n, at, '2020-01-01', 1, (SELECT max(id) FROM deletion_runs) FROM r RETURNING id, sha256, message_seq)
	INSERT INTO deletion_marks (sha256, archived_at, account_ids, group_ids, run_id, tombstone_id)
	SELECT r.sha, r.at, r.accounts, r.groups, (SELECT max(id) FROM deletion_runs), t.id FROM t JOIN r ON r.n = t.message_seq`

// finishedRun gives the records a finished retention run and purge.
func (w *offlineWorld) finishedRun() {
	w.t.Helper()
	w.exec(`INSERT INTO deletion_runs (state, confirmed_at, finished_at) VALUES ('done', now(), now())`)
	w.exec(`INSERT INTO account_purges (account_id, account_name, account_kind, account_version, state, expected, finished_at) VALUES (1, 'gone', 'import', 1, 'done', 1, now())`)
}

// marks records the deletions of rows, see insertMarked.
func (w *offlineWorld) marks(rows string, args ...any) {
	w.t.Helper()
	w.exec(fmt.Sprintf(insertMarked, rows), args...)
}

// TestDeletionMarksReadOwnRecordsOnly: DeletionMarksOf reads exactly the
// records of its account, of its group and those that count for every group,
// however many other groups deleted the message, and at most one message row
// per hash found, of the saving store. Counted by PostgreSQL, for one
// message and for 100, with statistics, without any, with outdated ones and
// on very small tables, in both plan modes.
//
// Counter-proofs, each fails: the plain query over deletion_marks and
// deleted_messages (plainMarks); without folderLookup, on the very small
// table.
func TestDeletionMarksReadOwnRecordsOnly(t *testing.T) {
	for _, c := range folderSetups {
		t.Run(c.name, func(t *testing.T) {
			w := newFolderWorld(t, c)
			w.finishedRun()
			own, mine := w.ids["own1"], w.ids["group mine"]
			others := 3
			if !c.tiny {
				others = 500
				w.marks(`SELECT 'bulk' || i, ARRAY[100000 + i % 50]::bigint[], ARRAY[200000 + i % 50]::bigint[], timestamptz '2010-01-01' FROM generate_series(1, 3000) i`)
				w.marks(`SELECT 'bulk' || i, ARRAY[$1::bigint], ARRAY[$2::bigint], timestamptz '2011-01-01' FROM generate_series(1, 3000) i`, own, mine)
			}
			if c.analyzed {
				w.exec(`ANALYZE deletion_mark_keys, deletion_marks, deleted_messages`)
			}
			// Deleted by many others, after the statistics; popular and own
			// also by the account and by its group, and latepopular by a
			// process of an older version, for every group.
			w.marks(`SELECT h, ARRAY[300000 + i]::bigint[], ARRAY[400000 + i]::bigint[], timestamptz '2012-01-01'
				FROM unnest(ARRAY['popular', 'own', 'foreign', 'latepopular']) h, generate_series(1, $1::int) i`, others)
			w.marks(`SELECT h, ARRAY[$1::bigint], ARRAY[$2::bigint], timestamptz '2009-01-01' FROM unnest(ARRAY['popular', 'own']) h
				UNION ALL SELECT 'popular', ARRAY[$3::bigint], ARRAY[$2::bigint], timestamptz '2008-01-01'`, own, mine, w.ids["mate"])
			w.exec(`INSERT INTO deleted_messages (sha256, size, message_seq, archived_at, retain_until, locations, run_id)
				SELECT $1, 1, 1, '2007-01-01', '2020-01-01', 1, max(id) FROM deletion_runs`, namedHash(hashLatePopular))
			found := 0
			asks := w.asks(c.tiny)
			for _, what := range slices.Sorted(maps.Keys(asks)) {
				a := asks[what]
				var records, hashes int64
				w.must(w.c.QueryRow(w.ctx, `SELECT count(*), count(DISTINCT sha256) FROM deletion_mark_keys
					WHERE sha256 = ANY ($1::bpchar[]) AND (scope = 0 OR scope = 1 AND scope_id = $2 OR scope = 2 AND scope_id = $3)`,
					a.shas, own, mine).Scan(&records, &hashes))
				found += int(records)
				s := statement(t, func(q *db.Queries) error {
					_, err := q.DeletionMarksOf(w.ctx, db.DeletionMarksOfParams{Shas: a.shas, AccountID: own, GroupID: mine, StoreID: w.stores["own1"]})
					return err
				})
				for _, mode := range planModes {
					var run lookupRun
					w.inTx(mode, true, func(tx pgx.Tx) { run = w.measureOne(tx, s, mode) })
					got := run.counts
					if got["deletion_mark_keys"] != records || got["deletion_mark_keys index entries"] != records {
						t.Errorf("%s, %s: read %v, want the %d records of the account, its group and every group\n%s", what, mode, got, records, run.text)
					}
					if got["deletion_marks"]+got["deletion_marks index entries"]+got["deleted_messages"]+got["deleted_messages index entries"] != 0 {
						t.Errorf("%s, %s: read %v, want nothing of the tables of record", what, mode, got)
					}
					if got["messages"] > hashes || got["messages index entries"] > hashes {
						t.Errorf("%s, %s: read %v, want at most a message row for each of the %d hashes found\n%s", what, mode, got, hashes, run.text)
					}
				}
			}
			if found == 0 {
				t.Error("no record found")
			}
		})
	}
}

// TestDeletionMarksProbeMessageRows: where one account has nearly all
// records, DeletionMarksOf still looks at one message row per hash found, and
// not at every message of the store.
//
// Counter-proof: the EXISTS without its OFFSET 0: fails.
func TestDeletionMarksProbeMessageRows(t *testing.T) {
	for _, c := range folderSetups[:3] {
		t.Run(c.name, func(t *testing.T) {
			w := newFolderWorld(t, c)
			w.exec(`INSERT INTO deletion_mark_keys SELECT 1, $1, encode(sha256(('bulk' || i)::bytea), 'hex'), '2010-01-01' FROM generate_series(1, 3000) i`, w.ids["own1"])
			if c.analyzed {
				w.exec(`ANALYZE deletion_mark_keys`)
			}
			for _, n := range []int64{1, 100} {
				var shas []string
				for i := range n {
					shas = append(shas, namedHash(fmt.Sprintf("bulk%d", i+1)))
				}
				s := statement(t, func(q *db.Queries) error {
					_, err := q.DeletionMarksOf(w.ctx, db.DeletionMarksOfParams{Shas: shas, AccountID: w.ids["own1"], GroupID: w.ids["group mine"], StoreID: w.stores["own1"]})
					return err
				})
				for _, mode := range planModes {
					var run lookupRun
					w.inTx(mode, true, func(tx pgx.Tx) { run = w.measureOne(tx, s, mode) })
					got := run.counts
					if got["deletion_mark_keys"] != n || got["messages"] > n || got["messages index entries"] > n {
						t.Errorf("%d messages, %s: read %v, want %d records and at most as many message rows\n%s", n, mode, got, n, run.text)
					}
				}
			}
		})
	}
}

// deletionHistory writes deletions of a few messages with a fixed seed: each
// message several times, with dates in any order, by 1 to 3 of six accounts
// and five groups (0: without an owner), as a retention run, as a purge that
// leaves the message in other accounts (a mark without a tombstone) or as a
// process of an older version (a tombstone without a mark); then batches of
// several deletions in one statement.
func (w *offlineWorld) deletionHistory(rnd *rand.Rand, n int) {
	w.t.Helper()
	some := func(low, count int) []int64 {
		var out []int64
		for range 1 + rnd.IntN(3) {
			out = append(out, int64(low+rnd.IntN(count)))
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	for range n {
		w.must(pgx.BeginFunc(w.ctx, w.c, func(tx pgx.Tx) error {
			// Up to four deletions in one transaction, some of one message.
			for range 1 + rnd.IntN(4) {
				sha := namedHash(fmt.Sprint("history", rnd.IntN(historyMessages)))
				at := time.Date(2010, 1, 1+rnd.IntN(1000), 0, 0, 0, 0, time.UTC)
				kind := rnd.IntN(4)
				var tombstone *int64
				if kind != 0 {
					if err := tx.QueryRow(w.ctx, `INSERT INTO deleted_messages (sha256, size, message_seq, archived_at, retain_until, locations, run_id)
						SELECT $1, 1, 1, $2, now(), 1, max(id) FROM deletion_runs RETURNING id`, sha, at).Scan(&tombstone); err != nil {
						return err
					}
				}
				if kind == 1 {
					continue
				}
				if _, err := tx.Exec(w.ctx, `INSERT INTO deletion_marks (sha256, archived_at, account_ids, group_ids, run_id, purge_id, tombstone_id)
					VALUES ($1, $2, $3, $4, CASE WHEN $5::bigint IS NOT NULL THEN (SELECT max(id) FROM deletion_runs) END,
						CASE WHEN $5::bigint IS NULL THEN (SELECT max(id) FROM account_purges) END, $5)`, sha, at, some(1, 6), some(0, 5), tombstone); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	// Batches of a retention run: one statement writes 40 marks of four
	// messages, so several for the same message and account or group, with
	// different dates (its copies in several stores).
	for range n / 10 {
		first := rnd.IntN(historyMessages - 4)
		var rows []string
		for range 40 {
			rows = append(rows, fmt.Sprintf(`('history%d', '%s'::bigint[], '%s'::bigint[], timestamptz '2009-01-01' + %d * interval '1 day')`,
				first+rnd.IntN(4), array(some(1, 6)), array(some(0, 5)), rnd.IntN(1500)))
		}
		w.marks(`VALUES ` + strings.Join(rows, ", "))
	}
}

// array is a list of numbers as an array literal of PostgreSQL.
func array(n []int64) string {
	return strings.NewReplacer("[", "{", "]", "}", " ", ",").Replace(fmt.Sprint(n))
}

const historyMessages = 60

// sameMarks checks that DeletionMarksOf answers as plainMarks for every
// account and group and all messages of deletionHistory at once, and returns
// how many answers it compared.
func (w *offlineWorld) sameMarks(what string) int {
	w.t.Helper()
	shas := []string{}
	for i := range historyMessages + 1 { // one was never deleted
		shas = append(shas, namedHash(fmt.Sprint("history", i)))
	}
	answers := 0
	for account := int64(1); account <= 6; account++ {
		for group := int64(0); group <= 4; group++ {
			got, err := askFolders(w.ctx, w.c, func(q *db.Queries) ([]db.DeletionMarksOfRow, error) {
				return q.DeletionMarksOf(w.ctx, db.DeletionMarksOfParams{Shas: shas, AccountID: account, GroupID: group, StoreID: 0})
			})
			w.must(err)
			rows, err := w.c.Query(w.ctx, plainMarks, shas, account, group, 0)
			w.must(err)
			want, err := pgx.CollectRows(rows, pgx.RowToStructByPos[db.DeletionMarksOfRow])
			w.must(err)
			order := func(a, b db.DeletionMarksOfRow) int { return cmp.Compare(a.Sha256, b.Sha256) }
			slices.SortFunc(got, order)
			slices.SortFunc(want, order)
			if !slices.EqualFunc(got, want, func(a, b db.DeletionMarksOfRow) bool {
				return a.Sha256 == b.Sha256 && a.ArchivedAt.Equal(b.ArchivedAt) && a.Archived == b.Archived
			}) {
				w.t.Errorf("%s, account %d, group %d: %v, want %v", what, account, group, got, want)
			}
			answers += len(want)
		}
	}
	return answers
}

// TestDeletionMarksSameAnswers: DeletionMarksOf answers as the plain query
// over the tables of record, for every pair of an account and a group (so
// also for an account that changed its group), for deletions written before
// the migration, after it, and both, also after its Down and Up.
//
// Counter-proofs, each fails: no constraint trigger on deleted_messages; no
// min in the migration's fill or in the trigger on deletion_marks (max
// instead, each); ON CONFLICT DO NOTHING in the trigger on deletion_marks,
// and in the one on deleted_messages; no groups (scope 2) in the trigger;
// the migration without its fill.
func TestDeletionMarksSameAnswers(t *testing.T) {
	w := newOfflineWorld(t)
	w.finishedRun()
	for i := range historyMessages / 2 {
		w.exec(`INSERT INTO messages (sha256, store_id, size, stored_path) VALUES ($1, 0, 1, 'x')`, namedHash(fmt.Sprint("history", 2*i)))
	}
	rnd := rand.New(rand.NewPCG(266, 66))
	compare := func(what string) {
		t.Helper()
		if n := w.sameMarks(what); n < historyMessages {
			t.Errorf("%s: only %d answers compared", what, n)
		}
	}
	w.deletionHistory(rnd, 60)
	compare("written by the triggers")
	for _, what := range []string{"filled by the migration", "after another Down and Up"} {
		storetest.DownAbove(t, w.st, 65)
		w.deletionHistory(rnd, 40)
		if _, err := w.st.Migrate(w.ctx); err != nil {
			t.Fatal(err)
		}
		compare(what)
	}
	w.deletionHistory(rnd, 40)
	compare("both")
}

// keysOf lists the rows of deletion_mark_keys for a message.
func (w *offlineWorld) keysOf(name string) string {
	w.t.Helper()
	return w.str(`SELECT coalesce(string_agg(scope || '/' || scope_id || '/' || to_char(archived_at AT TIME ZONE 'UTC', 'YYYY'), ' ' ORDER BY scope, scope_id), '')
		FROM deletion_mark_keys WHERE sha256 = $1`, namedHash(name))
}

// TestDeletionMarkKeysOfTombstones: a tombstone without a mark, as a process
// of a version before 1.6.0 writes it, before the migration or after it,
// counts for every group from its commit on; one whose mark follows in the
// same transaction counts only for the accounts and groups of the mark.
//
// Counter-proofs, each fails: make the constraint trigger immediate; no
// constraint trigger.
func TestDeletionMarkKeysOfTombstones(t *testing.T) {
	w := newOfflineWorld(t)
	w.finishedRun()
	deleted := func(name string, marked bool) {
		t.Helper()
		w.must(pgx.BeginFunc(w.ctx, w.c, func(tx pgx.Tx) error {
			_, err := tx.Exec(w.ctx, `INSERT INTO deleted_messages (sha256, size, message_seq, archived_at, retain_until, locations, run_id)
				SELECT $1, 1, 1, '2010-06-01', now(), 1, max(id) FROM deletion_runs`, namedHash(name))
			if err != nil || !marked {
				return err
			}
			_, err = tx.Exec(w.ctx, `INSERT INTO deletion_marks (sha256, archived_at, account_ids, group_ids, run_id, tombstone_id)
				SELECT sha256, archived_at, '{7}', '{0,8}', run_id, id FROM deleted_messages WHERE sha256 = $1`, namedHash(name))
			return err
		}))
	}
	storetest.DownAbove(t, w.st, 65)
	deleted("before, without", false)
	deleted("before, with", true)
	if _, err := w.st.Migrate(w.ctx); err != nil {
		t.Fatal(err)
	}
	deleted("after, without", false)
	deleted("after, with", true)
	for name, want := range map[string]string{
		"before, without": "0/0/2010", "after, without": "0/0/2010",
		"before, with": "1/7/2010 2/0/2010 2/8/2010", "after, with": "1/7/2010 2/0/2010 2/8/2010",
	} {
		if got := w.keysOf(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// TestDeletionMarkKeysMigration: deletion_mark_keys refuses DELETE and
// TRUNCATE; Down removes it with its triggers and functions, and leaves
// location_hold and location_release as migration 00048 made them.
//
// Counter-proofs, each fails: drop one of the two guards; leave out one of
// the two functions in Down.
func TestDeletionMarkKeysMigration(t *testing.T) {
	w := newOfflineWorld(t)
	w.finishedRun()
	w.marks(`SELECT 'one', ARRAY[1]::bigint[], ARRAY[1]::bigint[], timestamptz '2010-01-01'`)
	for _, sql := range []string{`DELETE FROM deletion_mark_keys`, `TRUNCATE deletion_mark_keys`} {
		if _, err := w.c.Exec(w.ctx, sql); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: %v", sql, err)
		}
	}
	if got := w.keysOf("one"); got != "1/1/2010 2/1/2010" {
		t.Errorf("keys %q", got)
	}
	storetest.DownAbove(t, w.st, 65)
	if got := w.str(`SELECT count(*) FROM (SELECT proname FROM pg_proc WHERE proname IN ('deletion_marks_keys', 'deleted_messages_key')
		UNION ALL SELECT relname FROM pg_class WHERE relname LIKE 'deletion_mark_keys%'
		UNION ALL SELECT tgname FROM pg_trigger WHERE tgname IN ('deletion_marks_keys', 'deleted_messages_key')) x`); got != "0" {
		t.Errorf("Down left %s objects", got)
	}
	src, err := os.ReadFile("migrations/00048_store_per_account.sql")
	w.must(err)
	for _, fn := range []string{"location_hold", "location_release"} {
		if body := w.str(`SELECT prosrc FROM pg_proc WHERE proname = $1`, fn); !strings.Contains(string(src), body) {
			t.Errorf("%s after Down is not that of 00048:\n%s", fn, body)
		}
	}
}

// TestDeletionMarkKeysDuringMigration: a deletion that runs while the
// migration starts is waited for and is in its fill; one that writes while
// the migration holds its locks waits for it and then reaches the table
// through the triggers. Neither ends in a deadlock or counts for every group.
//
// Counter-proofs, each fails: no LOCK TABLE in the migration (deadlock); no
// trigger on deletion_marks (the second deletion's records are missing).
func TestDeletionMarkKeysDuringMigration(t *testing.T) {
	w := newOfflineWorld(t)
	w.finishedRun()
	storetest.DownAbove(t, w.st, 65)
	limit := time.After(testwait.Limit(t))
	wait := func(what string, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", what, err)
			}
		case <-limit:
			t.Fatalf("%s did not end", what)
		}
	}
	const tombstone = `INSERT INTO deleted_messages (sha256, size, message_seq, archived_at, retain_until, locations, run_id)
		SELECT $1, 1, 1, '2010-06-01', now(), 1, max(id) FROM deletion_runs`
	const mark = `INSERT INTO deletion_marks (sha256, archived_at, account_ids, group_ids, run_id, tombstone_id)
		SELECT sha256, archived_at, '{7}', '{8}', run_id, id FROM deleted_messages WHERE sha256 = $1`
	conn1, conn2 := connect(t, w.url), connect(t, w.url)

	// The first deletion has written its tombstone and its mark, but not
	// committed.
	first, err := conn1.Begin(w.ctx)
	w.must(err)
	for _, sql := range []string{tombstone, mark} {
		_, err = first.Exec(w.ctx, sql, namedHash("first"))
		w.must(err)
	}
	migrated := make(chan error, 1)
	go func() { _, err := w.st.Migrate(w.ctx); migrated <- err }()
	waitForLockWait(t, w.c, migrated)

	// The second one starts while the migration waits: it queues behind it.
	second := make(chan error, 1)
	go func() {
		second <- pgx.BeginFunc(w.ctx, conn2, func(tx pgx.Tx) error {
			for _, sql := range []string{tombstone, mark} {
				if _, err := tx.Exec(w.ctx, sql, namedHash("second")); err != nil {
					return err
				}
			}
			return nil
		})
	}()
	waitForRow(t, w.c, second, "the second deletion waiting behind the migration", `SELECT (count(*) >= 2)::int FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock'`)
	w.must(first.Commit(w.ctx))
	wait("the migration", migrated)
	wait("the second deletion", second)
	for _, name := range []string{"first", "second"} {
		if got := w.keysOf(name); got != "1/7/2010 2/8/2010" {
			t.Errorf("%s deletion: %q", name, got)
		}
	}
}
