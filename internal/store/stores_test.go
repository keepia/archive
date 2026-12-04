package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// Message stores, part 2 (#35): the deduplication setting of a customer
// group, waiting groups, holdings, StoreSharing, moves and the statements
// of a save.

// sqlStateOf is the SQLSTATE of a PostgreSQL error, "" for none.
func sqlStateOf(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// groupSetting reads a group's setting: deduplicate (nil while waiting),
// whether it is fixed and whether the group has a store.
func groupSetting(t *testing.T, c *pgx.Conn, id int64) (dedup *bool, fixed, hasStore bool) {
	t.Helper()
	err := c.QueryRow(context.Background(), `SELECT g.deduplicate, g.deduplicate_fixed_at IS NOT NULL,
		EXISTS (SELECT 1 FROM message_stores s WHERE s.group_id = g.id) FROM customer_groups g WHERE g.id = $1`, id).
		Scan(&dedup, &fixed, &hasStore)
	if err != nil {
		t.Fatal(err)
	}
	return dedup, fixed, hasStore
}

// accountStore reads the store of an account and whether it is the
// account's own.
func accountStore(t *testing.T, c *pgx.Conn, account int64) (id int64, own bool) {
	t.Helper()
	err := c.QueryRow(context.Background(), `SELECT s.id, s.account_id IS NOT DISTINCT FROM a.id
		FROM accounts a JOIN message_stores s ON s.id = a.store_id WHERE a.id = $1`, account).Scan(&id, &own)
	if err != nil {
		t.Fatal(err)
	}
	return id, own
}

func boolPtr(b bool) *bool { return &b }

func sameSetting(a, b *bool) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// TestGroupDeduplicateSetting: a group's setting defaults to off, is
// chosen at creation, changes until the first account enters the group
// and is fixed for good afterwards, also once that account is gone; the
// store and a direct SQL update refuse a change then, and SQL can neither
// create a group without a setting nor take a setting back to NULL.
// Counter-proof: drop the fixed check from
// customer_groups_deduplicate_guard (OLD.deduplicate_fixed_at IS NOT NULL
// ...) and SetGroupDeduplicate's case for it, and the change after the
// first account succeeds: the test fails at "after the first account".
func TestGroupDeduplicateSetting(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	off, err := st.CreateGroup(ctx, "Aus")
	if err != nil {
		t.Fatal(err)
	}
	on, err := st.CreateGroupWith(ctx, "An", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		g     *store.Group
		dedup bool
	}{{off, false}, {on, true}} {
		d, fixed, hasStore := groupSetting(t, c, tc.g.ID)
		if !sameSetting(tc.g.Deduplicate, boolPtr(tc.dedup)) || !sameSetting(d, boolPtr(tc.dedup)) || fixed || hasStore != tc.dedup {
			t.Fatalf("%s: %v %v fixed %v store %v", tc.g.Name, tc.g.Deduplicate, d, fixed, hasStore)
		}
	}
	// Open: it changes, and a deduplicating group gets its store.
	for _, step := range []struct {
		to, changed bool
	}{{true, true}, {true, false}, {false, true}} {
		changed, err := st.SetGroupDeduplicate(ctx, off.ID, step.to)
		if err != nil || changed != step.changed {
			t.Fatalf("set %v: changed %v, %v", step.to, changed, err)
		}
	}
	if d, _, hasStore := groupSetting(t, c, off.ID); *d || !hasStore {
		t.Fatalf("after on and off: %v, store %v", *d, hasStore)
	}

	// The first account fixes it; the account gets a store of its own.
	u, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "ute", PasswordHash: "h", GroupID: off.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, fixed, _ := groupSetting(t, c, off.ID); fixed {
		t.Fatal("a user without accounts fixed the setting")
	}
	acc := &store.Account{Kind: store.KindImport, Name: "x", OwnerID: &u.ID}
	if err := st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	if _, own := accountStore(t, c, acc.ID); !own {
		t.Fatal("the account of a group without deduplication is on a group store")
	}
	if d, fixed, _ := groupSetting(t, c, off.ID); *d || !fixed {
		t.Fatalf("after the first account: %v fixed %v", *d, fixed)
	}
	if _, err := st.SetGroupDeduplicate(ctx, off.ID, true); !errors.Is(err, store.ErrGroupSettingFixed) {
		t.Fatalf("after the first account: %v", err)
	}
	if changed, err := st.SetGroupDeduplicate(ctx, off.ID, false); err != nil || changed {
		t.Fatalf("the setting it has: %v %v", changed, err)
	}
	if r, err := st.DeleteOrRemoveAccount(ctx, acc.Ref()); err != nil || r != store.AccountDeleted {
		t.Fatalf("delete: %v %v", r, err)
	}
	if _, err := st.SetGroupDeduplicate(ctx, off.ID, true); !errors.Is(err, store.ErrGroupSettingFixed) {
		t.Fatalf("after the account is gone: %v", err)
	}

	// The database refuses the same, and a NULL.
	for _, tc := range []struct {
		sql   string
		args  []any
		state string
	}{
		{`UPDATE customer_groups SET deduplicate = true WHERE id = $1`, []any{off.ID}, "KA003"},
		{`UPDATE customer_groups SET deduplicate_fixed_at = NULL WHERE id = $1`, []any{off.ID}, "KA003"},
		{`UPDATE customer_groups SET deduplicate_fixed_at = now() - interval '1 day' WHERE id = $1`, []any{off.ID}, "KA003"},
		{`UPDATE customer_groups SET deduplicate = NULL WHERE id = $1`, []any{on.ID}, "23514"},
		{`INSERT INTO customer_groups (name, deduplicate) VALUES ('Leer', NULL)`, nil, "23514"},
		{`INSERT INTO customer_groups (name, deduplicate, deduplicate_fixed_at) VALUES ('Fest', true, now())`, nil, "23514"},
	} {
		if _, err := c.Exec(ctx, tc.sql, tc.args...); sqlStateOf(err) != tc.state {
			t.Errorf("%s: %v, want SQLSTATE %s", tc.sql, err, tc.state)
		}
	}
}

// TestGroupDeduplicateRace: an entry into a group and a flag change are
// serialized on the group row. A flag change that starts while an entry
// is uncommitted waits for it and then finds the setting fixed; an entry
// that starts while a flag change is uncommitted waits for it and writes
// into the store the committed flag gives. Counter-proof: have
// customer_group_entry read the flag without a lock (a plain SELECT
// instead of the fixing UPDATE and FOR SHARE), and neither waits: the
// test fails at the first waitForRow.
func TestGroupDeduplicateRace(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	watch := connect(t, url)
	g, err := st.CreateGroup(ctx, "Neu")
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "ute", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	waiting := `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`

	// A flag change first: the entry waits, then writes into the group
	// store the change made.
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_groups SET deduplicate = true WHERE id = $1`, g.ID); err != nil {
		t.Fatal(err)
	}
	first := &store.Account{Kind: store.KindImport, Name: "eins", OwnerID: &u.ID}
	done := make(chan error, 1)
	go func() { done <- st.CreateAccount(ctx, first) }()
	waitForRow(t, watch, done, "the entry waiting for the flag change", waiting)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if id, own := accountStore(t, c, first.ID); own {
		t.Fatalf("the entry after the change is on its own store %d", id)
	}
	if d, fixed, _ := groupSetting(t, c, g.ID); !*d || !fixed {
		t.Fatalf("after the entry: %v fixed %v", *d, fixed)
	}

	// An entry first (into a second open group): the flag change waits,
	// then finds the setting fixed.
	g2, err := st.CreateGroup(ctx, "Zwei")
	if err != nil {
		t.Fatal(err)
	}
	u2, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "uwe", PasswordHash: "h", GroupID: g2.ID})
	if err != nil {
		t.Fatal(err)
	}
	orphan := &store.Account{Kind: store.KindImport, Name: "waise"}
	if err := st.CreateAccount(ctx, orphan); err != nil {
		t.Fatal(err)
	}
	tx, err = c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE accounts SET owner_id = $1 WHERE id = $2`, u2.ID, orphan.ID); err != nil {
		t.Fatal(err)
	}
	flag := make(chan error, 1)
	go func() {
		_, err := st.SetGroupDeduplicate(ctx, g2.ID, true)
		flag <- err
	}()
	waitForRow(t, watch, flag, "the flag change waiting for the entry", waiting)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-flag; !errors.Is(err, store.ErrGroupSettingFixed) {
		t.Fatalf("the flag change after the entry: %v", err)
	}
	if d, fixed, hasStore := groupSetting(t, c, g2.ID); *d || !fixed || hasStore {
		t.Fatalf("after the change: %v fixed %v store %v", *d, fixed, hasStore)
	}
}

