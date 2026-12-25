package store_test

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/db"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// The lookups of a save for copies its messages already have
// (pklnx/archivum#266): the five queries that folderLookup runs read only
// locations in the folders of the account or its customer group, and
// MessagesWithAttachment only message rows of the stores it is given. The
// tests run the statements with PostgreSQL's counters and plans.

// folderQueries are the queries of a save that look for locations in
// folders. They run only in folderLookup.
var folderQueries = []string{"GroupHasLocations", "GroupAttachmentTextOK", "AccountHeldMessages", "LocationsInFolder", "FindReceivedLocation"}

// lookupQueries are all queries that run only in folderLookup.
var lookupQueries = append([]string{"DeletionMarksOf", "LostMessages"}, folderQueries...)

// askFolders runs fn, one of folderQueries, on conn as a save runs it: in a
// transaction, in folderLookup.
func askFolders[T any](ctx context.Context, conn *pgx.Conn, fn func(q *db.Queries) (T, error)) (T, error) {
	var out T
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		var err error
		out, err = store.FolderLookupForTest(ctx, q, func() (T, error) { return fn(q) })
		return err
	})
	return out, err
}

// folderWorld is an archive of two customer groups, seeded in SQL: "mine"
// has the accounts own1, own2 (three folders each) and mate (one), "theirs"
// hashCopies accounts with one folder each, "empty" nothing; the account
// free has no owner. Every account has a store of its own.
type folderWorld struct {
	*hashWorld
	folder int64 // own1's f1
	ids    map[string]int64
	stores map[string]int64
}

// folderSetup names a folderWorld: with statistics or without any; with
// statistics from when own1's f1 held all mail, in the order of the hashes,
// so that the planner expects nothing from looking for the folder; or with a handful of messages only.
type folderSetup struct {
	name                      string
	analyzed, oneFolder, tiny bool
}

var folderSetups = []folderSetup{{name: "statistics", analyzed: true}, {name: "no statistics"}, {name: "one folder", analyzed: true, oneFolder: true}, {name: "tiny", analyzed: true, tiny: true}}

func newFolderWorld(t *testing.T, c folderSetup) *folderWorld {
	t.Helper()
	w := &folderWorld{hashWorld: &hashWorld{offlineWorld: newOfflineWorld(t)}, ids: map[string]int64{}, stores: map[string]int64{}}
	for _, table := range strings.Fields(w.str(`SELECT string_agg(format('%I', relname), ' ') FROM pg_class WHERE relkind = 'r' AND relnamespace = 'public'::regnamespace`)) {
		w.exec(`ALTER TABLE ` + table + ` SET (autovacuum_enabled = false)`)
	}
	w.exec(`INSERT INTO customer_groups (name) VALUES ('mine'), ('theirs'), ('empty')`)
	w.exec(`INSERT INTO users (name, password_hash, group_id)
		SELECT x.name, 'x', g.id FROM (VALUES ('owner', 'mine'), ('mate', 'mine'), ('others', 'theirs')) x (name, grp) JOIN customer_groups g ON g.name = x.grp`)
	w.exec(`INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
		SELECT x.name, 'h', 993, 'tls', 'u', '\x00', u.id
		FROM (SELECT 'owner' AS owner, 'own' || i AS name FROM generate_series(1, 2) i
		      UNION ALL SELECT 'mate', 'mate' UNION ALL SELECT NULL, 'free'
		      UNION ALL SELECT 'others', 'other' || i FROM generate_series(1, $1::int) i) x
		LEFT JOIN users u ON u.name = x.owner`, hashCopies)
	w.exec(`INSERT INTO folders (account_id, name, uidvalidity)
		SELECT a.id, 'f' || i, 1 FROM accounts a, generate_series(1, 3) i WHERE a.name LIKE 'own%' OR i = 1`)
	w.exec(`ALTER TABLE messages ALTER has_attachment SET DEFAULT true`)
	const elsewhere = `UNION ALL SELECT h, 'other' || i, 'f1' FROM unnest(ARRAY['%s', '%s']) h, generate_series(1, 40) i`
	if !c.tiny {
		w.store(`SELECT 'bulk' || i, CASE WHEN i % 3 = 0 OR ` + strconv.FormatBool(c.oneFolder) + ` THEN 'own' || (CASE WHEN ` + strconv.FormatBool(c.oneFolder) + ` THEN 1 ELSE i % 2 + 1 END) ELSE 'other' || (i % 40 + 1) END, 'f1' FROM generate_series(1, 3000) i`)
	}
	if c.oneFolder {
		// A save writes a batch in the order of the hashes.
		w.exec(`CLUSTER message_locations USING message_locations_sha_idx`)
		w.exec(`ANALYZE message_locations`)
	}
	w.store(`SELECT 'own', 'own1', 'f1'
		UNION ALL SELECT 'popular', a, f FROM (VALUES ('own1', 'f1'), ('own1', 'f2'), ('own2', 'f1'), ('mate', 'f1'), ('free', 'f1')) x (a, f) ` +
		fmt.Sprintf(elsewhere, "popular", "foreign"))
	w.exec(`SET session_replication_role = replica`)
	w.exec(`INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, received_at, addr_keys)
		SELECT id, 'a@example.com', '{b@example.com}', 'b@example.com', '2024-06-01', '{b@example.com}' FROM message_locations`)
	w.exec(`RESET session_replication_role`)
	if !c.tiny {
		w.deepenFolderIndex()
	}
	if c.oneFolder {
		w.exec(`VACUUM ANALYZE messages, folders, accounts, users, envelopes`)
	} else if c.analyzed {
		w.exec(`VACUUM ANALYZE`)
	} else if n := w.str(`SELECT count(*) FROM pg_statistic s JOIN pg_class c ON c.oid = s.starelid WHERE c.relname IN ('messages', 'message_locations', 'folders', 'envelopes')`); n != "0" {
		t.Fatalf("%s columns have statistics, want none", n)
	}
	// Stored after the statistics.
	w.store(`SELECT 'latepopular', a, f FROM (VALUES ('own1', 'f1'), ('mate', 'f1')) x (a, f) ` + fmt.Sprintf(elsewhere, "latepopular", "lateforeign"))
	w.must(w.c.QueryRow(w.ctx, `SELECT f.id FROM folders f JOIN accounts a ON a.id = f.account_id WHERE a.name = 'own1' AND f.name = 'f1'`).Scan(&w.folder))
	rows, err := w.c.Query(w.ctx, `SELECT 'group ' || name, id, 0 FROM customer_groups UNION ALL SELECT name, id, store_id FROM accounts`)
	w.must(err)
	var (
		name         string
		id, itsStore int64
	)
	_, err = pgx.ForEachRow(rows, []any{&name, &id, &itsStore}, func() error {
		w.ids[name], w.stores[name] = id, itsStore
		return nil
	})
	w.must(err)
	return w
}

