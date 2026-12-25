package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// The lookups by message hash (pklnx/archivum#262): the message view, raw,
// attachments and the files of an offline copy read only the locations in
// the folders of the scope. The tests record the statements the store sends
// and run them again on a connection of their own, with PostgreSQL's
// counters and plans.

// hashCopies is how many accounts of others hold a message with copies
// elsewhere: more than the reader has folders, so that a plan through the
// hash shows in the rows read.
const hashCopies = 40

// The messages of hashWorld, by name.
const (
	hashUnknown     = "unknown"     // nobody has it
	hashForeign     = "foreign"     // only others have it
	hashLateForeign = "lateforeign" // the same, stored after ANALYZE
	hashOwn         = "own"         // the reader alone has it
	hashPopular     = "popular"     // the reader and others have it
	hashLatePopular = "latepopular" // the same, stored after ANALYZE
	hashShared      = "shared"      // in the account shared with the reader, in its granted folder
	hashUngranted   = "ungranted"   // there, in the other folder
)

func namedHash(name string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(name))) }

// hashWorld is an archive of one customer group, seeded in SQL: a reader
// with two accounts of three folders, an account of another user that is
// shared with them, and hashCopies accounts of others with one folder each.
type hashWorld struct {
	*offlineWorld
	reader, device int64
	scopes         map[string]store.Scope
}

// newHashWorld seeds the world. dedup: the group has one store instead of
// one per account. analyzed: the tables have statistics, from before the
// late messages came; without, none has any, and autovacuum adds none.
func newHashWorld(t *testing.T, dedup, analyzed bool) *hashWorld {
	t.Helper()
	w := &hashWorld{offlineWorld: newOfflineWorld(t)}
	for _, table := range strings.Fields(w.str(`SELECT string_agg(format('%I', relname), ' ') FROM pg_class WHERE relkind = 'r' AND relnamespace = 'public'::regnamespace`)) {
		w.exec(`ALTER TABLE ` + table + ` SET (autovacuum_enabled = false)`)
	}
	w.exec(`INSERT INTO customer_groups (name, deduplicate) VALUES ('hash', $1)`, dedup)
	w.exec(`INSERT INTO users (name, password_hash, group_id) SELECT n, 'x', g.id FROM customer_groups g, unnest(ARRAY['reader', 'sharer', 'others']) n WHERE g.name = 'hash'`)
	w.exec(`INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
		SELECT x.name, 'h', 993, 'tls', 'u', '\x00', u.id
		FROM (SELECT 'reader' AS owner, 'own' || i AS name FROM generate_series(1, 2) i
		      UNION ALL SELECT 'sharer', 'shared'
		      UNION ALL SELECT 'others', 'other' || i FROM generate_series(1, $1::int) i) x
		JOIN users u ON u.name = x.owner`, hashCopies)
	w.exec(`INSERT INTO folders (account_id, name, uidvalidity)
		SELECT a.id, 'f' || i, 1 FROM accounts a, generate_series(1, 3) i WHERE a.name LIKE 'own%' OR a.name = 'shared' OR i = 1`)
	w.exec(`INSERT INTO account_shares (account_id, user_id) SELECT a.id, u.id FROM accounts a, users u WHERE a.name = 'shared' AND u.name = 'reader'`)
	// Bulk mail that one folder holds each, so that a hash is rare.
	w.store(`SELECT 'bulk' || i, CASE WHEN i % 3 = 0 THEN 'own' || (i % 2 + 1) ELSE 'other' || (i % 40 + 1) END, 'f1' FROM generate_series(1, 3000) i`)
	w.store(`SELECT 'own', 'own1', 'f1' UNION ALL SELECT 'popular', 'own1', 'f1'
		UNION ALL SELECT 'shared', 'shared', 'f1' UNION ALL SELECT 'ungranted', 'shared', 'f2'
		UNION ALL SELECT h, 'other' || i, 'f1' FROM unnest(ARRAY['popular', 'foreign']) h, generate_series(1, 40) i`)
	w.exec(`SET session_replication_role = replica`)
	w.exec(`INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, received_at, addr_keys)
		SELECT id, 'a@example.com', '{b@example.com}', 'b@example.com', '2024-06-01', '{b@example.com}'
		FROM message_locations WHERE message_sha256 = $1`, namedHash(hashShared))
	w.exec(`RESET session_replication_role`)
	w.deepenFolderIndex()
	if analyzed {
		w.exec(`VACUUM ANALYZE`)
	} else if n := w.str(`SELECT count(*) FROM pg_statistic s JOIN pg_class c ON c.oid = s.starelid WHERE c.relname IN ('messages', 'message_locations', 'folders')`); n != "0" {
		t.Fatalf("%s columns have statistics, want none", n)
	}
	w.store(`SELECT 'latepopular', 'own1', 'f1'
		UNION ALL SELECT h, 'other' || i, 'f1' FROM unnest(ARRAY['latepopular', 'lateforeign']) h, generate_series(1, 40) i`)

	w.must(w.c.QueryRow(w.ctx, `SELECT id FROM users WHERE name = 'reader'`).Scan(&w.reader))
	w.device = w.offlineWorld.device(w.reader)
	w.exec(`UPDATE devices SET scopes = '{read,annotate}' WHERE id = $1`, w.device)
	full := storetest.Viewer(t, w.st, w.reader)
	if len(full.Accounts) != 3 {
		t.Fatalf("scope %+v", full)
	}
	ids := map[string]int64{}
	for _, a := range full.Accounts {
		ids[a.Name] = a.ID
	}
	granted := func(account string) []int64 {
		var id int64
		w.must(w.c.QueryRow(w.ctx, `SELECT id FROM folders WHERE account_id = $1 AND name = 'f1'`, ids[account]).Scan(&id))
		return []int64{id}
	}
	from, until := day("2024-01-01T00:00:00Z"), day("2025-01-01T00:00:00Z")
	address := full
	address.Accounts = slices.Clone(full.Accounts)
	for i, a := range address.Accounts {
		if a.Name == "shared" {
			address.Accounts[i].Folders = []int64{}
			address.Accounts[i].Addresses = []store.ScopeAddress{{Address: "b@example.com", From: from, Until: until}}
		}
	}
	w.scopes = map[string]store.Scope{
		"whole accounts":     full,
		"folders and period": full.Restrict(map[int64][]int64{ids["own1"]: granted("own1"), ids["shared"]: granted("shared")}, &from, &until),
		"by address":         address,
	}
	return w
}

