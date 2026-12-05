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

	"github.com/keepia/archive/internal/archive"
	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/crypto"
	"github.com/keepia/archive/internal/imapsync"
	"github.com/keepia/archive/internal/imaptest"
	"github.com/keepia/archive/internal/oauth"
	"github.com/keepia/archive/internal/oauth/oauthtest"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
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
	syncer := &archive.Syncer{Store: st, Blobs: blobs, Sealer: sealer, Logger: log, Credentials: archive.NewCredentials(st, sealer, log, srv.Client(p))}
	f := newAuthFixtureOn(t, Options{Syncer: syncer, Runner: &archive.Runner{Syncer: syncer, Schedule: archive.Schedule{Sync: 6 * time.Hour, SyncMin: 5 * time.Minute}}},
		logs, st, dbURL)
	kim := f.addUser("kim", "correct horse battery", false)
	f.loginOK("kim", "correct horse battery")

	add := func(name string) (*store.Account, string) {
		t.Helper()
		rt := srv.GrantRefreshToken(p.IMAPScope)
		a := &store.Account{
			Name: name, Host: p.IMAP.Host, Port: p.IMAP.Port, TLSMode: store.TLSModeNone, Username: mailbox, Enabled: true, OwnerID: &kim.ID,
			Auth: store.AuthOAuth2, OAuthProvider: oauth.Google, OAuthSubject: "sub-" + name,
		}
		seal := func(id int64) ([]byte, error) {
			return archive.SealOAuthToken(sealer, id, archive.OAuthToken{Refresh: oauth.NewSecret(rt), Scope: p.IMAPScope})
		}
		if err := st.CreateAccountSealed(ctx, a, seal); err != nil {
			t.Fatal(err)
		}
		return a, rt
	}
	a, rt := add("mail")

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

	// Removal: the token is cleared and revoked at Google.
	b, rtB := add("second")
	out = f.expect("DELETE", "/api/accounts/second", nil, 200)
	if out["result"] != string(store.AccountDeleted) {
		t.Fatalf("remove: %v", out)
	}
	if _, err := st.GetAccount(ctx, b.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("not deleted: %v", err)
	}
	if revoked := srv.Revoked(); len(revoked) != 1 || revoked[0] != rtB {
		t.Fatalf("revoked %d tokens", len(revoked))
	}
	for _, marker := range []string{oauthtest.AccessMarker, oauthtest.RefreshMarker, oauthtest.SecretMarker} {
		if strings.Contains(logs.String(), marker) {
			t.Fatalf("the log holds %q", marker)
		}
	}
}