// statement is the statement that send sends.
func statement(t *testing.T, send func(q *db.Queries) error) sentStatement {
	t.Helper()
	var rec explainer
	if err := send(db.New(&rec)); !errors.Is(err, errRecorded) {
		t.Fatalf("record: %v", err)
	}
	return sentStatement(rec)
}

// ask is what a lookup is asked for.
type ask struct {
	shas   []string
	stores []int64 // of shas
	group  int64
	folder int64
}

// lookup is the statement of a query of folderQueries, or of
// MessagesWithAttachment.
func (a ask) lookup(t *testing.T, name string) sentStatement {
	t.Helper()
	return statement(t, func(q *db.Queries) (err error) {
		ctx := context.Background()
		switch name {
		case "GroupHasLocations":
			_, err = q.GroupHasLocations(ctx, db.GroupHasLocationsParams{Shas: a.shas, GroupID: a.group})
		case "GroupAttachmentTextOK":
			_, err = q.GroupAttachmentTextOK(ctx, db.GroupAttachmentTextOKParams{Shas: a.shas, Stores: a.stores, GroupID: a.group})
		case "AccountHeldMessages":
			_, err = q.AccountHeldMessages(ctx, db.AccountHeldMessagesParams{Shas: a.shas, FolderID: a.folder})
		case "LocationsInFolder":
			_, err = q.LocationsInFolder(ctx, db.LocationsInFolderParams{Shas: a.shas, FolderID: a.folder})
		case "FindReceivedLocation":
			_, err = q.FindReceivedLocation(ctx, db.FindReceivedLocationParams{Sha256: a.shas[0], FolderID: a.folder})
		case "MessagesWithAttachment":
			_, err = q.MessagesWithAttachment(ctx, db.MessagesWithAttachmentParams{Shas: a.shas, Stores: a.stores})
		default:
			t.Fatalf("unknown query %s", name)
		}
		return err
	})
}

// inFolders is the condition for the folders a query of folderQueries may
// read, for the group $2 and the folder $3.
var inFolders = map[string]string{
	"GroupHasLocations":     ofGroup,
	"GroupAttachmentTextOK": ofGroup,
	"AccountHeldMessages":   `f.account_id = (SELECT account_id FROM folders WHERE id = $3::bigint) AND $2::bigint IS NOT NULL`,
	"LocationsInFolder":     ofFolder,
	"FindReceivedLocation":  ofFolder,
}

const (
	ofGroup  = `coalesce(u.group_id, 0) = $2::bigint AND $3::bigint IS NOT NULL`
	ofFolder = `f.id = $3::bigint AND $2::bigint IS NOT NULL`
	fromAll  = ` FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN accounts a ON a.id = f.account_id LEFT JOIN users u ON u.id = a.owner_id `
)

