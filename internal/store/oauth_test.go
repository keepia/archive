package store_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// createOAuthAccount creates an OAuth account of provider whose sealed
// token is enc (the store does not open it).
func createOAuthAccount(t *testing.T, st *store.Store, name, provider string, enc []byte) *store.Account {
	t.Helper()
	a := &store.Account{
		Name: name, Host: "imap.example", Port: 993, TLSMode: store.TLSModeTLS, Username: name + "@example.com", Enabled: true,
		Auth: store.AuthOAuth2, OAuthProvider: provider, OAuthSubject: "subject-" + name,
	}
	if err := st.CreateAccountSealed(context.Background(), a, func(int64) ([]byte, error) { return enc, nil }); err != nil {
		t.Fatal(err)
	}
	return a
}

// oauthColumns reads the OAuth columns and the version of an account as
// stored.
type oauthColumns struct {
	auth, provider, subject string
	enc                     []byte
	refusedAt               *time.Time
	version                 int64
}

func readOAuthColumns(t *testing.T, conn *pgx.Conn, id int64) oauthColumns {
	t.Helper()
	var c oauthColumns
	var provider, subject *string
	if err := conn.QueryRow(context.Background(), `SELECT auth, oauth_provider, oauth_subject, oauth_token_enc, oauth_refused_at, version
		FROM accounts WHERE id = $1`, id).Scan(&c.auth, &provider, &subject, &c.enc, &c.refusedAt, &c.version); err != nil {
		t.Fatal(err)
	}
	if provider != nil {
		c.provider = *provider
	}
	if subject != nil {
		c.subject = *subject
	}
	return c
}

func (c oauthColumns) sameOAuth(o oauthColumns) bool {
	sameTime := c.refusedAt == nil && o.refusedAt == nil || c.refusedAt != nil && o.refusedAt != nil && c.refusedAt.Equal(*o.refusedAt)
	return c.auth == o.auth && c.provider == o.provider && c.subject == o.subject && bytes.Equal(c.enc, o.enc) && sameTime
}

