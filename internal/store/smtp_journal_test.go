package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/auth"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// journalAddress creates a journal address for a with grace at now and
// returns its local part, the credential and what it superseded. The local
// part is generated: no address is written into the tests.
func journalAddress(t *testing.T, st *store.Store, a *store.Account, grace time.Duration, now time.Time) (string, *store.SMTPCredential, []store.SupersededSMTPCredential) {
	t.Helper()
	local, hash, hint, err := auth.NewJournalAddressSecret()
	if err != nil {
		t.Fatal(err)
	}
	c, sup, err := st.CreateSMTPCredential(context.Background(), a.Ref(), store.NewSMTPCredential{
		Kind: store.SMTPKindJournal, Hash: hash, Hint: hint, Grace: grace, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind != store.SMTPKindJournal || c.Hint != hint || c.AccountID != a.ID {
		t.Fatalf("created %+v", c)
	}
	return local, c, sup
}

// listed returns the IDs and kinds of an account's listed credentials at
// now.
func listed(t *testing.T, st *store.Store, accountID int64, now time.Time) map[int64]store.SMTPCredentialKind {
	t.Helper()
	list, err := st.SMTPCredentials(context.Background(), accountID, now)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]store.SMTPCredentialKind{}
	for _, c := range list {
		out[c.ID] = c.Kind
	}
	return out
}

// allListed returns the IDs of every listed credential at now.
func allListed(t *testing.T, st *store.Store, now time.Time) map[int64]bool {
	t.Helper()
	list, err := st.AllSMTPCredentials(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]bool{}
	for _, c := range list {
		out[c.ID] = true
	}
	return out
}

// A login secret and a journal address are separate kinds: neither is
// found as the other, each kind has its own current credential and its own
// "at most two usable", and the audit entries name the kind.
func TestSMTPJournalAddressKinds(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	u, err := st.CreateUser(ctx, "alice", "h", true)
	if err != nil {
		t.Fatal(err)
	}
	a := createSMTPAccount(t, st, &u.ID, "journal", "journal@example.com")
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour

	secretHash, login, _ := smtpSecret(t, st, a, week, now)
	e := store.TargetedEntry(store.ActorCLI, "smtp_credential.create")
	e.SetTarget(store.TargetAccount, itoa64(a.ID), a.Name)
	local, jhash, hint, _ := auth.NewJournalAddressSecret()
	j1, sup, err := st.CreateSMTPCredential(store.WithAudit(ctx, e), a.Ref(), store.NewSMTPCredential{
		Kind: store.SMTPKindJournal, Hash: jhash, Hint: hint, Grace: week, Now: now,
	})
	// The journal address does not supersede the login secret.
	if err != nil || len(sup) != 0 {
		t.Fatalf("journal address: %+v %v %v", j1, sup, err)
	}
	if got := listed(t, st, a.ID, now); len(got) != 2 || got[login.ID] != store.SMTPKindLogin || got[j1.ID] != store.SMTPKindJournal {
		t.Fatalf("listed: %v", got)
	}
	if got := credentialStates(t, st, a.ID, now); got[login.ID] != store.SMTPCredentialActive || got[j1.ID] != store.SMTPCredentialActive {
		t.Fatalf("states: %v", got)
	}

	// Neither stands in for the other.
	if _, err := st.SMTPLogin(ctx, jhash, now); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("login with a journal address: %v", err)
	}
	if err := st.SMTPCredentialUsable(ctx, j1.ID, now); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a journal address as a logged-in secret: %v", err)
	}
	if _, err := st.SMTPJournalAddress(ctx, secretHash, now); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a login secret as a journal address: %v", err)
	}
	if _, err := st.SMTPJournalAddress(ctx, hash32(9), now); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown journal address: %v", err)
	}
	if _, err := st.SMTPLogin(ctx, secretHash, now); err != nil {
		t.Errorf("the login secret: %v", err)
	}

	// The journal address receives for its account, also with its local
	// part in upper case; the owner's group comes with it.
	got, err := st.SMTPJournalAddress(ctx, auth.HashJournalLocalPart(strings.ToUpper(local)), now)
	if err != nil || got.CredentialID != j1.ID || got.AccountID != a.ID || got.Hint != hint || !got.Enabled || got.GroupID == nil {
		t.Fatalf("journal address: %+v %v", got, err)
	}
	var group int64
	if err := st.QueryRowForTest(ctx, "SELECT group_id FROM users WHERE id = $1", u.ID).Scan(&group); err != nil || *got.GroupID != group {
		t.Fatalf("group %v, want %d: %v", got.GroupID, group, err)
	}

	// Two rotations of the journal address: at most two usable journal
	// addresses, and the login secret is untouched.
	now = now.Add(time.Hour)
	_, j2, sup := journalAddress(t, st, a, week, now)
	if len(sup) != 1 || sup[0].ID != j1.ID || sup[0].ExpiresAt == nil {
		t.Fatalf("second journal address superseded %+v", sup)
	}
	now = now.Add(time.Hour)
	_, j3, sup := journalAddress(t, st, a, week, now)
	if len(sup) != 2 {
		t.Fatalf("third journal address superseded %+v", sup)
	}
	if n, j, err := st.UsableSMTPCredentials(ctx, a.ID, now); err != nil || n != 1 || j != 2 {
		t.Fatalf("usable: %d logins, %d journal: %v", n, j, err)
	}
	if got := credentialStates(t, st, a.ID, now); got[login.ID] != store.SMTPCredentialActive || got[j1.ID] != store.SMTPCredentialRevoked ||
		got[j2.ID] != store.SMTPCredentialExpiring || got[j3.ID] != store.SMTPCredentialActive {
		t.Fatalf("states: %v", got)
	}
	if by, err := st.UsableSMTPCredentialsByOwner(ctx, u.ID, now); err != nil || len(by) != 1 || by[0].N != 1 || by[0].Journal != 2 {
		t.Fatalf("by owner: %+v %v", by, err)
	}
	// A login rotation leaves the journal addresses alone.
	_, _, sup = smtpSecret(t, st, a, 0, now)
	if len(sup) != 1 || sup[0].ID != login.ID {
		t.Fatalf("login rotation superseded %+v", sup)
	}
	if n, j, _ := st.UsableSMTPCredentials(ctx, a.ID, now); n != 1 || j != 2 {
		t.Fatalf("usable after the login rotation: %d, %d", n, j)
	}

	// Revoking names the kind; an unknown kind is refused.
	e = store.TargetedEntry(store.ActorCLI, "smtp_credential.revoke")
	r, err := st.RevokeSMTPCredential(store.WithAudit(ctx, e), &a.ID, j3.ID, nil, now)
	if err != nil || r.Kind != store.SMTPKindJournal || r.Hint != j3.Hint {
		t.Fatalf("revoke: %+v %v", r, err)
	}
	if _, _, err := st.CreateSMTPCredential(ctx, a.Ref(), store.NewSMTPCredential{Kind: "other", Hash: hash32(4), Hint: "abcd", Now: now}); !errors.Is(err, store.ErrSMTPCredentialKind) {
		t.Errorf("unknown kind: %v", err)
	}
	var creates, revokes []map[string]any
	for _, row := range auditRows(t, connect(t, url)) {
		switch row.Action {
		case "smtp_credential.create":
			creates = append(creates, row.Details)
		case "smtp_credential.revoke":
			revokes = append(revokes, row.Details)
		}
	}
	if len(creates) != 1 || creates[0]["kind"] != "journal" || creates[0]["credential_id"] != float64(j1.ID) {
		t.Errorf("create entries %v", creates)
	}
	if len(revokes) != 1 || revokes[0]["kind"] != "journal" || revokes[0]["credential_id"] != float64(j3.ID) || revokes[0]["hint"] != j3.Hint {
		t.Errorf("revoke entries %v", revokes)
	}
	// A login secret's entry names its kind too.
	e = store.TargetedEntry(store.ActorCLI, "smtp_credential.create")
	_, shash, shint, _ := auth.NewSMTPSecret()
	if _, _, err := st.CreateSMTPCredential(store.WithAudit(ctx, e), a.Ref(), store.NewSMTPCredential{Hash: shash, Hint: shint, Now: now}); err != nil {
		t.Fatal(err)
	}
	rows := auditRows(t, connect(t, url))
	if last := rows[len(rows)-1]; last.Action != "smtp_credential.create" || last.Details["kind"] != "login" {
		t.Errorf("login create entry %+v", last)
	}
}

