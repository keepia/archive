package store_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Tests of part 3b of content encryption (#22; pklnx/archivum#110): the
// switch's rights, the group default and lock, the rekey with its reseal.

// auditOf returns the audit entries of action, oldest first.
func auditOf(t *testing.T, f *cryptFixture, action string) []auditRow {
	t.Helper()
	var out []auditRow
	for _, r := range auditRows(t, f.c) {
		if r.Action == action {
			out = append(out, r)
		}
	}
	return out
}

// groupUser creates a group (deduplicating or not) with one user.
func groupUser(t *testing.T, f *cryptFixture, group, user string, dedup bool) (*store.Group, *store.User) {
	t.Helper()
	g, err := f.st.CreateGroupWith(f.ctx, group, dedup)
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.st.CreateUserInGroup(f.ctx, store.NewUser{Name: user, PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	return g, u
}

func (f *cryptFixture) account(t *testing.T, name string, owner *int64) *store.Account {
	t.Helper()
	a := &store.Account{Kind: store.KindImport, Name: name, OwnerID: owner}
	e := store.TargetedEntry(store.ActorCLI, "account.add")
	e.SetTarget(store.TargetAccount, "", name)
	ctx := store.WithAudit(f.ctx, e)
	if err := f.st.CreateAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	return a
}

func (f *cryptFixture) state(t *testing.T, account int64) string {
	t.Helper()
	var s string
	if err := f.c.QueryRow(f.ctx, `SELECT content_encryption FROM accounts WHERE id = $1`, account).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *cryptFixture) setGroup(t *testing.T, g int64, setting string, on bool) store.GroupEncryptionChange {
	t.Helper()
	c, err := f.st.SetGroupEncryption(store.WithAudit(f.ctx, store.TargetedEntry(store.ActorCLI, "group.encryption")), g, setting, on, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestGroupEncryptionDefaultAtInsert: with its group's default on, a new
// account of a user starts with content encryption on, on a message store
// of its own even in a deduplicating group, with no run and no job, and
// its account.add says encryption: on. An account without an owner, an
// account of another group and an account created after the default went
// off stay off; existing accounts keep their state. The first message
// saved into the default's account is sealed. Counter-proofs: drop the
// default branch of accounts_store_insert (00055): the new account is off,
// at "the default's account"; let writers seal only for an enabling
// account (drop ContentOn from the check in content_write.go): the save
// writes plaintext, which the store's guard refuses ("plaintext content in
// messages is refused"); drop the encryption detail of
// createAccount: at "account.add with encryption on".
func TestGroupEncryptionDefaultAtInsert(t *testing.T) {
	f := newCryptFixture(t)
	g, anna := groupUser(t, f, "Kanzlei", "anna", true)
	before := f.account(t, "vorher", &anna.ID)
	c := f.setGroup(t, g.ID, store.GroupEncryptionDefault, true)
	if !c.Changed || c.From || !c.To || c.KeyCreated {
		t.Fatalf("change: %+v", c)
	}
	a := f.account(t, "neu", &anna.ID)
	if got := f.state(t, a.ID); got != store.ContentOn || a.ContentEncryption != store.ContentOn {
		t.Fatalf("the default's account: %s %s", got, a.ContentEncryption)
	}
	asid, own := accountStore(t, f.c, a.ID)
	if !own {
		t.Fatal("the default's account is on its group's store")
	}
	// Its first message is sealed, with its attachment texts.
	f.saveTo(t, a, asid, 1)
	if got := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE store_id = $1 AND crypt_version = 1 AND crypt_key_id = 1`, asid); got != 1 {
		t.Fatalf("sealed messages of the default's account: %d", got)
	}
	if got := cryptCount(t, f.c, `SELECT count(*) FROM attachment_texts WHERE store_id = $1 AND crypt_version = 0`, asid); got != 0 {
		t.Fatalf("plaintext attachment texts of the default's account: %d", got)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM content_crypt_runs WHERE account_id = $1`, a.ID); n != 0 {
		t.Fatalf("runs: %d", n)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM jobs WHERE kind = 'content_crypt'`); n != 0 {
		t.Fatalf("jobs: %d", n)
	}
	if got := f.state(t, before.ID); got != store.ContentOff {
		t.Fatalf("the account from before: %s", got)
	}
	none := f.account(t, "ohne", nil)
	other := f.account(t, "otto2", &f.otto.ID)
	for _, x := range []*store.Account{none, other} {
		if got := f.state(t, x.ID); got != store.ContentOff {
			t.Fatalf("%s: %s", x.Name, got)
		}
	}
	adds := auditOf(t, f, "account.add")
	var on []string
	for _, r := range adds {
		if r.Details["encryption"] == store.ContentOn && r.TargetID != nil {
			on = append(on, *r.TargetID)
		}
	}
	if !slices.Equal(on, []string{strconv.FormatInt(a.ID, 10)}) {
		t.Fatalf("account.add with encryption on: %v", on)
	}
	f.setGroup(t, g.ID, store.GroupEncryptionDefault, false)
	if after := f.account(t, "danach", &anna.ID); f.state(t, after.ID) != store.ContentOff {
		t.Fatal("an account after the default went off is on")
	}
	if got := f.state(t, a.ID); got != store.ContentOn {
		t.Fatalf("the default's account after the default went off: %s", got)
	}
	var settings []string
	for _, r := range auditOf(t, f, "group.encryption") {
		settings = append(settings, r.Details["setting"].(string)+":"+boolText(r.Details["from"])+">"+boolText(r.Details["to"]))
	}
	if !slices.Equal(settings, []string{"default:off>on", "default:on>off"}) {
		t.Fatalf("group.encryption: %v", settings)
	}
}

func boolText(v any) string {
	switch v {
	case true, "on":
		return "on"
	case false, "off":
		return "off"
	}
	return "?"
}

// TestGroupEncryptionDefaultNeedsAtRest: the default on is refused while
// encryption at rest is off, and changes nothing; an unchanged setting
// writes no audit entry. Counter-proof: drop the atRestOn check of
// SetGroupEncryption: the default is set, at "default with at rest off".
func TestGroupEncryptionDefaultNeedsAtRest(t *testing.T) {
	f := newCryptFixture(t)
	g, _ := groupUser(t, f, "Kanzlei", "anna", false)
	f.exec(t, `DELETE FROM blob_encryption`)
	_, err := f.st.SetGroupEncryption(store.WithAudit(f.ctx, store.TargetedEntry(store.ActorCLI, "group.encryption")), g.ID, store.GroupEncryptionDefault, true, nil)
	var atRest *store.AtRestNotOnError
	if !errors.As(err, &atRest) {
		t.Fatalf("default with at rest off: %v", err)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM customer_groups WHERE encryption_default`); n != 0 {
		t.Fatalf("defaults on: %d", n)
	}
	if c := f.setGroup(t, g.ID, store.GroupEncryptionDefault, false); c.Changed {
		t.Fatalf("unchanged: %+v", c)
	}
	if got := auditOf(t, f, "group.encryption"); len(got) != 0 {
		t.Fatalf("audit: %+v", got)
	}
}

// TestGroupEncryptionDefaultCreatesKey: the default on creates the first
// content key with wrap, and refuses without a wrap when none exists.
// Counter-proof: drop the ensureContentKey call of SetGroupEncryption: the
// default is set without a key, at "without a wrap".
func TestGroupEncryptionDefaultCreatesKey(t *testing.T) {
	f := newCryptFixture(t)
	g, _ := groupUser(t, f, "Kanzlei", "anna", false)
	f.exec(t, `UPDATE content_keys SET retired_at = now(), wrapped = NULL, data_key_id = NULL`)
	audit := func() context.Context {
		return store.WithAudit(f.ctx, store.TargetedEntry(store.ActorCLI, "group.encryption"))
	}
	if _, err := f.st.SetGroupEncryption(audit(), g.ID, store.GroupEncryptionDefault, true, nil); !errors.Is(err, store.ErrNoContentKey) {
		t.Fatalf("without a wrap: %v", err)
	}
	wrap := wrapUnder(1, newRawKey(t))
	c, err := f.st.SetGroupEncryption(audit(), g.ID, store.GroupEncryptionDefault, true, wrap)
	if err != nil || !c.KeyCreated {
		t.Fatalf("with a wrap: %+v %v", c, err)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM content_keys WHERE retired_at IS NULL AND id = 2`); n != 1 {
		t.Fatalf("content keys: %d", n)
	}
	if r := auditOf(t, f, "group.encryption"); len(r) != 1 || r[0].Details["content_key_created"] != true {
		t.Fatalf("audit: %+v", r)
	}
}

// TestContentInUseNamesGroupDefault: encryption disable's check refuses
// while a group's default is on and names the group. Counter-proof: drop
// the GroupsWithEncryptionDefault part of contentInUse: the check passes,
// at "with a default on".
func TestContentInUseNamesGroupDefault(t *testing.T) {
	f := newCryptFixture(t)
	g, _ := groupUser(t, f, "Kanzlei", "anna", false)
	if err := f.st.CheckContentUnused(f.ctx); err != nil {
		t.Fatalf("without a default: %v", err)
	}
	f.setGroup(t, g.ID, store.GroupEncryptionDefault, true)
	var inUse *store.ContentInUseError
	if err := f.st.CheckContentUnused(f.ctx); !errors.As(err, &inUse) || !slices.Equal(inUse.Groups, []string{"Kanzlei"}) {
		t.Fatalf("with a default on: %v", err)
	}
	if _, err := f.st.RetireContentKeysUnused(f.ctx); !errors.As(err, &inUse) {
		t.Fatalf("retire with a default on: %v", err)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM content_keys WHERE retired_at IS NULL`); n != 1 {
		t.Fatalf("live keys: %d", n)
	}
}

// TestGroupLockRefusesSwitchOff: with its owner's group locked, switching
// an account off is refused, for the owner and for the operator, naming
// the group; switching on is not. Unlocked, the switch off goes through;
// locking names the accounts being switched off. Counter-proof: drop the
// checkContentLock call of SwitchContentEncryptionAs: the switch off goes
// through, at "the owner's switch off".
func TestGroupLockRefusesSwitchOff(t *testing.T) {
	f := newCryptFixture(t)
	g, anna := groupUser(t, f, "Kanzlei", "anna", false)
	a := f.account(t, "a", &anna.ID)
	if _, err := f.st.SwitchContentEncryption(f.ctx, a.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	f.setGroup(t, g.ID, store.GroupEncryptionLock, true)
	var locked *store.ContentLockedError
	_, err := f.st.SwitchContentEncryptionAs(f.ctx, a.ID, false, nil, store.ContentSwitchOptions{Owner: anna.ID})
	if !errors.As(err, &locked) || locked.Group != "Kanzlei" {
		t.Fatalf("the owner's switch off: %v", err)
	}
	if _, err := f.st.SwitchContentEncryption(f.ctx, a.ID, false, nil); !errors.As(err, &locked) {
		t.Fatalf("the operator's switch off: %v", err)
	}
	if err := f.st.ContentSwitchLock(f.ctx, a.ID); !errors.As(err, &locked) {
		t.Fatalf("the pre-check: %v", err)
	}
	if got := f.state(t, a.ID); got != store.ContentEnabling {
		t.Fatalf("state: %s", got)
	}
	f.setGroup(t, g.ID, store.GroupEncryptionLock, false)
	if _, err := f.st.SwitchContentEncryptionAs(f.ctx, a.ID, false, nil, store.ContentSwitchOptions{Owner: anna.ID}); err != nil {
		t.Fatalf("unlocked: %v", err)
	}
	c := f.setGroup(t, g.ID, store.GroupEncryptionLock, true)
	if len(c.Disabling) != 1 || c.Disabling[0].Name != "a" {
		t.Fatalf("disabling: %+v", c.Disabling)
	}
	if _, err := f.st.SwitchContentEncryption(f.ctx, a.ID, true, nil); err != nil {
		t.Fatalf("switching on while locked: %v", err)
	}
}

// TestGroupLockSetDuringSwitchOff: a switch off that waits for a lock
// being set (its group row FOR SHARE behind the FOR UPDATE) reads the lock
// once it commits, and is refused. Counter-proof: drop FOR SHARE from
// GroupEncryptionForShare: the switch does not wait, at "a statement
// waiting for a lock".
func TestGroupLockSetDuringSwitchOff(t *testing.T) {
	f := newCryptFixture(t)
	g, anna := groupUser(t, f, "Kanzlei", "anna", false)
	a := f.account(t, "a", &anna.ID)
	if _, err := f.st.SwitchContentEncryption(f.ctx, a.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	tx, err := f.c.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM customer_groups WHERE id = $1 FOR UPDATE`, g.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(f.ctx, `UPDATE customer_groups SET encryption_locked = true WHERE id = $1`, g.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.st.SwitchContentEncryptionAs(f.ctx, a.ID, false, nil, store.ContentSwitchOptions{Owner: anna.ID})
		done <- err
	}()
	c2 := connect(t, f.url)
	waitForLockWait(t, c2, done)
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	var locked *store.ContentLockedError
	if err := <-done; !errors.As(err, &locked) {
		t.Fatalf("the waiting switch off: %v", err)
	}
	if got := f.state(t, a.ID); got != store.ContentEnabling {
		t.Fatalf("state: %s", got)
	}
}

// TestSwitchOwnerAndSeparation: an owner switches only their own account,
// and switching on an account on its group's store (which needs a
// separation) is refused with NoSeparation; without it (an admin or the
// operator) it separates. Counter-proofs: drop the checkContentOwner call:
// the stranger's switch goes through, at "a stranger"; drop the
// NoSeparation check: the owner's switch separates, at "the owner on the
// group store".
func TestSwitchOwnerAndSeparation(t *testing.T) {
	f := newCryptFixture(t)
	_, anna := groupUser(t, f, "Kanzlei", "anna", true)
	a := f.account(t, "a", &anna.ID)
	if _, own := accountStore(t, f.c, a.ID); own {
		t.Fatal("the account of a deduplicating group has a store of its own")
	}
	if _, err := f.st.SwitchContentEncryptionAs(f.ctx, a.ID, true, nil, store.ContentSwitchOptions{Owner: f.otto.ID}); !errors.Is(err, store.ErrContentOwnerOnly) {
		t.Fatalf("a stranger: %v", err)
	}
	_, err := f.st.SwitchContentEncryptionAs(f.ctx, a.ID, true, nil, store.ContentSwitchOptions{Owner: anna.ID, NoSeparation: true})
	if !errors.Is(err, store.ErrContentNeedsAdmin) {
		t.Fatalf("the owner on the group store: %v", err)
	}
	if got := f.state(t, a.ID); got != store.ContentOff {
		t.Fatalf("state: %s", got)
	}
	sw, err := f.st.SwitchContentEncryptionAs(f.ctx, a.ID, true, nil, store.ContentSwitchOptions{})
	if err != nil || sw.Separation == nil {
		t.Fatalf("an admin: %+v %v", sw, err)
	}
	if _, err := f.st.SwitchContentEncryptionAs(f.ctx, f.enc.ID, true, nil, store.ContentSwitchOptions{Owner: f.otto.ID, NoSeparation: true}); err != nil {
		t.Fatalf("the owner on an own store: %v", err)
	}
}

// rawKeys returns content keys 1..n from raw keys.
func rawKeys(t *testing.T, raw ...[]byte) *contentcrypt.Keys {
	t.Helper()
	k := contentcrypt.NewKeys()
	for i, r := range raw {
		if err := k.Add(uint16(i+1), r); err != nil { //nolint:gosec // small
			t.Fatal(err)
		}
	}
	return k
}

// wrapUnder makes key the new content key, as if wrapped under the data key
// dataKeyID.
func wrapUnder(dataKeyID uint32, key []byte) store.ContentKeyWrap {
	return func(uint16) (store.WrappedContentKey, error) {
		return store.WrappedContentKey{DataKeyID: dataKeyID, Wrapped: make([]byte, 60), Key: bytes.Clone(key)}, nil
	}
}

// rewrapUnder rewraps the content keys 1 and up under the data key
// dataKeyID; one that is under it already stays.
func rewrapUnder(dataKeyID uint32, keys ...[]byte) store.ContentKeyRewrap {
	return func(k store.ContentKey) (store.WrappedContentKey, bool, error) {
		return store.WrappedContentKey{DataKeyID: dataKeyID, Wrapped: make([]byte, 60), Key: bytes.Clone(keys[k.ID-1])}, k.DataKeyID != dataKeyID, nil
	}
}

func newRawKey(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, contentcrypt.KeySize)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// TestRekeyReseals: a rekey under a new data key creates a content key,
// queues a reseal run for an account that is on, and keeps the old key
// while rows name it; the reseal seals every row under the new key, ends
// the run with the account on and an account.encryption_done with reseal,
// and the old key is retired then. A rerun creates no key. Counter-proofs:
// drop the ContentOn case from ConvertContent's seal: the conversion opens
// the sealed rows of an account that is on, which the guard refuses (in
// f.convert); drop the ContentKeyInUse check of retireOldContentKeys: the
// rekey retires key 1 while rows name it, at "rekey".
func TestRekeyReseals(t *testing.T) {
	f := newCryptFixture(t)
	k1, k2 := newRawKey(t), newRawKey(t)
	f.keys = rawKeys(t, k1)
	f.st.SetContentKeys(f.keys)
	f.switchTo(t, true)
	f.convert(t)
	f.save(t, 1, 2) // sealed under key 1
	wrap := func(id uint16) (store.WrappedContentKey, error) {
		if id != 2 {
			t.Errorf("new key id %d", id)
		}
		return wrapUnder(2, k2)(id)
	}
	rewrap := rewrapUnder(2, k1)
	r, err := f.st.RekeyContentKeys(f.ctx, 2, wrap, rewrap)
	if err != nil {
		t.Fatal(err)
	}
	if r.Created != 2 || !slices.Equal(r.Resealed, []int64{f.enc.ID}) || r.Retired != 0 || r.Rewrapped != 1 {
		t.Fatalf("rekey: %+v", r)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM content_keys WHERE retired_at IS NULL`); n != 2 {
		t.Fatalf("retired by the rekey: %d live keys", n)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM content_crypt_runs WHERE direction = 'reseal' AND finished_at IS NULL`); n != 1 {
		t.Fatalf("open reseal runs: %d", n)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM jobs WHERE kind = 'content_crypt' AND state = 'queued'`); n != 1 {
		t.Fatalf("queued jobs: %d", n)
	}
	// The next start opens both keys and seals under key 2.
	f.keys = rawKeys(t, k1, k2)
	f.st.SetContentKeys(f.keys)
	f.convert(t)
	if n := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE crypt_key_id = 2`); n != 2 {
		t.Fatalf("rows under key 2: %d", n)
	}
	if got := f.state(t, f.enc.ID); got != store.ContentOn {
		t.Fatalf("state: %s", got)
	}
	done := auditOf(t, f, "account.encryption_done")
	if len(done) == 0 || done[len(done)-1].Details["reseal"] != true {
		t.Fatalf("account.encryption_done: %+v", done)
	}
	if n, err := f.st.RetireOldContentKeys(f.ctx); err != nil || n != 1 {
		t.Fatalf("retire: %d %v", n, err)
	}
	r, err = f.st.RekeyContentKeys(f.ctx, 2, wrap, rewrapUnder(2, k1, k2))
	if err != nil || r.Created != 0 || len(r.Resealed) != 0 {
		t.Fatalf("rerun: %+v %v", r, err)
	}
}

// TestRekeyResealsOverLeftoverRun (#110; second review of PR #115,
// finding 5): an account that is on still has an open run of a switch on
// (left over, a crash between). The rekey ends that run as superseded and
// starts a reseal run, so the job seals the rows under the new key instead
// of ending the leftover run as done with the rows under the old key.
// Counter-proof: let queueReseal keep any open run (start a reseal run
// only when none is open): the test fails at "runs after the rekey".
func TestRekeyResealsOverLeftoverRun(t *testing.T) {
	f := newCryptFixture(t)
	k1, k2 := newRawKey(t), newRawKey(t)
	f.keys = rawKeys(t, k1)
	f.st.SetContentKeys(f.keys)
	f.switchTo(t, true)
	f.convert(t)
	f.save(t, 1, 2) // sealed under key 1
	f.exec(t, `INSERT INTO content_crypt_runs (account_id, direction) VALUES ($1, 'on')`, f.enc.ID)
	wrap := wrapUnder(2, k2)
	rewrap := rewrapUnder(2, k1)
	r, err := f.st.RekeyContentKeys(f.ctx, 2, wrap, rewrap)
	if err != nil || !slices.Equal(r.Resealed, []int64{f.enc.ID}) {
		t.Fatalf("rekey: %+v %v", r, err)
	}
	runs := func() []string {
		rows, err := f.c.Query(f.ctx, `SELECT direction || ' ' || coalesce(outcome, 'open') FROM content_crypt_runs WHERE account_id = $1 ORDER BY id`, f.enc.ID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := runs(); !slices.Equal(got, []string{"on done", "on superseded", "reseal open"}) {
		t.Fatalf("runs after the rekey: %q", got)
	}
	f.keys = rawKeys(t, k1, k2)
	f.st.SetContentKeys(f.keys)
	f.convert(t)
	if n := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE crypt_key_id = 2`); n != 2 {
		t.Fatalf("rows under key 2: %d", n)
	}
	if got := runs(); !slices.Equal(got, []string{"on done", "on superseded", "reseal done"}) {
		t.Fatalf("runs after the reseal: %q", got)
	}
}

// TestSearchDuringReseal (#110; plan section 13): while a reseal after a
// rekey has converted one row, rows are under both content keys, and a
// search finds them under both: a word, an attachment word and a negation.
// Counter-proof: let openIndexers return only the newest key's indexer
// (ids = ids[len(ids)-1:]): the rows still under key 1 are missed, at
// "q or".
func TestSearchDuringReseal(t *testing.T) {
	f := newCryptFixture(t)
	k1, k2 := newRawKey(t), newRawKey(t)
	f.keys = rawKeys(t, k1)
	f.st.SetContentKeys(f.keys)
	f.switchTo(t, true)
	f.convert(t)
	f.save(t, 1, 2, 5) // sealed under key 1
	wrap := wrapUnder(2, k2)
	rewrap := rewrapUnder(2, k1)
	if _, err := f.st.RekeyContentKeys(f.ctx, 2, wrap, rewrap); err != nil {
		t.Fatal(err)
	}
	f.keys = rawKeys(t, k1, k2)
	f.st.SetContentKeys(f.keys)
	if b, err := f.st.ConvertContent(f.ctx, f.enc.ID, f.sid, store.ContentOn, "", 1, 0); err != nil || b.Converted != 1 {
		t.Fatalf("one batch of the reseal: %+v %v", b, err)
	}
	if got := cryptCount(t, f.c, `SELECT count(DISTINCT crypt_key_id) FROM messages WHERE store_id = $1`, f.sid); got != 2 {
		t.Fatalf("keys of the rows during the reseal: %d", got)
	}
	sc := storetest.Viewer(t, f.st, f.otto.ID)
	for _, c := range []struct {
		name string
		sf   store.SearchFilter
		want []int
	}{
		{"q or", store.SearchFilter{Query: "Rechnung or Urlaubsantrag"}, []int{1, 5}},
		{"q word in an attachment", store.SearchFilter{Query: "Lärche"}, []int{2}},
		// As in TestSearchSealed: 2 is listed through its attachment text.
		{"q negated word", store.SearchFilter{Query: "-Angebot"}, []int{1, 2, 5}},
	} {
		sf := c.sf
		sf.Scope, sf.Limit = sc, 50
		rows, err := f.st.SearchMessages(f.ctx, sf)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		shas := make([]string, len(rows))
		for i, r := range rows {
			shas[i] = r.SHA256
		}
		if got := numbers(t, shas); !slices.Equal(got, c.want) {
			t.Fatalf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestContentRightsMigration: 00055 goes down while no reseal run is open
// and leaves accounts_store_insert as 00054 had it and the group columns
// gone; ended reseal runs stay. It refuses, changing nothing, while a
// reseal run is open. Counter-proof: drop the open-run check from the
// Down section: the rollback with an open reseal succeeds, at "down with
// an open reseal".
func TestContentRightsMigration(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	c := connect(t, url)
	insert := func() string {
		var def string
		if err := c.QueryRow(ctx, `SELECT pg_get_functiondef('accounts_store_insert'::regproc)`).Scan(&def); err != nil {
			t.Fatal(err)
		}
		return def
	}
	columns := func() int64 {
		var n int64
		if err := c.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'customer_groups' AND column_name LIKE 'encryption_%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	migrateDownTo(t, st, "00055_content_encryption_rights")
	before := insert()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if insert() == before || columns() != 2 {
		t.Fatal("00055 did not change accounts_store_insert or add the group columns")
	}
	u, err := st.CreateUser(ctx, "anna", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	a := &store.Account{Kind: store.KindImport, Name: "a", OwnerID: &u.ID}
	if err := st.CreateAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO content_crypt_runs (account_id, direction, finished_at, outcome) VALUES ($1, 'reseal', now(), 'done')`,
		`INSERT INTO content_crypt_runs (account_id, direction) VALUES ($1, 'reseal')`,
	} {
		if _, err := c.Exec(ctx, q, a.ID); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	storetest.DownAbove(t, st, 55)
	if m, err := st.MigrateDown(ctx); err == nil || !strings.Contains(err.Error(), "reseal of content encryption has not ended") {
		t.Fatalf("down with an open reseal: %s %v", m, err)
	}
	if columns() != 2 {
		t.Fatal("the refused down changed the schema")
	}
	if _, err := c.Exec(ctx, `UPDATE content_crypt_runs SET finished_at = now(), outcome = 'superseded' WHERE finished_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	migrateDownTo(t, st, "00055_content_encryption_rights")
	if got := insert(); got != before {
		t.Fatalf("accounts_store_insert after down:\n%s\nwant\n%s", got, before)
	}
	if columns() != 0 {
		t.Fatal("the group columns stayed")
	}
	if n := cryptCount(t, c, `SELECT count(*) FROM content_crypt_runs WHERE direction = 'reseal'`); n != 2 {
		t.Fatalf("reseal runs after down: %d", n)
	}
	if _, err := c.Exec(ctx, `INSERT INTO content_crypt_runs (account_id, direction, finished_at, outcome) VALUES ($1, 'reseal', now(), 'done')`, a.ID); err == nil {
		t.Fatal("a reseal run was written after down")
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}
