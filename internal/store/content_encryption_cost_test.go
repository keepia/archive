package store_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestContentEncryptionMigrationCost measures 00053_content_encryption
// (#22, part 1a) on an archive of MAIL_ARCHIVE_BENCH_MESSAGES messages
// (default 1,000,000) with rows of about 1.7 KB, 1.2 locations per
// message, the attachment text of a tenth and an envelope on a tenth of
// the locations, in 20 accounts with stores of their own: the time of the
// migration, the WAL it writes and the sizes before and after (numbers in
// docs/guide/operations.md, "One-time steps"), and the time of its
// rollback. The seed bypasses the triggers (session_replication_role, as a
// superuser). It asserts nothing about time and runs only with
// MAIL_ARCHIVE_BENCH=1:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestContentEncryptionMigrationCost -v -timeout 2h ./internal/store/
func TestContentEncryptionMigrationCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_MESSAGES", 1000000)
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	migrateDownTo(t, st, "00055_content_encryption_rights", "00054_content_crypt", "00053_content_encryption")
	benchTablespace(t, c)
	seedStart := time.Now()
	seed := fmt.Sprintf(`
INSERT INTO customer_groups (name) VALUES ('Bench');
INSERT INTO users (name, password_hash, group_id) VALUES ('owner', 'x', (SELECT id FROM customer_groups WHERE name = 'Bench'));
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
SELECT 'acct' || a, 'h', 993, 'tls', 'u', '\x00', (SELECT id FROM users WHERE name = 'owner') FROM generate_series(1, 20) a;
INSERT INTO folders (account_id, name, uidvalidity) SELECT a.id, 'folder' || f, 1 FROM accounts a, generate_series(1, 5) f;
CREATE TEMP TABLE seed_f AS SELECT dense_rank() OVER (ORDER BY a.id) - 1 AS an,
	row_number() OVER (PARTITION BY a.id ORDER BY f.id) - 1 AS k, f.id, a.store_id
	FROM folders f JOIN accounts a ON a.id = f.account_id;
SET session_replication_role = replica;
INSERT INTO messages (sha256, size, stored_path, store_id, subject, from_addr, to_addr, message_id, thread_id, body_text, sent_at, has_attachment)
SELECT encode(sha256(i::text::bytea), 'hex'), 50000, 'messages/' || i, f.store_id, 'subject ' || i, 'sender' || (i %% 1000) || '@example.com',
       'rcpt' || (i %% 300) || '@example.com', '<' || i || '@example.com>', '<' || (i / 4) || '@example.com>',
       repeat('lorem ipsum dolor ', 90) || i, now() - (i || ' minutes')::interval, i %% 10 = 0
FROM generate_series(1, %[1]d) i JOIN seed_f f ON f.an = i %% 20 AND f.k = 0;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, internal_date, attachment_text_ok, store_id)
SELECT encode(sha256(i::text::bytea), 'hex'), f.id, 1, i, now(), true, f.store_id
FROM generate_series(1, %[1]d) i JOIN seed_f f ON f.an = i %% 20 AND f.k = 0;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, internal_date, attachment_text_ok, store_id)
SELECT encode(sha256(i::text::bytea), 'hex'), f.id, 1, i, now(), true, f.store_id
FROM generate_series(1, %[1]d, 5) i JOIN seed_f f ON f.an = i %% 20 AND f.k = 1;
INSERT INTO attachment_texts (message_sha256, store_id, part_index, filename, status, body_text)
SELECT encode(sha256(i::text::bytea), 'hex'), f.store_id, 1, 'a.pdf', 'ok', repeat('text ', 200)
FROM generate_series(10, %[1]d, 10) i JOIN seed_f f ON f.an = i %% 20 AND f.k = 0;
INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, client_ip, helo, addr_keys)
SELECT id, 'sender@example.com', ARRAY['a@example.com', 'b@example.com'], E'a@example.com\nb@example.com', '192.0.2.1', 'mx.example.com',
       ARRAY['a@example.com', 'b@example.com', 'sender@example.com']
FROM message_locations WHERE id %% 10 = 0;
SET session_replication_role = DEFAULT;
`, n)
	if _, err := c.Exec(ctx, seed); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`VACUUM ANALYZE`, `CHECKPOINT`} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	var locs, envs int64
	if err := c.QueryRow(ctx, `SELECT (SELECT count(*) FROM message_locations), (SELECT count(*) FROM envelopes)`).Scan(&locs, &envs); err != nil {
		t.Fatal(err)
	}
	sizes := func() string {
		return fmt.Sprintf("messages %.0f MB, attachment_texts %.0f MB, envelopes %.0f MB, accounts %.2f MB, database %.0f MB",
			relationMB(t, c, "messages"), relationMB(t, c, "attachment_texts"), relationMB(t, c, "envelopes"), relationMB(t, c, "accounts"), dbMB(t, c))
	}
	t.Logf("seeded %d messages, %d locations, %d envelopes in %v; %s", n, locs, envs, time.Since(seedStart).Round(time.Second), sizes())

	wal := walLSN(t, c)
	start := time.Now()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	t.Logf("00053 ran from %s to %s (UTC)", start.UTC().Format("15:04:05.000"), start.Add(took).UTC().Format("15:04:05.000"))
	var walBytes int64
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("00053 up on %d messages: %v, WAL %.0f MB; after: %s", n, took.Round(10*time.Millisecond), float64(walBytes)/(1<<20), sizes())

	for _, q := range []string{`CHECKPOINT`} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	migrateDownTo(t, st, "00055_content_encryption_rights", "00054_content_crypt")
	start = time.Now()
	if m, err := st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00053_content_encryption") {
		t.Fatalf("down: %s %v", m, err)
	}
	t.Logf("00053 down on %d messages: %v", n, time.Since(start).Round(10*time.Millisecond))
}
