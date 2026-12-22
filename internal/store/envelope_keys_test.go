package store_test

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Envelope address keys (pklnx/archivum#128, part 1): every writer of an
// envelope sets addr_keys in the envelope's form, and the backfill gives
// the envelopes written before 00058 theirs.

// TestEnvelopeAddressKeys: whole addresses, trimmed, lower-cased in ASCII
// only, + parts kept, empty ones left out, without duplicates, sorted;
// never nil. Counter-proofs: strings.ToLower instead of the ASCII fold:
// "Ärger" becomes "ärger" and the test fails; strip the + part: fails at
// bert+news; drop the sort: the order differs.
func TestEnvelopeAddressKeys(t *testing.T) {
	got := store.EnvelopeAddressKeys("  Anna@Example.COM ", []string{"bert+news@example.com", "anna@example.com", "", "  ", "ÄRGER@Example.com", "Bert@example.com"})
	want := []string{"anna@example.com", "bert+news@example.com", "bert@example.com", "Ärger@example.com"}
	if !slices.Equal(got, want) {
		t.Errorf("keys %q, want %q", got, want)
	}
	if got := store.EnvelopeAddressKeys("", nil); got == nil || len(got) != 0 {
		t.Errorf("no addresses: %#v", got)
	}
}

// isTags reports whether keys are 32 hex digits each.
func isTags(keys []string) bool {
	for _, k := range keys {
		if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(k) {
			return false
		}
	}
	return true
}

// TestEnvelopeAddressKeysWriters: a plaintext delivery stores the
// addresses of MAIL FROM and the recipients; a split delivery (a second
// transaction of the same message) adds its recipients and keeps the
// first MAIL FROM; a sealed delivery and its split store the tags under
// the current content key, never an address. The database refuses an
// envelope without keys and plaintext keys on a sealed envelope.
// Counter-proofs: drop the keys from mergeRecipients' SetEnvelopeRecipients
// (AddrKeys of the first delivery kept): fails at "split, plaintext";
// write EnvelopeAddressKeys instead of the tags in sealEnvelope: the
// insert fails on envelopes_addr_keys_form; drop envelopes_addr_keys_set
// from 00058: the raw insert without keys succeeds.
func TestEnvelopeAddressKeysWriters(t *testing.T) {
	f := newWriteFixture(t)
	receive := func(a *store.Account, n int, from string, rcpt ...string) int64 {
		t.Helper()
		meta := writeMeta(n)
		env := store.Envelope{MailFrom: from, RcptTo: rcpt, ReceivedAt: time.Now(), HELO: "mx.example.com"}
		if _, err := f.st.ReceiveMessage(f.ctx, a.ID, meta, env, func() bool { return true }); err != nil {
			t.Fatalf("receive into %s: %v", a.Name, err)
		}
		return f.locationOf(t, a, meta.SHA256)
	}
	keys := func(loc int64) storetest.EnvelopeRow {
		t.Helper()
		e, ok := storetest.Envelope(t, f.url, f.keys, loc)
		if !ok {
			t.Fatalf("no envelope at location %d", loc)
		}
		return e
	}

	plain := receive(f.splain, 1, "Sender@Example.com", "Erste@example.com")
	if e := keys(plain); e.CryptVersion != 0 || !slices.Equal(e.AddrKeys, []string{"erste@example.com", "sender@example.com"}) {
		t.Fatalf("plaintext delivery: %+v", e)
	}
	receive(f.splain, 1, "other@example.com", "zweite@example.com")
	if e := keys(plain); !slices.Equal(e.AddrKeys, []string{"erste@example.com", "sender@example.com", "zweite@example.com"}) {
		t.Fatalf("split, plaintext: %+v", e)
	}

	sealed := receive(f.senc, 2, "Sender@Example.com", "Erste@example.com")
	e := keys(sealed)
	if e.CryptVersion != 1 || !isTags(e.AddrKeys) || !slices.Equal(e.AddrKeys, storetest.AddressTags(t, f.keys, "erste@example.com", "sender@example.com")) {
		t.Fatalf("sealed delivery: %+v", e)
	}
	receive(f.senc, 2, "other@example.com", "zweite@example.com")
	if e := keys(sealed); !slices.Equal(e.AddrKeys, storetest.AddressTags(t, f.keys, "erste@example.com", "sender@example.com", "zweite@example.com")) {
		t.Fatalf("split, sealed: %+v", e)
	}

	// The database's checks.
	if _, err := f.c.Exec(f.ctx, `UPDATE envelopes SET addr_keys = '{sender@example.com}' WHERE location_id = $1`, sealed); sqlStateOf(err) != "23514" ||
		!strings.Contains(err.Error(), "envelopes_addr_keys_form") {
		t.Errorf("plaintext keys on a sealed envelope: %v", err)
	}
	if _, err := f.c.Exec(f.ctx, `UPDATE envelopes SET addr_keys = NULL WHERE location_id = $1`, plain); sqlStateOf(err) != "23514" ||
		!strings.Contains(err.Error(), "envelopes_addr_keys_set") {
		t.Errorf("keys removed: %v", err)
	}
	if _, err := f.c.Exec(f.ctx, `UPDATE envelopes SET addr_keys = '{a@example.com,NULL}' WHERE location_id = $1`, plain); sqlStateOf(err) != "23514" {
		t.Errorf("a NULL key: %v", err)
	}
	if _, err := f.c.Exec(f.ctx, `DELETE FROM envelopes WHERE location_id = $1`, plain); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Exec(f.ctx, `INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text) VALUES ($1, 'a@example.com', '{b@example.com}', 'b@example.com')`,
		plain); sqlStateOf(err) != "23514" {
		t.Errorf("an envelope without keys: %v", err)
	}
}

// TestEnvelopeAddressKeysConversion: the content conversion writes the
// keys in the envelope's new form, tags when it seals and addresses when
// it decrypts. Counter-proof: pass the envelope's plaintext keys to
// SetSealedEnvelope in convertEnvelopes: the conversion fails on
// envelopes_addr_keys_form; pass none to SetPlainEnvelope: it fails on
// envelopes_addr_keys_set.
func TestEnvelopeAddressKeysConversion(t *testing.T) {
	f := newCryptFixture(t)
	f.save(t, 1)
	m, _ := searchMail(1)
	var loc int64
	if err := f.c.QueryRow(f.ctx, `SELECT id FROM message_locations WHERE store_id = $1 AND message_sha256 = $2`, f.sid, m.SHA256).Scan(&loc); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, helo, addr_keys)
		VALUES ($1, 'X@example.com', '{Erika@example.com}', 'Erika@example.com', 'mx.example.com', '{erika@example.com,x@example.com}')`, loc)
	f.switchTo(t, true)
	f.convert(t)
	e, _ := storetest.Envelope(t, f.url, f.keys, loc)
	if e.CryptVersion != 1 || !slices.Equal(e.AddrKeys, storetest.AddressTags(t, f.keys, "erika@example.com", "x@example.com")) {
		t.Fatalf("sealed: %+v", e)
	}
	f.switchTo(t, false)
	f.convert(t)
	e, _ = storetest.Envelope(t, f.url, f.keys, loc)
	if e.CryptVersion != 0 || !slices.Equal(e.AddrKeys, []string{"erika@example.com", "x@example.com"}) {
		t.Fatalf("decrypted: %+v", e)
	}
}

// TestEnvelopeWritersSetAddressKeys: every statement of
// internal/store/queries that inserts or updates envelopes names
// addr_keys (the NOT VALID check catches a writer at run time too).
// Counter-proof: remove addr_keys from SetEnvelopeRecipients in smtp.sql:
// the test names it.
func TestEnvelopeWritersSetAddressKeys(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("queries", "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("queries: %v %v", files, err)
	}
	writer := regexp.MustCompile(`(?is)\b(INSERT\s+INTO|UPDATE)\s+envelopes\b`)
	n := 0
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range strings.Split(string(b), "-- name: ")[1:] {
			name, _, _ := strings.Cut(q, " ")
			var code []string
			for _, line := range strings.Split(q, "\n") {
				if c, _, _ := strings.Cut(line, "--"); strings.TrimSpace(c) != "" {
					code = append(code, c)
				}
			}
			sql := strings.Join(code[1:], "\n")
			if !writer.MatchString(sql) {
				continue
			}
			n++
			if !regexp.MustCompile(`\baddr_keys\b`).MatchString(sql) {
				t.Errorf("%s: %s writes envelopes without addr_keys", filepath.Base(file), name)
			}
		}
	}
	// InsertEnvelope, SetEnvelopeRecipients, InsertSealedEnvelope,
	// SetSealedEnvelope, SetPlainEnvelope, SetEnvelopeAddressKeys.
	if n < 6 {
		t.Errorf("found %d envelope writers, want at least 6", n)
	}
}

// keysFixture is a writeFixture after the upgrade to 00058: its
// envelopes were written before (rolled back to 00057 and migrated
// again), so they have no keys, and the migration queued the backfill.
type keysFixture struct {
	*writeFixture
	plain1, plain2, sealed int64 // locations
	sha1                   string
}

func newKeysFixture(t *testing.T) *keysFixture {
	t.Helper()
	f := &keysFixture{writeFixture: newWriteFixture(t)}
	f.receive(t, f.splain, writeMeta(1), "Erste@example.com")
	f.receive(t, f.splain, writeMeta(2), "zweite@example.com")
	f.receive(t, f.senc, writeMeta(3), "dritte@example.com")
	f.sha1 = writeMeta(1).SHA256
	f.plain1, f.plain2 = f.locationOf(t, f.splain, f.sha1), f.locationOf(t, f.splain, writeMeta(2).SHA256)
	f.sealed = f.locationOf(t, f.senc, writeMeta(3).SHA256)
	f.downUp(t)
	return f
}

// downUp rolls 00058 back and applies it again: every envelope loses its
// keys.
func (f *keysFixture) downUp(t *testing.T) {
	t.Helper()
	storetest.DownAbove(t, f.st, 58)
	if m, err := f.st.MigrateDown(f.ctx); err != nil || !strings.Contains(m, "00058_envelope_address_keys") {
		t.Fatalf("down: %q %v", m, err)
	}
	if _, err := f.st.Migrate(f.ctx); err != nil {
		t.Fatal(err)
	}
}

func (f *keysFixture) addrKeys(t *testing.T, loc int64) []string {
	t.Helper()
	e, ok := storetest.Envelope(t, f.url, f.keys, loc)
	if !ok {
		t.Fatalf("no envelope at %d", loc)
	}
	return e.AddrKeys
}

// fill runs batches of limit envelopes until the backfill is done and
// returns what they passed and skipped.
func (f *keysFixture) fill(t *testing.T, limit int) (seen int64, skipped []int64) {
	t.Helper()
	after := int64(0)
	for range 100 {
		res, err := f.st.FillEnvelopeAddressKeys(f.ctx, after, limit)
		if err != nil {
			t.Fatal(err)
		}
		if res.Done {
			return seen, skipped
		}
		if res.Next <= after {
			t.Fatalf("the cursor did not move: %+v after %d", res, after)
		}
		seen, skipped, after = seen+res.Seen, append(skipped, res.Skipped...), res.Next
	}
	t.Fatal("the backfill did not end")
	return 0, nil
}

// TestEnvelopeAddressKeysMigration: 00058 adds the nullable column, the
// two NOT VALID checks, the partial GIN index and the backfill's job (only
// with envelopes); Down removes all of it, the job included, and Up works
// again over envelopes without keys. Counter-proofs: leave the job rows
// in Down (no DELETE): the test fails at "after Down" (the index and the
// checks go with the column anyway); queue the job without envelopes: the
// fresh database has a job row and the test fails at "no envelopes".
func TestEnvelopeAddressKeysMigration(t *testing.T) {
	_, url := storetest.NewWithURL(t)
	c := connect(t, url)
	ctx := context.Background()
	count := func(sql string) int {
		t.Helper()
		var n int
		if err := c.QueryRow(ctx, sql).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM jobs WHERE kind = 'envelope_address_keys'`); n != 0 {
		t.Fatalf("no envelopes: %d jobs", n)
	}

	f := newKeysFixture(t)
	c = f.c
	if n := count(`SELECT count(*) FROM envelopes WHERE addr_keys IS NULL`); n != 3 {
		t.Fatalf("%d envelopes without keys after Up", n)
	}
	var state string
	var prio, maxAttempts int
	var payload string
	if err := c.QueryRow(ctx, `SELECT state, priority, max_attempts, payload::text FROM jobs WHERE kind = 'envelope_address_keys' AND key = 'all'`).
		Scan(&state, &prio, &maxAttempts, &payload); err != nil || state != "queued" || prio != store.PriorityBackfill ||
		maxAttempts != store.AddressKeysMaxAttempts || payload != "{}" {
		t.Fatalf("job: %s %d %d %s %v", state, prio, maxAttempts, payload, err)
	}
	var def string
	if err := c.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'envelopes_addr_keys_idx'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if want := "USING gin (addr_keys) WHERE (addr_keys IS NOT NULL)"; !strings.Contains(def, want) {
		t.Errorf("index %q, want %q", def, want)
	}
	if n := count(`SELECT count(*) FROM pg_constraint WHERE conrelid = 'envelopes'::regclass AND NOT convalidated
		AND conname IN ('envelopes_addr_keys_set', 'envelopes_addr_keys_form')`); n != 2 {
		t.Errorf("%d NOT VALID checks", n)
	}

	storetest.DownAbove(t, f.st, 58)
	if m, err := f.st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00058_envelope_address_keys") {
		t.Fatalf("down: %q %v", m, err)
	}
	if n := count(`SELECT count(*) FROM pg_attribute WHERE attrelid = 'envelopes'::regclass AND attname = 'addr_keys' AND NOT attisdropped`); n != 0 {
		t.Error("addr_keys after Down")
	}
	if n := count(`SELECT count(*) FROM pg_indexes WHERE indexname = 'envelopes_addr_keys_idx'`) +
		count(`SELECT count(*) FROM pg_constraint WHERE conname LIKE 'envelopes_addr_keys_%'`) +
		count(`SELECT count(*) FROM jobs WHERE kind = 'envelope_address_keys'`); n != 0 {
		t.Errorf("%d index, checks or jobs after Down", n)
	}
	if _, err := f.st.Migrate(ctx); err != nil {
		t.Fatalf("Up again: %v", err)
	}
	if n := count(`SELECT count(*) FROM jobs WHERE kind = 'envelope_address_keys' AND state = 'queued'`); n != 1 {
		t.Errorf("%d jobs after Up again", n)
	}
}

