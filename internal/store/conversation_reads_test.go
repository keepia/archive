package store_test

import (
	"cmp"
	"crypto/md5"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/db"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// What a conversation and a list with a hash as thread key read
// (pklnx/archivum#264, pklnx/archivum#262), on the archives of
// hash_lookup_test.go.

// eachThreadWorld calls fn with a world for each store layout, with and
// without statistics.
func eachThreadWorld(t *testing.T, fn func(w *hashWorld, dedup, analyzed bool)) {
	for _, dedup := range []bool{false, true} {
		for _, analyzed := range []bool{true, false} {
			t.Run(fmt.Sprintf("group store %v, statistics %v", dedup, analyzed), func(t *testing.T) {
				fn(newHashWorld(t, dedup, analyzed), dedup, analyzed)
			})
		}
	}
}

// run runs fn as a subtest whose failures are its own.
func (w *hashWorld) run(name string, fn func(t *testing.T)) {
	outer := w.t
	outer.Run(name, func(t *testing.T) {
		w.t = t
		defer func() { w.t = outer }()
		fn(t)
	})
}

// allPlanModes are planModes and PostgreSQL's default.
var allPlanModes = append(slices.Clone(planModes), "auto")

// talkOpen is the message the conversation of the tests is opened from. All
// its linked messages have names that start with "talk-".
const talkOpen = "talk-open"

// talk adds a conversation with messages of the reader, of others and of
// both, in the thread and linked without a common thread ID.
func (w *hashWorld) talk() {
	w.t.Helper()
	const row = `SELECT %s, %s, %s, %s, %s, %s, timestamptz '2024-06-01'`
	var rows []string
	add := func(name, account, folder, irt, refs string) {
		rows = append(rows, fmt.Sprintf(row, name, account, folder, name, irt, refs))
	}
	add(`'talk-open'`, `'own1'`, `'f1'`, `'talk-parent'`, `'{talk}'::text[]`)
	add(`'talk-parent'`, `'own1'`, `'f2'`, `NULL`, `'{}'::text[]`)
	add(`'talk-reply'`, `'own2'`, `'f1'`, `'talk-open'`, `'{}'::text[]`)
	add(`'talk-own' || i`, `'own' || (i % 2 + 1)`, `'f2'`, `NULL`, `'{talk}'::text[]`)
	rows[len(rows)-1] += ` FROM generate_series(1, 6) i`
	add(`'talk-shared'`, `'shared'`, `'f1'`, `NULL`, `'{talk}'::text[]`)
	add(`'talk-ungranted'`, `'shared'`, `'f2'`, `NULL`, `'{talk}'::text[]`)
	add(`'talk-popular' || i`, `CASE j WHEN 0 THEN 'own1' ELSE 'other' || j END`, `'f1'`, `NULL`, `'{talk}'::text[]`)
	rows[len(rows)-1] += ` FROM generate_series(1, 2) i, generate_series(0, 10) j`
	add(`'talk-foreign' || i`, `'other' || (i + j)`, `'f1'`, `NULL`, `'{talk}'::text[]`)
	rows[len(rows)-1] += ` FROM generate_series(1, 5) i, generate_series(1, 3) j`
	add(`'talk-foreignreply'`, `'other' || j`, `'f1'`, `'talk-open'`, `'{}'::text[]`)
	rows[len(rows)-1] += ` FROM generate_series(1, 3) j`
	w.mail(strings.Join(rows, " UNION ALL "))
	w.exec(`SET session_replication_role = replica`)
	w.exec(`INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, received_at, addr_keys)
		SELECT id, 'a@example.com', '{b@example.com}', 'b@example.com', '2024-06-01', '{b@example.com}'
		FROM message_locations WHERE message_sha256 = $1`, namedHash("talk-shared"))
	w.exec(`RESET session_replication_role`)
}

// conversation opens the conversation of a message and returns it with the
// transactions, or single statements, it sent after the lookup of the
// message itself.
func (w *hashWorld) conversation(sc store.Scope, name string) (*store.Conversation, [][]sentStatement) {
	w.t.Helper()
	st, sent := w.recording()
	c, err := st.GetConversation(w.ctx, sc, namedHash(name))
	w.must(err)
	return c, transactions(sent())[1:]
}

// transactions splits statements at the bounds of their transactions; one
// outside a transaction stands alone.
func transactions(sent []sentStatement) [][]sentStatement {
	var out [][]sentStatement
	open := false
	for _, s := range sent {
		switch {
		case strings.HasPrefix(s.sql, "begin"):
			open = true
			out = append(out, nil)
		case s.sql == "rollback" || s.sql == "commit":
			open = false
		case open:
			out[len(out)-1] = append(out[len(out)-1], s)
		default:
			out = append(out, []sentStatement{s})
		}
	}
	return out
}

// TestConversationReads: a conversation reads each linked message once, in
// one statement. It reads no location of a message that lies in no store
// the accounts of the scope use, and each location of the others once.
// Counted by PostgreSQL, in every plan mode.
//
// Counter-proofs: leave out the comparison with the stores: fails with a
// store per account; ListConversation in its form of before
// pklnx/archivum#264: fails; count the members with a query of its own:
// fails.
func TestConversationReads(t *testing.T) {
	eachThreadWorld(t, func(w *hashWorld, dedup, analyzed bool) {
		w.talk()
		if analyzed {
			w.exec(`VACUUM ANALYZE`)
		}
		for _, scope := range slices.Sorted(maps.Keys(w.scopes)) {
			sc := w.scopes[scope]
			c, sent := w.conversation(sc, talkOpen)
			if c.Total < 4 {
				t.Fatalf("%s: %d members, the test needs more", scope, c.Total)
			}
			const linked = `m.subject LIKE 'talk-%'`
			var messages, locations, all int64
			w.must(w.c.QueryRow(w.ctx, `SELECT count(*) FROM messages m WHERE `+linked).Scan(&messages))
			w.must(w.c.QueryRow(w.ctx, `
				SELECT count(*) FILTER (WHERE EXISTS (
				           SELECT 1 FROM messages u JOIN accounts a ON a.store_id = u.store_id
				           WHERE u.sha256 = l.message_sha256 AND a.id = ANY ($1))),
				       count(*)
				FROM message_locations l JOIN messages m ON m.sha256 = l.message_sha256 AND m.store_id = l.store_id
				WHERE `+linked, store.ScopeIDs(sc)).Scan(&locations, &all))
			if (locations == all) != dedup {
				t.Fatalf("%s: %d of %d locations are of messages in a store of the scope", scope, locations, all)
			}
			for _, mode := range allPlanModes {
				w.run(scope+"/"+mode, func(t *testing.T) {
					var queries []string
					got := map[string]int64{}
					for _, tx := range sent {
						for _, run := range w.measure(tx, mode, "ListConversation", "CountConversation") {
							queries = append(queries, run.query)
							for k, n := range run.counts {
								got[k] += n
							}
						}
					}
					if !slices.Equal(queries, []string{"ListConversation"}) {
						t.Errorf("sent %q", queries)
					}
					if got["messages"] != messages || got["message_locations"] != locations {
						t.Errorf("read %d messages and %d locations, want %d and %d", got["messages"], got["message_locations"], messages, locations)
					}
				})
			}
		}
	})
}

// linkIndexes find the messages of a conversation by their links.
var linkIndexes = []string{
	"messages_thread_idx", "messages_message_id_idx", "messages_in_reply_to_idx", "messages_reference_ids_idx",
	"messages_id_tag_idx", "messages_in_reply_to_tag_idx", "messages_reference_tags_idx",
}

// checkConversationPlan checks the plan of a conversation with hashes
// distinct linked messages.
func checkConversationPlan(t *testing.T, run lookupRun, hashes float64) {
	t.Helper()
	fail := func(format string, args ...any) {
		t.Helper()
		t.Errorf(format, args...)
	}
	if run.plan["JIT"] != nil {
		fail("compiled")
	}
	found, locations := 0, 0
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		index, _ := n["Index Name"].(string)
		cond, _ := n["Index Cond"].(string)
		loops, _ := n["Actual Loops"].(float64)
		switch {
		case strings.HasPrefix(index, "message_locations_"):
			locations++
			if index != "message_locations_sha_idx" || !strings.Contains(cond, "message_sha256 = ") {
				fail("reads locations through %s with %q", index, cond)
			}
			if loops > hashes {
				fail("%v searches for locations, want at most one for each of %v messages", loops, hashes)
			}
		// Any index of sealed rows is as good while there are none.
		case strings.HasPrefix(index, "messages_") && !slices.Contains(linkIndexes, index) && n["Actual Rows"] != 0.0:
			fail("reads messages through %s with %q", index, cond)
		case n["Node Type"] == "Seq Scan" && (n["Relation Name"] == "messages" || n["Relation Name"] == "message_locations"):
			fail("scans all of %s", n["Relation Name"])
		case n["CTE Name"] == "found":
			found++
			if loops > 1 {
				fail("reads the linked messages %v times", loops)
			}
		}
		children, _ := n["Plans"].([]any)
		for _, c := range children {
			walk(c.(map[string]any))
		}
	}
	walk(run.plan["Plan"].(map[string]any))
	if found != 1 || locations != 1 {
		fail("%d scans of the linked messages and %d of the locations, want one each", found, locations)
	}
	if t.Failed() {
		t.Fatalf("the plan:\n%s", run.text)
	}
}