// deepenFolderIndex gives the index over (folder, hash) a level more than
// the one over the hash, as in a large archive: a probe of it then looks
// dearer to the planner than one by the hash.
func (w *hashWorld) deepenFolderIndex() {
	w.t.Helper()
	w.exec(`ALTER INDEX message_locations_folder_sha_idx SET (fillfactor = 10)`)
	w.exec(`REINDEX INDEX message_locations_folder_sha_idx`)
	w.exec(`REINDEX INDEX message_locations_sha_idx`)
	w.exec(`CREATE EXTENSION pageinspect`)
	if got := w.str(`SELECT (bt_metap('message_locations_folder_sha_idx')).level - (bt_metap('message_locations_sha_idx')).level`); got != "1" {
		w.t.Fatalf("the folder index is %s levels deeper than the hash index, want 1", got)
	}
}

// store adds a location for each row (message, account, folder) of rows,
// and the message in each store that has one. Each is its own thread.
func (w *hashWorld) store(rows string) {
	w.t.Helper()
	w.mail(`SELECT r.name, r.account, r.folder, r.name, NULL::text, '{}'::text[], timestamptz '2024-06-01' FROM (` + rows + `) r (name, account, folder)`)
}

// mail is store with the message's Message-ID, In-Reply-To, References and
// date in each row; the thread ID follows archive.threadID.
func (w *hashWorld) mail(rows string) {
	w.t.Helper()
	w.exec(`SET session_replication_role = replica`)
	w.exec(`CREATE TEMP TABLE hash_seed AS
		SELECT encode(sha256(r.name::bytea), 'hex') AS sha, r.*, a.store_id, f.id AS folder_id, row_number() OVER () AS n
		FROM (` + rows + `) r (name, account, folder, mid, irt, refs, sent) JOIN accounts a ON a.name = r.account JOIN folders f ON f.account_id = a.id AND f.name = r.folder`)
	w.exec(`INSERT INTO messages (sha256, store_id, size, stored_path, subject, message_id, in_reply_to, reference_ids, thread_id, sent_at, index_version)
		SELECT DISTINCT sha, store_id, 1000, 'x', name, mid, irt, refs, COALESCE(refs[1], irt, mid), sent, 3 FROM hash_seed`)
	w.exec(`INSERT INTO message_locations (message_sha256, store_id, folder_id, uidvalidity, uid, attachment_text_ok)
		SELECT sha, store_id, folder_id, 1, (SELECT coalesce(max(uid), 0) FROM message_locations) + n, true FROM hash_seed`)
	w.exec(`DROP TABLE hash_seed`)
	w.exec(`RESET session_replication_role`)
}

type sentStatement struct {
	sql  string
	args []any
}