// TestEnvelopeAddressKeysBackfill: the backfill gives plaintext envelopes
// their addresses and sealed ones the tags under the key they are sealed
// with, in batches whose cursor moves, and is then done; an envelope a
// writer filled first (a split delivery after the upgrade) keeps the
// writer's keys. The status reads the job's row. Counter-proofs: write
// the plaintext keys of a sealed envelope (fillAddressKeys without the
// sealed branch): the sealed envelope gets no tags ({}) and the test fails at
// "sealed"; drop "e.addr_keys IS NULL" from EnvelopesWithoutAddressKeys:
// the walk passes the merged envelope too and the test fails at "passed"
// and "again".
func TestEnvelopeAddressKeysBackfill(t *testing.T) {
	f := newKeysFixture(t)
	if st, err := f.st.AddressKeysStatus(f.ctx); err != nil || !st.Pending || st.State != "queued" || st.Cursor.Left != nil {
		t.Fatalf("status before: %+v %v", st, err)
	}
	if n, err := f.st.CountEnvelopesWithoutAddressKeys(f.ctx); err != nil || n != 3 {
		t.Fatalf("count: %d %v", n, err)
	}
	// A split delivery after the upgrade gives the old envelope its keys
	// (mergeRecipients); MAIL FROM is the first delivery's.
	f.receive(t, f.splain, writeMeta(1), "neu@example.com")
	if got := f.addrKeys(t, f.plain1); !slices.Equal(got, []string{"erste@example.com", "neu@example.com", "zûqenvfrom@example.com"}) {
		t.Fatalf("merged: %q", got)
	}
	seen, skipped := f.fill(t, 1)
	if seen != 2 || len(skipped) != 0 {
		t.Errorf("passed %d, skipped %v", seen, skipped)
	}
	if got := f.addrKeys(t, f.plain2); !slices.Equal(got, []string{"zweite@example.com", "zûqenvfrom@example.com"}) {
		t.Errorf("plaintext: %q", got)
	}
	if got := f.addrKeys(t, f.sealed); !slices.Equal(got, storetest.AddressTags(t, f.keys, "dritte@example.com", "zûqenvfrom@example.com")) {
		t.Errorf("sealed: %q", got)
	}
	if n, err := f.st.CountEnvelopesWithoutAddressKeys(f.ctx); err != nil || n != 0 {
		t.Errorf("left: %d %v", n, err)
	}
	if res, err := f.st.FillEnvelopeAddressKeys(f.ctx, 0, 10); err != nil || !res.Done || res.Seen != 0 {
		t.Errorf("again: %+v %v", res, err)
	}
}