// inTx runs fn in a read-only transaction in the given plan_cache_mode, with
// the settings of folderLookup if switched, and rolls it back.
func (w *folderWorld) inTx(mode string, switched bool, fn func(tx pgx.Tx)) {
	w.t.Helper()
	tx, err := w.c.BeginTx(w.ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	w.must(err)
	defer func() { _ = tx.Rollback(w.ctx) }()
	_, err = tx.Exec(w.ctx, `SELECT set_config('plan_cache_mode', $1, true), set_config('max_parallel_workers_per_gather', '0', true)`, mode)
	w.must(err)
	if switched {
		// Any plan is expensive enough for JIT compilation where it is on.
		_, err = tx.Exec(w.ctx, `SELECT set_config('jit_above_cost', '0', true)`)
		w.must(err)
		_, err = db.New(tx).SwitchFolderLookup(w.ctx)
		w.must(err)
	}
	fn(tx)
}

// asks are the batches the lookups are asked for, by name: of one message
// each, and of 100.
func (w *folderWorld) asks(tiny bool) map[string]ask {
	out := map[string]ask{}
	batch := func(names ...string) ask {
		a := ask{group: w.ids["group mine"], folder: w.folder}
		for _, n := range names {
			a.shas = append(a.shas, namedHash(n))
			a.stores = append(a.stores, w.stores["own1"])
		}
		return a
	}
	for _, n := range []string{hashUnknown, hashForeign, hashLateForeign, hashOwn, hashPopular, hashLatePopular} {
		out[n] = batch(n)
	}
	if tiny {
		return out
	}
	many := []string{hashPopular, hashLatePopular, hashForeign, hashLateForeign, hashUnknown, hashOwn}
	for i := range 94 {
		many = append(many, fmt.Sprintf("bulk%d", i+1))
	}
	out["100 messages"] = batch(many...)
	return out
}

// eachFolderLookup calls fn with what every query of folderQueries did, for
// every world, batch and plan mode, and with enable_indexscan off outside
// folderLookup.
func eachFolderLookup(t *testing.T, fn func(t *testing.T, w *folderWorld, query, what string, a ask, run lookupRun)) {
	for _, c := range folderSetups {
		t.Run(c.name, func(t *testing.T) {
			w := newFolderWorld(t, c)
			asks := w.asks(c.tiny)
			for _, indexscan := range []string{"on", "off"} {
				w.exec(`SET enable_indexscan = ` + indexscan)
				for _, mode := range planModes {
					for _, query := range folderQueries {
						for _, what := range slices.Sorted(maps.Keys(asks)) {
							a := asks[what]
							var run lookupRun
							w.inTx(mode, true, func(tx pgx.Tx) { run = w.measureOne(tx, a.lookup(t, query), mode) })
							fn(t, w, query, fmt.Sprintf("%s, %s, enable_indexscan %s", what, mode, indexscan), a, run)
						}
					}
				}
			}
		})
	}
}

// TestFolderLookupReadsOwnFoldersOnly: the five location lookups of a save
// read exactly the locations of their messages in the folders of the group,
// the account or the folder, however many copies others have, and
// FindReceivedLocation at most one envelope per location it found. Counted
// by PostgreSQL.
//
// Counter-proofs, each fails: each query in its form of before
// pklnx/archivum#266; in FindReceivedLocation EXISTS instead of the LATERAL
// subquery, and the LATERAL subquery without its OFFSET 0.
func TestFolderLookupReadsOwnFoldersOnly(t *testing.T) {
	found := map[string]bool{}
	eachFolderLookup(t, func(t *testing.T, w *folderWorld, query, what string, a ask, run lookupRun) {
		if query == "FindReceivedLocation" {
			a.shas = a.shas[:1]
		}
		var want int64
		w.must(w.c.QueryRow(w.ctx, `SELECT count(*)`+fromAll+`WHERE l.message_sha256 = ANY ($1::bpchar[]) AND `+inFolders[query],
			a.shas, a.group, a.folder).Scan(&want))
		found[query] = found[query] || want > 0
		got := run.counts
		if got["message_locations index entries"] != want || got["message_locations"] > want {
			t.Errorf("%s, %s: read %v, want the %d locations in the folders\n%s", query, what, got, want, run.text)
		}
		if got["envelopes index entries"] > want || got["envelopes"] > want || got["messages"] != 0 || got["messages index entries"] != 0 {
			t.Errorf("%s, %s: read %v, want at most %d envelopes and no message row\n%s", query, what, got, want, run.text)
		}
	})
	for _, query := range folderQueries {
		if !found[query] {
			t.Errorf("%s was asked for no message in its folders", query)
		}
	}
}

// TestFolderLookupPlan: the five location lookups find locations in one
// scan of message_locations_folder_sha_idx by folder and hash, scan no
// table, and are not compiled, with and without statistics, on a very small
// table, in both plan modes, and also where enable_indexscan is off outside
// folderLookup.
//
// Counter-proofs, each fails: drop the ORDER BY; folder_id = instead of
// = ANY in LocationsInFolder and FindReceivedLocation; leave jit,
// enable_indexscan, enable_seqscan or enable_sort out of
// SwitchFolderLookup. enable_incremental_sort:
// TestFolderLookupSettings.
func TestFolderLookupPlan(t *testing.T) {
	eachFolderLookup(t, func(t *testing.T, _ *folderWorld, query, what string, _ ask, run lookupRun) {
		if run.query != query {
			t.Fatalf("ran %s, want %s", run.query, query)
		}
		checkLookupPlan(t, what, run)
	})
}

// TestMessagesWithAttachmentReadsOwnStoresOnly: MessagesWithAttachment reads
// only the message rows of the stores it is given, with copies in many
// others, in both plan modes, with and without statistics.
//
// Counter-proofs, each fails: the plain join of before pklnx/archivum#266;
// the LATERAL subquery without its OFFSET 0.
func TestMessagesWithAttachmentReadsOwnStoresOnly(t *testing.T) {
	for _, c := range folderSetups[:3] {
		t.Run(c.name, func(t *testing.T) {
			w := newFolderWorld(t, c)
			for what, a := range w.asks(false) {
				var want int64
				w.must(w.c.QueryRow(w.ctx, `SELECT count(*) FROM messages WHERE sha256 = ANY ($1::bpchar[]) AND store_id = $2`,
					a.shas, w.stores["own1"]).Scan(&want))
				for _, mode := range planModes {
					var run lookupRun
					w.inTx(mode, false, func(tx pgx.Tx) { run = w.measureOne(tx, a.lookup(t, "MessagesWithAttachment"), mode) })
					if got := run.counts; got["messages index entries"] != want || got["messages"] != want || got["message_locations"] != 0 {
						t.Errorf("%s, %s: read %v, want the %d rows of the store\n%s", what, mode, got, want, run.text)
					}
				}
			}
		})
	}
}

// planSettings returns the server settings whose name decides plans, by
// name.
func planSettings(t *testing.T, ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) map[string]string {
	t.Helper()
	rows, err := q.Query(ctx, `SELECT name, setting FROM pg_settings WHERE name LIKE 'enable\_%' OR name LIKE 'jit%' OR category LIKE 'Query Tuning%'`)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	var name, value string
	if _, err := pgx.ForEachRow(rows, []any{&name, &value}, func() error { out[name] = value; return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestFolderLookupSettings: folderLookup switches exactly five plan settings
// for the lookup and sets the values from before again, whatever they were:
// after an answer and after "no rows" in the same transaction, after another
// error, which it returns as it is, with the rollback.
//
// Counter-proofs, each fails: leave enable_incremental_sort (or another
// setting) out of SwitchFolderLookup; leave out RestoreFolderLookup; run it
// only when the lookup returned no error.
func TestFolderLookupSettings(t *testing.T) {
	w := newOfflineWorld(t)
	during := map[string]string{"jit": "off", "enable_indexscan": "on", "enable_seqscan": "off", "enable_sort": "off", "enable_incremental_sort": "off"}
	for _, before := range []map[string]string{
		{"jit": "on", "enable_indexscan": "on", "enable_seqscan": "on", "enable_sort": "on", "enable_incremental_sort": "on"},
		{"jit": "on", "enable_indexscan": "off", "enable_seqscan": "on", "enable_sort": "on", "enable_incremental_sort": "on"},
		{"jit": "off", "enable_indexscan": "off", "enable_seqscan": "off", "enable_sort": "on", "enable_incremental_sort": "off"},
	} {
		for name, value := range before {
			w.exec(`SELECT set_config($1, $2, false)`, name, value)
		}
		outside := planSettings(t, w.ctx, w.c)
		want := maps.Clone(outside)
		maps.Copy(want, during)
		for what, c := range map[string]struct {
			sql string
			err func(error) bool
		}{
			"an answer": {`SELECT 7`, func(err error) bool { return err == nil }},
			"no rows":   {`SELECT 7 WHERE false`, func(err error) bool { return errors.Is(err, pgx.ErrNoRows) }},
			"an error":  {`SELECT 7 / 0`, func(err error) bool { return err != nil && strings.Contains(err.Error(), "division by zero") }},
		} {
			tx, err := w.c.Begin(w.ctx)
			w.must(err)
			got, err := store.FolderLookupForTest(w.ctx, db.New(tx), func() (int, error) {
				if in := planSettings(t, w.ctx, tx); !maps.Equal(in, want) {
					t.Errorf("before %v: the lookup runs with %v, want %v", before, in, want)
				}
				var n int
				err := tx.QueryRow(w.ctx, c.sql).Scan(&n)
				return n, err
			})
			if !c.err(err) || err == nil && got != 7 {
				t.Errorf("%s: %d %v", what, got, err)
			}
			if what != "an error" {
				if after := planSettings(t, w.ctx, tx); !maps.Equal(after, outside) {
					t.Errorf("before %v, after %s: %v, want %v", before, what, after, outside)
				}
			}
			w.must(tx.Rollback(w.ctx))
			if after := planSettings(t, w.ctx, w.c); !maps.Equal(after, outside) {
				t.Errorf("before %v, after %s and the rollback: %v, want %v", before, what, after, outside)
			}
		}
	}
}

// execModes are the ways pgx sends a query.
var execModes = []string{"cache_statement", "cache_describe", "describe_exec", "exec", "simple_protocol"}

// TestLocationInFolderSettings: LocationInFolder finds the location through
// message_locations_folder_sha_idx, with the plan settings of folderLookup
// although the connection has others, and leaves the connection as it was:
// after an answer, after an error of the lookup, and after it was cancelled
// while it waited for a lock or before it began. On a pool of one
// connection, in every mode in which pgx sends queries.
//
// Counter-proofs, each fails: leave SwitchFolderLookup out of the batch;
// let it set the session's settings (set_config with false); take its result
// for the lookup's.
func TestLocationInFolderSettings(t *testing.T) {
	w := newFolderWorld(t, folderSetups[3])
	locker := connect(t, w.url)
	for _, mode := range execModes {
		t.Run(mode, func(t *testing.T) {
			u, err := url.Parse(storetest.WithMaxConns(t, w.url, 1))
			w.must(err)
			q := u.Query()
			q.Set("default_query_exec_mode", mode)
			u.RawQuery = q.Encode()
			st, err := store.Open(w.ctx, u.String(), store.WithSessionSettings("SET enable_indexscan = off", "SET enable_bitmapscan = off"))
			w.must(err)
			defer st.Close()
			ctx, cancel := context.WithTimeout(w.ctx, testwait.Limit(t))
			defer cancel()
			const settings = `SELECT concat_ws(' ', current_setting('jit'), current_setting('enable_indexscan'), current_setting('enable_seqscan'),
				current_setting('enable_sort'), current_setting('enable_incremental_sort'))`
			setting := func() (s string) {
				t.Helper()
				w.must(st.QueryRowForTest(ctx, settings).Scan(&s))
				if n := st.AcquiredConnsForTest(); n != 0 {
					t.Errorf("%d connections in use", n)
				}
				return s
			}
			// scans are the scans of message_locations: whole, and through the
			// index by folder and hash. The pool's connection reports its own
			// when its next transaction ends.
			scans := func() (out string) {
				t.Helper()
				var void any
				w.must(st.QueryRowForTest(ctx, `SELECT pg_stat_force_next_flush()::text`).Scan(&void))
				w.must(locker.QueryRow(ctx, `SELECT t.seq_scan || ' ' || i.idx_scan FROM pg_stat_user_tables t JOIN pg_stat_user_indexes i USING (relid)
					WHERE t.relname = 'message_locations' AND i.indexrelname = 'message_locations_folder_sha_idx'`).Scan(&out))
				return out
			}
			before := setting()
			for n, want := range map[string]bool{hashPopular: true, hashForeign: false} {
				var seq, idx, seq2, idx2 int
				_, err := fmt.Sscan(scans(), &seq, &idx)
				w.must(err)
				if there, err := st.LocationInFolder(ctx, w.folder, namedHash(n)); err != nil || there != want {
					t.Errorf("%s: %v %v, want %v", n, there, err, want)
				}
				_, err = fmt.Sscan(scans(), &seq2, &idx2)
				w.must(err)
				if seq2 != seq || idx2 == idx {
					t.Errorf("%s: %d whole scans of the locations and %d of the index by folder and hash, want none and some", n, seq2-seq, idx2-idx)
				}
				if after := setting(); after != before {
					t.Errorf("%s: settings %q, before %q", n, after, before)
				}
			}
			// An error of the lookup.
			w.exec(`ALTER TABLE message_locations RENAME TO message_locations_away`)
			_, err = st.LocationInFolder(ctx, w.folder, namedHash(hashPopular))
			w.exec(`ALTER TABLE message_locations_away RENAME TO message_locations`)
			if err == nil {
				t.Error("no error without the table")
			}
			if after := setting(); after != before {
				t.Errorf("after an error: settings %q, before %q", after, before)
			}
			// Cancelled before it began, and while the lookup waits.
			gone, stop := context.WithCancel(ctx)
			stop()
			if _, err := st.LocationInFolder(gone, w.folder, namedHash(hashPopular)); !errors.Is(err, context.Canceled) {
				t.Errorf("cancelled before: %v", err)
			}
			tx, err := locker.Begin(ctx)
			w.must(err)
			_, err = tx.Exec(ctx, `LOCK TABLE message_locations IN ACCESS EXCLUSIVE MODE`)
			w.must(err)
			waiting, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			go func() {
				_, err := st.LocationInFolder(waiting, w.folder, namedHash(hashPopular))
				done <- err
			}()
			waitForLockWait(t, w.c, done)
			stop()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("cancelled while waiting: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("the cancelled lookup did not end")
			}
			w.must(tx.Rollback(ctx))
			if after := setting(); after != before {
				t.Errorf("after the cancelled lookups: settings %q, before %q", after, before)
			}
			if there, err := st.LocationInFolder(ctx, w.folder, namedHash(hashPopular)); err != nil || !there {
				t.Errorf("after the cancelled lookups: %v %v", there, err)
			}
		})
	}
}

// TestSavesUseFolderLookup: in every way of saving messages, into an account
// with content encryption and into one without, and in LostMessages, each of
// lookupQueries runs directly between the switching of the plan settings and
// their restoring, in one transaction, and nothing else runs with them. The
// check for one location in a folder sends the switching and the lookup, and
// nothing else, in one batch, which is a transaction of its own.
//
// Counter-proofs, each fails: call one of lookupQueries without
// folderLookup, for each of them; send the lookup of LocationInFolder
// outside the batch.
func TestSavesUseFolderLookup(t *testing.T) {
	// check returns the lookups among the statements.
	check := func(t *testing.T, sent []sentStatement) []string {
		t.Helper()
		var names, lookups []string
		for _, s := range sent {
			name := s.queryName()
			if name == "" {
				name = strings.Fields(s.sql)[0]
			}
			names = append(names, name)
		}
		at := func(i int) string {
			if i < 0 || i >= len(names) {
				return ""
			}
			return names[i]
		}
		open := false
		for i, name := range names {
			switch {
			case name == "begin":
				open = true
			case name == "commit" || name == "rollback":
				open = false
			case slices.Contains(lookupQueries, name):
				lookups = append(lookups, name)
				alone := at(i-2) == store.BatchStart && at(i+1) == store.BatchEnd
				if at(i-1) != "SwitchFolderLookup" || !alone && (at(i+1) != "RestoreFolderLookup" || !open) {
					t.Errorf("%s runs between %s and %s, in a transaction %v", name, at(i-1), at(i+1), open)
				}
			case name == "SwitchFolderLookup" && !slices.Contains(lookupQueries, at(i+1)):
				t.Errorf("%s runs with the settings of folderLookup", at(i+1))
			}
		}
		slices.Sort(lookups)
		return slices.Compact(lookups)
	}
	withText := func(n int) store.MessageMeta {
		m := offlineMeta(n)
		m.HasAttachment = true
		return m
	}
	// marked is a message deleted from the account and its group.
	marked := func(w *offlineWorld, account int64, m store.MessageMeta) {
		w.exec(`INSERT INTO deletion_runs (state, confirmed_at, finished_at) VALUES ('done', now(), now())`)
		w.exec(`INSERT INTO deleted_messages (sha256, size, message_seq, archived_at, retain_until, locations, run_id)
			SELECT $1, 1000, 1, '2010-03-05', '2011-12-31', 1, max(id) FROM deletion_runs`, m.SHA256)
		w.exec(`INSERT INTO deletion_marks (sha256, archived_at, account_ids, group_ids, run_id, tombstone_id)
			SELECT d.sha256, d.archived_at, ARRAY[a.id], ARRAY[u.group_id], d.run_id, d.id
			FROM deleted_messages d, accounts a JOIN users u ON u.id = a.owner_id WHERE d.sha256 = $1 AND a.id = $2`, m.SHA256, account)
	}
	want := map[string][]string{
		"SaveBatch":              {"AccountHeldMessages", "DeletionMarksOf", "GroupAttachmentTextOK", "GroupHasLocations"},
		"SaveFillBatch":          {"AccountHeldMessages", "DeletionMarksOf", "GroupAttachmentTextOK", "GroupHasLocations", "LocationsInFolder"},
		"SaveJournalImportBatch": {"AccountHeldMessages", "DeletionMarksOf", "GroupAttachmentTextOK", "GroupHasLocations", "LocationsInFolder"},
	}
	encrypt := func(w *hashWorld, st *store.Store, account int64) {
		st.SetContentKeys(storetest.ContentKeys(t))
		storetest.SetContentState(t, w.url, account, store.ContentOn)
	}
	// sealed counts the account's messages in the encrypted form.
	sealed := func(w *hashWorld, account int64) string {
		return w.str(`SELECT count(*) FROM messages m JOIN accounts a ON a.store_id = m.store_id WHERE a.id = $1 AND m.crypt_version > 0`, account)
	}
	for _, path := range newCountPaths {
		for _, encrypted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, encrypted %v", path.name, encrypted), func(t *testing.T) {
				w := &hashWorld{offlineWorld: newOfflineWorld(t)}
				st, sent := w.recording()
				var uid uint32
				target := path.target(t, st, w.user("alice"), &uid)
				if encrypted {
					encrypt(w, st, target.spare.AccountID)
				}
				saveAt(t, st, target.spare, &uid, []store.MessageMeta{withText(1)})
				marked(w.offlineWorld, target.spare.AccountID, offlineMeta(2))
				sent()
				target.save(t, []store.MessageMeta{withText(1), offlineMeta(2), withText(3)})
				if got := check(t, sent()); !slices.Equal(got, want[path.name]) {
					t.Errorf("lookups %v, want %v", got, want[path.name])
				}
				if n := sealed(w, target.spare.AccountID); (n != "0") != encrypted {
					t.Errorf("%s messages in the encrypted form", n)
				}
			})
		}
	}
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("ReceiveMessage, encrypted %v", encrypted), func(t *testing.T) {
			w := &hashWorld{offlineWorld: newOfflineWorld(t)}
			st, sent := w.recording()
			alice := w.user("alice")
			acc := w.journal(alice, "journal")
			if encrypted {
				encrypt(w, st, acc.ID)
			}
			var uid uint32
			saveAt(t, st, ownedFolder(t, st, alice, "journal", "Old"), &uid, []store.MessageMeta{withText(1)})
			marked(w.offlineWorld, acc.ID, offlineMeta(2))
			var got []string
			for _, m := range []store.MessageMeta{withText(1), offlineMeta(2), withText(3), withText(3)} {
				sent()
				env := store.Envelope{MailFrom: "sender@example.com", RcptTo: []string{"b@example.com"}, ReceivedAt: time.Now()}
				if _, err := st.ReceiveMessage(w.ctx, acc.ID, m, env, present); err != nil {
					t.Fatal(err)
				}
				got = append(got, check(t, sent())...)
			}
			slices.Sort(got)
			if got, want := slices.Compact(got), []string{"DeletionMarksOf", "FindReceivedLocation", "GroupAttachmentTextOK", "GroupHasLocations"}; !slices.Equal(got, want) {
				t.Errorf("lookups %v, want %v", got, want)
			}
			if n := sealed(w, acc.ID); (n != "0") != encrypted {
				t.Errorf("%s messages in the encrypted form", n)
			}
		})
	}
	t.Run("LocationInFolder", func(t *testing.T) {
		w := &hashWorld{offlineWorld: newOfflineWorld(t)}
		_, inbox := w.imap(w.user("alice"), "mail")
		w.save(inbox, 1)
		st, sent := w.recording()
		for n, want := range map[int]bool{1: true, 2: false} {
			if there, err := st.LocationInFolder(w.ctx, inbox.ID, offlineMeta(n).SHA256); err != nil || there != want {
				t.Errorf("message %d: %v %v, want %v", n, there, err, want)
			}
			all := sent()
			if got := check(t, all); !slices.Equal(got, []string{"LocationsInFolder"}) || len(all) != 4 {
				t.Errorf("lookups %v in %+v, want one batch of two statements", got, all)
			}
		}
	})
	t.Run("LostMessages", func(t *testing.T) {
		w := &hashWorld{offlineWorld: newOfflineWorld(t)}
		acc, _ := w.imap(w.user("alice"), "mail")
		st, sent := w.recording()
		if _, err := st.LostMessages(w.ctx, acc.ID, 1, nil); err != nil {
			t.Fatal(err)
		}
		if got := check(t, sent()); !slices.Equal(got, []string{"LostMessages"}) {
			t.Errorf("lookups %v", got)
		}
	})
}