// TestConversationPlan: a conversation finds the linked messages through
// the indexes on their links and reads them by one scan; it searches the
// locations through message_locations_sha_idx, at most once for each
// message; it scans no table of messages or locations and compiles nothing.
// Also for threads that are newer than the statistics, which know only
// threads of one message: one of the reader's, and one with each message in
// 20 stores of the scope.
//
// Counter-proofs: NOT MATERIALIZED: fails; without the inner OFFSET 0:
// fails without statistics; ListConversation outside hashLookup: fails;
// join found with the stores found per message instead of the window
// function: fails for the newer thread; without o.n = 1: fails for the
// thread in 20 stores.
func TestConversationPlan(t *testing.T) {
	eachThreadWorld(t, func(w *hashWorld, dedup, analyzed bool) {
		check := func(what string, sc store.Scope, open string, members, hashes int64) {
			t.Helper()
			c, sent := w.conversation(sc, open)
			if c.Total != members {
				t.Fatalf("%s: %d members, want %d", what, c.Total, members)
			}
			for _, mode := range allPlanModes {
				w.run(what+"/"+mode, func(t *testing.T) {
					n := 0
					for _, tx := range sent {
						for _, run := range w.measure(tx, mode, "ListConversation") {
							n++
							checkConversationPlan(t, run, float64(hashes))
						}
					}
					if n != 1 {
						t.Errorf("%d queries, want 1", n)
					}
				})
			}
		}
		if !analyzed {
			// Without statistics the planner guesses that a hash has a share
			// of the locations: with this many, a search through the scope's
			// folders looks cheaper to it, if nothing prevents that.
			w.store(`SELECT 'more' || i, 'other' || (i % 40 + 1), 'f1' FROM generate_series(1, 40000) i`)
		}
		// Without a Message-ID.
		w.mail(`SELECT 'late' || i, 'own1', 'f' || (i % 3 + 1), CASE WHEN i > 1 THEN 'late' || i END, NULL::text, '{late}'::text[], timestamptz '2024-06-01' FROM generate_series(1, 20) i`)
		check("newer than the statistics", w.scopes["whole accounts"], "late1", 20, 20)
		if !dedup {
			w.mail(`SELECT 'wide' || i, 'other' || j, 'f1', 'wide' || i, NULL::text, '{wide}'::text[], timestamptz '2024-06-01' FROM generate_series(1, 10) i, generate_series(1, 20) j`)
			var others int64
			w.must(w.c.QueryRow(w.ctx, `SELECT id FROM users WHERE name = 'others'`).Scan(&others))
			check("newer than the statistics, in 20 stores", storetest.Viewer(t, w.st, others), "wide1", 10, 10)
		}
		w.talk()
		if analyzed {
			w.exec(`VACUUM ANALYZE`)
		}
		var hashes int64
		w.must(w.c.QueryRow(w.ctx, `SELECT count(DISTINCT sha256) FROM messages WHERE subject LIKE 'talk-%'`).Scan(&hashes))
		for _, scope := range slices.Sorted(maps.Keys(w.scopes)) {
			c, _ := w.conversation(w.scopes[scope], talkOpen)
			check(scope, w.scopes[scope], talkOpen, c.Total, hashes)
		}
	})
}

