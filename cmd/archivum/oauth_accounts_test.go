package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/imapsync"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/oauth"
	"github.com/pklnx/archivum/internal/oauth/oauthtest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestOAuthAccountCommands: ./archivum account folders and ./archivum sync work for an
// OAuth account (an access token at the provider's server), set-password
// is refused, and ./archivum account remove clears the token and revokes the
// grant at Google, but keeps it, with a note, while another account signs
// in to the same Google account (pklnx/archivum#81).
func TestOAuthAccountCommands(t *testing.T) {
	const mailbox = "kim@example.com"
	x := imaptest.StartXOAUTH2(t, mailbox)
	imaptest.CreateMailboxes(t, x.User(mailbox), "INBOX")
	imaptest.Append(t, x.User(mailbox), "INBOX", []byte("Message-ID: <a@example.com>\r\nSubject: one\r\n\r\nbody\r\n"))
	srv := oauthtest.New(t)
	srv.OnIssue(func(at string) { x.Grant(mailbox, at) })
	p := srv.Provider(oauth.GoogleProvider())
	p.IMAP = oauth.IMAPServer{Host: x.Host, Port: x.Port, TLSMode: imapsync.TLSModeNone}
	// The commands get the fake provider instead of the configured apps.
	old := oauthClientsOf
	oauthClientsOf = func(*config.Config) []*oauth.Client { return []*oauth.Client{srv.Client(p)} }
	t.Cleanup(func() { oauthClientsOf = old })

	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvIMAPAllowedNetworks, "127.0.0.0/8")
	t.Setenv(config.EnvDataDir, t.TempDir())
	t.Setenv(config.EnvLogLevel, "error")
	keyStr, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, keyStr)
	key, _ := crypto.ParseKey(keyStr)
	sealer, _ := crypto.NewSealer(key)
	ctx := context.Background()
	rt := srv.GrantRefreshToken(p.IMAPScope)
	acc := &store.Account{
		Name: "work", Host: "account-row.invalid", Port: 1, TLSMode: store.TLSModeNone, Username: mailbox, Enabled: true,
		Auth: store.AuthOAuth2, OAuthProvider: oauth.Google, OAuthSubject: "sub",
	}
	seal := func(id int64) ([]byte, error) {
		return archive.SealOAuthToken(sealer, id, archive.OAuthToken{Refresh: oauth.NewSecret(rt), Scope: p.IMAPScope})
	}
	if err := st.CreateAccountSealed(ctx, acc, seal); err != nil {
		t.Fatal(err)
	}

	if err := runCmd(t, newAccountCmd(), "", "folders", "work"); err != nil {
		t.Fatalf("account folders: %v", err)
	}
	if err := runCmd(t, newSyncCmd(), ""); err != nil {
		t.Fatalf("sync: %v", err)
	}
	seen := x.Seen()
	if len(seen) != 2 || !seen[0].OK || !seen[1].OK || seen[1].Mechanism != "XOAUTH2" {
		t.Fatalf("logins: %d", len(seen))
	}
	stats, _, err := st.Stats(ctx, nil)
	if err != nil || len(stats) != 1 || stats[0].Messages != 1 {
		t.Fatalf("archived: %+v %v", stats, err)
	}
	if err := runCmd(t, newAccountCmd(), "new\n", "set-password", "work", "--password-stdin"); !errors.Is(err, store.ErrOAuthAccount) {
		t.Fatalf("set-password: %v", err)
	}

	// A second account on the same Google account keeps the grant.
	rt2 := srv.GrantRefreshToken(p.IMAPScope)
	acc2 := &store.Account{
		Name: "work2", Host: "account-row.invalid", Port: 1, TLSMode: store.TLSModeNone, Username: mailbox, Enabled: true,
		Auth: store.AuthOAuth2, OAuthProvider: oauth.Google, OAuthSubject: "sub",
	}
	seal2 := func(id int64) ([]byte, error) {
		return archive.SealOAuthToken(sealer, id, archive.OAuthToken{Refresh: oauth.NewSecret(rt2), Scope: p.IMAPScope})
	}
	if err := st.CreateAccountSealed(ctx, acc2, seal2); err != nil {
		t.Fatal(err)
	}

	var err2 error
	stderr := captureStderr(t, func() { err2 = runCmd(t, newAccountCmd(), "", "remove", "work") })
	if err2 != nil {
		t.Fatal(err2)
	}
	got, err := st.GetAccount(ctx, acc.ID)
	if err != nil || got.RemovedAt == nil || got.OAuthTokenEnc != nil {
		t.Fatalf("removed: %+v %v", got, err)
	}
	if revoked := srv.Revoked(); len(revoked) != 0 || !srv.Valid(rt2) {
		t.Fatalf("revoked %d tokens while another account uses the grant", len(revoked))
	}
	if !strings.Contains(stderr, "note: the sign-in with Google stays: another account of this archive signs in to the same Google account") {
		t.Fatalf("stderr: %q", stderr)
	}
	// The last one revokes it.
	if err := runCmd(t, newAccountCmd(), "", "remove", "work2"); err != nil {
		t.Fatal(err)
	}
	if revoked := srv.Revoked(); len(revoked) != 1 || revoked[0] != rt2 || srv.Valid(rt2) {
		t.Fatalf("revoked %d tokens", len(revoked))
	}
}