// plainForms are the lookups written plainly, for the hashes $1, their
// stores $2, the group $3 and the folder $4.
var plainForms = map[string]string{
	"GroupHasLocations": `SELECT DISTINCT l.message_sha256::text` + fromAll + `
		WHERE l.message_sha256 = ANY ($1::bpchar[]) AND coalesce(u.group_id, 0) = $3::bigint AND ($2::bigint[], $4::bigint) IS NOT NULL`,
	"GroupAttachmentTextOK": `SELECT DISTINCT l.message_sha256::text` + fromAll + `
		JOIN unnest($1::bpchar[], $2::bigint[]) k (sha, store_id) ON k.sha = l.message_sha256 AND k.store_id = l.store_id
		WHERE l.attachment_text_ok AND coalesce(u.group_id, 0) = $3::bigint AND $4::bigint IS NOT NULL`,
	"AccountHeldMessages": `SELECT DISTINCT l.message_sha256::text` + fromAll + `
		WHERE l.message_sha256 = ANY ($1::bpchar[]) AND a.id = (SELECT account_id FROM folders WHERE id = $4::bigint) AND ($2::bigint[], $3::bigint) IS NOT NULL`,
	"LocationsInFolder": `SELECT DISTINCT l.message_sha256::text` + fromAll + `
		WHERE l.message_sha256 = ANY ($1::bpchar[]) AND f.id = $4::bigint AND ($2::bigint[], $3::bigint) IS NOT NULL`,
	"FindReceivedLocation": `SELECT l.id, l.uid, l.store_id FROM message_locations l JOIN envelopes e ON e.location_id = l.id
		WHERE l.message_sha256 = ($1::bpchar[])[1] AND l.folder_id = $4::bigint AND ($2::bigint[], $3::bigint) IS NOT NULL ORDER BY l.id LIMIT 1`,
	"MessagesWithAttachment": `SELECT m.sha256::text, m.has_attachment FROM messages m
		JOIN unnest($1::bpchar[], $2::bigint[]) k (sha, store_id) ON k.sha = m.sha256 AND k.store_id = m.store_id WHERE ($3::bigint, $4::bigint) IS NOT NULL`,
}