// scopeCase is a scope as the parameters of the conversation queries.
type scopeCase struct {
	name                                  string
	accounts, all, folderAccounts, folder []int64
	address                               []int64
	addressFrom, addressUntil             time.Time
	after, before                         *time.Time
}

// linkArchive is a random archive for the comparison with the former
// queries: ten accounts, in two group stores, stores of their own and, for
// two of them, separated from a group store; messages in any store their
// accounts use or used, store 0 included, as plaintext, sealed under one of
// two keys, or not reindexed yet; and links to a few IDs, some of them the
// hash of a message.
type linkArchive struct {
	r    *rand.Rand
	msgs []linkedMail
}

type linkedMail struct {
	sha, id, inReplyTo, thread string
}

// tagOf stands for the tag of a value under a content key.
func tagOf(key int, v string) string {
	return fmt.Sprintf("%x", md5.Sum(fmt.Appendf(nil, "%d %s", key, v)))
}

func (a *linkArchive) pick(n int) []int64 {
	out := make([]int64, 0, n)
	for _, i := range a.r.Perm(10)[:n] {
		out = append(out, int64(i+1))
	}
	return out
}

func newLinkArchive(w *offlineWorld, seed uint64) *linkArchive {
	w.t.Helper()
	a := &linkArchive{r: rand.New(rand.NewPCG(seed, 264))}
	home := map[int]int{1: 500, 2: 500, 3: 500, 4: 700, 5: 700, 6: 606, 7: 607, 8: 608, 9: 609, 10: 610}
	from := map[int]int{8: 500, 9: 700}
	var sql []string
	add := func(format string, args ...any) { sql = append(sql, fmt.Sprintf(format, args...)) }
	add(`SET session_replication_role = replica`)
	add(`INSERT INTO customer_groups (id, name, deduplicate) VALUES (50, 'g', true), (51, 'h', true)`)
	add(`INSERT INTO users (id, name, password_hash, group_id) VALUES (1, 'u', 'x', 50), (2, 'v', 'x', 51)`)
	add(`INSERT INTO message_stores (id, group_id) VALUES (500, 50), (700, 51)`)
	for i := 1; i <= 10; i++ {
		if home[i] != 500 && home[i] != 700 {
			add(`INSERT INTO message_stores (id, account_id) VALUES (%d, %d)`, home[i], i)
		}
		if from[i] != 0 {
			add(`INSERT INTO store_separations (account_id, group_id, from_store, to_store, reason) VALUES (%d, 50, %d, %d, 'separate')`, i, from[i], home[i])
		}
		add(`INSERT INTO accounts (id, name, host, port, tls_mode, username, password_enc, owner_id, store_id) VALUES (%d, 'a%[1]d', 'h', 993, 'tls', 'u', '\x00', %d, %d)`, i, i%2+1, home[i])
		add(`INSERT INTO folders (id, account_id, name, uidvalidity) SELECT %d + i, %d, 'f' || i, 1 FROM generate_series(1, 3) i`, i*10, i)
	}
	text := func(s string) string {
		if s == "" {
			return "NULL"
		}
		return "'" + s + "'"
	}
	list := func(vs []string) string { return "'{" + strings.Join(vs, ",") + "}'" }
	const messages = 160
	name := func(i int) string { return namedHash(fmt.Sprintf("m%d", i)) }
	var ids []string
	for i := range 25 {
		ids = append(ids, fmt.Sprintf("id%d", i))
	}
	for i := range 12 {
		ids = append(ids, name(i))
	}
	anID := func(none int) string { // an ID of the list, or none
		if i := a.r.IntN(len(ids) + none); i < len(ids) {
			return ids[i]
		}
		return ""
	}
	week := func() string {
		return fmt.Sprintf("timestamptz '2024-01-01 00:00Z' + interval '%d days'", 7*(1+a.r.IntN(40)))
	}
	location := 0
	for i := range messages {
		m := linkedMail{sha: name(i), id: anID(8), inReplyTo: anID(40)}
		if a.r.IntN(3) == 0 {
			m.id = fmt.Sprintf("own%d", i)
		}
		var refs []string
		for _, j := range a.r.Perm(len(ids))[:[]int{0, 0, 0, 1, 2, 3}[a.r.IntN(6)]] {
			refs = append(refs, ids[j])
		}
		m.thread = cmp.Or(append(slices.Clone(refs), m.inReplyTo, m.id)...)
		a.msgs = append(a.msgs, m)
		sent, stored := week(), map[int]bool{}
		for range []int{1, 1, 2, 3, 6}[a.r.IntN(5)] {
			account := 1 + a.r.IntN(10)
			stores := []int{home[account], home[account], 0}
			if from[account] != 0 {
				stores = append(stores, from[account])
			}
			s := stores[a.r.IntN(len(stores))]
			if !stored[s] {
				stored[s] = true
				switch form := a.r.IntN(10); {
				case form < 3:
					key := 1 + a.r.IntN(2)
					tag := func(v string) string {
						if v == "" {
							return ""
						}
						return tagOf(key, v)
					}
					tags := make([]string, len(refs))
					for j, v := range refs {
						tags[j] = tag(v)
					}
					add(`INSERT INTO messages (sha256, store_id, size, stored_path, sent_at, crypt_version, crypt_key_id, sealed_meta, tokens, id_tag, in_reply_to_tag, reference_tags, thread_tag)
						VALUES ('%s', %d, 1, 'x', %s, 1, %d, '\x00', '', %s, %s, %s, %s)`, m.sha, s, sent, key, text(tag(m.id)), text(tag(m.inReplyTo)), list(tags), text(tag(m.thread)))
				case form < 4:
					add(`INSERT INTO messages (sha256, store_id, size, stored_path, sent_at, subject, message_id, index_version)
						VALUES ('%s', %d, 1, 'x', %s, 's%[2]d', %[4]s, 0)`, m.sha, s, sent, text(m.id))
				default:
					add(`INSERT INTO messages (sha256, store_id, size, stored_path, sent_at, subject, message_id, in_reply_to, reference_ids, thread_id, index_version)
						VALUES ('%s', %d, 1, 'x', %s, 's%[2]d', %[4]s, %s, %s, %s, 3)`, m.sha, s, sent, text(m.id), text(m.inReplyTo), list(refs), text(m.thread))
				}
			}
			location++
			add(`INSERT INTO message_locations (id, message_sha256, store_id, folder_id, uidvalidity, uid) VALUES (%d, '%s', %d, %d, 1, %[1]d)`, location, m.sha, s, account*10+1+a.r.IntN(3))
			if a.r.IntN(5) < 3 {
				add(`INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, received_at, addr_keys) VALUES (%d, 'a', '{b}', 'b', %s, '{%s}')`, location, week(), []string{"k", "j"}[a.r.IntN(2)])
			}
		}
	}
	add(`INSERT INTO store_holdings (store_id, sha256, row_store_id, locations)
		SELECT a.store_id, l.message_sha256, l.store_id, count(*) FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN accounts a ON a.id = f.account_id
		WHERE l.store_id <> a.store_id GROUP BY 1, 2, 3 ON CONFLICT DO NOTHING`)
	add(`RESET session_replication_role`)
	w.exec(strings.Join(sql, ";\n"))
	return a
}