// A journal address's states: it stops receiving when revoked, when its
// grace ends, when its account is removed or is of another kind; a
// disabled account's address is found, with Enabled false. Its use is
// recorded at most once a minute.
func TestSMTPJournalAddressStates(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	a := createSMTPAccount(t, st, nil, "journal", "journal@example.com")
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	// With mail, removing the account keeps it as removed.
	if _, err := st.ReceiveMessage(ctx, a.ID, receivedMeta(1), envelope("journal@example.com"), present); err != nil {
		t.Fatal(err)
	}

	l1, j1, _ := journalAddress(t, st, a, 0, now)
	h1 := auth.HashJournalLocalPart(l1)
	got, err := st.SMTPJournalAddress(ctx, h1, now)
	if err != nil || got.GroupID != nil || got.ExpiresAt != nil || got.RevokedAt != nil {
		t.Fatalf("without owner: %+v %v", got, err)
	}
	used := func(id int64) *time.Time {
		t.Helper()
		var at *time.Time
		if err := st.QueryRowForTest(ctx, "SELECT last_used_at FROM smtp_credentials WHERE id = $1", id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	if at := used(j1.ID); at == nil || !at.Equal(now) {
		t.Fatalf("first use %v", at)
	}
	if _, err := st.SMTPJournalAddress(ctx, h1, now.Add(59*time.Second)); err != nil || !used(j1.ID).Equal(now) {
		t.Errorf("within a minute: %v %v", used(j1.ID), err)
	}
	if _, err := st.SMTPJournalAddress(ctx, h1, now.Add(61*time.Second)); err != nil || !used(j1.ID).Equal(now.Add(61*time.Second)) {
		t.Errorf("after a minute: %v %v", used(j1.ID), err)
	}

	// Rotation with a grace: both receive until its end, then only the new
	// one. A refused address records no use.
	now = now.Add(time.Hour)
	l2, j2, _ := journalAddress(t, st, a, week, now)
	h2 := auth.HashJournalLocalPart(l2)
	for _, h := range [][]byte{h1, h2} {
		if _, err := st.SMTPJournalAddress(ctx, h, now); err != nil {
			t.Fatalf("during the grace period: %v", err)
		}
	}
	end := now.Add(week)
	if j, err := st.SMTPJournalAddress(ctx, h1, end); !errors.Is(err, store.ErrSMTPCredentialExpired) || j == nil || j.CredentialID != j1.ID {
		t.Errorf("expired: %+v %v", j, err)
	}
	if at := used(j1.ID); !at.Equal(now) {
		t.Errorf("the expired address recorded a use: %v", at)
	}
	// A rotation with a grace of 0 revokes the current one at once.
	l3, j3, sup := journalAddress(t, st, a, 0, end)
	if len(sup) != 1 || sup[0].ID != j2.ID || sup[0].RevokedAt == nil {
		t.Fatalf("grace 0: %+v", sup)
	}
	if _, err := st.SMTPJournalAddress(ctx, h2, end); !errors.Is(err, store.ErrSMTPCredentialRevoked) {
		t.Errorf("revoked by the rotation: %v", err)
	}
	h3 := auth.HashJournalLocalPart(l3)
	if _, err := st.RevokeSMTPCredential(ctx, &a.ID, j3.ID, nil, end); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SMTPJournalAddress(ctx, h3, end); !errors.Is(err, store.ErrSMTPCredentialRevoked) {
		t.Errorf("revoked: %v", err)
	}

	// A disabled account's address is found; the caller defers its mail.
	l4, _, _ := journalAddress(t, st, a, 0, end)
	h4 := auth.HashJournalLocalPart(l4)
	a, _ = st.GetAccount(ctx, a.ID)
	off := false
	if err := st.UpdateAccount(ctx, a.Ref(), store.AccountChange{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	if j, err := st.SMTPJournalAddress(ctx, h4, end); err != nil || j.Enabled {
		t.Errorf("disabled: %+v %v", j, err)
	}
	a, _ = st.GetAccount(ctx, a.ID)
	if res, err := st.DeleteOrRemoveAccount(ctx, a.Ref()); err != nil || res != store.AccountRemoved {
		t.Fatalf("remove: %v %v", res, err)
	}
	if j, err := st.SMTPJournalAddress(ctx, h4, end); !errors.Is(err, store.ErrAccountRemoved) || j.AccountID != a.ID {
		t.Errorf("removed: %+v %v", j, err)
	}

	// A journal address on an account of another kind (only possible past
	// the store) receives nothing.
	imap := createAccount(t, st, "imap")
	if _, err := connect(t, url).Exec(ctx, "INSERT INTO smtp_credentials (account_id, kind, secret_hash, hint) VALUES ($1, 'journal', $2, 'abcd')", imap.ID, hash32(7)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SMTPJournalAddress(ctx, hash32(7), end); !errors.Is(err, store.ErrNotSMTP) {
		t.Errorf("imap: %v", err)
	}
}

// Revoked and expired journal addresses are kept until their account is
// purged: housekeeping deletes only login secrets. They are never usable
// again, and the lists leave out every credential that ended more than 30
// days ago.
func TestSMTPJournalAddressRetention(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	a := createSMTPAccount(t, st, nil, "journal", "journal@example.com")
	b := createSMTPAccount(t, st, nil, "other", "other@example.com")
	start := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	// Of each kind: one revoked at start (by a rotation with grace 0), one
	// expired at start+day (a grace of one day), and the current one.
	_, loginRevoked, _ := smtpSecret(t, st, a, 0, start)
	_, loginExpired, _ := smtpSecret(t, st, a, 0, start)
	_, loginCurrent, _ := smtpSecret(t, st, a, day, start)
	revokedLocal, journalRevoked, _ := journalAddress(t, st, a, 0, start)
	expiredLocal, journalExpired, _ := journalAddress(t, st, a, 0, start)
	_, journalCurrent, _ := journalAddress(t, st, a, day, start)
	states := credentialStates(t, st, a.ID, start.Add(day))
	for id, want := range map[int64]string{
		loginRevoked.ID: store.SMTPCredentialRevoked, loginExpired.ID: store.SMTPCredentialExpired, loginCurrent.ID: store.SMTPCredentialActive,
		journalRevoked.ID: store.SMTPCredentialRevoked, journalExpired.ID: store.SMTPCredentialExpired, journalCurrent.ID: store.SMTPCredentialActive,
	} {
		if states[id] != want {
			t.Fatalf("credential %d: %s, want %s (%v)", id, states[id], want, states)
		}
	}

	// 29 days after the later end, every ended one is still listed.
	at29 := start.Add(day + 29*day)
	if got := listed(t, st, a.ID, at29); len(got) != 6 {
		t.Fatalf("listed 29 days after: %v", got)
	}
	if got := allListed(t, st, at29); len(got) != 6 {
		t.Fatalf("all listed 29 days after: %v", got)
	}
	// 31 days after both ends: housekeeping deletes the ended login
	// secrets and keeps the journal addresses.
	at31 := start.Add(day + 31*day)
	if n, err := st.DeleteOldSMTPCredentials(ctx, at31); err != nil || n != 2 {
		t.Fatalf("deleted %d: %v", n, err)
	}
	var kept []int64
	rows, err := connect(t, url).Query(ctx, "SELECT id FROM smtp_credentials WHERE account_id = $1 ORDER BY id", a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if kept, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
		t.Fatal(err)
	}
	want := []int64{loginCurrent.ID, journalRevoked.ID, journalExpired.ID, journalCurrent.ID}
	if len(kept) != len(want) {
		t.Fatalf("kept %v, want %v", kept, want)
	}
	for i := range want {
		if kept[i] != want[i] {
			t.Fatalf("kept %v, want %v", kept, want)
		}
	}
	// The lists no longer show the ended journal addresses.
	if got := listed(t, st, a.ID, at31); len(got) != 2 || got[loginCurrent.ID] != store.SMTPKindLogin || got[journalCurrent.ID] != store.SMTPKindJournal {
		t.Fatalf("listed 31 days after: %v", got)
	}
	if got := allListed(t, st, at31); len(got) != 2 || !got[loginCurrent.ID] || !got[journalCurrent.ID] {
		t.Fatalf("all listed 31 days after: %v", got)
	}
	// A journal address that ended 29 days before is still listed: one
	// revoked at at31 - 29 days.
	_, recent, _ := journalAddress(t, st, b, 0, start)
	if _, err := st.RevokeSMTPCredential(ctx, nil, recent.ID, nil, at31.Add(-29*day)); err != nil {
		t.Fatal(err)
	}
	if got := listed(t, st, b.ID, at31); len(got) != 1 || got[recent.ID] != store.SMTPKindJournal {
		t.Fatalf("listed 29 days after its end: %v", got)
	}
	if got := allListed(t, st, at31); !got[recent.ID] {
		t.Fatalf("all listed 29 days after its end: %v", got)
	}
	// The kept ones never receive again.
	if _, err := st.SMTPJournalAddress(ctx, auth.HashJournalLocalPart(revokedLocal), at31); !errors.Is(err, store.ErrSMTPCredentialRevoked) {
		t.Errorf("kept revoked: %v", err)
	}
	if _, err := st.SMTPJournalAddress(ctx, auth.HashJournalLocalPart(expiredLocal), at31); !errors.Is(err, store.ErrSMTPCredentialExpired) {
		t.Errorf("kept expired: %v", err)
	}
	// A second run deletes nothing more.
	if n, err := st.DeleteOldSMTPCredentials(ctx, at31.Add(365*day)); err != nil || n != 0 {
		t.Fatalf("second run deleted %d: %v", n, err)
	}

	// Purging the account deletes its journal addresses with it.
	a, _ = st.GetAccount(ctx, a.ID)
	if res, err := st.DeleteOrRemoveAccount(ctx, a.Ref()); err != nil || res != store.AccountDeleted {
		t.Fatalf("delete: %v %v", res, err)
	}
	var n int
	if err := st.QueryRowForTest(ctx, "SELECT count(*) FROM smtp_credentials WHERE account_id = $1", a.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("after the purge: %d %v", n, err)
	}
}

// 00052 adds the kind without rewriting the table, keeps one current
// credential per account and kind, goes down with login secrets and
// refuses while journal addresses exist, also revoked ones.
func TestSMTPJournalAddressesMigration(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	conn := connect(t, url)
	a := createSMTPAccount(t, st, nil, "journal", "journal@example.com")
	now := time.Now()
	_, login, _ := smtpSecret(t, st, a, 0, now)
	hasKind := func() bool {
		t.Helper()
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_name = 'smtp_credentials' AND column_name = 'kind')`).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	down := func() error {
		t.Helper()
		storetest.DownAbove(t, st, 52)
		m, err := st.MigrateDown(ctx)
		if err == nil && !strings.Contains(m, "00052_smtp_journal_addresses") {
			t.Fatalf("down: %q", m)
		}
		return err
	}
	filenode := func() uint32 {
		t.Helper()
		var n uint32
		if err := conn.QueryRow(ctx, `SELECT pg_relation_filenode('smtp_credentials')::oid`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Down with a login secret: the column goes, the secret stays, and the
	// index is per account again.
	if err := down(); err != nil {
		t.Fatal(err)
	}
	if hasKind() {
		t.Fatal("kind kept after the down migration")
	}
	if _, err := conn.Exec(ctx, "INSERT INTO smtp_credentials (account_id, secret_hash, hint) VALUES ($1, $2, 'abcd')", a.ID, hash32(5)); err == nil ||
		!strings.Contains(err.Error(), "smtp_credentials_current_idx") {
		t.Fatalf("second current secret after down: %v", err)
	}
	before := filenode()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if after := filenode(); after != before {
		t.Fatalf("smtp_credentials was rewritten: filenode %d, then %d", before, after)
	}
	var kind string
	if err := conn.QueryRow(ctx, "SELECT kind FROM smtp_credentials WHERE id = $1", login.ID).Scan(&kind); err != nil || kind != "login" {
		t.Fatalf("existing secret after up: %q %v", kind, err)
	}

	// One current credential per account and kind; no other kind.
	if _, err := conn.Exec(ctx, "INSERT INTO smtp_credentials (account_id, kind, secret_hash, hint) VALUES ($1, 'journal', $2, 'abcd')", a.ID, hash32(5)); err != nil {
		t.Fatalf("current journal address beside the current secret: %v", err)
	}
	for _, c := range []struct{ kind, constraint string }{
		{"journal", "smtp_credentials_current_idx"},
		{"login", "smtp_credentials_current_idx"},
		{"other", "smtp_credentials_kind_check"},
	} {
		if _, err := conn.Exec(ctx, "INSERT INTO smtp_credentials (account_id, kind, secret_hash, hint) VALUES ($1, $2, $3, 'abcd')", a.ID, c.kind, hash32(6)); err == nil ||
			!strings.Contains(err.Error(), c.constraint) {
			t.Errorf("kind %s: %v, want %s", c.kind, err, c.constraint)
		}
	}

	// Down is refused while a journal address exists, also a revoked one;
	// nothing changes.
	if _, err := conn.Exec(ctx, "UPDATE smtp_credentials SET revoked_at = now() WHERE kind = 'journal'"); err != nil {
		t.Fatal(err)
	}
	if err := down(); err == nil || !strings.Contains(err.Error(), "journal addresses exist") {
		t.Fatalf("down with a journal address: %v", err)
	}
	if !hasKind() {
		t.Fatal("the refused down migration dropped the column")
	}
	var n int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM smtp_credentials WHERE kind = 'journal'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("journal addresses after the refused down: %d %v", n, err)
	}
}

// SMTPJournalAddressAccount finds a journal address in any state, also of
// a removed account, and records no use; a login secret's hash and an
// unknown hash are not found (keepia/archive#64).
func TestSMTPJournalAddressAccount(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	a := createSMTPAccount(t, st, nil, "journal", "journal@example.com")
	if _, err := st.ReceiveMessage(ctx, a.ID, receivedMeta(1), envelope("journal@example.com"), present); err != nil {
		t.Fatal(err) // with mail, removing the account keeps it as removed
	}
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	l1, j1, _ := journalAddress(t, st, a, 0, now)
	l2, j2, _ := journalAddress(t, st, a, week, now) // l1 expires after a week
	l3, j3, _ := journalAddress(t, st, a, 0, now)    // revokes l2
	l4, j4, _ := journalAddress(t, st, a, week, now) // l3 expires after a week
	if _, err := st.RevokeSMTPCredential(ctx, &a.ID, j4.ID, nil, now); err != nil {
		t.Fatal(err)
	}
	later := now.Add(60 * 24 * time.Hour)
	if n, err := st.DeleteOldSMTPCredentials(ctx, later); err != nil || n != 0 {
		t.Fatalf("housekeeping deleted %d journal addresses, %v", n, err)
	}
	a, _ = st.GetAccount(ctx, a.ID)
	if res, err := st.DeleteOrRemoveAccount(ctx, a.Ref()); err != nil || res != store.AccountRemoved {
		t.Fatalf("remove: %v %v", res, err)
	}
	for local, c := range map[string]*store.SMTPCredential{l1: j1, l2: j2, l3: j3, l4: j4} {
		j, err := st.SMTPJournalAddressAccount(ctx, auth.HashJournalLocalPart(strings.ToUpper(local)))
		if err != nil || j.AccountID != a.ID || j.CredentialID != c.ID || j.Hint != c.Hint {
			t.Errorf("credential %d: %+v %v", c.ID, j, err)
		}
	}
	var used int
	if err := st.QueryRowForTest(ctx, "SELECT count(*) FROM smtp_credentials WHERE last_used_at IS NOT NULL").Scan(&used); err != nil || used != 0 {
		t.Errorf("%d credentials recorded a use, %v", used, err)
	}

	secret, hash, hint, err := auth.NewSMTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	b := createSMTPAccount(t, st, nil, "login", "login@example.com")
	if _, _, err := st.CreateSMTPCredential(ctx, b.Ref(), store.NewSMTPCredential{Hash: hash, Hint: hint, Now: now}); err != nil {
		t.Fatal(err)
	}
	for name, h := range map[string][]byte{"login secret": auth.HashSMTPSecret(secret), "unknown": hash32(9)} {
		if j, err := st.SMTPJournalAddressAccount(ctx, h); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: %+v %v", name, j, err)
		}
	}
}
