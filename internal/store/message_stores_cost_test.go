package store_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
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
// 1), with 00048_store_per_account (part 2) after it and then alone, on
// an archive of MAIL_ARCHIVE_BENCH_MESSAGES messages (default 1,000,000)
// with rows of about 1.7 KB, 1.2 locations per message, the
// extraction state of every message and the attachment text of a tenth:
// the time of the migration, the WAL it writes and the sizes before and
// after (numbers in docs/guide/operations.md, "One-time steps"). Peak
// memory and temporary files are read from the server while it runs. It
// asserts nothing about time and runs only with MAIL_ARCHIVE_BENCH=1:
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
SELECT encode(sha256(i::text::bytea), 'hex'), 1 FROM generate_series(1, %[1]d) i;
INSERT INTO attachment_texts (message_sha256, part_index, filename, status, body_text)
SELECT encode(sha256(i::text::bytea), 'hex'), 1, 'a.pdf', 'ok', repeat('text ', 200) FROM generate_series(10, %[1]d, 10) i;
INSERT INTO jobs (kind, key, message_sha256, max_attempts)
SELECT 'attachment_text', encode(sha256(i::text::bytea), 'hex'), encode(sha256(i::text::bytea), 'hex'), 3 FROM generate_series(1, %[1]d, 1000) i;
`, n)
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
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	// For a sampler of the server's processes (peak memory, temporary
	// files), which keeps its own clock. Migrate applies 00048 too.
	t.Logf("00047 and 00048 ran from %s to %s (UTC)", start.UTC().Format("15:04:05.000"), start.Add(took).UTC().Format("15:04:05.000"))
	var walBytes int64
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("00047 and 00048 on %d messages: %v, WAL %.0f MB; after: messages %.0f MB, message_locations %.0f MB, attachment_texts %.0f MB, attachment_index_state %.0f MB, database %.0f MB",
		n, took.Round(10*time.Millisecond), float64(walBytes)/(1<<20), relationMB(t, c, "messages"), relationMB(t, c, "message_locations"),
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
	start = time.Now()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	took = time.Since(start)
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	var holdings int64
	if err := c.QueryRow(ctx, `SELECT count(*) FROM store_holdings`).Scan(&holdings); err != nil {
		t.Fatal(err)
	}
	t.Logf("00048 on %d messages, %d locations: %v, WAL %.0f MB; store_holdings %d rows, %.0f MB",
		n, locs, took.Round(10*time.Millisecond), float64(walBytes)/(1<<20), holdings, relationMB(t, c, "store_holdings"))

	// Down, for development: the same work backwards.
	start = time.Now()
	downMessageStoresMigration(t, st)
	t.Logf("00048 and 00047 down on %d messages: %v", n, time.Since(start).Round(10*time.Millisecond))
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