// recording opens a second store on the world's database and returns it
// with a function that returns what it sent since the last call.
func (w *hashWorld) recording() (*store.Store, func() []sentStatement) {
	w.t.Helper()
	var sent []sentStatement
	st, err := store.Open(w.ctx, w.url, store.WithQueryStartArgsHook(func(sql string, args []any) {
		sent = append(sent, sentStatement{sql, args})
	}))
	w.must(err)
	w.t.Cleanup(st.Close)
	return st, func() []sentStatement { out := sent; sent = nil; return out }
}

// queryName is the name sqlc gives a statement, "" for any other.
func (s sentStatement) queryName() string {
	name, ok := strings.CutPrefix(s.sql, "-- name: ")
	if !ok {
		return ""
	}
	return strings.Fields(name)[0]
}

// withHash is the statement asked for other hashes instead of own's.
func (s sentStatement) withHash(shas ...string) sentStatement {
	args := slices.Clone(s.args)
	for i, a := range args {
		switch a := a.(type) {
		case string:
			if a == namedHash(hashOwn) {
				args[i] = shas[0]
			}
		case []string:
			if len(a) == 1 && a[0] == namedHash(hashOwn) {
				args[i] = shas
			}
		}
	}
	return sentStatement{s.sql, args}
}

// lookups are the operations that look a message up by its hash in a scope,
// each with the statements it sends for hashOwn, from the transaction's
// begin to its end.
func (w *hashWorld) lookups(sc store.Scope, offline bool) map[string][]sentStatement {
	w.t.Helper()
	st, sent := w.recording()
	out := map[string][]sentStatement{}
	d, err := st.GetMessageDetail(w.ctx, sc, namedHash(hashOwn))
	w.must(err)
	if len(d.Locations) != 1 {
		w.t.Fatalf("locations of the own message: %+v", d.Locations)
	}
	out["message"] = sent()
	if offline {
		files, err := st.OfflineFiles(w.ctx, w.reader, w.device, []string{namedHash(hashOwn)})
		w.must(err)
		if len(files) != 1 {
			w.t.Fatalf("offline files: %+v", files)
		}
		out["offline files"] = sent()
		if _, err := st.Annotations(w.ctx, w.reader, []string{namedHash(hashOwn)}); err != nil {
			w.t.Fatal(err)
		}
		out["tags and notes"] = sent()
		// The feed, for a changed entry on the message.
		feed := w.feedOf(st)
		p, err := feed.Changes(w.ctx, w.reader, w.device, "")
		w.must(err)
		w.exec(`INSERT INTO offline_changes (kind, user_id, sha256) VALUES (4, $1, $2)`, w.reader, namedHash(hashOwn))
		w.settled()
		sent()
		if p, err = feed.Changes(w.ctx, w.reader, w.device, p.Cursor); err != nil || len(p.Locations) != 1 {
			w.t.Fatalf("the feed: %+v %v", p, err)
		}
		changes := sent()
		out["changed tags and notes"] = changes[:slices.IndexFunc(changes, func(s sentStatement) bool { return s.sql == "commit" })+1]
	}
	// The message a conversation is asked for.
	_, err = st.GetConversation(w.ctx, sc, namedHash(hashOwn))
	w.must(err)
	all := sent()
	end := slices.IndexFunc(all, func(s sentStatement) bool { return s.sql == "rollback" })
	if end < 0 {
		w.t.Fatalf("the conversation looked its message up outside a transaction: %+v", all)
	}
	out["message of a conversation"] = all[:end+1]
	return out
}

// hashQueries are the statements of the lookups that take the hash.
var hashQueries = []string{"GetMessageSummary", "ListLocations", "OfflineFiles", "VisibleHashes", "OfflineHashLocations"}

// manyHashes are those that take a list of them, in one scan.
var manyHashes = []string{"OfflineFiles", "VisibleHashes", "OfflineHashLocations"}

// lookupRun is what one statement did: its plan and the rows and index
// entries PostgreSQL counted.
type lookupRun struct {
	query  string
	plan   map[string]any
	text   string
	counts map[string]int64
}

// replay runs the statements of an operation again, in one transaction of
// the same kind and in the given plan_cache_mode, for shas instead of
// hashOwn, and returns what those that take the hash did.
func (w *hashWorld) replay(sent []sentStatement, mode string, shas ...string) []lookupRun {
	w.t.Helper()
	other := make([]sentStatement, len(sent))
	for i, s := range sent {
		other[i] = s
		if slices.Contains(hashQueries, s.queryName()) {
			other[i] = s.withHash(shas...)
		}
	}
	return w.measure(other, mode, hashQueries...)
}

