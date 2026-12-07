package store_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// switchCostRun is one measured switch: a fresh database with one account
// in a deduplicating group, MAIL_ARCHIVE_BENCH_LOCATIONS messages of about
// 1.7 KB with one location each, in the group's store. With legacy the
// rows are then put where an upgrade from 1.8.0 leaves them (store 0,
// which the group's store holds through store_holdings, as 00048 fills
// them). It returns the time of SwitchStore and the WAL it wrote.
func switchCostRun(t *testing.T, n int, legacy bool) (time.Duration, int64) {
	t.Helper()
	ctx := context.Background()
	st, url := storetest.NewWithURL(t)
	c := connect(t, url)
	benchTablespace(t, c)
	storetest.Deduplicate(t, st)
	u, err := st.CreateUser(ctx, "owner", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	seedStart := time.Now()
	if _, err := c.Exec(ctx, fmt.Sprintf(`
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
VALUES ('acct', 'h', 993, 'tls', 'u', '\x00', %[2]d);
INSERT INTO folders (account_id, name, uidvalidity) SELECT id, 'INBOX', 1 FROM accounts;
CREATE TEMP TABLE switch_cost_seed AS
SELECT f.id AS folder_id, a.store_id FROM folders f JOIN accounts a ON a.id = f.account_id;
INSERT INTO messages (store_id, sha256, size, stored_path, subject, from_addr, body_text, sent_at)
SELECT s.store_id, encode(sha256(i::text::bytea), 'hex'), 50000, 'messages/' || i, 'subject ' || i, 'sender' || (i %% 1000) || '@example.com',
       repeat('lorem ipsum dolor ', 90) || i, now() - (i || ' minutes')::interval
FROM generate_series(1, %[1]d) i CROSS JOIN switch_cost_seed s;
INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid, internal_date, attachment_text_ok)
SELECT s.store_id, encode(sha256(i::text::bytea), 'hex'), s.folder_id, 1, i, now(), true
FROM generate_series(1, %[1]d) i CROSS JOIN switch_cost_seed s;
DROP TABLE switch_cost_seed;`, n, u.ID)); err != nil {
		t.Fatal(err)
	}
	var accountID, group int64
	if err := c.QueryRow(ctx, `SELECT a.id, a.store_id FROM accounts a`).Scan(&accountID, &group); err != nil {
		t.Fatal(err)
	}
	if legacy {
		storetest.Upgraded(t, url)
		var held int64
		if err := c.QueryRow(ctx, `SELECT count(*) FROM store_holdings WHERE store_id = $1 AND row_store_id = 0`, group).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if held != int64(n) {
			t.Fatalf("the group's store holds %d rows of store 0 before the switch, want %d", held, n)
		}
	}
	// The first touch of each page writes a full page: the worst case.
	for _, q := range []string{`VACUUM ANALYZE`, `CHECKPOINT`} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	seeded := time.Since(seedStart).Round(time.Second)

	wal := walLSN(t, c)
	start := time.Now()
	sw, err := st.SwitchStore(ctx, accountID, store.SwitchSeparate)
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	var walBytes int64
	if err := c.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, wal).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}

	// What the switch must have done, whatever it cost.
	var own, owned, holdings, groupHoldings, locations int64
	if err := c.QueryRow(ctx, `
		SELECT (SELECT store_id FROM accounts WHERE id = $1),
		       (SELECT count(*) FROM message_stores WHERE id = $2 AND account_id = $1),
		       (SELECT count(*) FROM store_holdings WHERE store_id = $2),
		       (SELECT count(*) FROM store_holdings WHERE store_id = $3),
		       (SELECT count(*) FROM message_locations l JOIN folders f ON f.id = l.folder_id WHERE f.account_id = $1)`,
		accountID, sw.To, group).Scan(&own, &owned, &holdings, &groupHoldings, &locations); err != nil {
		t.Fatal(err)
	}
	if sw.To == 0 || sw.To == group || owned != 1 {
		t.Fatalf("the switch returned store %d (the group's is %d; own stores of the account: %d)", sw.To, group, owned)
	}
	if own != sw.To {
		t.Fatalf("accounts.store_id = %d, want the new store %d", own, sw.To)
	}
	if holdings != int64(n) {
		t.Fatalf("the account's own store holds %d rows, want %d", holdings, n)
	}
	if legacy && groupHoldings != 0 {
		t.Fatalf("the group's store still holds %d rows of store 0", groupHoldings)
	}
	if locations != int64(n) {
		t.Fatalf("the account has %d locations after the switch, want %d", locations, n)
	}
	t.Logf("seeded %d locations in %v; switch %v, WAL %.0f MB", n, seeded, took.Round(time.Millisecond), float64(walBytes)/(1<<20))
	return took, walBytes
}

// TestStoreSwitchCost measures the store switch (#35, part 3: the function
// store_switch of 00049, SwitchStore) of an account with
// MAIL_ARCHIVE_BENCH_LOCATIONS locations (default 100,000; one message of
// about 1.7 KB each) in two cases: the rows are the group store's own, or
// they are store-0 rows the group's store holds, as an upgrade from 1.8.0
// leaves them (the case with the large WAL: it deletes the group store's
// holdings). Each case runs three times on a fresh database after VACUUM
// and CHECKPOINT, so that the first touch of a page writes a full page;
// the log gives the minimum, median and maximum of the time and the WAL
// (numbers in docs/guide/operations.md, "One-time steps"). It asserts what
// the switch did, never its time, and runs only with MAIL_ARCHIVE_BENCH=1:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestStoreSwitchCost -v -timeout 2h ./internal/store/
func TestStoreSwitchCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_LOCATIONS", 100000)
	for _, c := range []struct {
		name   string
		legacy bool
	}{
		{"on the group's store", false},
		{"on store-0 messages", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var times []time.Duration
			var wals []int64
			for run := 1; run <= 3; run++ {
				t.Run(fmt.Sprintf("run %d", run), func(t *testing.T) {
					d, w := switchCostRun(t, n, c.legacy)
					times, wals = append(times, d), append(wals, w)
				})
			}
			if len(times) != 3 {
				t.Fatalf("%d of 3 runs finished", len(times))
			}
			slices.Sort(times)
			slices.Sort(wals)
			mb := func(b int64) float64 { return float64(b) / (1 << 20) }
			t.Logf("switch of %d locations %s: time min %v, median %v, max %v; WAL min %.0f MB, median %.0f MB, max %.0f MB",
				n, c.name, times[0].Round(time.Millisecond), times[1].Round(time.Millisecond), times[2].Round(time.Millisecond),
				mb(wals[0]), mb(wals[1]), mb(wals[2]))
		})
	}
}
