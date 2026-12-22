package store_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// benchSize reads a size from the environment, def without it.
func benchSize(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("%s: %q", name, v)
	}
	return n
}

// benchTablespace moves the tables and indexes of the test database to the
// tablespace MAIL_ARCHIVE_BENCH_TABLESPACE names, if set (a disk-backed one
// when the server's data directory is in memory).
func benchTablespace(t *testing.T, c *pgx.Conn) {
	t.Helper()
	ts := os.Getenv("MAIL_ARCHIVE_BENCH_TABLESPACE")
	if ts == "" {
		return
	}
	for _, sql := range []string{
		`ALTER TABLE ALL IN TABLESPACE pg_default SET TABLESPACE ` + pgx.Identifier{ts}.Sanitize(),
		`ALTER INDEX ALL IN TABLESPACE pg_default SET TABLESPACE ` + pgx.Identifier{ts}.Sanitize(),
	} {
		if _, err := c.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
}

// relationMB is the size of a table with its indexes and TOAST, in MB.
func relationMB(t *testing.T, c *pgx.Conn, table string) float64 {
	t.Helper()
	var b int64
	if err := c.QueryRow(context.Background(), `SELECT pg_total_relation_size($1::regclass)`, table).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return float64(b) / (1 << 20)
}

func walLSN(t *testing.T, c *pgx.Conn) string {
	t.Helper()
	var lsn string
	if err := c.QueryRow(context.Background(), `SELECT pg_current_wal_lsn()::text`).Scan(&lsn); err != nil {
		t.Fatal(err)
	}
	return lsn
}

// TestMessageStoresMigrationCost measures 00047_message_stores (#35, part
// 1), with 00048_store_per_account (part 2) after it and then alone, and
// 00049_store_split (part 3) alone with its index, on
// an archive of MAIL_ARCHIVE_BENCH_MESSAGES messages (default 1,000,000)
// with rows of about 1.7 KB, 1.2 locations per message, the
// extraction state of every message and the attachment text of a tenth:
// the time of the migration, the WAL it writes and the sizes before and
// after (numbers in docs/guide/operations.md, "One-time steps"). A Migrate
// applies every migration that is pending, so each phase logs the time of
// each migration it applied (migrateTimed). Peak
// memory and temporary files are read from the server while it runs. It
// asserts nothing about time (only that the per-migration times add up and
// that the index is valid) and runs only with MAIL_ARCHIVE_BENCH=1:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestMessageStoresMigrationCost -v -timeout 2h ./internal/store/
func TestMessageStoresMigrationCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_MESSAGES", 1000000)
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	downMessageStoresMigration(t, st)
	benchTablespace(t, c)
	seedStart := time.Now()
	seed := fmt.Sprintf(`
INSERT INTO users (name, password_hash, group_id) VALUES ('owner', 'x', (SELECT min(id) FROM customer_groups));
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
SELECT 'acct' || a, 'h', 993, 'tls', 'u', '\x00', (SELECT id FROM users WHERE name = 'owner') FROM generate_series(1, 20) a;
INSERT INTO folders (account_id, name, uidvalidity) SELECT a.id, 'folder' || f, 1 FROM accounts a, generate_series(1, 5) f;
CREATE TEMP TABLE seed_f AS SELECT row_number() OVER (ORDER BY id) - 1 AS n, id FROM folders;
INSERT INTO messages (sha256, size, stored_path, subject, from_addr, body_text, sent_at, has_attachment)
SELECT encode(sha256(i::text::bytea), 'hex'), 50000, 'messages/' || i, 'subject ' || i, 'sender' || (i %% 1000) || '@example.com',
       repeat('lorem ipsum dolor ', 90) || i, now() - (i || ' minutes')::interval, i %% 10 = 0
FROM generate_series(1, %[1]d) i;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, internal_date, attachment_text_ok)
SELECT encode(sha256(i::text::bytea), 'hex'), f.id, 1, i, now(), true
FROM generate_series(1, %[1]d) i JOIN seed_f f ON f.n = i %% 100;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, internal_date, attachment_text_ok)
SELECT encode(sha256(i::text::bytea), 'hex'), f.id, 1, i, now(), i %% 50 <> 0
FROM generate_series(1, %[1]d, 5) i JOIN seed_f f ON f.n = (i + 37) %% 100;
INSERT INTO attachment_index_state (message_sha256, version)
SELECT encode(sha256(i::text::bytea), 'hex'), %[2]d FROM generate_series(1, %[1]d) i;
INSERT INTO attachment_texts (message_sha256, part_index, filename, status, body_text)
SELECT encode(sha256(i::text::bytea), 'hex'), 1, 'a.pdf', 'ok', repeat('text ', 200) FROM generate_series(10, %[1]d, 10) i;
INSERT INTO jobs (kind, key, message_sha256, max_attempts)
SELECT 'attachment_text', encode(sha256(i::text::bytea), 'hex'), encode(sha256(i::text::bytea), 'hex'), 3 FROM generate_series(1, %[1]d, 1000) i;
`, n, store.AttachmentIndexVersion)
	if _, err := c.Exec(ctx, seed); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `CHECKPOINT`); err != nil {
		t.Fatal(err)
	}
	var locs int64
	if err := c.QueryRow(ctx, `SELECT count(*) FROM message_locations`).Scan(&locs); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d messages, %d locations in %v; messages %.0f MB, message_locations %.0f MB, attachment_texts %.0f MB, attachment_index_state %.0f MB, database %.0f MB",
		n, locs, time.Since(seedStart).Round(time.Second), relationMB(t, c, "messages"), relationMB(t, c, "message_locations"),
		relationMB(t, c, "attachment_texts"), relationMB(t, c, "attachment_index_state"), dbMB(t, c))

	// The page cache holds what the seed wrote: the "in memory" case.
	wal := walLSN(t, c)
	start := time.Now()
	took, times := migrateTimed(t, c, st)
	// For a sampler of the server's processes (peak memory, temporary
	// files), which keeps its own clock. Migrate applies every migration
	// above 00046.
	t.Logf("%s ran from %s to %s (UTC)", migrationRange(times), start.UTC().Format("15:04:05.000"), start.Add(took).UTC().Format("15:04:05.000"))
	var walBytes int64
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s on %d messages: %v (%s), WAL %.0f MB; after: messages %.0f MB, message_locations %.0f MB, attachment_texts %.0f MB, attachment_index_state %.0f MB, database %.0f MB",
		migrationRange(times), n, took.Round(10*time.Millisecond), times, float64(walBytes)/(1<<20), relationMB(t, c, "messages"), relationMB(t, c, "message_locations"),
		relationMB(t, c, "attachment_texts"), relationMB(t, c, "attachment_index_state"), dbMB(t, c))

	// 00048 alone (#35, part 2): back to every row in store 0, then Up
	// again. The 20 accounts of one user make Default wait with a group
	// store that holds every message through store_holdings, one holding
	// per message, filled from every location.
	downStorePerAccountMigration(t, st)
	if _, err := c.Exec(ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `CHECKPOINT`); err != nil {
		t.Fatal(err)
	}
	wal = walLSN(t, c)
	took, times = migrateTimed(t, c, st)
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	var holdings int64
	if err := c.QueryRow(ctx, `SELECT count(*) FROM store_holdings`).Scan(&holdings); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s on %d messages, %d locations: %v (%s), WAL %.0f MB; store_holdings %d rows, %.0f MB",
		migrationRange(times), n, locs, took.Round(10*time.Millisecond), times, float64(walBytes)/(1<<20), holdings, relationMB(t, c, "store_holdings"))

	// 00049 alone (#35, part 3): back to 00048, then Up again. It adds
	// tables and the index messages_archive_seq_idx, whose build locks
	// writes to messages; it queues the split when a store-0 row has more
	// than one holding.
	storetest.DownStoreSplit(t, st)
	for _, q := range []string{`VACUUM ANALYZE`, `CHECKPOINT`} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	wal = walLSN(t, c)
	took, times = migrateTimed(t, c, st)
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s on %d messages, %d locations, %d holdings: %v (%s), WAL %.0f MB", migrationRange(times), n, locs, holdings,
		took.Round(10*time.Millisecond), times, float64(walBytes)/(1<<20))

	// The index alone: its definition from the server, dropped, then built
	// again after a checkpoint. temp_bytes is the sort's spill.
	var indexDef string
	if err := c.QueryRow(ctx, `SELECT pg_get_indexdef('messages_archive_seq_idx'::regclass)`).Scan(&indexDef); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP INDEX messages_archive_seq_idx`, `CHECKPOINT`} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	tempBefore := tempBytes(t, c)
	wal = walLSN(t, c)
	start = time.Now()
	if _, err := c.Exec(ctx, indexDef); err != nil {
		t.Fatal(err)
	}
	took = time.Since(start)
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	tempUsed := tempBytes(t, c) - tempBefore
	var valid bool
	var indexBytes int64
	if err := c.QueryRow(ctx, `
		SELECT i.indisvalid, pg_relation_size(i.indexrelid)
		FROM pg_index i WHERE i.indexrelid = to_regclass('messages_archive_seq_idx')`).Scan(&valid, &indexBytes); err != nil {
		t.Fatalf("messages_archive_seq_idx after the build: %v", err)
	}
	if !valid {
		t.Fatal("messages_archive_seq_idx is not valid")
	}
	t.Logf("messages_archive_seq_idx on %d messages: %v, WAL %.0f MB, temporary files %.0f MB, index %.0f MB",
		n, took.Round(10*time.Millisecond), float64(walBytes)/(1<<20), float64(tempUsed)/(1<<20), float64(indexBytes)/(1<<20))

	// Down, for development: the same work backwards.
	start = time.Now()
	downMessageStoresMigration(t, st)
	t.Logf("00048 and 00047 down on %d messages: %v", n, time.Since(start).Round(10*time.Millisecond))
}

// migrationTime is the time one migration took.
type migrationTime struct {
	version int64
	took    time.Duration
}

type migrationTimes []migrationTime

func (m migrationTimes) String() string {
	var out []string
	for _, x := range m {
		out = append(out, fmt.Sprintf("%05d %v", x.version, x.took.Round(10*time.Millisecond)))
	}
	return strings.Join(out, ", ")
}

// migrationRange names the migrations of a Migrate, "00047 to 00053".
func migrationRange(m migrationTimes) string {
	if len(m) == 0 {
		return "no migration"
	}
	return fmt.Sprintf("%05d to %05d", m[0].version, m[len(m)-1].version)
}

// migrateTimed applies every pending migration and returns the wall time
// of the call and the time of each migration. The versions' own times
// come from goose_db_version: a migration's row is written in its own
// transaction, whose start is the row's AppliedAt (now() of the
// transaction), so a migration takes from its AppliedAt to the next one's;
// the last one to the end of the call, read from the server's clock.
// The times must add up to the call's wall time within a second (what
// happens before the first migration is a few milliseconds), or the
// method does not hold.
func migrateTimed(t *testing.T, c *pgx.Conn, st *store.Store) (time.Duration, migrationTimes) {
	t.Helper()
	ctx := context.Background()
	appliedBefore := map[string]bool{}
	before, err := st.MigrationStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range before {
		appliedBefore[s.Path] = s.Applied
	}
	start := time.Now()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	var end time.Time
	if err := c.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&end); err != nil {
		t.Fatal(err)
	}
	after, err := st.MigrationStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var applied []store.MigrationStatus
	for _, s := range after {
		if s.Applied && !appliedBefore[s.Path] {
			applied = append(applied, s)
		}
	}
	slices.SortFunc(applied, func(a, b store.MigrationStatus) int { return a.AppliedAt.Compare(b.AppliedAt) })
	var times migrationTimes
	var sum time.Duration
	for i, s := range applied {
		next := end
		if i+1 < len(applied) {
			next = applied[i+1].AppliedAt
		}
		num, _, _ := strings.Cut(s.Path[strings.LastIndex(s.Path, "/")+1:], "_")
		v, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			t.Fatalf("migration %q: %v", s.Path, err)
		}
		times = append(times, migrationTime{version: v, took: next.Sub(s.AppliedAt)})
		sum += next.Sub(s.AppliedAt)
	}
	if len(times) == 0 {
		t.Fatal("Migrate applied no migration")
	}
	if d := took - sum; d < -time.Second || d > time.Second {
		t.Fatalf("the migrations' times (%v) do not add up to the call's %v", times, took)
	}
	return took, times
}

// tempBytes is the temporary file bytes of the database since the
// statistics began, after the session's own counts were flushed.
func tempBytes(t *testing.T, c *pgx.Conn) int64 {
	t.Helper()
	ctx := context.Background()
	if _, err := c.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
		t.Fatal(err)
	}
	var b int64
	if err := c.QueryRow(ctx, `SELECT temp_bytes FROM pg_stat_database WHERE datname = current_database()`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return b
}

func dbMB(t *testing.T, c *pgx.Conn) float64 {
	t.Helper()
	var b int64
	if err := c.QueryRow(context.Background(), `SELECT pg_database_size(current_database())`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return float64(b) / (1 << 20)
}

// TestScopeCopiesCost measures the collapse of copies (#35, parts 1 and 2)
// for a wide scope over a group without deduplication, the worst case of
// the read paths: MAIL_ARCHIVE_BENCH_ACCOUNTS accounts (default 50) of one
// user, each with its own store as the migration gives it (part 2), and
// MAIL_ARCHIVE_BENCH_MESSAGES messages (default 100,000), each in every
// account, so every hash has a copy in every store; against the same
// archive in a deduplicating group (one row per hash in the group's store,
// the locations of all accounts on it). The user's list
// (first page, newest first), a word search, the threads, the counts, a
// message's detail and the conversation, as the web UI asks for them. It
// asserts nothing about time and runs only with MAIL_ARCHIVE_BENCH=1:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestScopeCopiesCost -v -timeout 2h ./internal/store/
func TestScopeCopiesCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	accounts := benchSize(t, "MAIL_ARCHIVE_BENCH_ACCOUNTS", 50)
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_MESSAGES", 100000)
	for _, copies := range []bool{false, true} {
		name := "one group store"
		if copies {
			name = "a store per account"
		}
		t.Run(name, func(t *testing.T) {
			st, url := storetest.NewWithURL(t)
			ctx := context.Background()
			c := connect(t, url)
			benchTablespace(t, c)
			if !copies {
				storetest.Deduplicate(t, st)
			}
			u, err := st.CreateUser(ctx, "owner", "h", false)
			if err != nil {
				t.Fatal(err)
			}
			seedStart := time.Now()
			seed := fmt.Sprintf(`
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
SELECT 'acct' || a, 'h', 993, 'tls', 'u', '\x00', %[3]d FROM generate_series(1, %[1]d) a;
INSERT INTO folders (account_id, name, uidvalidity) SELECT a.id, 'INBOX', 1 FROM accounts a;
CREATE TEMP TABLE seed_s AS
SELECT f.id AS folder_id, a.store_id FROM folders f JOIN accounts a ON a.id = f.account_id;
INSERT INTO messages (store_id, sha256, size, stored_path, subject, from_addr, body_text, sent_at)
SELECT s.store_id, encode(sha256(i::text::bytea), 'hex'), 50000, 'messages/' || i, 'subject ' || i, 'sender' || (i %% 1000) || '@example.com',
       'lorem ipsum ' || CASE WHEN i %% 100 = 0 THEN 'quarterly ' ELSE '' END || i, now() - (i || ' minutes')::interval
