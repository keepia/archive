package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
)

// legacySeedOff and legacySeedOn wrap a seed that inserts message rows
// into store 0 and locations on them for accounts of any store, as an
// archive upgraded to #35 part 2 holds them: the location trigger is off
// while the seed runs, and store_holdings is then filled from the
// locations as migration 00048 fills it.
const (
	legacySeedOff = "ALTER TABLE message_locations DISABLE TRIGGER message_locations_store_guard;\n"
	legacySeedOn  = `
ALTER TABLE message_locations ENABLE TRIGGER message_locations_store_guard;
INSERT INTO store_holdings (store_id, sha256, row_store_id, locations)
SELECT a.store_id, l.message_sha256, l.store_id, count(*)
FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN accounts a ON a.id = f.account_id
WHERE l.store_id <> a.store_id
GROUP BY a.store_id, l.message_sha256, l.store_id
ON CONFLICT (store_id, sha256) DO UPDATE SET locations = EXCLUDED.locations;
ANALYZE;
`
)

// legacySeed wraps seed in legacySeedOff and legacySeedOn.
func legacySeed(seed string) string { return legacySeedOff + seed + legacySeedOn }

// seedGroupFolders seeds groups for the group lookup tests in SQL: the
// default group with users × accounts × folders folders, a second group
// "other" with the same shape, and unowned accounts without an owner
// (group 0) with one folder each. Every message has one location in a
// folder of each of the three groups, so a hash has few copies: the case
// in which a lookup by hash is cheapest for the planner. The rows are in
// store 0, held by the accounts' stores (legacySeed). It returns the
// default group's id.
func seedGroupFolders(t *testing.T, conn *pgx.Conn, users, accounts, folders, unowned, messages int) int64 {
	t.Helper()
	ctx := context.Background()
	seed := legacySeed(fmt.Sprintf(`
INSERT INTO customer_groups (name) VALUES ('other');
INSERT INTO users (name, password_hash, group_id)
SELECT 'g' || g.id || '-u' || u, 'x', g.id FROM customer_groups g, generate_series(1, %[1]d) u;
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
SELECT 'acct' || a, 'h', 993, 'tls', 'u', '\x00', u.id FROM users u, generate_series(1, %[2]d) a;
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
SELECT 'unowned' || a, 'h', 993, 'tls', 'u', '\x00', NULL FROM generate_series(1, %[4]d) a;
INSERT INTO folders (account_id, name, uidvalidity)
SELECT a.id, 'folder' || f, 1 FROM accounts a, generate_series(1, %[3]d) f WHERE a.owner_id IS NOT NULL;
INSERT INTO folders (account_id, name, uidvalidity)
SELECT a.id, 'INBOX', 1 FROM accounts a WHERE a.owner_id IS NULL;
CREATE TEMP TABLE seed_gf AS
SELECT row_number() OVER (PARTITION BY coalesce(u.group_id, 0) ORDER BY f.id) - 1 AS n, coalesce(u.group_id, 0) AS group_id, f.id
FROM folders f JOIN accounts a ON a.id = f.account_id LEFT JOIN users u ON u.id = a.owner_id;
INSERT INTO messages (sha256, size, stored_path)
SELECT encode(sha256(i::text::bytea), 'hex'), 1000, 'x' FROM generate_series(1, %[5]d) i;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid)
SELECT encode(sha256(i::text::bytea), 'hex'), gf.id, 1, i
FROM generate_series(1, %[5]d) i
CROSS JOIN (SELECT group_id, count(*) AS c FROM seed_gf GROUP BY group_id) gc
JOIN seed_gf gf ON gf.group_id = gc.group_id AND gf.n = i %% gc.c;
ANALYZE;`, users, accounts, folders, unowned, messages))
	if _, err := conn.Exec(ctx, seed); err != nil {
		t.Fatal(err)
	}
	var group int64
	if err := conn.QueryRow(ctx, `SELECT min(id) FROM customer_groups`).Scan(&group); err != nil {
		t.Fatal(err)
	}
	return group
}

// seedHash is the hash seedGroupFolders stores for message i.
func seedHash(i int) string {
	h := sha256.Sum256([]byte(strconv.Itoa(i)))
	return hex.EncodeToString(h[:])
}