// measure runs statements in one read-only transaction, in the given
// plan_cache_mode, and returns what the named queries did. In the mode auto,
// PostgreSQL's default, each of them has run seven times before, so that it
// has chosen between a plan for the values and the generic one.
func (w *hashWorld) measure(sent []sentStatement, mode string, queries ...string) []lookupRun {
	t, ctx := w.t, w.ctx
	t.Helper()
	tx, err := w.c.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	w.must(err)
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// Any plan is expensive enough for JIT compilation where it is on.
	exec(`SELECT set_config('plan_cache_mode', $1, true), set_config('max_parallel_workers_per_gather', '0', true),
		set_config('jit_above_cost', '0', true)`, mode)
	var out []lookupRun
	for _, s := range sent {
		if strings.HasPrefix(s.sql, "begin") || s.sql == "rollback" || s.sql == "commit" {
			continue
		}
		name := s.queryName()
		if !slices.Contains(queries, name) {
			exec(s.sql, s.args...)
			continue
		}
		// Said here too, for a server without JIT support.
		var jit string
		w.must(tx.QueryRow(ctx, `SELECT current_setting('jit')`).Scan(&jit))
		if jit != "off" {
			t.Errorf("%s runs with jit %s", name, jit)
		}
		out = append(out, w.measureOne(tx, s, mode))
	}
	return out
}

// measureOne runs one statement in tx, whose plan_cache_mode is mode, and
// returns its plan and what it read. The mode auto is as in measure.
func (w *hashWorld) measureOne(tx pgx.Tx, s sentStatement, mode string) lookupRun {
	t, ctx := w.t, w.ctx
	t.Helper()
	sd, err := tx.Prepare(ctx, "hash_lookup", s.sql)
	w.must(err)
	// EXPLAIN EXECUTE takes no parameters: the values as literals.
	literals := make([]string, len(s.args))
	for i, a := range s.args {
		b, err := w.c.TypeMap().Encode(sd.ParamOIDs[i], pgx.TextFormatCode, a, []byte{})
		w.must(err)
		literals[i] = "NULL"
		if b != nil {
			literals[i] = "'" + strings.ReplaceAll(string(b), "'", "''") + "'"
		}
	}
	execute := "EXECUTE hash_lookup(" + strings.Join(literals, ", ") + ")"
	explain := func(options string) ([]byte, map[string]int64) {
		t.Helper()
		before := w.counters(tx)
		var raw []byte
		w.must(tx.QueryRow(ctx, "EXPLAIN ("+options+"FORMAT JSON) "+execute, pgx.QueryExecModeSimpleProtocol).Scan(&raw))
		counts := w.counters(tx)
		for k, n := range before {
			counts[k] -= n
		}
		return raw, counts
	}
	if mode == "auto" {
		for range 7 {
			if _, err := tx.Exec(ctx, execute, pgx.QueryExecModeSimpleProtocol); err != nil {
				t.Fatalf("%s: %v", s.queryName(), err)
			}
		}
	}
	// The planner looks up the ends of an index itself, whatever the
	// hash is. Its reads are taken off: those of a second EXPLAIN, since
	// the first one also makes the generic plan, which then stays.
	explain("")
	_, planning := explain("")
	raw, counts := explain("ANALYZE, ")
	run := lookupRun{query: s.queryName(), text: string(raw), counts: counts}
	for k, n := range planning {
		run.counts[k] -= n
	}
	var generic bool
	w.must(tx.QueryRow(ctx, `SELECT generic_plans > 0 FROM pg_prepared_statements WHERE name = 'hash_lookup'`).Scan(&generic))
	if mode != "auto" && generic != (mode == "force_generic_plan") {
		t.Fatalf("%s: generic plan %v in mode %s:\n%s", run.query, generic, mode, raw)
	}
	w.must(w.c.Deallocate(ctx, "hash_lookup"))
	var plans []map[string]any
	w.must(json.Unmarshal(raw, &plans))
	run.plan = plans[0]
	return run
}

// countedTables are the tables whose rows counters counts.
var countedTables = []string{"messages", "message_locations", "envelopes", "deletion_mark_keys", "deletion_marks", "deleted_messages", "store_holdings"}