// TestOAuthAccountRemoveMicrosoft (pklnx/archivum#81): Microsoft has no
// revoke endpoint, so ./archivum account remove tells the user to remove the
// app's access, but not while another account of the archive signs in to
// the same Microsoft account: that would end its grant too. It says that
// the sign-in stays instead.
func TestOAuthAccountRemoveMicrosoft(t *testing.T) {
	srv := oauthtest.New(t)
	ms, err := oauth.MicrosoftProvider("")
	if err != nil {
		t.Fatal(err)
	}
	p := srv.Provider(ms)
	p.RevokeURL = ""
	old := oauthClientsOf
	oauthClientsOf = func(*config.Config) []*oauth.Client { return []*oauth.Client{srv.Client(p)} }
	t.Cleanup(func() { oauthClientsOf = old })

	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvDataDir, t.TempDir())
	t.Setenv(config.EnvLogLevel, "error")
	keyStr, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, keyStr)
	// A made-up Microsoft app, so the hint knows the provider; no request
	// leaves the test.
	t.Setenv(config.EnvOAuthMicrosoftClientID, "test-client-id")
	t.Setenv(config.EnvOAuthMicrosoftClientSecret, "test-client-secret")
	t.Setenv(config.EnvPublicURL, "http://localhost")
	key, _ := crypto.ParseKey(keyStr)
	sealer, _ := crypto.NewSealer(key)
	ctx := context.Background()
	for _, name := range []string{"one", "two"} {
		rt := srv.GrantRefreshToken(p.IMAPScope)
		acc := &store.Account{
			Name: name, Host: "account-row.invalid", Port: 1, TLSMode: store.TLSModeNone, Username: "kim@example.com", Enabled: true,
			Auth: store.AuthOAuth2, OAuthProvider: oauth.Microsoft, OAuthSubject: "sub",
		}
		seal := func(id int64) ([]byte, error) {
			return archive.SealOAuthToken(sealer, id, archive.OAuthToken{Refresh: oauth.NewSecret(rt), Scope: p.IMAPScope})
		}
		if err := st.CreateAccountSealed(ctx, acc, seal); err != nil {
			t.Fatal(err)
		}
	}
	const stays, hint = "note: the sign-in with Microsoft stays", "has no way to revoke"
	remove := func(name string) string {
		t.Helper()
		var err error
		out := captureStderr(t, func() { err = runCmd(t, newAccountCmd(), "", "remove", name) })
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := remove("one"); !strings.Contains(out, stays) || strings.Contains(out, hint) {
		t.Fatalf("first removal, stderr: %q", out)
	}
	if out := remove("two"); !strings.Contains(out, hint) || strings.Contains(out, stays) {
		t.Fatalf("last removal, stderr: %q", out)
	}
	if len(srv.Revoked()) != 0 {
		t.Fatal("revoked at Microsoft")
	}
}
