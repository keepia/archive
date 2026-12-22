package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestAddressScopeCost measures the read paths with access by address
// (pklnx/archivum#128, part 2, plan 2.6): a journal of
// MAIL_ARCHIVE_BENCH_ENVELOPES envelopes (default 1,000,000; MAIL FROM and
// four recipients each, every thousandth an Exchange journal report with
// 10,000 recipients) and an IMAP account of the same number of messages
// for a user without access by address. The journal's owner and the IMAP
// user run the same requests on the base (without the address arm) and on
// this branch: the first page, a word search (1 % of the messages), the
// threads, the folder counts, a message's detail and its conversation.
// Then the readers: 500 with 2 entries each, one at the limit of 100
// entries, one whose addresses are in about 0.2 % of the journal, one with
// 5 %, one with none, one whose address is in every report, and a user
// with a small IMAP account of their own (measured before, too) with an
// entry (the walk instead of the narrowed path). The seed bypasses the triggers (session_replication_role, as a
// superuser). It asserts nothing about time and runs only with
// MAIL_ARCHIVE_BENCH=1:
//
//	MAIL_ARCHIVE_BENCH=1 go test -run TestAddressScopeCost -v -timeout 3h ./internal/store/
//
// For the base, the file without the part between the reader markers
// runs on the commit before this one.
func TestAddressScopeCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := benchSize(t, "MAIL_ARCHIVE_BENCH_ENVELOPES", 1000000)
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	benchTablespace(t, c)
	owner, err := st.CreateUser(ctx, "owner", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	journal := &store.Account{Name: "journal", Enabled: true, OwnerID: &owner.ID}
	if err := st.CreateSMTPAccount(ctx, journal, []string{"journal@archive.test"}); err != nil {
		t.Fatal(err)
	}
	jStore, _ := accountStore(t, c, journal.ID)
	var jFolder int64
	if err := c.QueryRow(ctx, `SELECT id FROM folders WHERE account_id = $1`, journal.ID).Scan(&jFolder); err != nil {
		t.Fatal(err)
	}
	imapUser, err := st.CreateUser(ctx, "imapuser", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	_, imapStore, imapFolder := benchIMAPAccount(t, c, "mailbox", imapUser.ID)

	seedStart := time.Now()
	seed := fmt.Sprintf(`
SET session_replication_role = replica;
INSERT INTO messages (sha256, size, stored_path, store_id, subject, from_addr, to_addr, message_id, body_text, sent_at)
SELECT encode(sha256(('e' || i)::bytea), 'hex'), 20000, 'messages/e' || i, %[2]d, 'subject ' || i, 'sender' || (i %% 1000) || '@example.com',
       'kunde' || (i %% 5000) || '@example.com', '<e' || i || '@example.com>',
       'lorem ipsum ' || CASE WHEN i %% 100 = 0 THEN 'quarterly ' ELSE '' END || i, now() - (i || ' minutes')::interval
FROM generate_series(1, %[1]d) i;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, internal_date, store_id, attachment_text_ok)
SELECT encode(sha256(('e' || i)::bytea), 'hex'), %[3]d, 1, i, now() - (i || ' minutes')::interval, %[2]d, true
FROM generate_series(1, %[1]d) i;
INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, received_at, client_ip, helo, addr_keys)
SELECT l.id, x.f, x.r, array_to_string(x.r, E'\n'), l.internal_date, '192.0.2.1', 'mx.example.com', x.f || x.r
FROM message_locations l
CROSS JOIN LATERAL (SELECT 'sender' || (l.uid %% 1000) || '@example.com', CASE WHEN l.uid %% 1000 = 0
    THEN ARRAY(SELECT 'member' || k || '@example.com' FROM generate_series(1, 10000) k)
    ELSE ARRAY['kunde' || (l.uid %% 5000) || '@example.com', 'bcc' || (l.uid %% 700) || '@example.com',
               'team' || (l.uid %% 20) || '@example.com', 'info@example.com'] END) x (f, r)
WHERE l.folder_id = %[3]d;
INSERT INTO messages (sha256, size, stored_path, store_id, subject, from_addr, to_addr, message_id, body_text, sent_at)
SELECT encode(sha256(('i' || i)::bytea), 'hex'), 20000, 'messages/i' || i, %[4]d, 'subject ' || i, 'sender' || (i %% 1000) || '@example.com',
       'imapuser@example.com', '<i' || i || '@example.com>',
       'lorem ipsum ' || CASE WHEN i %% 100 = 0 THEN 'quarterly ' ELSE '' END || i, now() - (i || ' minutes')::interval
FROM generate_series(1, %[1]d) i;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, internal_date, store_id, attachment_text_ok)
SELECT encode(sha256(('i' || i)::bytea), 'hex'), %[5]d, 1, i, now() - (i || ' minutes')::interval, %[4]d, true
FROM generate_series(1, %[1]d) i;
SET session_replication_role = DEFAULT;
`, n, jStore, jFolder, imapStore, imapFolder)
	if _, err := c.Exec(ctx, seed); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d journal envelopes and %d IMAP messages in %v; envelopes %.0f MB, messages %.0f MB, database %.0f MB",
		n, n, time.Since(seedStart).Round(time.Second), relationMB(t, c, "envelopes"), relationMB(t, c, "messages"), dbMB(t, c))

	measure := func(who string, uid int64, sha string) {
		t.Helper()
		sc := storetest.Viewer(t, st, uid)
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
				m := 0
				for _, a := range r {
					for _, f := range a.Folders {
						m += int(f.Messages)
					}
				}
				return m
			}},
			{"detail", func() int {
				if sha == "" {
					return 0
				}
				d, err := st.GetMessageDetail(ctx, sc, sha)
				if err != nil {
					t.Fatal(err)
				}
				return len(d.Locations)
			}},
			{"conversation", func() int {
				if sha == "" {
					return 0
				}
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
			t.Logf("%s: %s: %d, median %v, max %v", who, cs.name, got, medianOf(times).Round(100*time.Microsecond), slices.Max(times).Round(100*time.Microsecond))
		}
	}
	// A user with a small IMAP account of their own: on this branch it
	// gets an entry later and then takes the walk.
	walker, err := st.CreateUser(ctx, "walker", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	_, wStore, wFolder := benchIMAPAccount(t, c, "own", walker.ID)
	if _, err := c.Exec(ctx, fmt.Sprintf(`
SET session_replication_role = replica;
INSERT INTO messages (sha256, size, stored_path, store_id, subject, from_addr, sent_at)
SELECT encode(sha256(('w' || i)::bytea), 'hex'), 20000, 'messages/w' || i, %[1]d, 'own ' || i, 'x@example.com', now() - (i || ' hours')::interval
FROM generate_series(1, 1000) i;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid, internal_date, store_id, attachment_text_ok)
SELECT encode(sha256(('w' || i)::bytea), 'hex'), %[2]d, 1, i, now() - (i || ' hours')::interval, %[1]d, true
FROM generate_series(1, 1000) i;
SET session_replication_role = DEFAULT;
ANALYZE;`, wStore, wFolder)); err != nil {
		t.Fatal(err)
	}
	measure("owner", owner.ID, benchSHA("e", n/2))
	measure("IMAP-only user", imapUser.ID, benchSHA("i", n/2))
	measure("small user, 1,000 own messages", walker.ID, benchSHA("w", 500))

	// --- readers (#128, part 2): begin
	entry := func(uid int64, addr string) {
		t.Helper()
		if _, err := st.AddAddressAccess(ctx, journal.Ref(), uid, addr, "2000-01-01", ""); err != nil {
			t.Fatalf("entry %s: %v", addr, err)
		}
	}
	reader := func(name string, addrs ...string) int64 {
		t.Helper()
		u, err := st.CreateUser(ctx, name, "h", false)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range addrs {
			entry(u.ID, a)
		}
		return u.ID
	}
	start := time.Now()
	for i := range 500 {
		reader(fmt.Sprintf("filler%d", i), fmt.Sprintf("kunde%d@example.com", 1000+2*i), fmt.Sprintf("kunde%d@example.com", 1001+2*i))
	}
	var limitAddrs []string
	for i := range store.MaxAddressAccessPerUser {
		limitAddrs = append(limitAddrs, fmt.Sprintf("kunde%d@example.com", i))
	}
	readers := []struct {
		name  string
		id    int64
		addrs []string
	}{
		{name: "reader, 0.2 %", addrs: []string{"bcc5@example.com", "kunde4000@example.com"}},
		{name: "reader, 5 %", addrs: []string{"team3@example.com"}},
		{name: "reader, none", addrs: []string{"nobody@example.com"}},
		{name: "reader, 100 entries", addrs: limitAddrs},
		{name: "reader in every report", addrs: []string{"member42@example.com"}},
	}
	for i := range readers {
		readers[i].id = reader(fmt.Sprintf("reader%d", i), readers[i].addrs...)
	}
	entry(walker.ID, "bcc6@example.com")
	readers = append(readers, struct {
		name  string
		id    int64
		addrs []string
	}{"small user with an entry (walk)", walker.ID, []string{"bcc6@example.com"}})
	t.Logf("entries for %d readers in %v", 500+len(readers), time.Since(start).Round(time.Millisecond))
	for _, r := range readers {
		var visible int64
		var sha string
		if err := c.QueryRow(ctx, `SELECT count(*) FROM envelopes WHERE addr_keys && $1::text[]`, r.addrs).Scan(&visible); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRow(ctx, `SELECT l.message_sha256 FROM envelopes e JOIN message_locations l ON l.id = e.location_id
			WHERE e.addr_keys && $1::text[] ORDER BY l.id LIMIT 1`, r.addrs).Scan(&sha); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		t.Logf("%s: %d entries, %d envelopes (%.2f %% of the journal)", r.name, len(r.addrs), visible, 100*float64(visible)/float64(n))
		measure(r.name, r.id, sha)
	}
	// --- readers (#128, part 2): end
}

// benchIMAPAccount creates an IMAP account with one folder for the user and
// returns the account, its store and the folder.
func benchIMAPAccount(t *testing.T, c *pgx.Conn, name string, owner int64) (account, storeID, folder int64) {
	t.Helper()
	ctx := context.Background()
	if err := c.QueryRow(ctx, `INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
		VALUES ($1, 'h', 993, 'tls', 'u', '\x00', $2) RETURNING id`, name, owner).Scan(&account); err != nil {
		t.Fatal(err)
	}
	if err := c.QueryRow(ctx, `INSERT INTO folders (account_id, name, uidvalidity) VALUES ($1, 'INBOX', 1) RETURNING id`, account).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	storeID, _ = accountStore(t, c, account)
	return account, storeID, folder
}

// benchSHA is the hash the seed gives message i with the prefix p.
func benchSHA(p string, i int) string {
	h := sha256.Sum256(fmt.Appendf(nil, "%s%d", p, i))
	return hex.EncodeToString(h[:])
}