// counters are the transaction's rows read of each of countedTables, and
// the entries read of its indexes.
func (w *hashWorld) counters(tx pgx.Tx) map[string]int64 {
	w.t.Helper()
	rows, err := tx.Query(w.ctx, `
		SELECT relname::text, coalesce(seq_tup_read, 0) + coalesce(idx_tup_fetch, 0) FROM pg_stat_xact_user_tables WHERE relname = ANY ($1)
		UNION ALL
		SELECT c.relname || ' index entries', sum(pg_stat_get_xact_tuples_returned(i.indexrelid))::bigint
		FROM pg_index i JOIN pg_class c ON c.oid = i.indrelid WHERE c.relname = ANY ($1) GROUP BY 1`, countedTables)
	w.must(err)
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		w.must(rows.Scan(&k, &n))
		out[k] = n
	}
	w.must(rows.Err())
	return out
}

var planModes = []string{"force_custom_plan", "force_generic_plan"}

// eachLookup calls fn for every operation, scope and plan mode of a world.
func (w *hashWorld) eachLookup(fn func(t *testing.T, sent []sentStatement, scope, mode string)) {
	for _, scope := range slices.Sorted(maps.Keys(w.scopes)) {
		// An offline copy takes whole accounts only.
		for op, sent := range w.lookups(w.scopes[scope], scope == "whole accounts") {
			for _, mode := range planModes {
				outer := w.t
				outer.Run(scope+"/"+op+"/"+mode, func(t *testing.T) {
					w.t = t
					defer func() { w.t = outer }()
					fn(t, sent, scope, mode)
				})
			}
		}
	}
}

// eachHashWorld calls fn with a world for each store layout with
// statistics, and with one without.
func eachHashWorld(t *testing.T, fn func(w *hashWorld)) {
	for _, c := range []struct{ dedup, analyzed bool }{{false, true}, {true, true}, {false, false}} {
		t.Run(fmt.Sprintf("group store %v, statistics %v", c.dedup, c.analyzed), func(t *testing.T) {
			fn(newHashWorld(t, c.dedup, c.analyzed))
		})
	}
}

// TestHashLookupReadsScopeOnly: a lookup by hash reads no location and no
// message row for a message that nobody or only others have, and for a
// message of the reader as much with copies elsewhere as without. Counted
// by PostgreSQL, in both plan modes.
//
// Counter-proofs: each query in its form of before pklnx/archivum#262, by
// the hash alone (GetMessageSummary: the EXISTS on the row; ListLocations:
// message_sha256 = the hash; OfflineFiles: message_sha256 = ANY (hashes)):
// each fails here and in TestHashLookupPlan. VisibleHashes or
// OfflineHashLocations without its folder condition: fails.
func TestHashLookupReadsScopeOnly(t *testing.T) {
	eachHashWorld(t, func(w *hashWorld) {
		w.eachLookup(func(t *testing.T, sent []sentStatement, scope, mode string) {
			for _, sha := range []string{hashUnknown, hashForeign, hashLateForeign} {
				for _, run := range w.replay(sent, mode, namedHash(sha)) {
					for what, n := range run.counts {
						if n != 0 {
							t.Errorf("%s, %s: read %d %s, want none", sha, run.query, n, what)
						}
					}
				}
			}
			own := w.replay(sent, mode, namedHash(hashOwn))
			for _, sha := range []string{hashPopular, hashLatePopular} {
				for i, run := range w.replay(sent, mode, namedHash(sha)) {
					if own[i].counts["message_locations"] == 0 || !maps.Equal(run.counts, own[i].counts) {
						t.Errorf("%s, %s: read %v, without copies elsewhere %v", sha, run.query, run.counts, own[i].counts)
					}
				}
			}
			if scope == "whole accounts" {
				return
			}
			// Of the shared account, what the grant leaves out: a folder is
			// not searched, and access by address decides on the location.
			for _, run := range w.replay(sent, mode, namedHash(hashUngranted)) {
				want := int64(0)
				if scope == "by address" {
					want = 1
				}
				if n := run.counts["message_locations"]; n != want || run.counts["messages"] != 0 {
					t.Errorf("not granted, %s: read %v, want %d locations and no message", run.query, run.counts, want)
				}
			}
		})
	})
}