FROM generate_series(1, %[2]d) i CROSS JOIN (SELECT DISTINCT store_id FROM seed_s) s;
INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid, internal_date, attachment_text_ok)
SELECT s.store_id, encode(sha256(i::text::bytea), 'hex'), s.folder_id, 1, i, now(), true
FROM generate_series(1, %[2]d) i CROSS JOIN seed_s s;
`, accounts, n, u.ID)
			if _, err := c.Exec(ctx, seed); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Exec(ctx, `VACUUM ANALYZE`); err != nil {
				t.Fatal(err)
			}
			var rows, locs int64
			if err := c.QueryRow(ctx, `SELECT (SELECT count(*) FROM messages), (SELECT count(*) FROM message_locations)`).Scan(&rows, &locs); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: %d message rows, %d locations in %v; messages %.0f MB, message_locations %.0f MB",
				name, rows, locs, time.Since(seedStart).Round(time.Second), relationMB(t, c, "messages"), relationMB(t, c, "message_locations"))

			sc := storetest.Viewer(t, st, u.ID)
			sha := seedHash(n / 2)
			// The cursor of page 20: the 1000th message, newest first.
			var cursorAt time.Time
			var cursorSHA string
			if err := c.QueryRow(ctx, `SELECT sort_at, sha256 FROM messages ORDER BY sort_at DESC, sha256 DESC OFFSET 999 LIMIT 1`).Scan(&cursorAt, &cursorSHA); err != nil {
				t.Fatal(err)
			}
			cases := []struct {
				name string
				fn   func() int
			}{
				{"list, first page", func() int {
					r, err := st.SearchMessages(ctx, store.SearchFilter{Scope: sc, Limit: 50})
					if err != nil {
						t.Fatal(err)
					}
					return len(r)
				}},
				{"list, page 20", func() int {
					r, err := st.SearchMessages(ctx, store.SearchFilter{Scope: sc, Limit: 50, CursorAt: &cursorAt, CursorSHA: cursorSHA})
					if err != nil {
						t.Fatal(err)
					}
					return len(r)
				}},
				{"search (1 % of messages)", func() int {
					r, err := st.SearchMessages(ctx, store.SearchFilter{Scope: sc, Limit: 50, Query: "quarterly"})
					if err != nil {
						t.Fatal(err)
					}
					return len(r)
				}},
				{"threads, first page", func() int {
					r, err := st.SearchThreads(ctx, store.SearchFilter{Scope: sc, Limit: 50})
					if err != nil {
						t.Fatal(err)
					}
					return len(r)
				}},
				{"folder counts", func() int {
					r, err := st.ListAccountFolders(ctx, sc)
					if err != nil {
						t.Fatal(err)
					}
					return len(r)
				}},
				{"stats", func() int {
					_, unique, err := st.Stats(ctx, &u.ID)
					if err != nil {
						t.Fatal(err)
					}
					return int(unique)
				}},
				{"detail", func() int {
					d, err := st.GetMessageDetail(ctx, sc, sha)
					if err != nil {
						t.Fatal(err)
					}
					return len(d.Locations)
				}},
				{"conversation", func() int {
					cv, err := st.GetConversation(ctx, sc, sha)
					if err != nil {
						t.Fatal(err)
					}
					return len(cv.Messages)
				}},
			}
			for _, cs := range cases {
				var times []time.Duration
				got := 0
				for i := range 8 { // the first 3 warm the cache
					start := time.Now()
					got = cs.fn()
					if i >= 3 {
						times = append(times, time.Since(start))
					}
				}
				t.Logf("%s: %s: %d results, median %v, max %v", name, cs.name, got, medianOf(times).Round(100*time.Microsecond), slices.Max(times).Round(100*time.Microsecond))
			}
		})
	}
}
