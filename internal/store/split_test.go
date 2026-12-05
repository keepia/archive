package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// The store switch, the choice for waiting groups and the bookkeeping of
// the split and the separation (#35, part 3), on the waiting fixture:
// alice's accounts eins and zwei write into the store G of the waiting
// group Default, imp has its own store, and all three hold the store-0
// row of hashOf('a'). splitFixture adds G's own rows: b (eins only) and c
// (eins and zwei).
func splitFixture(t *testing.T) (*waitingFixture, int64) {
	t.Helper()
	f := newWaitingFixture(t)
	f.save(t, f.einsInbox, 2, hashOf('b'))
	f.save(t, f.einsInbox, 3, hashOf('c'))
	f.save(t, f.zweiInbox, 2, hashOf('c'))
	g, own := accountStore(t, f.c, f.eins.ID)
	if own {
		t.Fatal("eins is not on the group store")
	}
	return f, g
}

// jobOf returns the state and payload of a job, "" when there is none.
func jobOf(t *testing.T, f *waitingFixture, kind, key string) (state string, payload map[string]any) {
	t.Helper()
	var raw []byte
	err := f.c.QueryRow(context.Background(), `SELECT state, payload FROM jobs WHERE kind = $1 AND key = $2`, kind, key).Scan(&state, &raw)
	if err != nil {
		return "", nil
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	return state, payload
}

// TestStoreSwitch: the switch moves eins to a new store A of its own and
// turns its locations on other stores' rows into A's holdings, in the
// same transaction: A holds (0, a), (G, b) and (G, c) once each, G's
// holding of (0, a) loses eins's location, and the holdings match the
// locations. No row, location or file changes. The switch is recorded in
// store_separations, queues the account's separation job (payload: A) and
// the split (A shares a store-0 row), and writes account.storage_separate
// with phase start. A second switch is refused (ErrOwnStore), and an
// unknown account is not found. Counter-proofs: leave the count of G's
// remaining holdings unchanged in store_switch, and G's holding of (0, a)
// stays 2; leave out the StoreSharesRetired check (no split job), and the
// test fails at "split job".
func TestStoreSwitch(t *testing.T) {
	f, g := splitFixture(t)
	ctx := context.Background()
	rows := func() []string {
		t.Helper()
		r, err := f.c.Query(ctx, `SELECT format('%s %s %s', store_id, left(sha256, 1), seq) FROM messages ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for r.Next() {
			var s string
			if err := r.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	before := rows()
	if holding(t, f.c, g, 0, hashOf('a')) != 2 {
		t.Fatal("fixture: G holds (0, a) twice")
	}
	// The split of the upgrade ran already.
	if _, err := f.c.Exec(ctx, `UPDATE jobs SET state = 'done', finished_at = now() WHERE kind = 'store_split'`); err != nil {
		t.Fatal(err)
	}
	e := storetest.Entry(store.ActorCLI, "account.storage_separate")
	sw, err := f.st.SwitchStore(store.WithAudit(ctx, e), f.eins.ID, store.SwitchSeparate)
	if err != nil {
		t.Fatal(err)
	}
	a, own := accountStore(t, f.c, f.eins.ID)
	if !own || a != sw.To || sw.From != g || sw.Group == nil || *sw.Group != f.def.ID {
		t.Fatalf("switch %+v, eins on %d own %v", sw, a, own)
	}
	for _, h := range []struct {
		row  int64
		sha  string
		want int
	}{{0, hashOf('a'), 1}, {g, hashOf('b'), 1}, {g, hashOf('c'), 1}} {
		if got := holding(t, f.c, a, h.row, h.sha); got != h.want {
			t.Errorf("A's holding of (%d, %s): %d, want %d", h.row, h.sha[:1], got, h.want)
		}
	}
	if got := holding(t, f.c, g, 0, hashOf('a')); got != 1 {
		t.Errorf("G's holding of (0, a): %d, want 1", got)
	}
	if m := holdingsMismatch(t, f.c); len(m) != 0 {
		t.Fatalf("holdings: %v", m)
	}
	if got := rows(); !slices.Equal(got, before) {
		t.Fatalf("rows changed: %v, want %v", got, before)
	}
	sep, err := f.st.SeparationOf(ctx, a)
	if err != nil || sep.Account != f.eins.ID || sep.From != g || sep.Reason != store.SwitchSeparate || sep.FinishedAt != nil {
		t.Fatalf("separation %+v %v", sep, err)
	}
	if state, p := jobOf(t, f, store.JobStoreSeparate, store.SeparateAccountJob(f.eins.ID, a).Key); state != "queued" || p["to"] != float64(a) {
		t.Fatalf("separation job: %q %v", state, p)
	}
	if state, _ := jobOf(t, f, store.JobStoreSplit, store.StoreSplitKey); state != "queued" {
		t.Fatalf("split job: %q", state)
	}
	var phase, from string
	if err := f.c.QueryRow(ctx, `SELECT details->>'phase', details->>'from_store' FROM audit_log
		WHERE action = 'account.storage_separate' AND target_id = $1`, strconv.FormatInt(f.eins.ID, 10)).Scan(&phase, &from); err != nil || phase != "start" {
		t.Fatalf("audit: %q %q %v", phase, from, err)
	}
	if _, err := f.st.SwitchStore(ctx, f.eins.ID, store.SwitchSeparate); !errors.Is(err, store.ErrOwnStore) {
		t.Fatalf("second switch: %v", err)
	}
	if _, err := f.st.SwitchStore(ctx, 1<<40, store.SwitchSeparate); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown account: %v", err)
	}
	// A saves of eins reuses G's row c through the holding (rule 2) and
	// never writes a row of its own meanwhile.
	f.save(t, f.einsInbox, 4, hashOf('c'))
	if got := holding(t, f.c, a, g, hashOf('c')); got != 2 {
		t.Fatalf("A's holding of (G, c) after a save: %d", got)
	}
	if m := holdingsMismatch(t, f.c); len(m) != 0 {
		t.Fatalf("holdings after a save: %v", m)
	}
}

// TestStoreSwitchWaits: the switch locks the account FOR UPDATE, so it
// waits for a save that holds the account FOR KEY SHARE (rowStores), and
// it takes the blob lock shared, so it waits for a retention or purge
// batch, which holds it exclusively (finding 18 of the plan review: such
// batches delete a location before its row, the switch takes rows before
// locations; no other delete of locations exists). Counter-proofs: lock
// the account FOR NO KEY UPDATE in store_switch, and the switch does not
// wait for the save ("finished before"); run SwitchStore in
// inWriteTx(ctx, false, ...), and it does not wait for the batch.
func TestStoreSwitchWaits(t *testing.T) {
	f, _ := splitFixture(t)
	ctx := context.Background()
	watch := connect(t, f.url)

	// A save's account lock.
	tx, err := f.c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR KEY SHARE`, f.eins.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.st.SwitchStore(ctx, f.eins.ID, store.SwitchSeparate)
		done <- err
	}()
	waitForLockWait(t, watch, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// A batch's exclusive blob lock.
	b, err := f.st.StartBlobSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	if ok, err := b.TryLockBlobs(ctx); err != nil || !ok {
		t.Fatalf("blob lock: %v %v", ok, err)
	}
	go func() {
		_, err := f.st.SwitchStore(ctx, f.zwei.ID, store.SwitchSeparate)
		done <- err
	}()
	waitForLockWait(t, watch, done)
	if err := b.UnlockBlobs(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, own := accountStore(t, f.c, f.zwei.ID); !own {
		t.Fatal("zwei is still on the group store")
	}
	if m := holdingsMismatch(t, f.c); len(m) != 0 {
		t.Fatalf("holdings: %v", m)
	}
}

// TestChooseWaitingGroup: the choice decides a waiting group once. The
// estimate of "off" counts the accounts on the group store and, per row
// several of them hold, the copies (accounts minus one) and bytes.
// WaitingGroups lists exactly the waiting groups. "on" fixes the setting
// and queues nothing; a second choice is refused (ErrNotWaiting), and so
// is an estimate. "off" in a second waiting group queues its
// store_separate job "g<id>" in the same transaction and writes
// group.deduplicate with waiting true. Counter-proofs: drop "AND
// deduplicate IS NULL" from ChooseWaitingGroup, and the second choice
// succeeds ("second choice"); count copies per row instead of accounts
// minus one in ChoiceEstimate, and the estimate is off.
func TestChooseWaitingGroup(t *testing.T) {
	f, _ := splitFixture(t)
	ctx := context.Background()
	waiting := func() []string {
		t.Helper()
		gs, err := f.st.WaitingGroups(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, g := range gs {
			out = append(out, g.Name)
		}
		return out
	}
	if got := waiting(); !slices.Equal(got, []string{"Default"}) {
		t.Fatalf("waiting: %v", got)
	}
	// Rows eins and zwei both hold: (0, a) and (G, c), size 10 each.
	est, err := f.st.EstimateChoice(ctx, f.def.ID)
	if err != nil || est != (store.ChoiceEstimate{Accounts: 2, Messages: 2, Copies: 2, Bytes: 20}) {
		t.Fatalf("estimate: %+v %v", est, err)
	}
	if _, err := f.st.EstimateChoice(ctx, f.leer.ID); !errors.Is(err, store.ErrNotWaiting) {
		t.Fatalf("estimate of an open group: %v", err)
	}

	// A second waiting group, made as the upgrade makes it.
	if _, err := f.c.Exec(ctx, `ALTER TABLE customer_groups DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	var zweite int64
	if err := f.c.QueryRow(ctx, `INSERT INTO customer_groups (name, deduplicate) VALUES ('Zweite', NULL) RETURNING id`).Scan(&zweite); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Exec(ctx, `ALTER TABLE customer_groups ENABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if got := waiting(); !slices.Equal(got, []string{"Default", "Zweite"}) {
		t.Fatalf("waiting: %v", got)
	}

	e := storetest.Entry(store.ActorCLI, "group.deduplicate")
	if err := f.st.ChooseGroupDeduplicate(store.WithAudit(ctx, e), f.def.ID, true); err != nil {
		t.Fatal(err)
	}
	if d, fixed, _ := groupSetting(t, f.c, f.def.ID); d == nil || !*d || !fixed {
		t.Fatalf("after on: %v %v", d, fixed)
	}
	if err := f.st.ChooseGroupDeduplicate(ctx, f.def.ID, false); !errors.Is(err, store.ErrNotWaiting) {
		t.Fatalf("second choice: %v", err)
	}
	if err := f.st.ChooseGroupDeduplicate(ctx, 1<<40, false); !errors.Is(err, store.ErrUnknownGroup) {
		t.Fatalf("unknown group: %v", err)
	}
	if state, _ := jobOf(t, f, store.JobStoreSeparate, store.SeparateGroupJob(f.def.ID).Key); state != "" {
		t.Fatalf("on queued a job: %s", state)
	}
	if err := f.st.ChooseGroupDeduplicate(store.WithAudit(ctx, storetest.Entry(store.ActorCLI, "group.deduplicate")), zweite, false); err != nil {
		t.Fatal(err)
	}
	if state, _ := jobOf(t, f, store.JobStoreSeparate, store.SeparateGroupJob(zweite).Key); state != "queued" {
		t.Fatalf("off: job %q", state)
	}
	if got := waiting(); len(got) != 0 {
		t.Fatalf("waiting after both choices: %v", got)
	}
	var n int
	if err := f.c.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'group.deduplicate'
		AND details->>'waiting' = 'true'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("audit entries: %d %v", n, err)
	}
}

// TestChoiceRacesEntry: an entry into a waiting group and the choice are
// serialized. The choice first: an entry waits for it and then gets a
// store of its own ("off"). An entry first: the choice waits for it, and
// the account is on the group store, where the group job finds it.
// Counter-proof: drop the FOR SHARE of customer_group_entry's waiting
// branch (a plain SELECT), and the entry does not wait for the choice.
func TestChoiceRacesEntry(t *testing.T) {
	f, g := splitFixture(t)
	ctx := context.Background()
	watch := connect(t, f.url)

	// An entry first.
	tx, err := f.c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var drei int64
	if err := tx.QueryRow(ctx, `INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
		VALUES ('drei', 'h', 993, 'tls', 'u', '\x01', $1) RETURNING id`, f.alice.ID).Scan(&drei); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.st.ChooseGroupDeduplicate(ctx, f.def.ID, false) }()
	waitForLockWait(t, watch, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s, own := accountStore(t, f.c, drei); own || s != g {
		t.Fatalf("the entry before the choice: store %d own %v", s, own)
	}
	accounts, err := f.st.AccountsOnStore(ctx, g)
	if err != nil || !slices.Contains(accounts, drei) || len(accounts) != 3 {
		t.Fatalf("accounts on G: %v %v", accounts, err)
	}

	// The choice first, in the empty group Leer made waiting.
	if _, err := f.c.Exec(ctx, `ALTER TABLE customer_groups DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	var w int64
	if err := f.c.QueryRow(ctx, `INSERT INTO customer_groups (name, deduplicate) VALUES ('Wartend', NULL) RETURNING id`).Scan(&w); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Exec(ctx, `ALTER TABLE customer_groups ENABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	u, err := f.st.CreateUserInGroup(ctx, store.NewUser{Name: "wanda", PasswordHash: "h", GroupID: w})
	if err != nil {
		t.Fatal(err)
	}
	tx, err = f.c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_groups SET deduplicate = false, deduplicate_fixed_at = now() WHERE id = $1 AND deduplicate IS NULL`, w); err != nil {
		t.Fatal(err)
	}
	entered := make(chan error, 1)
	acc := &store.Account{Kind: store.KindImport, Name: "vier", OwnerID: &u.ID}
	go func() { entered <- f.st.CreateAccount(ctx, acc) }()
	waitForLockWait(t, watch, entered)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-entered; err != nil {
		t.Fatal(err)
	}
	if _, own := accountStore(t, f.c, acc.ID); !own {
		t.Fatal("the entry after off is on a group store")
	}
}
