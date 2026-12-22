package store_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestEnvelopeAddressKeysMigrationCost measures 00058_envelope_address_keys
// (pklnx/archivum#128, part 1) on a journal of MAIL_ARCHIVE_BENCH_ENVELOPES
// envelopes (default 1,000,000): MAIL FROM and three recipients each, and
// every thousandth an Exchange journal report with 10,000 recipients. It
// logs the time of the migration, its WAL and the sizes before and after
// (numbers in docs/guide/operations.md, "One-time steps"), then the time
// of the backfill (batches of store.AddressKeysBatch, plaintext envelopes)
// with the size of the keys and their index, and the time of the
// rollback. The seed bypasses the triggers (session_replication_role, as
// a superuser). It asserts nothing about time and runs only with
// MAIL_ARCHIVE_BENCH=1:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestEnvelopeAddressKeysMigrationCost -v -timeout 2h ./internal/store/
func TestEnvelopeAddressKeysMigrationCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_ENVELOPES", 1000000)
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	u, err := st.CreateUser(ctx, "owner", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Name: "journal", Enabled: true, OwnerID: &u.ID}
	if err := st.CreateSMTPAccount(ctx, acc, []string{"journal@archive.test"}); err != nil {
		t.Fatal(err)
	}
	sid, _ := accountStore(t, c, acc.ID)
	var folder int64
	if err := c.QueryRow(ctx, `SELECT id FROM folders WHERE account_id = $1`, acc.ID).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	migrateDownTo(t, st, "00058_envelope_address_keys")
	benchTablespace(t, c)
	seedStart := time.Now()
	seed := fmt.Sprintf(`
SET session_replication_role = replica;
INSERT INTO messages (sha256, size, stored_path, store_id, subject, from_addr, to_addr, message_id, body_text, sent_at)
SELECT encode(sha256(('e' || i)::bytea), 'hex'), 20000, 'messages/' || i, %[2]d, 'subject ' || i, 'sender' || (i %% 1000) || '@example.com',
       'kunde' || (i %% 5000) || '@example.com', '<' || i || '@example.com>', 'body ' || i, now() - (i || ' minutes')::interval
FROM generate_series(1, %[1]d) i;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, internal_date, store_id)
SELECT encode(sha256(('e' || i)::bytea), 'hex'), %[3]d, 1, i, now() - (i || ' minutes')::interval, %[2]d
FROM generate_series(1, %[1]d) i;
INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, received_at, client_ip, helo)
SELECT l.id, 'Sender' || (l.uid %% 1000) || '@example.com', x.r, array_to_string(x.r, E'\n'), l.internal_date, '192.0.2.1', 'mx.example.com'
FROM message_locations l
CROSS JOIN LATERAL (SELECT CASE WHEN l.uid %% 1000 = 0
    THEN ARRAY(SELECT 'member' || k || '@example.com' FROM generate_series(1, 10000) k)
    ELSE ARRAY['Kunde' || (l.uid %% 5000) || '@example.com', 'bcc' || (l.uid %% 700) || '@example.com', 'info@example.com'] END) x (r)
WHERE l.folder_id = %[3]d;
SET session_replication_role = DEFAULT;
`, n, sid, folder)
	if _, err := c.Exec(ctx, seed); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`VACUUM ANALYZE`, `CHECKPOINT`} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	sizes := func() string {
		var keys, idx float64
		if err := c.QueryRow(ctx, `SELECT coalesce(sum(pg_column_size(addr_keys)), 0)::float8 / 1048576 FROM envelopes`).Scan(&keys); err != nil {
			keys = 0 // the column does not exist before the migration
		}
		if err := c.QueryRow(ctx, `SELECT coalesce((SELECT pg_relation_size('envelopes_addr_keys_idx')), 0)::float8 / 1048576`).Scan(&idx); err != nil {
			idx = 0
		}
		return fmt.Sprintf("envelopes %.0f MB (addr_keys %.0f MB, its index %.0f MB), database %.0f MB", relationMB(t, c, "envelopes"), keys, idx, dbMB(t, c))
	}
	var envs int64
	if err := c.QueryRow(ctx, `SELECT count(*) FROM envelopes`).Scan(&envs); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d envelopes in %v; %s", envs, time.Since(seedStart).Round(time.Second), sizes())

	wal := walLSN(t, c)
	start := time.Now()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	var walBytes int64
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("00058 up on %d envelopes: %v, WAL %.1f MB; after: %s", envs, took.Round(10*time.Millisecond), float64(walBytes)/(1<<20), sizes())

	start = time.Now()
	left, err := st.CountEnvelopesWithoutAddressKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("count of the envelopes without keys: %d in %v", left, time.Since(start).Round(time.Millisecond))

	wal = walLSN(t, c)
	start = time.Now()
	after, batches := int64(0), 0
	for {
		res, err := st.FillEnvelopeAddressKeys(ctx, after, store.AddressKeysBatch)
		if err != nil {
			t.Fatal(err)
		}
		if res.Done {
			break
		}
		after, batches = res.Next, batches+1
	}
	took = time.Since(start)
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `VACUUM ANALYZE envelopes`); err != nil {
		t.Fatal(err)
	}
	t.Logf("backfill of %d envelopes in %d batches: %v (%.0f envelopes/s), WAL %.0f MB; after: %s",
		left, batches, took.Round(time.Second), float64(left)/took.Seconds(), float64(walBytes)/(1<<20), sizes())

	if _, err := c.Exec(ctx, `CHECKPOINT`); err != nil {
		t.Fatal(err)
	}
	storetest.DownAbove(t, st, 58)
	start = time.Now()
	if m, err := st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00058_envelope_address_keys") {
		t.Fatalf("down: %s %v", m, err)
	}
	t.Logf("00058 down on %d envelopes: %v", envs, time.Since(start).Round(10*time.Millisecond))
}