// scopes are one random scope of each kind.
func (a *linkArchive) scopes() []scopeCase {
	date := func() *time.Time {
		d := time.Date(2024, time.Month(1+a.r.IntN(10)), 1, 0, 0, 0, 0, time.UTC)
		return &d
	}
	day := func(s string) *time.Time { d := day(s + "T00:00:00Z"); return &d }
	whole := func(name string, accounts []int64) scopeCase {
		return scopeCase{name: name, accounts: accounts, all: accounts}
	}
	period := func(name string, after, before *time.Time) scopeCase {
		c := whole(name, a.pick(5))
		c.after, c.before = after, before
		return c
	}
	grant := func(c *scopeCase, account int64, folders int) {
		for _, f := range a.r.Perm(3)[:folders] {
			c.folderAccounts, c.folder = append(c.folderAccounts, account), append(c.folder, account*10+int64(f)+1)
		}
	}
	folders := scopeCase{name: "folders", accounts: a.pick(4)}
	folders.all = folders.accounts[:1]
	onlyFolders := scopeCase{name: "only folders", accounts: a.pick(3)}
	for _, i := range folders.accounts[1:] {
		grant(&folders, i, 2)
	}
	for _, i := range onlyFolders.accounts {
		grant(&onlyFolders, i, 1)
	}
	address := func(name string, from, until *time.Time) scopeCase {
		accounts := a.pick(4)
		return scopeCase{name: name, accounts: accounts, address: accounts, addressFrom: *from, addressUntil: *until}
	}
	mixed := address("mixed", day("2000-01-01"), day("2100-01-01"))
	mixed.accounts = a.pick(7)
	mixed.all, mixed.address = mixed.accounts[:2], mixed.accounts[4:]
	mixed.after, mixed.before = day("2024-02-01"), day("2024-10-01")
	grant(&mixed, mixed.accounts[2], 1)
	grant(&mixed, mixed.accounts[3], 1)
	return []scopeCase{
		whole("one account", a.pick(1)), whole("three accounts", a.pick(3)), whole("all accounts", a.pick(10)), whole("no account", []int64{}),
		folders, onlyFolders,
		period("period", day("2024-03-01"), day("2024-08-01")), period("after", date(), nil), period("before", nil, date()),
		address("by address", day("2000-01-01"), day("2100-01-01")), address("by address, period", day("2024-03-01"), day("2024-07-01")),
		mixed,
	}
}