// TestEnvelopeAddressKeysBackfillTwoKeys (note 1 of the first review): a
// sealed envelope gets its tags under its own content key, not the
// current one. Message 3 is sealed under key 1, then key 2 becomes current
// and message 4 is sealed under it; the backfill gives each envelope the
// tags of its own key. Counter-proof: compute the tags under the current
// key in fillAddressKeys (s.indexer instead of
// s.keysFor(e.Sealed).Indexer(crypt_key_id)): the test fails at "key 1".
func TestEnvelopeAddressKeysBackfillTwoKeys(t *testing.T) {
	f := &keysFixture{writeFixture: newWriteFixture(t)}
	f.receive(t, f.senc, writeMeta(3), "dritte@example.com")
	k2 := make([]byte, contentcrypt.KeySize)
	if _, err := rand.Read(k2); err != nil {
		t.Fatal(err)
	}
	if err := f.keys.Add(2, k2); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Exec(f.ctx, `INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (2, 1, $1)`, make([]byte, 60)); err != nil {
		t.Fatal(err)
	}
	if f.keys.Current() != 2 {
		t.Fatalf("current key %d", f.keys.Current())
	}
	f.receive(t, f.senc, writeMeta(4), "vierte@example.com")
	old, cur := f.locationOf(t, f.senc, writeMeta(3).SHA256), f.locationOf(t, f.senc, writeMeta(4).SHA256)
	for loc, want := range map[int64]int{old: 1, cur: 2} {
		var id int
		if err := f.c.QueryRow(f.ctx, `SELECT crypt_key_id FROM envelopes WHERE location_id = $1`, loc).Scan(&id); err != nil || id != want {
			t.Fatalf("envelope %d under key %d, want %d (%v)", loc, id, want, err)
		}
	}
	f.downUp(t)
	if seen, skipped := f.fill(t, 10); seen != 2 || len(skipped) != 0 {
		t.Fatalf("passed %d, skipped %v", seen, skipped)
	}
	tags := func(id uint16, addresses ...string) []string {
		x, err := f.keys.Indexer(id)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(addresses))
		for _, a := range addresses {
			out = append(out, x.AddressTag(a))
		}
		slices.Sort(out)
		return out
	}
	if got, want := f.addrKeys(t, old), tags(1, "dritte@example.com", "zûqenvfrom@example.com"); !slices.Equal(got, want) {
		t.Errorf("key 1: %q, want %q", got, want)
	}
	if got, want := f.addrKeys(t, cur), tags(2, "vierte@example.com", "zûqenvfrom@example.com"); !slices.Equal(got, want) {
		t.Errorf("key 2: %q, want %q", got, want)
	}
}