// TestHashLookupPlan: the lookups find locations only through
// message_locations_folder_sha_idx, by folder and hash, or by primary key
// for those already found, read message rows by hash and store, scan no
// table, and do the same work for a message nobody has as for one only
// others have. The queries of manyHashes read their folders and hashes in
// one scan. The hashes are unknown, frequent in the statistics, or stored in many places
// after them; in both plan modes, with and without statistics.
//
// Counter-proofs: compare with the parameter instead of the value from
// unnest: fails for the unknown and the late hash in the custom plan; "="
// instead of the range: fails; drop the ORDER BY in OfflineFiles,
// VisibleHashes or OfflineHashLocations: fails; leave out LocalHashLookup
// in annotationChanges: fails; drop from LocalHashLookup the sort settings, enable_seqscan or jit:
// fails each time; leave out LocalHashLookup in
// hashLookup or in Store.OfflineFiles: fails.
func TestHashLookupPlan(t *testing.T) {
	eachHashWorld(t, func(w *hashWorld) {
		w.eachLookup(func(t *testing.T, sent []sentStatement, _, mode string) {
			work := map[string][]string{}
			for _, sha := range []string{hashUnknown, hashForeign, hashLateForeign, hashOwn, hashPopular, hashLatePopular} {
				for _, run := range w.replay(sent, mode, namedHash(sha)) {
					work[sha] = append(work[sha], checkLookupPlan(t, sha, run))
				}
			}
			for _, sha := range []string{hashForeign, hashLateForeign} {
				if !slices.Equal(work[sha], work[hashUnknown]) {
					t.Errorf("%s: probes %q, for an unknown message %q", sha, work[sha], work[hashUnknown])
				}
			}
			if slices.ContainsFunc(sent, func(s sentStatement) bool { return slices.Contains(manyHashes, s.queryName()) }) {
				// A full request.
				many := []string{namedHash(hashForeign), namedHash(hashLatePopular), namedHash(hashUnknown)}
				for i := range 97 {
					many = append(many, namedHash(fmt.Sprintf("bulk%d", i)))
				}
				for _, run := range w.replay(sent, mode, many...) {
					checkLookupPlan(t, "100 hashes", run)
				}
			}
		})
	})
}

// oneScan are the lookups that read their folders and hashes in one scan.
var oneScan = slices.Concat(manyHashes, folderQueries)

// checkLookupPlan checks the plan of one lookup and returns the loops and
// index searches of its scans for the hash.
func checkLookupPlan(t *testing.T, what string, run lookupRun) string {
	t.Helper()
	fail := func(format string, args ...any) {
		t.Helper()
		t.Errorf("%s, %s: %s", what, run.query, fmt.Sprintf(format, args...))
	}
	defer func() {
		if t.Failed() {
			t.Fatalf("the plan:\n%s", run.text)
		}
	}()
	if run.plan["JIT"] != nil {
		fail("compiled")
	}
	var probes []string
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		table, _ := n["Relation Name"].(string)
		index, _ := n["Index Name"].(string)
		cond, _ := n["Index Cond"].(string)
		loops, _ := n["Actual Loops"].(float64)
		both := func(a, b string) bool { return strings.Contains(cond, a) && strings.Contains(cond, b) }
		switch {
		case strings.HasPrefix(index, "message_locations_folder_sha"):
			if !both("folder_id", "message_sha256") {
				fail("%s with %q, want the folder and the hash", index, cond)
			}
			if slices.Contains(oneScan, run.query) && loops != 1 {
				fail("%v scans of %s, want 1", loops, index)
			}
			probes = append(probes, fmt.Sprintf("%v loops, %v searches", loops, n["Index Searches"]))
		case strings.HasPrefix(index, "message_locations_") && index != "message_locations_pkey":
			fail("reads locations through %s with %q", index, cond)
		case strings.HasPrefix(index, "messages_") && !both("sha256", "store_id"):
			fail("reads messages through %s with %q, want the hash and the store", index, cond)
		case strings.HasPrefix(index, "envelopes_") && !strings.Contains(cond, "location_id"):
			fail("reads envelopes through %s with %q, want the location", index, cond)
		case n["Node Type"] == "Seq Scan":
			fail("scans all of %s", table)
		}
		children, _ := n["Plans"].([]any)
		for _, c := range children {
			walk(c.(map[string]any))
		}
	}
	walk(run.plan["Plan"].(map[string]any))
	if len(probes) != 1 {
		fail("%d scans of message_locations_folder_sha_idx, want 1", len(probes))
	}
	return run.query + ": " + strings.Join(probes, "; ")
}