// waitingFixture is an archive upgraded from 1.8.0 by the migrations under
// test: alice (Default) with accounts "eins" and "zwei" that both hold
// hashOf('a'), an account "imp" without an owner that holds it too, and
// the empty group "Leer" with a user but no accounts.
type waitingFixture struct {
	st                   *store.Store
	url                  string
	c                    *pgx.Conn
	alice, lea           *store.User
	def, leer            *store.Group
	eins, zwei, imp      *store.Account
	einsInbox, zweiInbox *store.Folder
}

func newWaitingFixture(t *testing.T) *waitingFixture {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	f := &waitingFixture{st: st, url: url, c: connect(t, url)}
	var err error
	if f.alice, err = st.CreateUser(ctx, "alice", "h", false); err != nil {
		t.Fatal(err)
	}
	if f.leer, err = st.CreateGroup(ctx, "Leer"); err != nil {
		t.Fatal(err)
	}
	if f.lea, err = st.CreateUserInGroup(ctx, store.NewUser{Name: "lea", PasswordHash: "h", GroupID: f.leer.ID}); err != nil {
		t.Fatal(err)
	}
	if f.def, err = st.GetGroupByName(ctx, "Default"); err != nil {
		t.Fatal(err)
	}
	account := func(name string, owner *int64) (*store.Account, *store.Folder) {
		a := &store.Account{Kind: store.KindImport, Name: name, OwnerID: owner}
		if err := st.CreateAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		fo, err := st.GetOrCreateFolder(ctx, a.ID, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		return a, fo
	}
	f.eins, f.einsInbox = account("eins", &f.alice.ID)
	f.zwei, f.zweiInbox = account("zwei", &f.alice.ID)
	var impInbox *store.Folder
	f.imp, impInbox = account("imp", nil)
	for _, fo := range []*store.Folder{f.einsInbox, f.zweiInbox, impInbox} {
		f.save(t, fo, 1, hashOf('a'))
	}
	// Back to 1.8.0's shape, then the migration of part 2 again.
	downStorePerAccountMigration(t, st)
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *waitingFixture) save(t *testing.T, fo *store.Folder, uid uint32, sha string) store.SaveResult {
	t.Helper()
	meta := store.MessageMeta{SHA256: sha, Size: 10, StoredPath: "x"}
	lk, ok, err := f.st.NewLookup(fo.AccountID).Find(context.Background(), sha)
	if err != nil || !ok {
		t.Fatalf("lookup: %v %v", ok, err)
	}
	meta.Known, meta.Lookup = lk.Known, &lk
	res, err := f.st.SaveBatch(context.Background(), fo.ID, uid, []store.MessageMeta{meta}, []store.Location{{FolderID: fo.ID, UID: uid}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// holdingsMismatch lists the differences between store_holdings and the
// aggregate of the locations on other stores' rows; empty when they match.
func holdingsMismatch(t *testing.T, c *pgx.Conn) []string {
	t.Helper()
	rows, err := c.Query(context.Background(), `
		WITH agg AS (
		    SELECT a.store_id, l.message_sha256 AS sha256, l.store_id AS row_store_id, count(*)::int AS n
		    FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN accounts a ON a.id = f.account_id
		    WHERE l.store_id <> a.store_id
		    GROUP BY 1, 2, 3)
		SELECT format('%s holds (%s, %s): %s, locations %s', coalesce(h.store_id, g.store_id),
		       coalesce(h.row_store_id, g.row_store_id), left(coalesce(h.sha256, g.sha256), 4), h.locations, g.n)
		FROM store_holdings h FULL JOIN agg g USING (store_id, sha256, row_store_id)
		WHERE h.locations IS DISTINCT FROM g.n ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// allowLocationDeletes turns off the retention guard of the locations (as
// someone with owner rights on the database could), for tests that
// delete locations directly.
func allowLocationDeletes(t *testing.T, c *pgx.Conn) {
	t.Helper()
	if _, err := c.Exec(context.Background(), `ALTER TABLE message_locations DISABLE TRIGGER message_locations_retention_guard`); err != nil {
		t.Fatal(err)
	}
}

// holding is the count of store s's holding of row (r, sha), 0 without.
func holding(t *testing.T, c *pgx.Conn, s, r int64, sha string) int {
	t.Helper()
	var n int
	err := c.QueryRow(context.Background(), `SELECT coalesce(max(locations), 0) FROM store_holdings
		WHERE store_id = $1 AND row_store_id = $2 AND sha256 = $3`, s, r, sha).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestWaitingGroupMigration: the migration makes the group with accounts
// waiting (NULL, a group store, its accounts on it), leaves the empty
// group off and open, gives the account without an owner its own store,
// and fills store_holdings with the locations on store 0. A new account
// entering the waiting group keeps it waiting and gets the group store;
// the same bytes saved into two of its accounts are one row; SQL can set
// the setting neither back to NULL nor to a value without fixing it.
// Counter-proof: have account_store_for treat NULL as false
// (customer_group_entry(gid) IS true), and the new account gets its own
// store and the bytes two rows: the test fails at "the entry".
func TestWaitingGroupMigration(t *testing.T) {
	f := newWaitingFixture(t)
	ctx := context.Background()
	d, fixed, hasStore := groupSetting(t, f.c, f.def.ID)
	if d != nil || fixed || !hasStore {
		t.Fatalf("Default with accounts: %v fixed %v store %v", d, fixed, hasStore)
	}
	if d, fixed, hasStore := groupSetting(t, f.c, f.leer.ID); d == nil || *d || fixed || hasStore {
		t.Fatalf("Leer without accounts: %v fixed %v store %v", d, fixed, hasStore)
	}
	var groupStore int64
	if err := f.c.QueryRow(ctx, `SELECT id FROM message_stores WHERE group_id = $1`, f.def.ID).Scan(&groupStore); err != nil {
		t.Fatal(err)
	}
	for _, a := range []*store.Account{f.eins, f.zwei} {
		if s, _ := accountStore(t, f.c, a.ID); s != groupStore {
			t.Fatalf("%s on store %d, want the group store %d", a.Name, s, groupStore)
		}
	}
	impStore, own := accountStore(t, f.c, f.imp.ID)
	if !own {
		t.Fatal("the account without an owner has no store of its own")
	}
	// The locations on store 0's row: two of the group store, one of imp's.
	if h, i := holding(t, f.c, groupStore, 0, hashOf('a')), holding(t, f.c, impStore, 0, hashOf('a')); h != 2 || i != 1 {
		t.Fatalf("holdings %d and %d", h, i)
	}
	if m := holdingsMismatch(t, f.c); len(m) != 0 {
		t.Fatalf("holdings after the migration: %v", m)
	}

	// The entry: a new account of alice's waits with the group.
	drei := &store.Account{Kind: store.KindImport, Name: "drei", OwnerID: &f.alice.ID}
	if err := f.st.CreateAccount(ctx, drei); err != nil {
		t.Fatal(err)
	}
	if s, _ := accountStore(t, f.c, drei.ID); s != groupStore {
		t.Fatalf("the entry: store %d, want the group store %d", s, groupStore)
	}
	if d, fixed, _ := groupSetting(t, f.c, f.def.ID); d != nil || fixed {
		t.Fatalf("the entry changed the waiting group: %v fixed %v", d, fixed)
	}
	dreiInbox, err := f.st.GetOrCreateFolder(ctx, drei.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	f.save(t, f.einsInbox, 2, hashOf('b'))
	if res := f.save(t, dreiInbox, 1, hashOf('b')); res.Added != 1 {
		t.Fatalf("the second account's save %+v", res)
	}
	if keys, err := f.st.MessageCopies(ctx, hashOf('b')); err != nil || len(keys) != 1 || keys[0].Store != groupStore {
		t.Fatalf("copies of the same bytes in the waiting group: %v %v", keys, err)
	}

	for _, tc := range []struct {
		sql   string
		id    int64
		state string
	}{
		{`UPDATE customer_groups SET deduplicate = NULL WHERE id = $1`, f.leer.ID, "23514"},
		{`UPDATE customer_groups SET deduplicate = true WHERE id = $1`, f.def.ID, "23514"},
		{`UPDATE customer_groups SET deduplicate_fixed_at = now() WHERE id = $1`, f.def.ID, "23514"},
	} {
		if _, err := f.c.Exec(ctx, tc.sql, tc.id); sqlStateOf(err) != tc.state {
			t.Errorf("%s (%d): %v, want SQLSTATE %s", tc.sql, tc.id, err, tc.state)
		}
	}
	if _, err := f.st.SetGroupDeduplicate(ctx, f.def.ID, true); !errors.Is(err, store.ErrGroupWaiting) {
		t.Errorf("the store's change of a waiting group: %v", err)
	}
	if g, err := f.st.GetGroup(ctx, f.def.ID); err != nil || !g.Waiting() {
		t.Errorf("GetGroup: %+v %v", g, err)
	}
	if gs, err := f.st.ListGroups(ctx); err != nil || len(gs) != 2 || !gs[0].Waiting() || gs[1].Waiting() || *gs[1].Deduplicate {
		t.Errorf("ListGroups: %+v %v", gs, err)
	}
}

// TestStoreHoldings: the location trigger keeps store_holdings equal to
// the aggregate of the locations: a location of the holding store adds
// one (also a second location of the hash, in another folder); an upsert
// that ends as an update counts nothing (finding 17), and neither does a
// location saved twice in one batch; a location moved to another
// account's folder moves its count; a deleted location counts down, the
// holding goes at 0, and an update cascaded from messages (a row moved to
// the store that holds it, as part 3's separation does) removes the
// holding. A location on
// another store's row without a holding, and an own-store location of a
// hash the store holds elsewhere, are refused (KA001). Counter-proof:
// create message_locations_store_guard as a BEFORE trigger (it then runs
// for the INSERT of an upsert before the conflict), and the upsert counts
// one more: the test fails at "the upsert".
func TestStoreHoldings(t *testing.T) {
	f := newWaitingFixture(t)
	ctx := context.Background()
	gs, _ := accountStore(t, f.c, f.eins.ID)
	sha := hashOf('a')
	check := func(step string, want int) {
		t.Helper()
		if n := holding(t, f.c, gs, 0, sha); n != want {
			t.Fatalf("%s: holding %d, want %d", step, n, want)
		}
		if m := holdingsMismatch(t, f.c); len(m) != 0 {
			t.Fatalf("%s: %v", step, m)
		}
	}
	check("after the migration", 2)
	// The lookup finds the holding; the save reuses store 0's row.
	if res := f.save(t, f.einsInbox, 2, sha); res.Added != 0 {
		t.Fatalf("a second location: %+v", res)
	}
	check("a second location", 3)
	archiv, err := f.st.GetOrCreateFolder(ctx, f.eins.ID, "Archiv")
	if err != nil {
		t.Fatal(err)
	}
	f.save(t, archiv, 1, sha)
	check("a location in another folder", 4)
	f.save(t, archiv, 1, sha)
	check("the upsert", 4)
	lk, _, err := f.st.NewLookup(f.eins.ID).Find(ctx, sha)
	if err != nil {
		t.Fatal(err)
	}
	meta := store.MessageMeta{SHA256: sha, Size: 10, StoredPath: "x", Known: true, Lookup: &lk}
	if _, err := f.st.SaveBatch(ctx, archiv.ID, 3, []store.MessageMeta{meta, meta},
		[]store.Location{{FolderID: archiv.ID, UID: 3}, {FolderID: archiv.ID, UID: 3}}); err != nil {
		t.Fatal(err)
	}
	check("a location saved twice in one batch", 5)
	allowLocationDeletes(t, f.c)
	if _, err := f.c.Exec(ctx, `DELETE FROM message_locations WHERE folder_id = $1 AND uid = 3`, archiv.ID); err != nil {
		t.Fatal(err)
	}
	check("a deleted location", 4)
	impStore, _ := accountStore(t, f.c, f.imp.ID)
	impInbox, err := f.st.GetOrCreateFolder(ctx, f.imp.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Exec(ctx, `UPDATE message_locations SET folder_id = $1, uid = 100 WHERE folder_id = $2 AND uid = 1`, impInbox.ID, archiv.ID); err != nil {
		t.Fatal(err)
	}
	check("a location moved to imp's folder", 3)
	if n := holding(t, f.c, impStore, 0, sha); n != 2 {
		t.Fatalf("imp's holding after the move: %d", n)
	}

	// Refused: a location on another store's row without a holding ...
	_, err = f.c.Exec(ctx, `INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid)
		VALUES ($1, $2, $3, 1, 9)`, impStore, hashOf('c'), f.einsInbox.ID)
	if sqlStateOf(err) != "23503" { // no row (impStore, c): the foreign key
		t.Fatalf("a location on a missing row: %v", err)
	}
	if _, err := f.c.Exec(ctx, `INSERT INTO messages (store_id, sha256, size, stored_path) VALUES ($1, $2, 1, 'x')`, impStore, hashOf('c')); err != nil {
		t.Fatal(err)
	}
	_, err = f.c.Exec(ctx, `INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid)
		VALUES ($1, $2, $3, 1, 9)`, impStore, hashOf('c'), f.einsInbox.ID)
	if sqlStateOf(err) != "KA001" {
		t.Fatalf("a location on another store's row without a holding: %v", err)
	}
	// ... and an own-store location while the store holds the hash
	// through another row (the group store holds store 0's row of a).
	if _, err := f.c.Exec(ctx, `INSERT INTO messages (store_id, sha256, size, stored_path) VALUES ($1, $2, 1, 'x')`, gs, sha); err != nil {
		t.Fatal(err)
	}
	_, err = f.c.Exec(ctx, `INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid)
		VALUES ($1, $2, $3, 1, 9)`, gs, sha, f.einsInbox.ID)
	if sqlStateOf(err) != "KA001" {
		t.Fatalf("an own-store location while the store holds the hash elsewhere: %v", err)
	}

	if _, err := f.c.Exec(ctx, `DELETE FROM message_locations WHERE store_id = 0 AND folder_id IN ($1, $2)`, f.einsInbox.ID, f.zweiInbox.ID); err != nil {
		t.Fatal(err)
	}
	check("the group store's locations gone", 0)
	var rows int
	if err := f.c.QueryRow(ctx, `SELECT count(*) FROM store_holdings WHERE store_id = $1`, gs).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("holdings at 0: %d %v", rows, err)
	}
	// A cascaded update, as the separation of part 3 makes it: a row of
	// the group store that only imp (adopted into the group, with its own
	// store) holds moves to imp's store, and imp's location with it
	// becomes its own: the holding goes.
	h := hashOf('h')
	f.save(t, f.einsInbox, 7, h)
	imp, err := f.st.GetAccount(ctx, f.imp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetAccountOwner(ctx, imp.Ref(), f.alice.ID, false); err != nil {
		t.Fatal(err)
	}
	tx, err := f.c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		fmt.Sprintf(`INSERT INTO store_holdings (store_id, sha256, row_store_id, locations) VALUES (%d, '%s', %d, 1)`, impStore, h, gs),
		`SET LOCAL session_replication_role = replica`,
		fmt.Sprintf(`INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid) VALUES (%d, '%s', %d, 1, 7)`, gs, h, impInbox.ID),
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Exec(ctx, `DELETE FROM message_locations WHERE folder_id = $1 AND uid = 7`, f.einsInbox.ID); err != nil {
		t.Fatal(err)
	}
	if m := holdingsMismatch(t, f.c); len(m) != 0 || holding(t, f.c, impStore, gs, h) != 1 {
		t.Fatalf("before the cascade: %v", m)
	}
	if _, err := f.c.Exec(ctx, `UPDATE messages SET store_id = $1 WHERE store_id = $2 AND sha256 = $3`, impStore, gs, h); err != nil {
		t.Fatal(err)
	}
	if n := holding(t, f.c, impStore, gs, h); n != 0 {
		t.Fatalf("imp's holding after the cascade: %d", n)
	}
	if m := holdingsMismatch(t, f.c); len(m) != 0 {
		t.Fatalf("after the cascade: %v", m)
	}
}

// TestStoreSharingKinds: StoreSharing is empty on a migrated archive whose
// rows are held by one store each, and finds each of its kinds: "pending"
// for a legacy row held by the group store and by an own-store account of
// the same group (finding 15; the adoption keeps imp's store), "shared"
// and "stray" for a location written past the trigger on another group's
// active row, and "stray" for a holding whose count is off. Counter-proof:
// let StoreSharingPending's "holders" branch need more than 99 holdings,
// and the test fails at "after the migration".
func TestStoreSharingKinds(t *testing.T) {
	f := newWaitingFixture(t)
	ctx := context.Background()
	sharing := func() []string {
		t.Helper()
		es, err := f.st.StoreSharing(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range es {
			out = append(out, e.Kind+"/"+e.Reason)
		}
		slices.Sort(out)
		return out
	}
	// imp has no owner: a group of its own, a holding of its own.
	if got := sharing(); !slices.Equal(got, []string{"pending/holders"}) {
		t.Fatalf("after the migration: %v", got)
	}
	imp, err := f.st.GetAccount(ctx, f.imp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetAccountOwner(ctx, imp.Ref(), f.alice.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, own := accountStore(t, f.c, f.imp.ID); !own {
		t.Fatal("the adoption put imp on the group store")
	}
	if got := sharing(); !slices.Equal(got, []string{"pending/holders"}) {
		t.Fatalf("after the adoption: %v", got)
	}

	// Past the trigger: lea (group Leer) gets a location on a row of
	// alice's group store.
	gs, _ := accountStore(t, f.c, f.eins.ID)
	f.save(t, f.einsInbox, 5, hashOf('d'))
	lea := &store.Account{Kind: store.KindImport, Name: "lea", OwnerID: &f.lea.ID}
	if err := f.st.CreateAccount(ctx, lea); err != nil {
		t.Fatal(err)
	}
	leaInbox, err := f.st.GetOrCreateFolder(ctx, lea.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`SET LOCAL session_replication_role = replica`,
		fmt.Sprintf(`INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid) VALUES (%d, '%s', %d, 1, 1)`, gs, hashOf('d'), leaInbox.ID),
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := sharing()
	if !slices.Equal(got, []string{"pending/holders", "shared/", "stray/"}) {
		t.Fatalf("a location of another group: %v", got)
	}
	allowLocationDeletes(t, f.c)
	if _, err := f.c.Exec(ctx, `DELETE FROM message_locations WHERE folder_id = $1`, leaInbox.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Exec(ctx, `UPDATE store_holdings SET locations = locations + 1 WHERE store_id = $1`, gs); err != nil {
		t.Fatal(err)
	}
	if got := sharing(); !slices.Equal(got, []string{"pending/holders", "stray/"}) {
		t.Fatalf("a holding that is off: %v", got)
	}
}

// TestMovesRefused: an account on its group's store cannot leave the group
// (ErrSeparateStorage), neither by its owner's move nor by an owner change,
// and a database update of the user's group is refused at commit (KA002);
// an own-store account whose store holds a row another store holds too
// cannot leave either (ErrStorageShared); an own-store account with nothing
// shared moves as before. Counter-proof: let account_move_blocker return
// NULL, and every refused move succeeds: the test fails at "alice's move".
func TestMovesRefused(t *testing.T) {
	f := newWaitingFixture(t)
	ctx := context.Background()
	if _, err := f.st.SetUserGroup(ctx, f.alice.ID, f.leer.ID); !errors.Is(err, store.ErrSeparateStorage) {
		t.Fatalf("alice's move: %v", err)
	}
	eins, err := f.st.GetAccount(ctx, f.eins.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetAccountOwner(ctx, eins.Ref(), f.lea.ID, true); !errors.Is(err, store.ErrSeparateStorage) {
		t.Fatalf("eins to lea: %v", err)
	}
	if _, err := f.c.Exec(ctx, `UPDATE users SET group_id = $1 WHERE id = $2`, f.leer.ID, f.alice.ID); sqlStateOf(err) != "KA002" {
		t.Fatalf("the update of alice's group: %v", err)
	}

	// imp's store holds store 0's row, which the group store holds too.
	imp, err := f.st.GetAccount(ctx, f.imp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetAccountOwner(ctx, imp.Ref(), f.lea.ID, false); err != nil {
		t.Fatal(err) // the adoption into Leer: not a move
	}
	bert, err := f.st.CreateUserInGroup(ctx, store.NewUser{Name: "bert", PasswordHash: "h", GroupID: f.def.ID})
	if err != nil {
		t.Fatal(err)
	}
	if imp, err = f.st.GetAccount(ctx, f.imp.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetAccountOwner(ctx, imp.Ref(), bert.ID, true); !errors.Is(err, store.ErrStorageShared) {
		t.Fatalf("imp to Default: %v", err)
	}
	if _, err := f.st.SetUserGroup(ctx, f.lea.ID, f.def.ID); !errors.Is(err, store.ErrStorageShared) {
		t.Fatalf("lea's move: %v", err)
	}

	// Nothing shared once imp's locations are gone: imp moves with lea.
	allowLocationDeletes(t, f.c)
	if _, err := f.c.Exec(ctx, `DELETE FROM message_locations WHERE folder_id IN (SELECT id FROM folders WHERE account_id = $1)`, f.imp.ID); err != nil {
		t.Fatal(err)
	}
	if ch, err := f.st.SetUserGroup(ctx, f.lea.ID, f.def.ID); err != nil || !ch.Changed {
		t.Fatalf("lea's move with nothing shared: %+v %v", ch, err)
	}
	if _, own := accountStore(t, f.c, f.imp.ID); !own {
		t.Fatal("the moved account left its own store")
	}
}

// TestMessageStoresUnique: one store per account and per group (a
// follow-up of the part 1 reviews). Counter-proof: drop
// message_stores_account_key, and the account's second store is inserted.
// message_stores_group_key is also the arbiter of customer_groups_store's
// ON CONFLICT: without it, creating a deduplicating group fails.
func TestMessageStoresUnique(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	g, err := st.CreateGroupWith(ctx, "An", true)
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Kind: store.KindImport, Name: "x"}
	if err := st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sql string
		id  int64
	}{
		{`INSERT INTO message_stores (account_id) VALUES ($1)`, acc.ID},
		{`INSERT INTO message_stores (group_id) VALUES ($1)`, g.ID},
	} {
		if _, err := c.Exec(ctx, tc.sql, tc.id); sqlStateOf(err) != "23505" {
			t.Errorf("%s: %v, want a unique violation", tc.sql, err)
		}
	}
}

// traced is a statement a store ran, with the rows it returned or changed.
type traced struct {
	sql  string
	rows int64
}

// TestSaveStatementsIndependent: the statements a save runs (the store
// lookup included), and their row counts, are the same whether or not an
// account of another group holds a legacy row of the hash and another
// store of the group holds a copy (#35, Done-when 2 of part 2).
// Counter-proof: make Lookup find any row of the hash (messages
// without the store_id condition), and with the others' rows the lookup
// answers Known: the test fails at "lookup".
func TestSaveStatementsIndependent(t *testing.T) {
	sha := hashOf('e')
	run := func(others bool) []traced {
		st, url := storetest.NewWithURL(t)
		ctx := context.Background()
		var trace []traced
		traceSt, err := store.Open(ctx, url, store.WithQueryEndHook(func(sql string, rows int64) {
			trace = append(trace, traced{sql, rows})
		}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(traceSt.Close)
		alice, err := st.CreateUser(ctx, "alice", "h", false)
		if err != nil {
			t.Fatal(err)
		}
		other, err := st.CreateGroup(ctx, "Andere")
		if err != nil {
			t.Fatal(err)
		}
		olga, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "olga", PasswordHash: "h", GroupID: other.ID})
		if err != nil {
			t.Fatal(err)
		}
		folder := func(owner int64, name string) *store.Folder {
			a := &store.Account{Kind: store.KindImport, Name: name, OwnerID: &owner}
			if err := st.CreateAccount(ctx, a); err != nil {
				t.Fatal(err)
			}
			fo, err := st.GetOrCreateFolder(ctx, a.ID, "INBOX")
			if err != nil {
				t.Fatal(err)
			}
			return fo
		}
		work, legacy, copyFo := folder(alice.ID, "work"), folder(olga.ID, "alt"), folder(alice.ID, "kopie")
		if others {
			// olga's location on store 0's row, as the upgrade leaves it,
			// and a copy in alice's second account's store.
			if _, err := st.SaveBatch(ctx, legacy.ID, 1, []store.MessageMeta{{SHA256: sha, Size: 10, StoredPath: "x"}},
				[]store.Location{{FolderID: legacy.ID, UID: 1}}); err != nil {
				t.Fatal(err)
			}
			storetest.Upgraded(t, url)
			if _, err := st.SaveBatch(ctx, copyFo.ID, 1, []store.MessageMeta{{SHA256: sha, Size: 10, StoredPath: "x"}},
				[]store.Location{{FolderID: copyFo.ID, UID: 1}}); err != nil {
				t.Fatal(err)
			}
			if keys, err := st.MessageCopies(ctx, sha); err != nil || len(keys) != 2 {
				t.Fatalf("the others' copies %v %v", keys, err)
			}
		}
		trace = nil
		lk, ok, err := traceSt.NewLookup(work.AccountID).Find(ctx, sha)
		if err != nil || !ok || lk.Known {
			t.Fatalf("lookup %+v %v %v", lk, ok, err)
		}
		meta := store.MessageMeta{SHA256: sha, Size: 10, StoredPath: "x", Lookup: &lk}
		if res, err := traceSt.SaveBatch(ctx, work.ID, 1, []store.MessageMeta{meta}, []store.Location{{FolderID: work.ID, UID: 1}}); err != nil || res.Added != 1 {
			t.Fatalf("save %+v %v", res, err)
		}
		return trace
	}
	alone, beside := run(false), run(true)
	if len(alone) < 3 {
		t.Fatalf("trace %v", alone)
	}
	if !slices.Equal(alone, beside) {
		var b strings.Builder
		for i := range max(len(alone), len(beside)) {
			var a, o traced
			if i < len(alone) {
				a = alone[i]
			}
			if i < len(beside) {
				o = beside[i]
			}
			if a != o {
				fmt.Fprintf(&b, "\n%d: %d rows %.120q\n   %d rows %.120q", i, a.rows, a.sql, o.rows, o.sql)
			}
		}
		t.Fatalf("the save differs with the others' rows:%s", b.String())
	}
}

// TestGoBDSelectedAmongOneRow: two selected copies of a hash, written per
// store with different dates, give one row, the copy with the lowest seq
// (a follow-up of the part 1 reviews). Counter-proof: SELECT DISTINCT
// m.sha256, m.sort_at instead of DISTINCT ON (m.sha256), and the query
// returns two rows.
func TestGoBDSelectedAmongOneRow(t *testing.T) {
	f := newRetentionFixture(t)
	sha := hashOf('g')
	early, late := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	a := f.folder(f.alice, "a", "INBOX")
	b := f.folder(f.alice, "b", "INBOX")
	f.save(a, sha, "eins", &late, &late)
	f.save(b, sha, "zwei", &early, &early)
	rows, err := store.GoBDSelectedAmongRowsForTest(f.ctx, f.st, []int64{a.AccountID, b.AccountID}, []string{sha})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !rows[0].Equal(late) {
		t.Fatalf("rows %v, want one, of the first copy (%v)", rows, late)
	}
}

// insertAccountSQL inserts an IMAP account of owner in tx, as an
// application that writes accounts directly would, and returns its id.
func insertAccountSQL(t *testing.T, tx pgx.Tx, name string, owner int64) int64 {
	t.Helper()
	var id int64
	err := tx.QueryRow(context.Background(), `INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
		VALUES ($1, 'h', 993, 'tls', 'u', '\x00', $2) RETURNING id`, name, owner).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestUserMoveFixesGroup: a user with accounts who moves into an open
// group enters it with them (users_group_entry), which fixes the group's
// setting; the moved account keeps its own store. A user without
// accounts fixes nothing by moving. Counter-proof: drop the
// users_group_entry trigger, and the group stays open after the move: the
// test fails at "after ute's move".
func TestUserMoveFixesGroup(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	group := func(name string, dedup bool) *store.Group {
		t.Helper()
		g, err := st.CreateGroupWith(ctx, name, dedup)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	a, b, leer := group("A", false), group("B", true), group("Leer", false)
	user := func(name string, g *store.Group) *store.User {
		t.Helper()
		u, err := st.CreateUserInGroup(ctx, store.NewUser{Name: name, PasswordHash: "h", GroupID: g.ID})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	ute, lea := user("ute", a), user("lea", a)
	acc := &store.Account{Kind: store.KindImport, Name: "ute", OwnerID: &ute.ID}
	if err := st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	own, isOwn := accountStore(t, c, acc.ID)
	if !isOwn {
		t.Fatal("the account of a group without deduplication is on a group store")
	}

	// lea has no accounts: her move enters nothing.
	if ch, err := st.SetUserGroup(ctx, lea.ID, leer.ID); err != nil || !ch.Changed {
		t.Fatalf("lea's move: %+v %v", ch, err)
	}
	if _, fixed, _ := groupSetting(t, c, leer.ID); fixed {
		t.Fatal("the move of a user without accounts fixed the setting")
	}
	if _, fixed, _ := groupSetting(t, c, b.ID); fixed {
		t.Fatal("B fixed before ute's move")
	}

	if ch, err := st.SetUserGroup(ctx, ute.ID, b.ID); err != nil || !ch.Changed {
		t.Fatalf("ute's move: %+v %v", ch, err)
	}
	if d, fixed, _ := groupSetting(t, c, b.ID); d == nil || !*d || !fixed {
		t.Fatalf("after ute's move: %v fixed %v", d != nil && *d, fixed)
	}
	if s, isOwn := accountStore(t, c, acc.ID); s != own || !isOwn {
		t.Fatalf("the moved account is on store %d (own %v), want its own store %d", s, isOwn, own)
	}
	if _, err := st.SetGroupDeduplicate(ctx, b.ID, false); !errors.Is(err, store.ErrGroupSettingFixed) {
		t.Fatalf("B's change after ute's move: %v", err)
	}
}

// TestFirstEntriesAtOnce: two first entries into one open group at once
// both commit (plan of #35, concurrency): the second waits for the
// first's fixing UPDATE, then finds the setting fixed and only locks the
// group row; both accounts write into the group's store. Counter-proof:
// let customer_group_entry fix without "AND deduplicate_fixed_at IS
// NULL", and the second entry changes a fixed setting (KA003): the test
// fails at "the second entry".
func TestFirstEntriesAtOnce(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	watch := connect(t, url)
	g, err := st.CreateGroupWith(ctx, "An", true)
	if err != nil {
		t.Fatal(err)
	}
	var groupStore int64
	if err := c.QueryRow(ctx, `SELECT id FROM message_stores WHERE group_id = $1`, g.ID).Scan(&groupStore); err != nil {
		t.Fatal(err)
	}
	var users []*store.User
	for _, name := range []string{"ute", "uwe"} {
		u, err := st.CreateUserInGroup(ctx, store.NewUser{Name: name, PasswordHash: "h", GroupID: g.ID})
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, u)
	}

	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	first := insertAccountSQL(t, tx, "eins", users[0].ID)
	second := &store.Account{Kind: store.KindImport, Name: "zwei", OwnerID: &users[1].ID}
	done := make(chan error, 1)
	go func() { done <- st.CreateAccount(ctx, second) }()
	waitForLockWait(t, watch, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("the first entry: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the second entry: %v", err)
	}
	for _, id := range []int64{first, second.ID} {
		if s, _ := accountStore(t, c, id); s != groupStore {
			t.Errorf("account %d on store %d, want the group store %d", id, s, groupStore)
		}
	}
	if d, fixed, _ := groupSetting(t, c, g.ID); d == nil || !*d || !fixed {
		t.Fatalf("after both entries: %v fixed %v", d != nil && *d, fixed)
	}
}

// TestUserMoveWaitsForAccountInsert: a direct UPDATE of a user's group
// waits for an uncommitted insert of an account the user owns, and is
// then refused at commit (KA002), because the new account writes into
// the old group's store; likewise for an uncommitted owner change to that
// user. The store-choice triggers lock the owner FOR SHARE, which
// conflicts with the UPDATE's FOR NO KEY UPDATE (second review of
// keepia/archive#45, finding 5). Counter-proof: read the owner FOR KEY
// SHARE in account_store_for (and accounts_store_update), and the
// UPDATE does not wait: the test fails at the first waitForRow.
func TestUserMoveWaitsForAccountInsert(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	watch := connect(t, url)
	mover := connect(t, url)
	a, err := st.CreateGroupWith(ctx, "A", true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.CreateGroup(ctx, "B")
	if err != nil {
		t.Fatal(err)
	}
	ute, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "ute", PasswordHash: "h", GroupID: a.ID})
	if err != nil {
		t.Fatal(err)
	}
	uwe, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "uwe", PasswordHash: "h", GroupID: a.ID})
	if err != nil {
		t.Fatal(err)
	}
	moved := func(u *store.User) int64 {
		t.Helper()
		var gid int64
		if err := c.QueryRow(ctx, `SELECT group_id FROM users WHERE id = $1`, u.ID).Scan(&gid); err != nil {
			t.Fatal(err)
		}
		return gid
	}
	race := func(step string, u *store.User, write func(tx pgx.Tx) int64) {
		t.Helper()
		tx, err := c.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		id := write(tx)
		done := make(chan error, 1)
		go func() {
			_, err := mover.Exec(ctx, `UPDATE users SET group_id = $1 WHERE id = $2`, b.ID, u.ID)
			done <- err
		}()
		waitForRow(t, watch, done, step+": the move waiting for the account", `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'UPDATE users SET group_id%'`)
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if err := <-done; sqlStateOf(err) != "KA002" {
			t.Fatalf("%s: the move after the commit: %v, want KA002", step, err)
		}
		if gid := moved(u); gid != a.ID {
			t.Fatalf("%s: %s in group %d, want %d", step, u.Name, gid, a.ID)
		}
		var accGroup int64
		if err := c.QueryRow(ctx, `SELECT s.group_id FROM accounts x JOIN message_stores s ON s.id = x.store_id WHERE x.id = $1`, id).
			Scan(&accGroup); err != nil || accGroup != a.ID {
			t.Fatalf("%s: the account's store belongs to group %d (%v), want %d", step, accGroup, err, a.ID)
		}
	}
	race("an account insert", ute, func(tx pgx.Tx) int64 { return insertAccountSQL(t, tx, "eins", ute.ID) })

	// An account of ute's on the group store, handed to uwe.
	acc := &store.Account{Kind: store.KindImport, Name: "zwei", OwnerID: &ute.ID}
	if err := st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	race("an owner change", uwe, func(tx pgx.Tx) int64 {
		if _, err := tx.Exec(ctx, `UPDATE accounts SET owner_id = $1 WHERE id = $2`, uwe.ID, acc.ID); err != nil {
			t.Fatal(err)
		}
		return acc.ID
	})
}