// TestFolderLookupAnswers: the lookups answer as their plain forms do, for a
// hash twice in a batch, an empty batch, groups with and without the
// message, a group without accounts, group 0, gone locations, copies in
// several stores of which one shows the attachment text, and several
// locations of a message in one folder of which some have an envelope.
//
// Counter-proofs, each fails: drop the store from the join of
// GroupAttachmentTextOK; drop attachment_text_ok there; drop the last
// ORDER BY in FindReceivedLocation.
func TestFolderLookupAnswers(t *testing.T) {
	w := newFolderWorld(t, folderSetups[0])
	w.store(`SELECT 'gone', 'own1', 'f1' UNION ALL SELECT 'textless', a, 'f1' FROM unnest(ARRAY['own1', 'own2']) a
		UNION ALL SELECT 'filled', 'own1', 'f1'`)
	w.exec(`UPDATE messages SET has_attachment = false WHERE sha256 = $1`, namedHash(hashOwn))
	w.exec(`UPDATE message_locations SET gone_at = now() WHERE message_sha256 = $1`, namedHash("gone"))
	w.exec(`UPDATE message_locations SET attachment_text_ok = false WHERE message_sha256 = $1 AND store_id = $2`, namedHash("textless"), w.stores["own1"])
	// Four locations of one message in one folder, stored in the reverse
	// order of their ids; the first one has no envelope.
	w.exec(`SET session_replication_role = replica`)
	w.exec(`INSERT INTO messages (sha256, store_id, size, stored_path) VALUES ($1, $2, 1, 'x')`, namedHash("several"), w.stores["own1"])
	for i := 4; i > 0; i-- {
		w.exec(`INSERT INTO message_locations (id, message_sha256, store_id, folder_id, uidvalidity, uid) VALUES ($1, $2, $3, $4, 1, $1)`,
			1000000+i, namedHash("several"), w.stores["own1"], w.folder)
	}
	w.exec(`INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, addr_keys) SELECT id, 'a@example.com', '{b@example.com}', 'b@example.com', '{b@example.com}'
		FROM message_locations WHERE message_sha256 = $1 AND id > 1000001`, namedHash("several"))
	w.exec(`RESET session_replication_role`)

	answer := func(tx pgx.Tx, sql string, args ...any) []string {
		t.Helper()
		rows, err := tx.Query(w.ctx, sql, args...)
		w.must(err)
		out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
			v, err := r.Values()
			return fmt.Sprint(v...), err
		})
		w.must(err)
		slices.Sort(out)
		return out
	}
	single := []string{hashUnknown, hashForeign, hashOwn, hashPopular, "gone", "textless", "filled", "several"}
	batches := [][]string{{}, {hashOwn, hashOwn, hashPopular, hashPopular}, append(slices.Clone(single), "bulk3", "bulk4", "bulk6")}
	for _, n := range single {
		batches = append(batches, []string{n})
	}
	found := map[string]bool{}
	for _, names := range batches {
		for _, account := range []string{"own1", "own2", "mate", "free", "other1"} {
			for _, group := range []string{"group mine", "group theirs", "group empty", "group 0"} {
				a := ask{group: w.ids[group], shas: []string{}, stores: []int64{}} // group 0 is not in ids
				w.must(w.c.QueryRow(w.ctx, `SELECT id FROM folders WHERE account_id = $1 AND name = 'f1'`, w.ids[account]).Scan(&a.folder))
				for _, n := range names {
					a.shas, a.stores = append(a.shas, namedHash(n)), append(a.stores, w.stores[account])
				}
				for query, plain := range plainForms {
					if query == "FindReceivedLocation" && len(names) == 0 {
						continue
					}
					s := a.lookup(t, query)
					var got, want []string
					w.inTx("auto", query != "MessagesWithAttachment", func(tx pgx.Tx) { got = answer(tx, s.sql, s.args...) })
					w.inTx("auto", false, func(tx pgx.Tx) { want = answer(tx, plain, a.shas, a.stores, a.group, a.folder) })
					if !slices.Equal(got, want) {
						t.Errorf("%s of %v for %s and %s: %v, want %v", query, names, account, group, got, want)
					}
					found[query] = found[query] || len(want) > 0
				}
			}
		}
	}
	if len(found) != len(plainForms) || slices.Contains(slices.Collect(maps.Values(found)), false) {
		t.Errorf("lookups with an answer: %v", found)
	}
}