// TestEnvelopeAddressKeysBackfillUnreadable (non-blocking note 2 of the
// plan's delta review): a sealed envelope that does not open while the
// content keys are open is skipped, reported and left without keys; the
// rest of the batch gets its keys and the cursor moves past it. Without
// open keys the batch fails with ErrKeysNotOpen and writes nothing, not
// even its plaintext envelopes. Counter-proofs: return the open error in
// fillAddressKeys (no skip): the batch fails at "unreadable"; treat
// ErrKeysNotOpen as a skip: the batch without keys succeeds and the test
// fails at "keys not open".
func TestEnvelopeAddressKeysBackfillUnreadable(t *testing.T) {
	f := &keysFixture{writeFixture: newWriteFixture(t)}
	f.receive(t, f.splain, writeMeta(1), "erste@example.com")
	f.receive(t, f.senc, writeMeta(3), "dritte@example.com")
	f.receive(t, f.senc, writeMeta(4), "vierte@example.com")
	f.plain1 = f.locationOf(t, f.splain, writeMeta(1).SHA256)
	f.sealed = f.locationOf(t, f.senc, writeMeta(3).SHA256)
	good := f.locationOf(t, f.senc, writeMeta(4).SHA256)
	// Damage the sealed value of one envelope: its last byte.
	if _, err := f.c.Exec(f.ctx, `UPDATE envelopes SET sealed = set_byte(sealed, length(sealed) - 1, get_byte(sealed, length(sealed) - 1) # 1)
		WHERE location_id = $1`, f.sealed); err != nil {
		t.Fatal(err)
	}
	f.downUp(t)

	// Keys not open: the batch fails and writes nothing.
	f.st.SetContentKeys(nil)
	if _, err := f.st.FillEnvelopeAddressKeys(f.ctx, 0, 10); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		t.Fatalf("keys not open: %v", err)
	}
	if got := f.addrKeys(t, f.plain1); got != nil {
		t.Fatalf("written without keys: %q", got)
	}
	f.st.SetContentKeys(f.keys)
	res, err := f.st.FillEnvelopeAddressKeys(f.ctx, 0, 10)
	if err != nil {
		t.Fatalf("unreadable: %v", err)
	}
	if res.Done || res.Seen != 3 || res.Written != 2 || !slices.Equal(res.Skipped, []int64{f.sealed}) || res.Next != max(f.plain1, f.sealed, good) {
		t.Fatalf("batch: %+v", res)
	}
	var got []string
	if err := f.c.QueryRow(f.ctx, `SELECT addr_keys FROM envelopes WHERE location_id = $1`, f.sealed).Scan(&got); err != nil || got != nil {
		t.Errorf("unreadable envelope got keys: %q %v", got, err)
	}
	if got := f.addrKeys(t, good); !slices.Equal(got, storetest.AddressTags(t, f.keys, "vierte@example.com", "zûqenvfrom@example.com")) {
		t.Errorf("readable sealed envelope: %q", got)
	}
	if res, err := f.st.FillEnvelopeAddressKeys(f.ctx, res.Next, 10); err != nil || !res.Done {
		t.Errorf("after the batch: %+v %v", res, err)
	}
}