// TestHashLookupSamePath: for a message that only others have the store
// sends the same statements as for one nobody has, and answers the same.
// Counter-proof: return before the transaction ends for one of them, for
// example after a query whether the message exists: fails.
func TestHashLookupSamePath(t *testing.T) {
	w := newHashWorld(t, false, true)
	st, sent := w.recording()
	for _, scope := range slices.Sorted(maps.Keys(w.scopes)) {
		sc := w.scopes[scope]
		for op, fn := range map[string]func(sha string) error{
			"message":      func(sha string) error { _, err := st.GetMessageDetail(w.ctx, sc, sha); return err },
			"conversation": func(sha string) error { _, err := st.GetConversation(w.ctx, sc, sha); return err },
			"offline files": func(sha string) error {
				files, err := st.OfflineFiles(w.ctx, w.reader, w.device, []string{sha})
				if err == nil && len(files) == 0 {
					return store.ErrNotFound
				}
				return err
			},
		} {
			path := func(name string) []string {
				sent()
				if err := fn(namedHash(name)); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("%s, %s, %s: %v, want ErrNotFound", scope, op, name, err)
				}
				var out []string
				for _, s := range sent() {
					out = append(out, strings.ReplaceAll(fmt.Sprintf("%s %v", s.sql, s.args), namedHash(name), "HASH"))
				}
				return out
			}
			if unknown, foreign := path(hashUnknown), path(hashForeign); len(unknown) == 0 || !slices.Equal(unknown, foreign) {
				t.Errorf("%s, %s: sent %q for an unknown message, %q for one only others have", scope, op, unknown, foreign)
			}
		}
	}
}

// TestHashLookupOneConnection: on a pool of one connection every lookup,
// the conversation and the lists with a hash as thread key finish, so none
// asks for a second one inside its transaction, and the plan settings end
// with that transaction.
//
// Counter-proofs: use s.q in GetMessageDetail's function for hashLookup:
// fails (also TestNoPoolInTransactions); set the settings for the session
// and commit in hashLookup: fails; use s.q for ListConversation in
// GetConversation, or for HashIsThreadID in threadEmpty: fails for each.
func TestHashLookupOneConnection(t *testing.T) {
	w := newOfflineWorld(t)
	alice := w.user("alice")
	_, inbox := w.imap(alice, "mail")
	w.save(inbox, 1)
	device := w.device(alice.ID)
	sc := storetest.Viewer(t, w.st, alice.ID)
	st, err := store.Open(w.ctx, storetest.WithMaxConns(t, w.url, 1))
	w.must(err)
	defer st.Close()
	const settings = `SELECT concat_ws(' ', current_setting('jit'), current_setting('enable_seqscan'), current_setting('enable_sort'), current_setting('enable_incremental_sort'))`
	setting := func() (s string) {
		t.Helper()
		w.must(st.QueryRowForTest(w.ctx, settings).Scan(&s))
		return s
	}
	before := setting()
	// A guard against a hang, not a delay.
	ctx, cancel := context.WithTimeout(w.ctx, testwait.Limit(t))
	defer cancel()
	sha := offlineMeta(1).SHA256
	for op, fn := range map[string]func() error{
		"message":      func() error { _, err := st.GetMessageDetail(ctx, sc, sha); return err },
		"conversation": func() error { _, err := st.GetConversation(ctx, sc, sha); return err },
		"offline files": func() error {
			files, err := st.OfflineFiles(ctx, alice.ID, device, []string{sha})
			if err == nil && len(files) != 1 {
				return store.ErrNotFound
			}
			return err
		},
		"list of a thread": func() error {
			_, err := st.SearchMessages(ctx, store.SearchFilter{Scope: sc, Thread: sha, Limit: 10})
			return err
		},
		"grouped list of a thread": func() error {
			_, err := st.SearchThreads(ctx, store.SearchFilter{Scope: sc, Thread: sha, Limit: 10})
			return err
		},
	} {
		if err := fn(); err != nil {
			t.Errorf("%s with one connection: %v", op, err)
		}
		if after := setting(); after != before {
			t.Errorf("%s left the settings %q on its connection, before %q", op, after, before)
		}
	}
}

// hashCompare finds a hash column compared with a value from outside the
// tables: a parameter, a value from unnest, or a list or subquery of them,
// with "=", IN, ANY or a range. The names of unnest's columns are found by
// unnestAlias.
var (
	sqlComment  = regexp.MustCompile(`--[^\n]*`)
	hashCompare = regexp.MustCompile(`\b(?:message_)?sha256\)?\s*(?:=|>=|<=|<|>|IN)\s*(?:(?:ANY|ARRAY|SELECT)\b|[\s(\[])*(@|sqlc\.n?arg\(|unnest\(|\w+\.\w+)`)
	tableAlias  = regexp.MustCompile(`\b(?:FROM|JOIN)\s+\w+\s+(?:AS\s+)?(\w+)\b`)
	unnestAlias = regexp.MustCompile(`unnest\([^;]*?\)\s*(?:WITH ORDINALITY\s+)?AS (\w+) \(([^)]*)\)`)
)