// storeCalls returns, for every function of the package by name, the names
// of what it selects or calls.
func storeCalls(t *testing.T) map[string][]string {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fn := call.Fun.(type) {
				case *ast.Ident:
					out[fd.Name.Name] = append(out[fd.Name.Name], fn.Name)
				case *ast.SelectorExpr:
					out[fd.Name.Name] = append(out[fd.Name.Name], fn.Sel.Name)
				}
				return true
			})
		}
	}
	return out
}

// TestSaveHashQueriesListed: every query that a save, or a check before one,
// can send and that compares the hash of a location, a message row, a
// holding or a deletion record with a value from outside the tables is on
// this list, with what it looks up by. A new one has to look up by the
// folders of the account or its group, by the hash together with the store,
// or by the account and the group.
//
// Counter-proofs, each fails: take a query off the list; add a query that
// looks a location up by its hash to a save.
func TestSaveHashQueriesListed(t *testing.T) {
	const (
		byGroup   = "by the folders of the account's group and the hash (folderLookup)"
		byAccount = "by the folders of the account and the hash (folderLookup)"
		byFolder  = "by the folder and the hash (folderLookup)"
		byStore   = "by the hash and the store"
	)
	listed := map[string]string{
		"GroupHasLocations": byGroup, "GroupAttachmentTextOK": byGroup,
		"AccountHeldMessages": byAccount,
		"LocationsInFolder":   byFolder, "FindReceivedLocation": byFolder,
		"MessagesWithAttachment": byStore, "StoreLookup": byStore,
		"StoreHoldingsOf": byStore,
		"DeletionMarksOf": "by the account or its group and the hash (folderLookup), message rows by the hash and the store",
	}
	queries := map[string]string{}
	paths, err := filepath.Glob("queries/*.sql")
	if err != nil || len(paths) == 0 {
		t.Fatal(paths, err)
	}
	for _, p := range paths {
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range strings.Split(string(src), "-- name: ")[1:] {
			queries[strings.Fields(q)[0]] = sqlComment.ReplaceAllString(q, "")
		}
	}
	calls := storeCalls(t)
	reached := map[string]bool{}
	todo := []string{"SaveBatch", "SaveFillBatch", "SaveJournalImportBatch", "ReceiveMessage", "LocationInFolder", "Find"}
	for len(todo) > 0 {
		name := todo[0]
		todo = todo[1:]
		if reached[name] {
			continue
		}
		reached[name] = true
		// A query and a method of the store can have one name; both count.
		todo = append(todo, calls[name]...)
	}
	copies := regexp.MustCompile(`(?i)\b(?:FROM|JOIN|UPDATE|USING)\s+(?:messages|message_locations|store_holdings|deletion_mark_keys|deletion_marks|deleted_messages)\b`)
	for name, q := range queries {
		is := reached[name] && copies.MatchString(q) && comparesHash(q)
		if _, ok := listed[name]; ok != is {
			t.Errorf("%s: listed %v, a lookup of a save by hash %v", name, ok, is)
		}
		delete(listed, name)
	}
	for name := range listed {
		t.Errorf("%s is listed, but no query", name)
	}
}