// TestEnvelopeAddressKeysDeletionBatch (review B of #219): a retention
// deletion batch holds the blob lock exclusively, as a confirmed run does,
// and deletes its locations in no fixed order: here location 2, then
// location 1, which a third transaction holds back. A backfill batch that
// starts meanwhile waits for the blob lock before it locks a location, so
// both end without error once the holder lets go. Counter-proof: run the
// batch in inTx instead of inWriteTx(ctx, true, …): the batch takes
// location 1 FOR SHARE beside the holder and waits for location 2, the
// deletion waits for location 1, and one of them fails with 40P01
// ("deadlock detected").
func TestEnvelopeAddressKeysDeletionBatch(t *testing.T) {
	f := newKeysFixture(t)
	// Both messages are past their retention (a one-year rule, old dates),
	// as the candidates of a confirmed deletion run are.
	if _, err := f.st.AddRetentionRule(f.ctx, store.NewRetentionRule{AccountID: f.splain.ID, Years: 1}); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`UPDATE messages SET sent_at = '2020-01-01', created_at = '2020-01-01'`,
		`UPDATE message_locations SET internal_date = '2020-01-01'`,
	} {
		if _, err := f.c.Exec(f.ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	hold, err := f.c.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(f.ctx) }()
	if _, err := hold.Exec(f.ctx, `SELECT 1 FROM message_locations WHERE id = $1 FOR SHARE`, f.plain1); err != nil {
		t.Fatal(err)
	}
	var storeID int64
	var sha1, sha2 string
	if err := f.c.QueryRow(f.ctx, `SELECT store_id, message_sha256::text FROM message_locations WHERE id = $1`, f.plain1).Scan(&storeID, &sha1); err != nil {
		t.Fatal(err)
	}
	if err := f.c.QueryRow(f.ctx, `SELECT message_sha256::text FROM message_locations WHERE id = $1`, f.plain2).Scan(&sha2); err != nil {
		t.Fatal(err)
	}
	dc := f.c2(t)
	del, err := dc.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = del.Rollback(f.ctx) }()
	if _, err := del.Exec(f.ctx, `SELECT pg_advisory_xact_lock($1, 0)`, store.BlobLockClass); err != nil {
		t.Fatal(err)
	}
	// The statement of DeleteLocationsOf (queries/deletion.sql).
	const deleteLocationsOf = `DELETE FROM message_locations l
USING (SELECT ks.store_id, kh.sha FROM unnest($1::bigint[]) WITH ORDINALITY AS ks (store_id, i)
      JOIN unnest($2::bpchar[]) WITH ORDINALITY AS kh (sha, i) ON kh.i = ks.i) AS k
WHERE l.store_id = k.store_id AND l.message_sha256 = k.sha`
	if _, err := del.Exec(f.ctx, deleteLocationsOf, []int64{storeID}, []string{sha2}); err != nil {
		t.Fatalf("delete location 2: %v", err)
	}
	watch := f.c2(t)
	deletion := race(func() error {
		_, err := del.Exec(f.ctx, deleteLocationsOf, []int64{storeID}, []string{sha1})
		return err
	})
	waitForLockWaits(t, watch, deletion, 1)
	batch := race(func() error {
		_, err := f.st.FillEnvelopeAddressKeys(f.ctx, 0, 10)
		return err
	})
	waitForLockWaits(t, watch, batch, 2)
	if err := hold.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	de := waitDone(t, deletion)
	if de == nil {
		de = del.Commit(f.ctx)
	}
	be := waitDone(t, batch)
	if de != nil || be != nil {
		t.Fatalf("deletion %v, batch %v", de, be)
	}
	var left int64
	if err := f.c.QueryRow(f.ctx, `SELECT count(*) FROM message_locations WHERE id = ANY ($1)`, []int64{f.plain1, f.plain2}).Scan(&left); err != nil || left != 0 {
		t.Fatalf("locations left after the deletion: %d %v", left, err)
	}
}