// comparesHash reports whether the query compares a hash that way.
func comparesHash(query string) bool {
	query = sqlComment.ReplaceAllString(query, "")
	fromUnnest := map[string]bool{}
	for _, m := range unnestAlias.FindAllStringSubmatch(query, -1) {
		for _, col := range strings.Split(m[2], ",") {
			fromUnnest[m[1]+"."+strings.TrimSpace(col)] = true
			fromUnnest[strings.TrimSpace(col)] = true
		}
	}
	tables := map[string]bool{}
	for _, m := range tableAlias.FindAllStringSubmatch(query, -1) {
		tables[m[1]] = true
	}
	for _, m := range hashCompare.FindAllStringSubmatch(query, -1) {
		alias, col, _ := strings.Cut(m[1], ".")
		// A subquery passes a column of unnest on under the same name.
		passed := !tables[alias] && fromUnnest[col]
		if !strings.Contains(m[1], ".") || strings.HasPrefix(m[1], "sqlc.") || fromUnnest[m[1]] || passed {
			return true
		}
	}
	return false
}

// TestHashQueriesListed: every query for a scope's accounts that compares a
// message hash with a value from outside the tables is on this list, with
// the reason why that is right. A new one that looks a hash up for a user
// has to start from the scope's folders, as GetMessageSummary does.
//
// Counter-proofs: take a query off the list: fails; add a query with a
// scope and a hash compared by "=", a range, = ANY or a value from unnest:
// fails for each; drop the case of a subquery that passes a column on from
// comparesHash: fails.
func TestHashQueriesListed(t *testing.T) {
	for query, want := range map[string]bool{
		"SELECT 1 FROM message_locations l WHERE l.message_sha256 = @sha256":                                            true,
		"SELECT 1 FROM messages m WHERE m.sha256 >= @a::bpchar AND m.sha256 <= @b":                                      true,
		"SELECT 1 FROM messages m WHERE m.sha256 = ANY (sqlc.narg(shas)::bpchar[])":                                     true,
		"SELECT 1 FROM messages m WHERE m.sha256 = ANY (ARRAY(SELECT unnest(@shas::bpchar[])))":                         true,
		"SELECT 1 FROM messages m WHERE m.sha256 IN (SELECT unnest(@shas::bpchar[]))":                                   true,
		"SELECT 1 FROM unnest(@shas::bpchar[]) AS s (sha) JOIN messages m ON m.sha256 = s.sha":                          true,
		"SELECT 1 FROM (SELECT s.sha FROM unnest(@shas::bpchar[]) AS s (sha)) AS k JOIN messages m ON m.sha256 = k.sha": true,
		"SELECT 1 FROM messages m WHERE COALESCE(m.thread_id, m.sha256) = ANY (@keys::text[])":                          true,
		"SELECT 1 FROM messages m JOIN message_locations l ON l.message_sha256 = m.sha256 AND l.id = @id":               false,
		"SELECT 1 FROM messages m -- m.sha256 = @sha256":                                                                false,
	} {
		if got := comparesHash(query); got != want {
			t.Errorf("comparesHash %v, want %v: %s", got, want, query)
		}
	}
	const (
		byFolder = "looks the hash up in the folders of the scope"
		shown    = "takes the hashes of rows a query for the scope or the viewer returned before"
		thread   = "takes a thread key, which can be a hash: the list runs for it only if threadEmpty finds a message with this hash in the scope or a message with this text as its thread ID"
		counts   = "takes the thread keys of rows SearchThreads returned before"
		links    = "takes the keys of a message the scope sees: finds the linked messages through indexes over the whole archive and drops those outside the scope (docs/development/architecture.md, Conversations)"
		marks    = "takes the hashes of messages just shown and reads all their copies: starting from the reader's folders costs many times more (docs/development/architecture.md, Lookups by message hash)"
	)
	listed := map[string]string{
		"GetMessageSummary": byFolder, "ListLocations": byFolder, "OfflineFiles": byFolder, "VisibleHashes": byFolder, "OfflineHashLocations": byFolder,
		"AttachmentSnippets": shown, "AuditSubjects": shown, "GoBDSelectedAmong": shown,
		"SearchMessages": thread, "SearchThreads": thread, "CountThreadMatches": counts,
		"ListConversation": links, "ListShareOnlyLocations": marks,
	}
	scope := regexp.MustCompile(`(?:@|arg\()(?:offline_|shared_|own_)?accounts\b`)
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
			name := strings.Fields(q)[0]
			is := scope.MatchString(sqlComment.ReplaceAllString(q, "")) && comparesHash(q)
			if _, ok := listed[name]; ok != is {
				t.Errorf("%s: %s: listed %v, compares a hash for a scope %v", filepath.Base(p), name, ok, is)
			}
			delete(listed, name)
		}
	}
	for name := range listed {
		t.Errorf("%s is listed, but no query", name)
	}
}