// TestOAuthMigration: the migration adds the columns without rewriting
// the accounts table, its checks refuse inconsistent rows, oauth_flows
// checks its rows, and rolling back works without OAuth accounts and is
// refused while any exist, removed ones included.
func TestOAuthMigration(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	filenode := func() uint32 {
		t.Helper()
		var n uint32
		if err := conn.QueryRow(ctx, `SELECT pg_relation_filenode('accounts')::oid`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	hasColumn := func(name string) bool {
		t.Helper()
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_name = 'accounts' AND column_name = $1)`, name).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}

	// Down and up again, with an account in the table: the columns go and
	// come back, the table's file stays (no rewrite).
	pw := createAccount(t, st, "password")
	if err := migrateDownThrough(st, "00050_oauth_accounts.sql"); err != nil {
		t.Fatal(err)
	}
	if hasColumn("auth") || hasColumn("oauth_token_enc") {
		t.Fatal("columns kept after the down migration")
	}
	before := filenode()
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if after := filenode(); after != before {
		t.Fatalf("the accounts table was rewritten: filenode %d, then %d", before, after)
	}
	if c := readOAuthColumns(t, conn, pw.ID); c.auth != "password" || c.provider != "" || c.enc != nil {
		t.Fatalf("existing account after the migration: %+v", c)
	}

	user, err := st.CreateUser(ctx, "kim", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	oa := createOAuthAccount(t, st, "oauth", "google", []byte{9, 9, 9})
	// Each statement violates exactly the named check.
	for _, c := range []struct{ sql, constraint string }{
		{`UPDATE accounts SET auth = 'oauth2', password_enc = '', oauth_subject = 's' WHERE id = $1`, "accounts_oauth_provider_check"},
		{`UPDATE accounts SET oauth_provider = 'google' WHERE id = $1`, "accounts_oauth_provider_check"},
		{`UPDATE accounts SET auth = 'other' WHERE id = $1`, "accounts_auth_check"},
		{`UPDATE accounts SET oauth_subject = 's' WHERE id = $1`, "accounts_password_no_oauth_check"},
		{`UPDATE accounts SET oauth_token_enc = '\x01' WHERE id = $1`, "accounts_password_no_oauth_check"},
		{`UPDATE accounts SET oauth_refused_at = now() WHERE id = $1`, "accounts_password_no_oauth_check"},
	} {
		if _, err := conn.Exec(ctx, c.sql, pw.ID); err == nil || !strings.Contains(err.Error(), c.constraint) {
			t.Errorf("password account: %s: %v, want %s", c.sql, err, c.constraint)
		}
	}
	for _, c := range []struct{ sql, constraint string }{
		{`UPDATE accounts SET oauth_provider = 'yahoo' WHERE id = $1`, "accounts_oauth_provider_check"},
		{`UPDATE accounts SET oauth_provider = NULL WHERE id = $1`, "accounts_oauth_provider_check"},
		{`UPDATE accounts SET password_enc = '\x01' WHERE id = $1`, "accounts_oauth_password_check"},
		{`UPDATE accounts SET kind = 'smtp', port = 0 WHERE id = $1`, "accounts_oauth_imap_check"},
		{`UPDATE accounts SET oauth_subject = NULL WHERE id = $1`, "accounts_oauth_subject_check"},
		{`UPDATE accounts SET oauth_subject = '' WHERE id = $1`, "accounts_oauth_subject_check"},
	} {
		if _, err := conn.Exec(ctx, c.sql, oa.ID); err == nil || !strings.Contains(err.Error(), c.constraint) {
			t.Errorf("OAuth account: %s: %v, want %s", c.sql, err, c.constraint)
		}
	}
	// What the checks allow: a flagged OAuth account, and one whose token
	// removal cleared.
	if _, err := conn.Exec(ctx, `UPDATE accounts SET oauth_refused_at = now(), oauth_token_enc = NULL WHERE id = $1`, oa.ID); err != nil {
		t.Fatal(err)
	}

	// oauth_flows.
	id32 := bytes.Repeat([]byte{1}, 32)
	insert := `INSERT INTO oauth_flows (id, user_id, account_id, provider, verifier_enc, token_enc, subject, username, expires_at)
		VALUES ($1, $2, $3, $4, '\x01', $5, $6, $7, now() + $8::interval)`
	type flow struct {
		id                []byte
		account           *int64
		provider          string
		token             []byte
		subject, username *string
		expires           string
	}
	s, u := "sub", "u@example.com"
	ok := flow{id: id32, account: &oa.ID, provider: "microsoft", expires: "10 minutes"}
	for _, bad := range []flow{
		{id: id32[:31], provider: "google", expires: "5 minutes"},
		{id: id32, provider: "yahoo", expires: "5 minutes"},
		{id: id32, provider: "google", expires: "11 minutes"},
		{id: id32, provider: "google", expires: "0 minutes"},
		{id: id32, provider: "google", expires: "5 minutes", token: []byte{1}},
		{id: id32, provider: "google", expires: "5 minutes", token: []byte{1}, subject: &s},
		{id: id32, provider: "google", expires: "5 minutes", subject: &s, username: &u},
	} {
		if _, err := conn.Exec(ctx, insert, bad.id, user.ID, bad.account, bad.provider, bad.token, bad.subject, bad.username, bad.expires); err == nil {
			t.Errorf("oauth_flows accepted %+v", bad)
			_, _ = conn.Exec(ctx, `DELETE FROM oauth_flows`)
		}
	}
	for i, f := range []flow{ok, {id: bytes.Repeat([]byte{2}, 32), provider: "google", token: []byte{1}, subject: &s, username: &u, expires: "1 minute"}} {
		if _, err := conn.Exec(ctx, insert, f.id, user.ID, f.account, f.provider, f.token, f.subject, f.username, f.expires); err != nil {
			t.Fatalf("flow %d: %v", i, err)
		}
	}

	// Rolling back is refused while an OAuth account exists, also a
	// removed one; nothing is changed.
	if _, err := conn.Exec(ctx, `UPDATE accounts SET removed_at = now(), enabled = false WHERE id = $1`, oa.ID); err != nil {
		t.Fatal(err)
	}
	if err := migrateDownThrough(st, "00050_oauth_accounts.sql"); err == nil || !strings.Contains(err.Error(), "OAuth accounts exist") {
		t.Fatalf("migrate down with an OAuth account: %v", err)
	}
	if !hasColumn("oauth_token_enc") {
		t.Fatal("the refused down migration dropped the column")
	}
	var flows int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM oauth_flows`).Scan(&flows); err != nil || flows != 2 {
		t.Fatalf("flows after the refused down migration: %d %v", flows, err)
	}
}

// TestOAuthAccountStore: creating an OAuth account, the compare-and-swaps
// of the token and the refusal flag (none changes the version), removal
// and deletion clearing the token and returning the grant, and the
// refusal of server and password changes.
func TestOAuthAccountStore(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()

	// Creation checks.
	for _, bad := range []*store.Account{
		{Name: "a", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Auth: store.AuthOAuth2, OAuthProvider: "google"},
		{Name: "b", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Auth: store.AuthOAuth2, OAuthSubject: "s"},
		{Name: "c", Kind: store.KindSMTP, Auth: store.AuthOAuth2, OAuthProvider: "google", OAuthSubject: "s"},
		{Name: "d", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, OAuthProvider: "google"},
		{Name: "e", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Auth: "other"},
	} {
		if err := st.CreateAccountSealed(ctx, bad, func(int64) ([]byte, error) { return []byte{1}, nil }); err == nil {
			t.Errorf("created %+v", bad)
		}
	}
	noToken := &store.Account{Name: "f", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Auth: store.AuthOAuth2, OAuthProvider: "google", OAuthSubject: "s"}
	if err := st.CreateAccountSealed(ctx, noToken, func(int64) ([]byte, error) { return nil, nil }); err == nil {
		t.Error("created an OAuth account without a token")
	}

	t1, t2, t3 := []byte("sealed-1"), []byte("sealed-2"), []byte("sealed-3")
	a := createOAuthAccount(t, st, "mail", "microsoft", t1)
	got, err := st.GetAccount(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsOAuth() || got.OAuthProvider != "microsoft" || got.OAuthSubject != "subject-mail" || !bytes.Equal(got.OAuthTokenEnc, t1) ||
		len(got.PasswordEnc) != 0 || got.OAuthRefusedAt != nil {
		t.Fatalf("created: %+v", got)
	}
	version := got.Version
	state, err := st.OAuthToken(ctx, a.ID)
	if err != nil || state.Provider != "microsoft" || !bytes.Equal(state.TokenEnc, t1) || state.RefusedAt != nil {
		t.Fatalf("OAuthToken: %+v %v", state, err)
	}
	pw := createAccount(t, st, "password")
	if _, err := st.OAuthToken(ctx, pw.ID); !errors.Is(err, store.ErrNotOAuth) {
		t.Fatalf("OAuthToken of a password account: %v", err)
	}

	// The refusal flag: only on the token that was refused.
	if ok, err := st.SetOAuthRefused(ctx, a.ID, t2); err != nil || ok {
		t.Fatalf("flag with another token: %v %v", ok, err)
	}
	if c := readOAuthColumns(t, conn, a.ID); c.refusedAt != nil {
		t.Fatal("flagged by another token")
	}
	if ok, err := st.SetOAuthRefused(ctx, a.ID, t1); err != nil || !ok {
		t.Fatalf("flag: %v %v", ok, err)
	}
	first := readOAuthColumns(t, conn, a.ID)
	if first.refusedAt == nil || first.version != version {
		t.Fatalf("flag: %+v, version %d", first, version)
	}
	if ok, err := st.SetOAuthRefused(ctx, a.ID, t1); err != nil || !ok {
		t.Fatalf("flag again: %v %v", ok, err)
	}
	if c := readOAuthColumns(t, conn, a.ID); !c.refusedAt.Equal(*first.refusedAt) {
		t.Fatalf("the first refusal's time changed: %v, then %v", first.refusedAt, c.refusedAt)
	}
	if ok, err := st.ClearOAuthRefused(ctx, a.ID, t2); err != nil || ok {
		t.Fatalf("clear with another token: %v %v", ok, err)
	}
	if ok, err := st.ClearOAuthRefused(ctx, a.ID, t1); err != nil || !ok {
		t.Fatalf("clear: %v %v", ok, err)
	}
	if c := readOAuthColumns(t, conn, a.ID); c.refusedAt != nil || c.version != version {
		t.Fatalf("after clear: %+v", c)
	}

	// The rotation: a compare-and-swap that also ends a refusal.
	if _, err := st.SetOAuthRefused(ctx, a.ID, t1); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ReplaceOAuthToken(ctx, a.ID, t2, t3); err != nil || ok {
		t.Fatalf("swap from another token: %v %v", ok, err)
	}
	if ok, err := st.ReplaceOAuthToken(ctx, a.ID, t1, t2); err != nil || !ok {
		t.Fatalf("swap: %v %v", ok, err)
	}
	if c := readOAuthColumns(t, conn, a.ID); !bytes.Equal(c.enc, t2) || c.refusedAt != nil || c.version != version {
		t.Fatalf("after swap: %+v, version %d", c, version)
	}
	if ok, err := st.ReplaceOAuthToken(ctx, pw.ID, nil, t3); err == nil || ok {
		t.Fatalf("swap on a password account: %v %v", ok, err)
	}

	// Server and password changes are refused; every other change leaves
	// the OAuth columns as they are.
	a, _ = st.GetAccount(ctx, a.ID)
	for _, c := range []store.AccountChange{
		{Connection: &store.Connection{Host: "evil.example", Port: 143, TLSMode: store.TLSModeNone, Username: "x"}},
		{PasswordEnc: []byte{1}},
	} {
		if err := st.UpdateAccount(ctx, a.Ref(), c); !errors.Is(err, store.ErrOAuthAccount) {
			t.Fatalf("change %+v: %v", c, err)
		}
	}
	if _, err := st.SetOAuthRefused(ctx, a.ID, t2); err != nil {
		t.Fatal(err)
	}
	before := readOAuthColumns(t, conn, a.ID)
	name, disabled, hour := "renamed", false, time.Hour
	for _, c := range []store.AccountChange{
		{Name: &name},
		{Folders: &store.FolderFilters{Excluded: []string{"Junk"}}},
		{Enabled: &disabled},
		{SyncInterval: &store.OwnInterval{D: &hour}},
		{Name: &name, Folders: &store.FolderFilters{Included: []string{"INBOX"}}, Enabled: &disabled, SyncInterval: &store.OwnInterval{}},
	} {
		cur, _ := st.GetAccount(ctx, a.ID)
		if err := st.UpdateAccount(ctx, cur.Ref(), c); err != nil {
			t.Fatalf("change %+v: %v", c, err)
		}
		after := readOAuthColumns(t, conn, a.ID)
		if !after.sameOAuth(before) || after.version != cur.Version+1 {
			t.Fatalf("change %+v: OAuth columns %+v, were %+v", c, after, before)
		}
	}

	// Removal with archived mail clears the token and the flag, keeps the
	// rest, and returns the grant as stored.
	folder, err := st.GetOrCreateFolder(ctx, a.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	meta := store.MessageMeta{SHA256: strings.Repeat("d", 64), Size: 1, StoredPath: "p"}
	if _, err := st.SaveBatch(ctx, folder.ID, 1, []store.MessageMeta{meta}, []store.Location{{FolderID: folder.ID, UIDValidity: 1, UID: 1}}); err != nil {
		t.Fatal(err)
	}
	cur, _ := st.GetAccount(ctx, a.ID)
	res, grant, ok, err := st.RemoveAccountLockedGrant(ctx, cur.Ref())
	if err != nil || !ok || res != store.AccountRemoved {
		t.Fatalf("remove: %v %v %v", res, ok, err)
	}
	if grant == nil || grant.AccountID != a.ID || grant.Provider != "microsoft" || !bytes.Equal(grant.TokenEnc, t2) {
		t.Fatalf("grant: %+v", grant)
	}
	c := readOAuthColumns(t, conn, a.ID)
	if c.enc != nil || c.refusedAt != nil || c.auth != "oauth2" || c.provider != "microsoft" || c.subject != "subject-mail" {
		t.Fatalf("removed: %+v", c)
	}
	if state, err := st.OAuthToken(ctx, a.ID); err != nil || state.TokenEnc != nil {
		t.Fatalf("OAuthToken of a removed account: %+v %v", state, err)
	}
	if ok, err := st.ReplaceOAuthToken(ctx, a.ID, t2, t3); err != nil || ok {
		t.Fatalf("swap after removal: %v %v", ok, err)
	}

	// Deleting one without mail returns its grant too; a password account
	// has none.
	b := createOAuthAccount(t, st, "other", "google", t3)
	if res, grant, ok, err := st.RemoveAccountLockedGrant(ctx, b.Ref()); err != nil || !ok || res != store.AccountDeleted ||
		grant == nil || grant.Provider != "google" || !bytes.Equal(grant.TokenEnc, t3) {
		t.Fatalf("delete: %v %+v %v %v", res, grant, ok, err)
	}
	if _, grant, _, err := st.RemoveAccountLockedGrant(ctx, pw.Ref()); err != nil || grant != nil {
		t.Fatalf("password account: %+v %v", grant, err)
	}
}