// TestEnvelopeAddressKeysMovedStore (review B of #219, note 3): a location
// that moves to another store between the batch's read and its lock ends
// the batch before it, with nothing written and the cursor where it was;
// the next batch reads it again on its new store and gives it its keys.
// The move happens while the batch waits for the account of its store.
// Counter-proof: drop the store check after LockLocationForAddressKeys:
// the first batch writes the keys of the moved location (Seen 2).
func TestEnvelopeAddressKeysMovedStore(t *testing.T) {
	f := newKeysFixture(t)
	from, to := f.storeOf(t, f.splain), f.storeOf(t, f.plain)
	if from == to {
		t.Fatalf("one store %d for both accounts", from)
	}
	tx, err := f.c.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, f.splain.ID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		res store.AddressKeysBatchResult
		err error
	}
	got := make(chan result, 1)
	done := race(func() error {
		res, err := f.st.FillEnvelopeAddressKeys(f.ctx, 0, 10)
		got <- result{res, err}
		return err
	})
	waitForLockWait(t, f.c2(t), done)
	// The move: the message row on the other store, the location after it
	// (triggers off, as a move between stores rewrites both).
	var cols, picks string
	if err := tx.QueryRow(f.ctx, `SELECT string_agg(quote_ident(column_name), ', ' ORDER BY ordinal_position),
	string_agg(CASE column_name WHEN 'store_id' THEN '$3::bigint' ELSE quote_ident(column_name) END, ', ' ORDER BY ordinal_position)
	FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'messages' AND is_generated = 'NEVER' AND is_identity = 'NO'`).Scan(&cols, &picks); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`SET LOCAL session_replication_role = replica`,
		`INSERT INTO messages (` + cols + `) SELECT ` + picks + ` FROM messages WHERE sha256 = $1 AND store_id = $2`,
		`UPDATE message_locations SET store_id = $3 WHERE message_sha256 = $1 AND store_id = $2`,
	} {
		args := []any{f.sha1, from, to}
		if strings.HasPrefix(sql, "SET") {
			args = nil
		}
		if _, err := tx.Exec(f.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.res.Seen != 0 || r.res.Written != 0 || r.res.Next != 0 || r.res.Done {
		t.Fatalf("first batch: %+v", r.res)
	}
	if k := f.addrKeys(t, f.plain1); k != nil {
		t.Fatalf("keys of the moved location after the first batch: %q", k)
	}
	f.fill(t, 10)
	if k := f.addrKeys(t, f.plain1); !slices.Equal(k, []string{"erste@example.com", "zûqenvfrom@example.com"}) {
		t.Errorf("keys of the moved location: %q", k)
	}
}

// TestEnvelopeAddressKeysWaitForPurge: a batch racing a purge of the
// account waits for the account before it locks a location, so the
// purge's row lock does not wait for it; neither side deadlocks. The
// envelope is plaintext in an account store, where the content trigger
// locks the account (content_store_on). Counter-proof: drop
// lockStoreAccounts from FillEnvelopeAddressKeys: the batch holds the
// location and the message row while the trigger waits for the account,
// the purge's row lock waits for the batch, and one of them fails with
// 40P01 ("deadlock detected").
func TestEnvelopeAddressKeysWaitForPurge(t *testing.T) {
	f := newKeysFixture(t)
	f.purgeRace(t, f.splain, f.sha1, func() error {
		res, err := f.st.FillEnvelopeAddressKeys(f.ctx, 0, 1)
		if err == nil && res.Written != 1 {
			err = errors.New("no keys written")
		}
		return err
	})
	if got := f.addrKeys(t, f.plain1); !slices.Equal(got, []string{"erste@example.com", "zûqenvfrom@example.com"}) {
		t.Errorf("keys: %q", got)
	}
}