// TestConversationSameAsBefore: ListConversation gives the rows, their
// order, relation and store, and the total, of the two queries it replaced
// (formerListConversation, formerCountConversation), on random archives
// from fixed seeds, for every kind of scope, also when the limit leaves
// messages out.
//
// Counter-proofs, each fails: leave store 0, or the store an account was
// separated from, out of the stores; max instead of min for held_store;
// leave out the period; leave out the scope predicate; show every copy
// ("m.held_store IS NOT NULL" instead of the comparison).
func TestConversationSameAsBefore(t *testing.T) {
	compared, listed, limited := 0, map[string]int{}, 0
	for i, mode := range []string{"force_custom_plan", "force_generic_plan", "auto"} {
		t.Run(mode, func(t *testing.T) {
			w := newOfflineWorld(t)
			a := newLinkArchive(w, uint64(i+1))
			if i != 1 {
				w.exec(`VACUUM ANALYZE`)
			}
			w.exec(`SET plan_cache_mode = ` + mode)
			tx, err := w.c.BeginTx(w.ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
			w.must(err)
			defer func() { _ = tx.Rollback(w.ctx) }()
			q := db.New(tx)
			w.must(q.LocalHashLookup(w.ctx))
			for range 3 {
				for _, sc := range a.scopes() {
					for _, n := range a.r.Perm(len(a.msgs))[:40] {
						got, gotTotal, want, wantTotal := a.compare(w, q, tx, sc, a.msgs[n], []int32{store.MaxConversation, 2}[a.r.IntN(2)])
						compared++
						if len(want) > 0 {
							listed[sc.name]++
						}
						if int64(len(want)) < wantTotal {
							limited++
						}
						if !slices.Equal(got, want) || gotTotal != wantTotal {
							t.Fatalf("%s %+v, message %s: total %d\n%s\nbefore: total %d\n%s", sc.name, sc, a.msgs[n].sha, gotTotal, strings.Join(got, "\n"), wantTotal, strings.Join(want, "\n"))
						}
					}
				}
			}
		})
	}
	t.Logf("%d conversations, %d limited, with rows: %v", compared, limited, listed)
	if len(listed) != 11 || listed["no account"] != 0 || limited == 0 {
		t.Errorf("the archives do not cover every scope: with rows %v, limited %d", listed, limited)
	}
}

// compare runs ListConversation and the former queries for a message.
func (a *linkArchive) compare(w *offlineWorld, q *db.Queries, tx pgx.Tx, sc scopeCase, m linkedMail, limit int32) (got []string, gotTotal int64, want []string, wantTotal int64) {
	w.t.Helper()
	opt := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	tags := func(s string) []string {
		if s == "" {
			return []string{}
		}
		return []string{tagOf(1, s), tagOf(2, s)}
	}
	p := db.ListConversationParams{
		Sha256: m.sha, RowLimit: limit, ThreadKeys: []string{m.sha}, MessageID: opt(m.id), InReplyTo: opt(m.inReplyTo),
		MessageIDTags: tags(m.id), InReplyToTags: tags(m.inReplyTo),
		Accounts: sc.accounts, ScopeAllFolderAccounts: append([]int64{}, sc.all...), ScopeFolderAccounts: append([]int64{}, sc.folderAccounts...), ScopeFolders: append([]int64{}, sc.folder...),
		ScopeAddressAccounts: append([]int64{}, sc.address...), ScopeAddressKeys: []string{}, ScopeAddressFrom: []time.Time{}, ScopeAddressUntil: []time.Time{},
		ScopeAfter: sc.after, ScopeBefore: sc.before,
	}
	if m.thread != "" {
		p.ThreadKeys = append([]string{m.thread}, tags(m.thread)...)
	}
	for range sc.address {
		p.ScopeAddressKeys = append(p.ScopeAddressKeys, "k")
		p.ScopeAddressFrom, p.ScopeAddressUntil = append(p.ScopeAddressFrom, sc.addressFrom), append(p.ScopeAddressUntil, sc.addressUntil)
	}
	row := func(r db.ListConversationRow) string {
		return fmt.Sprintln(r.Sha256, r.StoreID, r.Relation, r.SortAt.UTC(), r.CryptVersion, r.Subject == nil)
	}
	rows, err := q.ListConversation(w.ctx, p)
	w.must(err)
	for _, r := range rows {
		got = append(got, row(r))
		if r.Total != rows[0].Total {
			w.t.Fatalf("totals %d and %d in one answer", r.Total, rows[0].Total)
		}
		gotTotal = r.Total
	}
	args := pgx.NamedArgs{
		"sha256": p.Sha256, "row_limit": p.RowLimit, "thread_keys": p.ThreadKeys, "message_id": p.MessageID, "in_reply_to": p.InReplyTo,
		"message_id_tags": p.MessageIDTags, "in_reply_to_tags": p.InReplyToTags, "accounts": p.Accounts,
		"scope_all_folder_accounts": p.ScopeAllFolderAccounts, "scope_folder_accounts": p.ScopeFolderAccounts, "scope_folders": p.ScopeFolders,
		"scope_address_accounts": p.ScopeAddressAccounts, "scope_address_keys": p.ScopeAddressKeys, "scope_address_from": p.ScopeAddressFrom, "scope_address_until": p.ScopeAddressUntil,
		"scope_after": p.ScopeAfter, "scope_before": p.ScopeBefore,
	}
	before, err := tx.Query(w.ctx, formerListConversation, args)
	w.must(err)
	want, err = pgx.CollectRows(before, func(c pgx.CollectableRow) (string, error) {
		var r db.ListConversationRow
		err := c.Scan(&r.Sha256, &r.Subject, &r.FromAddr, &r.SentAt, &r.SortAt, &r.StoreID, &r.CryptVersion, &r.SealedMeta, &r.Relation)
		return row(r), err
	})
	w.must(err)
	w.must(tx.QueryRow(w.ctx, formerCountConversation, args).Scan(&wantTotal))
	return got, gotTotal, want, wantTotal
}

// Messages of the thread key tests, besides those of hashWorld. A key in
// the form of a hash is the hash of a message without any ID, or the thread
// ID of a message.
const (
	keyUnknown = "key-unknown" // nobody has it, and it is no thread ID
	keyForeign = "key-foreign" // a message without an ID that only others have
	keyOwn     = "key-own"     // one the reader has, with copies elsewhere
	keyOwnID   = "key-id"      // a thread ID that comes from the Message-ID,
	keyReply   = "key-reply"   // from In-Reply-To,
	keyRef     = "key-ref"     // or from the first reference
)

// TestThreadHashKey: a list of a thread by a key in the form of a hash
// sends the same statements for a hash nobody has and for one only others
// have, which read no row and no index entry, and no list query. For a
// message of the reader, and for a text that is a thread ID, it lists what
// the unchanged list does, also with a folder, a period and a cursor.
// Another key is not checked.
//
// Counter-proofs, each fails: leave out threadEmpty in SearchMessages or
// in SearchThreads; ignore the answer of GetMessageSummary; leave out one of
// the three ID conditions of HashIsThreadID; ask HashIsThreadID by the
// thread key of messages_thread_idx (COALESCE) without them; return after
// GetMessageSummary for a message no one has.
func TestThreadHashKey(t *testing.T) {
	eachThreadWorld(t, func(w *hashWorld, _, analyzed bool) {
		id := func(name string) string { return "'" + namedHash(name) + "'" }
		w.mail(`SELECT 'key-foreign', 'other' || i, 'f1', NULL::text, NULL::text, '{}'::text[], timestamptz '2024-06-01' FROM generate_series(1, 40) i
			UNION ALL SELECT 'key-own', CASE i WHEN 0 THEN 'own1' ELSE 'other' || i END, 'f1', NULL, NULL, '{}', '2024-06-01' FROM generate_series(0, 20) i
			UNION ALL SELECT 'with-id' || i, 'own' || (i % 2 + 1), 'f' || (i % 3 + 1), ` + id(keyOwnID) + `, NULL, '{}', timestamptz '2024-05-01' + i * interval '10 days' FROM generate_series(1, 6) i
			UNION ALL SELECT 'with-reply' || i, 'own' || (i % 2 + 1), 'f' || (i % 3 + 1), 'with-reply' || i, ` + id(keyReply) + `, '{}', timestamptz '2024-05-01' + i * interval '10 days' FROM generate_series(1, 6) i
			UNION ALL SELECT 'with-ref' || i, 'own' || (i % 2 + 1), 'f' || (i % 3 + 1), 'with-ref' || i, 'x', ARRAY[` + id(keyRef) + `, 'x'], timestamptz '2024-05-01' + i * interval '10 days' FROM generate_series(1, 6) i`)
		if analyzed {
			w.exec(`VACUUM ANALYZE`)
		}
		st, sent := w.recording()
		lists := map[string]func(f store.SearchFilter) ([]store.MessageSummary, error){
			"SearchMessages": func(f store.SearchFilter) ([]store.MessageSummary, error) { return st.SearchMessages(w.ctx, f) },
			"SearchThreads":  func(f store.SearchFilter) ([]store.MessageSummary, error) { return st.SearchThreads(w.ctx, f) },
		}
		from, until, at := day("2024-05-15T00:00:00Z"), day("2024-06-15T00:00:00Z"), day("2024-06-05T00:00:00Z")
		filters := map[string]store.SearchFilter{
			"plain":  {},
			"folder": {Folder: "f1"},
			"period": {After: &from, Before: &until},
			"cursor": {CursorAt: &at, CursorSHA: strings.Repeat("8", 64)},
		}
		for _, scope := range slices.Sorted(maps.Keys(w.scopes)) {
			for name, list := range lists {
				w.run(scope+"/"+name, func(t *testing.T) {
					// path lists a thread nobody of the scope sees.
					path := func(key string) (out []string, stmts []sentStatement) {
						t.Helper()
						sent()
						rows, err := list(store.SearchFilter{Scope: w.scopes[scope], Thread: namedHash(key), Limit: 50})
						if err != nil || rows == nil || len(rows) != 0 {
							t.Errorf("%s: %v, %v, want an empty list", key, rows, err)
						}
						stmts = sent()
						for _, s := range stmts {
							out = append(out, strings.ReplaceAll(fmt.Sprintf("%s %v", s.sql, s.args), namedHash(key), "HASH"))
							if n := s.queryName(); n == "SearchMessages" || n == "SearchThreads" || n == "CountThreadMatches" {
								t.Errorf("%s: sent %s", key, n)
							}
						}
						return out, stmts
					}
					unknown, _ := path(keyUnknown)
					foreign, stmts := path(keyForeign)
					if len(unknown) == 0 || !slices.Equal(unknown, foreign) {
						t.Errorf("sent %q for an unknown message, %q for one only others have", unknown, foreign)
					}
					for _, mode := range allPlanModes {
						var queries []string
						for _, tx := range transactions(stmts) {
							for _, run := range w.measure(tx, mode, "GetMessageSummary", "HashIsThreadID") {
								queries = append(queries, run.query)
								for what, n := range run.counts {
									if n != 0 {
										t.Errorf("%s, %s: read %d %s, want none", mode, run.query, n, what)
									}
								}
								if strings.Contains(run.text, "Seq Scan") {
									t.Errorf("%s, %s scans a table:\n%s", mode, run.query, run.text)
								}
							}
						}
						if !slices.Equal(queries, []string{"GetMessageSummary", "HashIsThreadID"}) {
							t.Errorf("%s: asked %q", mode, queries)
						}
					}
					for what, f := range filters {
						f.Scope, f.Limit = w.scopes[scope], 50
						// The unchanged list: what the query lists for a key
						// that is not checked, sent for the key instead.
						f.Thread = "not a hash"
						sent()
						_, err := list(f)
						w.must(err)
						var unchanged sentStatement
						for _, s := range sent() {
							switch s.queryName() {
							case name:
								unchanged = s
							case "GetMessageSummary", "HashIsThreadID":
								t.Errorf("%s: sent %s for a key that is no hash", what, s.queryName())
							}
						}
						for _, key := range []string{keyOwn, keyOwnID, keyReply, keyRef} {
							f.Thread = namedHash(key)
							rows, err := list(f)
							w.must(err)
							got := make([]string, len(rows))
							for i, r := range rows {
								got[i] = r.SHA256
							}
							args := slices.Clone(unchanged.args)
							for i, a := range args {
								if p, ok := a.(*string); ok && p != nil && *p == "not a hash" {
									args[i] = &f.Thread
								}
							}
							want := w.hashes(unchanged.sql, args)
							if !slices.Equal(got, want) {
								t.Errorf("%s, %s: listed %q, the unchanged list %q", what, key, got, want)
							}
							if what == "plain" && len(want) == 0 {
								t.Errorf("%s: the unchanged list is empty, the test needs rows", key)
							}
						}
					}
				})
			}
		}
	})
}

// hashes are the sha256 column of a query's rows.
func (w *hashWorld) hashes(sql string, args []any) []string {
	w.t.Helper()
	rows, err := w.c.Query(w.ctx, sql, args...)
	w.must(err)
	maps, err := pgx.CollectRows(rows, pgx.RowToMap)
	w.must(err)
	out := make([]string, len(maps))
	for i, m := range maps {
		out[i] = m["sha256"].(string)
	}
	return out
}

// TestLowestStoreShown: of a message in two stores of the scope the view
// shows the copy in the lowest one, with its date.
// Counter-proof: ORDER BY m.store_id DESC in GetMessageSummary: fails.
func TestLowestStoreShown(t *testing.T) {
	w := newHashWorld(t, false, true)
	w.mail(`SELECT 'two', 'own' || i, 'f1', 'two', NULL::text, '{}'::text[], timestamptz '2024-03-01 00:00Z' + i * interval '1 day' FROM generate_series(1, 2) i`)
	var lowest, highest int64
	var sent time.Time
	w.must(w.c.QueryRow(w.ctx, `SELECT min(store_id), max(store_id) FROM messages WHERE sha256 = $1`, namedHash("two")).Scan(&lowest, &highest))
	if lowest == highest {
		t.Fatalf("the message is only in store %d", lowest)
	}
	w.must(w.c.QueryRow(w.ctx, `SELECT sent_at FROM messages WHERE sha256 = $1 AND store_id = $2`, namedHash("two"), lowest).Scan(&sent))
	d, err := w.st.GetMessageDetail(w.ctx, w.scopes["whole accounts"], namedHash("two"))
	w.must(err)
	if d.Store != lowest || d.SentAt == nil || !d.SentAt.Equal(sent) || len(d.Locations) != 2 {
		t.Errorf("store %d, sent %v, %d locations, want store %d, %v and 2", d.Store, d.SentAt, len(d.Locations), lowest, sent)
	}
}

// The conversation queries of before pklnx/archivum#264, unchanged, as the
// reference of TestConversationSameAsBefore.
const (
	formerListConversation = `
SELECT m.sha256, m.subject, m.from_addr, m.sent_at, m.sort_at,
       m.store_id, m.crypt_version, m.sealed_meta,
       (CASE
            WHEN m.sha256 = @sha256 THEN 'self'
            WHEN m.message_id = @in_reply_to::text OR m.id_tag = ANY (@in_reply_to_tags::text[]) THEN 'parent'
            WHEN m.in_reply_to = @message_id::text OR m.reference_ids @> ARRAY[@message_id::text]
                 OR m.in_reply_to_tag = ANY (@message_id_tags::text[]) OR m.reference_tags && @message_id_tags::text[] THEN 'reply'
            ELSE 'thread'
        END)::text AS relation
FROM messages m
WHERE (COALESCE(m.thread_id, m.thread_tag, m.sha256) = ANY (@thread_keys::text[])
       OR m.message_id = @in_reply_to::text
       OR m.crypt_version > 0 AND m.id_tag = ANY (@in_reply_to_tags::text[])
       OR m.in_reply_to = @message_id::text
       OR m.reference_ids @> ARRAY[@message_id::text]
       OR m.crypt_version > 0 AND m.in_reply_to_tag = ANY (@message_id_tags::text[])
       OR m.crypt_version > 0 AND m.reference_tags && @message_id_tags::text[])
  AND EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[])))
  AND (m.store_id = 0 OR NOT EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id < m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))))
  AND (@scope_after::timestamptz IS NULL OR m.sort_at >= @scope_after::timestamptz)
  AND (@scope_before::timestamptz IS NULL OR m.sort_at < @scope_before::timestamptz)
ORDER BY m.sort_at DESC, m.sha256 DESC
LIMIT @row_limit`
	formerCountConversation = `
SELECT count(*)::bigint
FROM messages m
WHERE (COALESCE(m.thread_id, m.thread_tag, m.sha256) = ANY (@thread_keys::text[])
       OR m.message_id = @in_reply_to::text
       OR m.crypt_version > 0 AND m.id_tag = ANY (@in_reply_to_tags::text[])
       OR m.in_reply_to = @message_id::text
       OR m.reference_ids @> ARRAY[@message_id::text]
       OR m.crypt_version > 0 AND m.in_reply_to_tag = ANY (@message_id_tags::text[])
       OR m.crypt_version > 0 AND m.reference_tags && @message_id_tags::text[])
  AND EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id = m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[])))
  AND (m.store_id = 0 OR NOT EXISTS (
      SELECT 1 FROM message_locations l
      JOIN folders f ON f.id = l.folder_id
      WHERE l.message_sha256 = m.sha256 AND l.store_id < m.store_id AND f.account_id = ANY (@accounts::bigint[])
        AND (f.account_id = ANY (@scope_all_folder_accounts::bigint[]) OR scope_folder_granted(f.account_id, f.id, @scope_folder_accounts::bigint[], @scope_folders::bigint[]) OR f.account_id = ANY (@scope_address_accounts::bigint[]) AND scope_address_granted(l.id, f.account_id, @scope_address_accounts::bigint[], @scope_address_keys::text[], @scope_address_from::timestamptz[], @scope_address_until::timestamptz[]))))
  AND (@scope_after::timestamptz IS NULL OR m.sort_at >= @scope_after::timestamptz)
  AND (@scope_before::timestamptz IS NULL OR m.sort_at < @scope_before::timestamptz)`
)
