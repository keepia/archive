package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/imapsync"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/oauth"
	"github.com/pklnx/archivum/internal/oauth/oauthtest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestOAuthAccountsInTheWebServer: the web server lists an OAuth
// account's folders with an access token, refuses a change of its server
// or password (409) but saves other changes without touching the grant,
// reports a revoked grant's failing syncs in /healthz/sync, and on removal
// clears the token and revokes the grant at Google.
func TestOAuthAccountsInTheWebServer(t *testing.T) {
	st, dbURL := storetest.NewWithURL(t)
	ctx := context.Background()
	sealer, err := crypto.NewSealer(bytes.Repeat([]byte{7}, 32)) // the fixture's key
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := blobstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const mailbox = "kim@example.com"
	x := imaptest.StartXOAUTH2(t, mailbox)
	imaptest.CreateMailboxes(t, x.User(mailbox), "INBOX", "Projects")
	srv := oauthtest.New(t)
	srv.OnIssue(func(at string) { x.Grant(mailbox, at) })
	p := srv.Provider(oauth.GoogleProvider())
	p.IMAP = oauth.IMAPServer{Host: x.Host, Port: x.Port, TLSMode: imapsync.TLSModeNone}
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	syncer := &archive.Syncer{IMAP: archive.IMAPSettings{AllowedNetworks: imaptest.Loopback}, Store: st, Blobs: blobs, Sealer: sealer, Logger: log, Credentials: archive.NewCredentials(st, sealer, log, srv.Client(p))}
	f := newAuthFixtureOn(t, Options{Syncer: syncer, Runner: &archive.Runner{Syncer: syncer, Schedule: archive.Schedule{Sync: 6 * time.Hour, SyncMin: 5 * time.Minute}}},
		logs, st, dbURL)
	kim := f.addUser("kim", "correct horse battery", false)
	f.loginOK("kim", "correct horse battery")

	add := func(name, subject string) (*store.Account, string) {
		t.Helper()
		rt := srv.GrantRefreshToken(p.IMAPScope)
		a := &store.Account{
			Name: name, Host: p.IMAP.Host, Port: p.IMAP.Port, TLSMode: store.TLSModeNone, Username: mailbox, Enabled: true, OwnerID: &kim.ID,
			Auth: store.AuthOAuth2, OAuthProvider: oauth.Google, OAuthSubject: subject,
		}
		seal := func(id int64) ([]byte, error) {
			return archive.SealOAuthToken(sealer, id, archive.OAuthToken{Refresh: oauth.NewSecret(rt), Scope: p.IMAPScope})
		}
		if err := st.CreateAccountSealed(ctx, a, seal); err != nil {
			t.Fatal(err)
		}
		return a, rt
	}
	a, rt := add("mail", "sub-mail")

	// Folders, live, with a token at the provider's server.
	out := f.expect("GET", "/api/accounts/mail/server-folders", nil, 200)
	raw, _ := json.Marshal(out["folders"])
	if !strings.Contains(string(raw), `"Projects"`) || !strings.Contains(string(raw), `"INBOX"`) {
		t.Fatalf("folders: %s", raw)
	}
	if seen := x.Seen(); len(seen) != 1 || seen[0].Mechanism != "XOAUTH2" || !seen[0].OK {
		t.Fatalf("logins: %+v", seen)
	}

	// No new server or password; other changes keep the grant.
	for _, body := range []map[string]any{{"host": "evil.example"}, {"port": 143}, {"tls": "none"}, {"username": "other@example.com"}, {"password": "pw"}} {
		out := f.expect("PATCH", "/api/accounts/mail", body, 409)
		if msg, _ := out["error"].(string); !strings.Contains(msg, "signs in with Google") || !strings.Contains(msg, "Reconnect") {
			t.Fatalf("%v: %v", body, out)
		}
	}
	f.expect("PATCH", "/api/accounts/mail", map[string]any{"name": "renamed", "excludedFolders": []string{"Projects"}}, 204)
	got, err := st.GetAccount(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "renamed" || !bytes.Equal(got.OAuthTokenEnc, a.OAuthTokenEnc) || got.OAuthSubject != a.OAuthSubject || !got.IsOAuth() {
		t.Fatalf("after the change: %+v", got)
	}

	// A revoked grant: failing syncs, then /healthz/sync degraded.
	srv.RevokeGrant(rt)
	// The cached access token (from the folder list) works until it
	// expires; without it, each sync refreshes.
	syncer.Credentials.Forget(a.ID)
	for range 3 {
		if r := syncer.SyncAccount(ctx, got); !errors.Is(r.Err, oauth.ErrGrantRefused) {
			t.Fatalf("sync: %v", r.Err)
		}
	}
	status, body := f.syncHealth("")
	var health syncHealthJSON
	if err := json.Unmarshal([]byte(body), &health); err != nil || status != 503 || !slices.Equal(health.Failing, []int64{a.ID}) {
		t.Fatalf("/healthz/sync: %d %s", status, body)
	}

	// Removal: the token is cleared, and the grant kept while another
	// account signs in to the same Google account (pklnx/archivum#81).
	b, rtB := add("second", subjectMarker81)
	c, rtC := add("third", subjectMarker81)
	out = f.expect("DELETE", "/api/accounts/second", nil, 200)
	if out["result"] != string(store.AccountDeleted) {
		t.Fatalf("remove: %v", out)
	}
	if _, err := st.GetAccount(ctx, b.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("not deleted: %v", err)
	}
	if revoked := srv.Revoked(); len(revoked) != 0 || !srv.Valid(rtB) {
		t.Fatalf("revoked %d tokens while another account uses the grant", len(revoked))
	}
	// The last one revokes it at Google.
	f.expect("DELETE", "/api/accounts/third", nil, 200)
	if _, err := st.GetAccount(ctx, c.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("not deleted: %v", err)
	}
	if revoked := srv.Revoked(); len(revoked) != 1 || revoked[0] != rtC {
		t.Fatalf("revoked %d tokens", len(revoked))
	}
	for _, marker := range []string{oauthtest.AccessMarker, oauthtest.RefreshMarker, oauthtest.SecretMarker, subjectMarker81} {
		if strings.Contains(logs.String(), marker) {
			t.Fatalf("the log holds %q", marker)
		}
	}
	if got := grantInUseAudit(t, dbURL); !slices.Equal(got, []string{"second true", "third false"}) {
		t.Fatalf("account.remove entries: %q", got)
	}
}

// subjectMarker81 is the subject of accounts that sign in to one
// Google account; it must appear in no log line and no audit entry.
const subjectMarker81 = "SUBJECT-MARKER-81"

// grantInUseAudit returns the account.remove entries of the database at
// dbURL, oldest first, each as its target's name and its
// oauth_grant_in_use detail. It fails if any entry names
// subjectMarker81.
func grantInUseAudit(t *testing.T, dbURL string) []string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	rows, err := conn.Query(ctx, `SELECT coalesce(target_name, ''), coalesce((details->'oauth_grant_in_use')::text, ''), details::text
		FROM audit_log WHERE action = 'account.remove' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name, inUse, details string
		if err := rows.Scan(&name, &inUse, &details); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(details, subjectMarker81) {
			t.Fatalf("the audit entry of %s names the subject: %s", name, details)
		}
		out = append(out, name+" "+inUse)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestOAuthAccountsRemoveWithoutSyncer (pklnx/archivum#81): a web server
// without a sync cannot revoke the grant a removal cleared; it warns that
// it was not revoked only when no other account still uses it.
// requireManage refuses DELETE /api/accounts without a sync, so the test
// removes in the store and hands the grant to the server.
func TestOAuthAccountsRemoveWithoutSyncer(t *testing.T) {
	logs := &syncBuffer{}
	f := newAuthFixtureLog(t, Options{}, logs)
	ctx := context.Background()
	var accounts []*store.Account
	for _, name := range []string{"first", "second"} {
		a := &store.Account{
			Name: name, Host: "imap.example", Port: 993, TLSMode: store.TLSModeTLS, Username: "kim@example.com", Enabled: true,
			Auth: store.AuthOAuth2, OAuthProvider: oauth.Google, OAuthSubject: subjectMarker81,
		}
		if err := f.st.CreateAccountSealed(ctx, a, func(int64) ([]byte, error) { return []byte("sealed-" + name), nil }); err != nil {
			t.Fatal(err)
		}
		accounts = append(accounts, a)
	}
	const warning = "was not revoked: no sync configured"
	remove := func(a *store.Account) {
		t.Helper()
		_, grant, ok, err := f.st.RemoveAccountLockedGrant(ctx, a.Ref())
		if err != nil || !ok || grant == nil {
			t.Fatalf("remove %s: %+v %v %v", a.Name, grant, ok, err)
		}
		f.server.revokeRemoved(ctx, grant)
	}
	remove(accounts[0])
	if strings.Contains(logs.String(), warning) {
		t.Fatalf("warned while another account uses the grant: %s", logs.String())
	}
	remove(accounts[1])
	if !strings.Contains(logs.String(), warning) || strings.Contains(logs.String(), subjectMarker81) {
		t.Fatalf("last removal, log: %s", logs.String())
	}
}
