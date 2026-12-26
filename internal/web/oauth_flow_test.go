package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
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
	"github.com/pklnx/archivum/internal/testwait"
)

// oauthPublicURL is the public URL of the flow tests; requests that come
// from the page carry it as Origin and its host as Host.
const oauthPublicURL = "https://archive.example"

// The mailboxes of the fake IMAP server and the claims of their sign-ins:
// kim's at Google and at Microsoft, and lee's.
var (
	kimGoogle = map[string]any{"sub": "g-kim", "email": "kim@example.com", "email_verified": true}
	leeGoogle = map[string]any{"sub": "g-lee", "email": "lee@example.com", "email_verified": true}
	kimMS     = map[string]any{"tid": "t-1", "oid": "o-kim", "preferred_username": "kim@example.com"}
	leeMS     = map[string]any{"tid": "t-1", "oid": "o-lee", "preferred_username": "lee@example.com"}
)

// oauthFlowFixture is a web server with Google and Microsoft configured
// against fake providers, whose IMAP server is one fake XOAUTH2 server
// with the mailboxes of kim (an invoice) and lee (a meeting). An access
// token logs in to the mailbox named by the sign-in it belongs to. Every
// answer of call, the server and sync logs, the audit log and the sync
// runs are scanned for secrets by noLeaks.
type oauthFlowFixture struct {
	*authFixture
	ctx                   context.Context
	x                     *imaptest.XOAUTH2Server
	google, microsoft     *oauthtest.Server
	gp, mp                oauth.Provider
	syncer                *archive.Syncer
	runner                *archive.Runner
	logs                  *syncBuffer
	answers               *syncBuffer
	mu                    sync.Mutex
	states, authorizeURLs []string
}

func newOAuthFlowFixture(t *testing.T) *oauthFlowFixture {
	t.Helper()
	st, dbURL := storetest.NewWithURL(t)
	sealer, err := crypto.NewSealer(bytes.Repeat([]byte{7}, 32)) // the fixture's key
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := blobstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	x := imaptest.StartXOAUTH2(t, "kim@example.com", "lee@example.com")
	imaptest.CreateMailboxes(t, x.User("kim@example.com"), "INBOX", "Projects")
	imaptest.Append(t, x.User("kim@example.com"), "INBOX", []byte(msgInvoice))
	imaptest.CreateMailboxes(t, x.User("lee@example.com"), "INBOX")
	imaptest.Append(t, x.User("lee@example.com"), "INBOX", []byte(msgMeeting))
	grant := func(at string, claims map[string]any) {
		for _, k := range []string{"email", "preferred_username"} {
			if mailbox, ok := claims[k].(string); ok {
				x.Grant(strings.ToLower(mailbox), at) // the fake's user names are lower case
				return
			}
		}
	}
	server := oauth.IMAPServer{Host: x.Host, Port: x.Port, TLSMode: imapsync.TLSModeNone}
	g, m := oauthtest.New(t), oauthtest.New(t)
	g.OnIssueIdentity(grant)
	m.OnIssueIdentity(grant)
	g.Identity(kimGoogle)
	m.Identity(kimMS)
	gp := g.Provider(oauth.GoogleProvider())
	gp.IMAP = server
	msPreset, err := oauth.MicrosoftProvider("")
	if err != nil {
		t.Fatal(err)
	}
	mp := m.Provider(msPreset)
	mp.IMAP = server
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	syncer := &archive.Syncer{IMAP: archive.IMAPSettings{AllowedNetworks: imaptest.Loopback}, Store: st, Blobs: blobs, Sealer: sealer, Logger: log, Credentials: archive.NewCredentials(st, sealer, log, m.Client(mp), g.Client(gp))}
	runner := &archive.Runner{Syncer: syncer, Schedule: archive.Schedule{Sync: 6 * time.Hour, SyncMin: 5 * time.Minute}}
	af := newAuthFixtureOn(t, Options{PublicURL: oauthPublicURL, Syncer: syncer, Runner: runner}, logs, st, dbURL)
	return &oauthFlowFixture{
		authFixture: af, ctx: context.Background(), x: x, google: g, microsoft: m, gp: gp, mp: mp,
		syncer: syncer, runner: runner, logs: logs, answers: &syncBuffer{},
	}
}

// as is authFixture.as for the flow fixture: another browser.
func (f *oauthFlowFixture) as() *oauthFlowFixture {
	g := &oauthFlowFixture{
		authFixture: f.authFixture.as(), ctx: f.ctx, x: f.x, google: f.google, microsoft: f.microsoft, gp: f.gp, mp: f.mp,
		syncer: f.syncer, runner: f.runner, logs: f.logs, answers: f.answers,
	}
	return g
}

// call sends a request as the page at the public URL does (Origin and
// Host of oauthPublicURL) and records the answer.
func (f *oauthFlowFixture) call(method, path string, body any, want int) map[string]any {
	f.t.Helper()
	return f.callFrom(oauthPublicURL, method, path, body, want)
}

// callFrom is call with another Origin (and Host).
func (f *oauthFlowFixture) callFrom(origin, method, path string, body any, want int) map[string]any {
	f.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, f.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	u, _ := url.Parse(origin)
	req.Host = u.Host
	// The browser's cookies are those of the test server's address; the
	// jar would look them up under the Host set here.
	srv, _ := url.Parse(f.srv.URL)
	for _, c := range f.client.Jar.Cookies(srv) {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	_, _ = f.answers.Write(append(raw, '\n'))
	if resp.StatusCode != want {
		f.t.Fatalf("%s %s: status %d, want %d: %s", method, path, resp.StatusCode, want, raw)
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

// begin starts a sign-in with provider (and account, if not empty) and
// returns the authorize URL.
func (f *oauthFlowFixture) begin(provider, account string) string {
	f.t.Helper()
	body := map[string]any{"provider": provider}
	if account != "" {
		body["account"] = account
	}
	out := f.call("POST", oauthFlowsPath, body, http.StatusOK)
	u, _ := out["authorizeUrl"].(string)
	if u == "" {
		f.t.Fatalf("begin: %v", out)
	}
	f.mu.Lock()
	f.authorizeURLs = append(f.authorizeURLs, u)
	f.mu.Unlock()
	return u
}

// noRedirect is a browser at the provider that does not follow its
// redirect back to the (not existing) public URL.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// consent opens the authorize URL at the fake provider, where the user
// consents at once, and returns the code and state it sends back to
// /oauth/callback.
func (f *oauthFlowFixture) consent(authorizeURL string) (code, state string) {
	f.t.Helper()
	resp, err := noRedirect.Get(authorizeURL)
	if err != nil {
		f.t.Fatal(err)
	}
	_ = resp.Body.Close()
	back, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || resp.StatusCode != http.StatusFound || !strings.HasPrefix(back.String(), "https://archive.example/oauth/callback?") {
		f.t.Fatalf("authorize: %d %q %v", resp.StatusCode, resp.Header.Get("Location"), err)
	}
	code, state = back.Query().Get("code"), back.Query().Get("state")
	f.mu.Lock()
	f.states = append(f.states, state)
	f.mu.Unlock()
	return code, state
}

// signIn starts a sign-in and consents; it returns code and state.
func (f *oauthFlowFixture) signIn(provider, account string) (code, state string) {
	f.t.Helper()
	return f.consent(f.begin(provider, account))
}

// finish sends what the provider sent back.
func (f *oauthFlowFixture) finish(code, state string, want int) map[string]any {
	f.t.Helper()
	return f.call("POST", oauthFlowFinishPath, map[string]string{"state": state, "code": code}, want)
}

// addAccount adds an OAuth account of the current identity at provider.
func (f *oauthFlowFixture) addAccount(provider, name string) *store.Account {
	f.t.Helper()
	code, state := f.signIn(provider, "")
	f.finish(code, state, http.StatusOK)
	f.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": state, "name": name}, http.StatusCreated)
	return f.account(name)
}

// account reads the caller's... any owner's account by name from the
// store.
func (f *oauthFlowFixture) account(name string) *store.Account {
	f.t.Helper()
	list, err := f.st.ListAccountsByName(f.ctx, name)
	if err != nil || len(list) != 1 {
		f.t.Fatalf("account %q: %v (%d)", name, err, len(list))
	}
	return list[0]
}

// refreshToken opens the stored refresh token of a.
func (f *oauthFlowFixture) refreshToken(a *store.Account) string {
	f.t.Helper()
	tok, err := archive.OpenOAuthToken(f.sealer, a.ID, a.OAuthTokenEnc)
	if err != nil {
		f.t.Fatal(err)
	}
	return tok.Refresh.Reveal()
}

// countFlows counts the rows of oauth_flows.
func (f *oauthFlowFixture) countFlows() int {
	f.t.Helper()
	conn, err := pgx.Connect(f.ctx, f.dbURL)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = conn.Close(f.ctx) }()
	var n int
	if err := conn.QueryRow(f.ctx, "SELECT count(*) FROM oauth_flows").Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// expireFlows moves every flow 20 minutes into the past, as if the time
// had passed.
func (f *oauthFlowFixture) expireFlows() {
	f.t.Helper()
	f.exec("UPDATE oauth_flows SET created_at = created_at - interval '20 minutes', expires_at = expires_at - interval '20 minutes'")
}

// noLeaks scans every recorded answer, the logs, the audit log and the
// sync runs' errors for the fakes' secret marker, and everything but the
// answers of the starts for the states and authorize URLs.
func (f *oauthFlowFixture) noLeaks() {
	f.t.Helper()
	conn, err := pgx.Connect(f.ctx, f.dbURL)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = conn.Close(f.ctx) }()
	var audit, runs string
	if err := conn.QueryRow(f.ctx, "SELECT coalesce(string_agg(to_jsonb(a)::text, E'\\n'), '') FROM audit_log a").Scan(&audit); err != nil {
		f.t.Fatal(err)
	}
	if err := conn.QueryRow(f.ctx, "SELECT coalesce(string_agg(coalesce(error, ''), E'\\n'), '') FROM sync_runs").Scan(&runs); err != nil {
		f.t.Fatal(err)
	}
	answers := f.answers.String()
	for what, text := range map[string]string{"answers": answers, "logs": f.logs.String(), "audit log": audit, "sync runs": runs} {
		if strings.Contains(text, "SECRET-") {
			f.t.Errorf("the %s hold a secret marker:\n%s", what, text)
		}
		f.mu.Lock()
		secrets := append(append([]string(nil), f.states...), f.authorizeURLs...)
		f.mu.Unlock()
		for _, s := range secrets {
			if what == "answers" {
				// The starts answer the authorize URL, with the state in
				// it; nothing else does.
				text = strings.ReplaceAll(text, `"authorizeUrl":`+jsonString(s), "")
				for _, u := range f.authorizeURLs {
					text = strings.ReplaceAll(text, jsonString(u), "")
				}
			}
			if strings.Contains(text, s) || strings.Contains(text, url.QueryEscape(s)) {
				f.t.Errorf("the %s hold a state or authorize URL %q", what, s)
			}
		}
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestOAuthFlowAddAccount: a sign-in with Google adds an account: the
// finish answers the address, a free name and the folders to confirm,
// saving checks the login and the folders, stores the preset's server
// and the subject, records auth and provider, and uses up the flow.
func TestOAuthFlowAddAccount(t *testing.T) {
	f := newOAuthFlowFixture(t)
	kim := f.addUser("kim", "correct horse battery", false)
	f.loginOK("kim", "correct horse battery")

	list := f.call("GET", "/api/accounts", nil, http.StatusOK)
	providers, _ := json.Marshal(list["oauthProviders"])
	if string(providers) != `[{"id":"microsoft","name":"Microsoft"},{"id":"google","name":"Google"}]` || list["oauthRedirectUri"] != nil {
		t.Fatalf("providers %s, redirect URI %v", providers, list["oauthRedirectUri"])
	}

	f.x.Roles(map[string]imap.MailboxAttr{"INBOX": "", "Projects": "", "Trash": imap.MailboxAttrTrash})
	code, state := f.signIn(oauth.Google, "")
	out := f.finish(code, state, http.StatusOK)
	if out["result"] != "pending" || out["provider"] != "google" || out["username"] != "kim@example.com" || out["suggestedName"] != "kim@example.com" ||
		jsonString(strings.Join(toStrings(out["suggestedExclusions"]), ",")) != `"Trash"` || out["expiresAt"] == nil {
		t.Fatalf("finish: %v", out)
	}
	// Not saved yet; the token waits in the flow.
	if n := len(f.call("GET", "/api/accounts", nil, http.StatusOK)["accounts"].([]any)); n != 0 {
		t.Fatalf("%d accounts before saving", n)
	}
	// No server or password of the request.
	for _, extra := range []map[string]any{{"host": "evil.example"}, {"port": 143}, {"tls": "none"}, {"password": "pw"}, {"kind": "smtp"}} {
		body := map[string]any{"auth": "oauth2", "flow": state, "name": "mail"}
		for k, v := range extra {
			body[k] = v
		}
		f.call("POST", "/api/accounts", body, http.StatusBadRequest)
	}
	// The folders are confirmed as for a password account; the flow stays.
	conf := f.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": state, "name": "mail"}, http.StatusConflict)
	if strings.Join(toStrings(conf["suggestedExclusions"]), ",") != "Trash" {
		t.Fatalf("confirmation: %v", conf)
	}
	f.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": state, "name": "mail", "excludedFolders": []string{"Trash"}}, http.StatusCreated)
	f.x.Roles(nil)

	a := f.account("mail")
	if !a.IsOAuth() || a.OAuthProvider != oauth.Google || a.OAuthSubject != "g-kim" || a.Username != "kim@example.com" ||
		a.Host != f.gp.IMAP.Host || a.Port != f.gp.IMAP.Port || a.TLSMode != store.TLSMode(f.gp.IMAP.TLSMode) ||
		len(a.PasswordEnc) != 0 || *a.OwnerID != kim.ID || strings.Join(a.ExcludedFolders, ",") != "Trash" {
		t.Fatalf("account: %+v", a)
	}
	if rt := f.refreshToken(a); !f.google.Valid(rt) {
		t.Fatal("the stored refresh token is not the sign-in's")
	}
	if _, queued := f.runner.Pending()[a.ID]; !queued {
		t.Error("no sync queued")
	}
	var details map[string]any
	if err := json.Unmarshal(f.lastEntry("account.add").Details, &details); err != nil || details["auth"] != "oauth2" || details["provider"] != "google" {
		t.Fatalf("account.add: %v %v", details, err)
	}
	if n := f.countFlows(); n != 0 {
		t.Fatalf("%d flows left", n)
	}
	// The flow is used up: neither saving nor finishing works again.
	f.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": state, "name": "again"}, http.StatusNotFound)
	f.finish(code, state, http.StatusNotFound)

	got := f.call("GET", "/api/accounts", nil, http.StatusOK)["accounts"].([]any)[0].(map[string]any)
	if got["auth"] != "oauth2" || got["provider"] != "google" || got["reconnectNeeded"] != false || got["host"] != f.gp.IMAP.Host {
		t.Fatalf("listed: %v", got)
	}

	// Its server, user name and password come from the sign-in: a change
	// is refused and changes nothing; the rest can change.
	for _, change := range []map[string]any{{"host": "evil.example"}, {"port": 143}, {"tls": "none"}, {"username": "lee@example.com"}, {"password": "pw"}} {
		if out := f.call("PATCH", "/api/accounts/mail", change, http.StatusConflict); !strings.Contains(out["error"].(string), "signs in with Google") {
			t.Fatalf("PATCH %v: %v", change, out)
		}
	}
	f.call("PATCH", "/api/accounts/mail", map[string]any{"auth": "password"}, http.StatusBadRequest)
	if got := f.account("mail"); got.Version != a.Version || got.Host != a.Host || got.Username != a.Username || !bytes.Equal(got.OAuthTokenEnc, a.OAuthTokenEnc) {
		t.Fatalf("changed: %+v", got)
	}
	f.call("PATCH", "/api/accounts/mail", map[string]any{"syncInterval": "1h"}, http.StatusNoContent)

	// The account syncs kim's mail with the stored grant.
	if r := f.syncer.SyncAccount(f.ctx, a); r.Err != nil || r.New != 1 {
		t.Fatalf("sync: %+v", r)
	}

	// A Microsoft work account without an email claim: the user name is
	// preferred_username; the next name is suggested as the address is
	// taken... by a name typed by the user instead.
	code, state = f.signIn(oauth.Microsoft, "")
	out = f.finish(code, state, http.StatusOK)
	if out["username"] != "kim@example.com" || out["provider"] != "microsoft" {
		t.Fatalf("Microsoft finish: %v", out)
	}
	f.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": state, "name": "work"}, http.StatusCreated)
	if w := f.account("work"); w.OAuthSubject != "t-1/o-kim" || w.OAuthProvider != oauth.Microsoft {
		t.Fatalf("Microsoft account: %+v", w)
	}
	f.noLeaks()
}

// TestOAuthFlowRefusals: a foreign origin, a missing or unknown provider,
// too many flows, another user's or session's state, a reused state, an
// expired flow, a code of another flow (wrong verifier), a grant without
// mail access and an answer without a refresh token are each refused.
func TestOAuthFlowRefusals(t *testing.T) {
	f := newOAuthFlowFixture(t)
	kim := f.addUser("kim", "correct horse battery", false)
	f.addUser("lee", "correct horse battery", false)
	admin := f.addUser("ada", "correct horse battery", true)
	f.loginOK("kim", "correct horse battery")

	// The page opened at another address than the public URL.
	out := f.callFrom(f.srv.URL, "POST", oauthFlowsPath, map[string]any{"provider": "google"}, http.StatusConflict)
	if out["code"] != errOAuthOrigin || !strings.Contains(out["error"].(string), "https://archive.example") {
		t.Fatalf("foreign origin: %v", out)
	}
	f.call("POST", oauthFlowsPath, map[string]any{}, http.StatusBadRequest)
	f.call("POST", oauthFlowsPath, map[string]any{"provider": "yahoo"}, http.StatusBadRequest)
	f.call("POST", oauthFlowsPath, map[string]any{"provider": "google", "account": "nope"}, http.StatusNotFound)
	if n := f.countFlows(); n != 0 {
		t.Fatalf("%d flows after refusals", n)
	}

	// Five flows per user; expired ones are deleted at the next start.
	for range store.MaxOAuthFlowsPerUser {
		f.begin(oauth.Google, "")
	}
	if out := f.call("POST", oauthFlowsPath, map[string]any{"provider": "google"}, http.StatusTooManyRequests); out["code"] != errOAuthFlows {
		t.Fatalf("over the user limit: %v", out)
	}
	f.expireFlows()
	f.begin(oauth.Google, "")
	if n := f.countFlows(); n != 1 {
		t.Fatalf("%d flows after the expired ones, want 1", n)
	}
	// 1000 in total, of any user.
	f.exec(`INSERT INTO oauth_flows (id, user_id, provider, verifier_enc, created_at, expires_at)
		SELECT sha256(convert_to('flow-' || i, 'UTF8')), $1, 'google', '\x00'::bytea, now(), now() + interval '5 minutes'
		FROM generate_series(1, $2::int - 1) i`, admin.ID, store.MaxOAuthFlows)
	f.call("POST", oauthFlowsPath, map[string]any{"provider": "google"}, http.StatusTooManyRequests)
	f.expireFlows()

	// Another user's state is unknown; so is one of another session.
	code, state := f.signIn(oauth.Google, "")
	lee := f.as()
	lee.loginOK("lee", "correct horse battery")
	if out := lee.finish(code, state, http.StatusNotFound); out["code"] != errOAuthFlow {
		t.Fatalf("another user: %v", out)
	}
	kim2 := f.as()
	kim2.loginOK("kim", "correct horse battery")
	kim2.finish(code, state, http.StatusNotFound)
	// The flow was not touched by them: kim finishes it, once.
	f.finish(code, state, http.StatusOK)
	f.finish(code, state, http.StatusNotFound)
	// Saving in another session or as another user does not work either.
	kim2.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": state, "name": "mail"}, http.StatusNotFound)
	lee.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": state, "name": "mail"}, http.StatusNotFound)

	// An expired flow.
	code, state = f.signIn(oauth.Google, "")
	f.expireFlows()
	f.finish(code, state, http.StatusNotFound)

	// The code of another flow: its verifier does not match. The provider
	// echoes the request's secrets, which reach no answer or log.
	f.google.Echo(true)
	codeA, _ := f.signIn(oauth.Google, "")
	_, stateB := f.signIn(oauth.Google, "")
	if out := f.finish(codeA, stateB, http.StatusConflict); out["code"] != errOAuthRefused {
		t.Fatalf("wrong verifier: %v", out)
	}
	f.google.Echo(false)

	// Access to mail not granted: 409, and the flow stays usable; the
	// same sign-in page then grants it.
	f.google.GrantScope("openid email")
	authURL := f.begin(oauth.Google, "")
	code, state = f.consent(authURL)
	if out := f.finish(code, state, http.StatusConflict); out["code"] != errOAuthScope || out["error"] != "grant access to mail to continue" {
		t.Fatalf("no mail scope: %v", out)
	}
	f.google.ResetGrantScope()
	code, state2 := f.consent(authURL)
	if state2 != state {
		t.Fatal("another state")
	}
	f.finish(code, state, http.StatusOK)

	// No refresh token in the answer.
	f.google.NoRefreshToken(true)
	code, state = f.signIn(oauth.Google, "")
	f.finish(code, state, http.StatusBadGateway)
	f.google.NoRefreshToken(false)

	// Saving before the finish.
	_, state = f.signIn(oauth.Google, "")
	if out := f.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": state, "name": "early"}, http.StatusConflict); out["code"] != errOAuthFlow {
		t.Fatalf("save before finish: %v", out)
	}
	// A flow is no field of a password account, nor of a change.
	f.call("POST", "/api/accounts", map[string]any{"flow": state, "name": "x", "host": "h", "username": "u", "password": "p"}, http.StatusBadRequest)
	f.call("POST", "/api/accounts", map[string]any{"auth": "magic", "name": "x"}, http.StatusBadRequest)

	// An admin sees the redirect URI to register.
	ada := f.as()
	ada.login("ada", "correct horse battery")
	if out := ada.call("GET", "/api/accounts", nil, http.StatusOK); out["oauthRedirectUri"] != "https://archive.example/oauth/callback" {
		t.Fatalf("admin: %v", out["oauthRedirectUri"])
	}
	// Nothing was saved.
	if list, err := f.st.ListOwnedAccounts(f.ctx, kim.ID); err != nil || len(list) != 0 {
		t.Fatalf("accounts: %d %v", len(list), err)
	}
	f.noLeaks()
}

// TestHousekeepingDeletesExpiredOAuthFlows: one pass of the hourly
// housekeeping, with no sign-in started, deletes the expired sign-ins (one
// holding a sealed token, one only its verifier) and keeps the sign-ins in
// progress: one holding its token while a save holds its row, which the
// pass does not wait for, and one waiting for the provider's answer. Both
// complete afterwards (pklnx/archivum#63).
func TestHousekeepingDeletesExpiredOAuthFlows(t *testing.T) {
	f := newOAuthFlowFixture(t)
	f.addUser("kim", "correct horse battery", false)
	f.loginOK("kim", "correct horse battery")

	code, state := f.signIn(oauth.Google, "")
	if out := f.finish(code, state, http.StatusOK); out["result"] != "pending" {
		t.Fatalf("finish: %v", out)
	}
	f.begin(oauth.Google, "")
	savingCode, saving := f.signIn(oauth.Google, "")
	if out := f.finish(savingCode, saving, http.StatusOK); out["result"] != "pending" {
		t.Fatalf("finish: %v", out)
	}
	openCode, open := f.signIn(oauth.Google, "")
	f.exec(`UPDATE oauth_flows SET created_at = created_at - interval '20 minutes', expires_at = expires_at - interval '20 minutes'
		WHERE id NOT IN (sha256(convert_to($1, 'UTF8')), sha256(convert_to($2, 'UTF8')))`, saving, open)
	if got := f.flowRows(saving, open); got != "expired 2 (1 with a token), open 2 (1 with a token), of them given 2" {
		t.Fatalf("before housekeeping: %s", got)
	}

	// A save of one sign-in in progress holds its row meanwhile.
	conn, err := pgx.Connect(f.ctx, f.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(f.ctx) }()
	tx, err := conn.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var locked int
	if err := tx.QueryRow(f.ctx, "SELECT count(*) FROM (SELECT 1 FROM oauth_flows WHERE id = sha256(convert_to($1, 'UTF8')) FOR UPDATE) l", saving).Scan(&locked); err != nil || locked != 1 {
		t.Fatalf("lock the sign-in being saved: %d %v", locked, err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, testwait.Limit(t)) // a hang guard, not a delay
	f.server.housekeep(ctx)
	stopped := ctx.Err()
	cancel()
	if err := tx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if stopped != nil {
		t.Fatalf("housekeeping waited for the row of the sign-in being saved: %v", stopped)
	}
	if got := f.flowRows(saving, open); got != "expired 0 (0 with a token), open 2 (1 with a token), of them given 2" {
		t.Fatalf("after housekeeping: %s", got)
	}

	// The expired sign-in cannot be saved; the two in progress complete.
	f.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": state, "name": "old"}, http.StatusNotFound)
	f.call("POST", "/api/accounts", map[string]any{"auth": "oauth2", "flow": saving, "name": "mail"}, http.StatusCreated)
	if rt := f.refreshToken(f.account("mail")); !f.google.Valid(rt) {
		t.Fatal("the stored refresh token is not the sign-in's")
	}
	if out := f.finish(openCode, open, http.StatusOK); out["result"] != "pending" {
		t.Fatalf("finish after housekeeping: %v", out)
	}
	if got := f.flowRows(open); got != "expired 0 (0 with a token), open 1 (1 with a token), of them given 1" {
		t.Fatalf("at the end: %s", got)
	}
	f.noLeaks()
}

// flowRows counts the rows of oauth_flows: expired and open, each with
// how many hold a sealed token, and how many of the given states' flows
// are there.
func (f *oauthFlowFixture) flowRows(states ...string) string {
	f.t.Helper()
	var expired, expiredToken, open, openToken, given int
	f.queryRow(&expired, "SELECT count(*) FROM oauth_flows WHERE expires_at <= now()")
	f.queryRow(&expiredToken, "SELECT count(*) FROM oauth_flows WHERE expires_at <= now() AND token_enc IS NOT NULL")
	f.queryRow(&open, "SELECT count(*) FROM oauth_flows WHERE expires_at > now()")
	f.queryRow(&openToken, "SELECT count(*) FROM oauth_flows WHERE expires_at > now() AND token_enc IS NOT NULL")
	f.queryRow(&given, "SELECT count(*) FROM oauth_flows f, unnest($1::text[]) s WHERE f.id = sha256(convert_to(s, 'UTF8'))", states)
	return fmt.Sprintf("expired %d (%d with a token), open %d (%d with a token), of them given %d", expired, expiredToken, open, openToken, given)
}

// queryRow scans the one value of sql into dst.
func (f *oauthFlowFixture) queryRow(dst any, sql string, args ...any) {
	f.t.Helper()
	conn, err := pgx.Connect(f.ctx, f.dbURL)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = conn.Close(f.ctx) }()
	if err := conn.QueryRow(f.ctx, sql, args...).Scan(dst); err != nil {
		f.t.Fatal(err)
	}
}

// TestOAuthFlowNotConfigured: a provider without an app on this server is
// refused at the start.
func TestOAuthFlowNotConfigured(t *testing.T) {
	st, dbURL := storetest.NewWithURL(t)
	sealer, err := crypto.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	g := oauthtest.New(t)
	syncer := &archive.Syncer{Store: st, Sealer: sealer, Credentials: archive.NewCredentials(st, sealer, nil, g.Client(g.Provider(oauth.GoogleProvider())))}
	af := newAuthFixtureOn(t, Options{PublicURL: oauthPublicURL, Syncer: syncer, Runner: &archive.Runner{Syncer: syncer}}, io.Discard, st, dbURL)
	f := &oauthFlowFixture{authFixture: af, answers: &syncBuffer{}}
	f.addUser("kim", "correct horse battery", false)
	f.loginOK("kim", "correct horse battery")
	if out := f.call("POST", oauthFlowsPath, map[string]any{"provider": "microsoft"}, http.StatusConflict); !strings.Contains(out["error"].(string), "not configured") {
		t.Fatalf("not configured: %v", out)
	}
	out := f.call("GET", "/api/accounts", nil, http.StatusOK)
	if p, _ := json.Marshal(out["oauthProviders"]); string(p) != `[{"id":"google","name":"Google"}]` {
		t.Fatalf("providers: %s", p)
	}
}

// TestOAuthFlowReconnectAndSwitch: a reconnect replaces the grant of an
// OAuth account of the same mailbox, a switch turns a Gmail password
// account into a Google account; a sign-in of another mailbox answers 409
// and changes nothing, with shares in place, and the share recipient's
// reads stay on the original mailbox. Only the owner reconnects.
func TestOAuthFlowReconnectAndSwitch(t *testing.T) {
	f := newOAuthFlowFixture(t)
	kim := f.addUser("kim", "correct horse battery", false)
	leeUser := f.addUser("lee", "correct horse battery", false)
	f.loginOK("kim", "correct horse battery")
	lee := f.as()
	lee.loginOK("lee", "correct horse battery")

	a := f.addAccount(oauth.Google, "mail")
	ms := f.addAccount(oauth.Microsoft, "work")
	if r := f.syncer.SyncAccount(f.ctx, a); r.Err != nil || r.New != 1 {
		t.Fatalf("sync: %+v", r)
	}
	if _, err := f.st.ShareAccount(f.ctx, a.Ref(), leeUser.ID); err != nil {
		t.Fatal(err)
	}
	a = f.account("mail")
	// A switch candidate: kim's Gmail mailbox with a password, on the
	// provider's server, also shared with lee.
	pw := &store.Account{
		Name: "gmail", Host: f.gp.IMAP.Host, Port: f.gp.IMAP.Port, TLSMode: store.TLSModeNone, Username: "kim@example.com",
		Enabled: true, OwnerID: &kim.ID,
	}
	if err := f.st.CreateAccountSealed(f.ctx, pw, func(id int64) ([]byte, error) { return archive.SealPassword(f.sealer, id, "app-password") }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ShareAccount(f.ctx, pw.Ref(), leeUser.ID); err != nil {
		t.Fatal(err)
	}
	pw = f.account("gmail")
	other := &store.Account{Name: "other", Host: "imap.example.org", Port: 993, TLSMode: store.TLSModeTLS, Username: "kim@example.com", Enabled: true, OwnerID: &kim.ID}
	if err := f.st.CreateAccountSealed(f.ctx, other, func(id int64) ([]byte, error) { return archive.SealPassword(f.sealer, id, "pw") }); err != nil {
		t.Fatal(err)
	}

	// The grant is refused: "Sign-in needed".
	if ok, err := f.st.SetOAuthRefused(f.ctx, a.ID, a.OAuthTokenEnc); err != nil || !ok {
		t.Fatalf("flag: %v %v", ok, err)
	}
	if got := f.listed("mail"); got["reconnectNeeded"] != true {
		t.Fatalf("listed: %v", got)
	}

	// Only the owner: the share recipient does not find the account.
	lee.call("POST", oauthFlowsPath, map[string]any{"provider": "google", "account": "mail"}, http.StatusNotFound)
	lee.call("POST", oauthFlowsPath, map[string]any{"provider": "google", "account": "kim/mail"}, http.StatusNotFound)
	// Not with another provider, not for an account on another server.
	f.call("POST", oauthFlowsPath, map[string]any{"provider": "microsoft", "account": "mail"}, http.StatusConflict)
	f.call("POST", oauthFlowsPath, map[string]any{"provider": "microsoft", "account": "gmail"}, http.StatusConflict)
	f.call("POST", oauthFlowsPath, map[string]any{"provider": "google", "account": "other"}, http.StatusConflict)

	// Reconnect with lee's mailbox: 409, nothing changes.
	before := f.account("mail")
	f.google.Identity(leeGoogle)
	code, state := f.signIn(oauth.Google, "mail")
	if out := f.finish(code, state, http.StatusConflict); out["code"] != errOAuthOtherMailbox || !strings.Contains(out["error"].(string), "sign in as kim@example.com") {
		t.Fatalf("other mailbox: %v", out)
	}
	after := f.account("mail")
	if !bytes.Equal(after.OAuthTokenEnc, before.OAuthTokenEnc) || after.OAuthSubject != "g-kim" || after.Version != before.Version || after.OAuthRefusedAt == nil {
		t.Fatalf("changed: %+v", after)
	}
	// The same for Microsoft (tid/oid).
	f.microsoft.Identity(leeMS)
	code, state = f.signIn(oauth.Microsoft, "work")
	f.finish(code, state, http.StatusConflict)
	if got := f.account("work"); !bytes.Equal(got.OAuthTokenEnc, ms.OAuthTokenEnc) || got.Version != ms.Version {
		t.Fatalf("Microsoft account changed: %+v", got)
	}

	// Switch with lee's verified address, and with kim's unverified one:
	// 409, the password stays.
	code, state = f.signIn(oauth.Google, "gmail")
	f.finish(code, state, http.StatusConflict)
	f.google.Identity(map[string]any{"sub": "g-kim", "email": "kim@example.com", "email_verified": false})
	code, state = f.signIn(oauth.Google, "gmail")
	f.finish(code, state, http.StatusConflict)
	if got := f.account("gmail"); got.IsOAuth() || !bytes.Equal(got.PasswordEnc, pw.PasswordEnc) || got.Version != pw.Version {
		t.Fatalf("switched: %+v", got)
	}

	// Lee's reads of kim's accounts stay on kim's mailbox: kim's invoice,
	// never lee's meeting.
	if r := f.syncer.SyncAccount(f.ctx, f.account("work")); r.Err != nil {
		t.Fatalf("sync: %v", r.Err)
	}
	f.expectSharedMail(lee)

	// Reconnect with kim's mailbox: the grant is replaced, the refusal
	// ends, the version changes, a sync is queued.
	f.google.Identity(kimGoogle)
	oldRT := f.refreshToken(before)
	f.emptyQueue()
	code, state = f.signIn(oauth.Google, "mail")
	if out := f.finish(code, state, http.StatusOK); out["result"] != "reconnected" || out["account"] != "mail" {
		t.Fatalf("reconnect: %v", out)
	}
	got := f.account("mail")
	if bytes.Equal(got.OAuthTokenEnc, before.OAuthTokenEnc) || f.refreshToken(got) == oldRT || got.OAuthRefusedAt != nil ||
		got.Version != before.Version+1 || got.OAuthSubject != "g-kim" || !f.google.Valid(f.refreshToken(got)) {
		t.Fatalf("after the reconnect: %+v", got)
	}
	if _, queued := f.runner.Pending()[got.ID]; !queued {
		t.Error("no sync queued")
	}
	var details map[string]any
	if err := json.Unmarshal(f.lastEntry("account.change").Details, &details); err != nil || details["provider"] != "google" {
		t.Fatalf("account.change: %v %v", details, err)
	}
	if fields, _ := json.Marshal(details["fields"]); string(fields) != `["oauth"]` {
		t.Fatalf("fields %s", fields)
	}
	if f.listed("mail")["reconnectNeeded"] != false {
		t.Fatal("still needs a reconnect")
	}
	f.finish(code, state, http.StatusNotFound) // used up

	// Switch with kim's verified address (case differs): the account
	// signs in with Google from now on, without a password.
	f.google.Identity(map[string]any{"sub": "g-kim", "email": "Kim@Example.com", "email_verified": true})
	code, state = f.signIn(oauth.Google, "gmail")
	f.google.Identity(kimGoogle)
	if out := f.finish(code, state, http.StatusOK); out["result"] != "switched" {
		t.Fatalf("switch: %v", out)
	}
	sw := f.account("gmail")
	if !sw.IsOAuth() || sw.OAuthProvider != oauth.Google || sw.OAuthSubject != "g-kim" || len(sw.PasswordEnc) != 0 || sw.Version != pw.Version+1 ||
		sw.Host != f.gp.IMAP.Host || sw.Port != f.gp.IMAP.Port || sw.Username != "kim@example.com" || !f.google.Valid(f.refreshToken(sw)) {
		t.Fatalf("switched: %+v", sw)
	}
	if err := json.Unmarshal(f.lastEntry("account.change").Details, &details); err != nil || details["auth"] == nil {
		t.Fatalf("switch entry: %v %v", details, err)
	}
	// It syncs with the grant, and lee still reads kim's mail only.
	for _, name := range []string{"mail", "gmail"} {
		if r := f.syncer.SyncAccount(f.ctx, f.account(name)); r.Err != nil {
			t.Fatalf("sync %s: %v", name, r.Err)
		}
	}
	f.expectSharedMail(lee)
	// A switched account is reconnected, not switched again.
	f.call("POST", oauthFlowsPath, map[string]any{"provider": "google", "account": "gmail"}, http.StatusOK)

	// A grant that fails: the syncs' errors hold no secret either.
	f.google.RevokeGrant(f.refreshToken(got))
	f.syncer.Credentials.Forget(got.ID)
	if r := f.syncer.SyncAccount(f.ctx, f.account("mail")); r.Err == nil {
		t.Fatal("sync with a revoked grant")
	}
	f.noLeaks()
}

// TestOAuthAccountsListShowsSignIn: GET /api/accounts tells a share
// recipient how a shared account signs in and whether its owner has to
// sign in again (the "Sign-in needed" tag), and tells the owner which
// password accounts can switch to Google sign-in. The recipient can start
// neither a reconnect nor a switch.
func TestOAuthAccountsListShowsSignIn(t *testing.T) {
	f := newOAuthFlowFixture(t)
	kim := f.addUser("kim", "correct horse battery", false)
	leeUser := f.addUser("lee", "correct horse battery", false)
	f.loginOK("kim", "correct horse battery")
	lee := f.as()
	lee.loginOK("lee", "correct horse battery")

	a := f.addAccount(oauth.Google, "mail")
	if r := f.syncer.SyncAccount(f.ctx, a); r.Err != nil || r.New != 1 {
		t.Fatalf("sync: %+v", r)
	}
	pw := &store.Account{
		Name: "gmail", Host: strings.ToUpper(f.gp.IMAP.Host) + ".", Port: f.gp.IMAP.Port, TLSMode: store.TLSModeNone, Username: "kim@example.com",
		Enabled: true, OwnerID: &kim.ID,
	}
	other := &store.Account{Name: "other", Host: "imap.example.org", Port: 993, TLSMode: store.TLSModeTLS, Username: "kim@example.com", Enabled: true, OwnerID: &kim.ID}
	for _, acc := range []*store.Account{pw, other} {
		if err := f.st.CreateAccountSealed(f.ctx, acc, func(id int64) ([]byte, error) { return archive.SealPassword(f.sealer, id, "app-password") }); err != nil {
			t.Fatal(err)
		}
	}
	for _, acc := range []*store.Account{a, pw} {
		if _, err := f.st.ShareAccount(f.ctx, acc.Ref(), leeUser.ID); err != nil {
			t.Fatal(err)
		}
	}
	shared := func(name string) map[string]any {
		t.Helper()
		for _, e := range lee.call("GET", "/api/accounts", nil, http.StatusOK)["shared"].([]any) {
			if m := e.(map[string]any); m["name"] == name {
				return m
			}
		}
		t.Fatalf("lee has no shared %q", name)
		return nil
	}
	expect := func(got map[string]any, auth string, provider any, reconnect bool) {
		t.Helper()
		if got["auth"] != auth || got["provider"] != provider || got["reconnectNeeded"] != reconnect {
			t.Fatalf("%v: want auth %s, provider %v, reconnectNeeded %v", got, auth, provider, reconnect)
		}
	}

	// The owner: only the Gmail password account can switch.
	for name, want := range map[string]any{"gmail": "google", "other": nil, "mail": nil} {
		if got := f.listed(name)["switchTo"]; got != want {
			t.Errorf("%s: switchTo %v, want %v", name, got, want)
		}
	}
	expect(shared("mail"), "oauth2", "google", false)
	expect(shared("gmail"), "password", nil, false)

	// The grant is refused: lee sees it too.
	if ok, err := f.st.SetOAuthRefused(f.ctx, a.ID, f.account("mail").OAuthTokenEnc); err != nil || !ok {
		t.Fatalf("flag: %v %v", ok, err)
	}
	expect(shared("mail"), "oauth2", "google", true)
	// Neither a reconnect nor a switch for lee, by name or owner/name.
	for _, name := range []string{"mail", "kim/mail", "gmail", "kim/gmail"} {
		lee.call("POST", oauthFlowsPath, map[string]any{"provider": "google", "account": name}, http.StatusNotFound)
	}
	// A removed account (it keeps its mail) needs no sign-in.
	f.call("DELETE", "/api/accounts/mail", nil, http.StatusOK)
	expect(shared("mail"), "oauth2", "google", false)
	f.noLeaks()
}

// emptyQueue empties the runner's queue (it never runs here), so what a
// request enqueues shows.
func (f *oauthFlowFixture) emptyQueue() {
	*f.runner = archive.Runner{Syncer: f.syncer, Schedule: f.runner.Schedule}
	if n := len(f.runner.Pending()); n != 0 {
		f.t.Fatalf("%d queued", n)
	}
}

// listed returns the caller's account name from GET /api/accounts.
func (f *oauthFlowFixture) listed(name string) map[string]any {
	f.t.Helper()
	for _, a := range f.call("GET", "/api/accounts", nil, http.StatusOK)["accounts"].([]any) {
		if m := a.(map[string]any); m["name"] == name {
			return m
		}
	}
	f.t.Fatalf("no account %q", name)
	return nil
}

// expectSharedMail checks that lee reads kim's invoice in kim's shared
// accounts and never lee's own meeting.
func (f *oauthFlowFixture) expectSharedMail(lee *oauthFlowFixture) {
	f.t.Helper()
	for _, key := range []string{"kim/mail", "kim/work", "kim/gmail"} {
		resp, out := lee.do("GET", "/api/messages?account="+url.QueryEscape(key), nil)
		raw, _ := json.Marshal(out)
		if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "Team sync") {
			f.t.Fatalf("lee reads %s: %d %s", key, resp.StatusCode, raw)
		}
		if key == "kim/mail" && !strings.Contains(string(raw), "Rechnung") {
			f.t.Fatalf("lee does not read kim's invoice in %s: %s", key, raw)
		}
	}
}

// TestOAuthCallbackServedLikeRoot: the provider's redirect to
// /oauth/callback, a cross-site navigation with the code and state in the
// query, gets the page code exactly as "/" does: same status, headers
// (policies included) and body, and nothing of the query in the log. The
// page posts to the finish endpoint itself; a navigation or embedding
// cannot reach it, and /oauth/callback takes no other method.
func TestOAuthCallbackServedLikeRoot(t *testing.T) {
	var logs bytes.Buffer
	h := (&Server{allowedHosts: []string{"mail.example"}, log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}).Handler()
	site := "cross-site"
	serve := func(method, path, mode, dest string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://mail.example"+path, nil)
		req.Header.Set("Sec-Fetch-Site", site)
		req.Header.Set("Sec-Fetch-Mode", mode)
		req.Header.Set("Sec-Fetch-Dest", dest)
		if method != "GET" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	root := serve("GET", "/", "navigate", "document")
	back := serve("GET", oauth.CallbackPath+"?code=SECRET-code-1&state=SECRET-state-1&scope=openid", "navigate", "document")
	if back.Code != root.Code || back.Body.String() != root.Body.String() {
		t.Fatalf("callback: %d %q, root: %d %q", back.Code, back.Body, root.Code, root.Body)
	}
	if got, want := back.Header(), root.Header(); !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("callback headers %v, root %v", got, want)
	}
	checkUIPolicies(t, oauth.CallbackPath, back)
	// The provider's error answer is served the same way; the page shows it.
	if rec := serve("GET", oauth.CallbackPath+"?error=access_denied&state=SECRET-state-2", "navigate", "document"); rec.Body.String() != root.Body.String() {
		t.Fatalf("error answer: %d", rec.Code)
	}
	// Another method: refused cross-site by the same-origin check in
	// protect (the Fetch Metadata guard covers only /api), and same-origin
	// by the route table.
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		for s, want := range map[string]int{"cross-site": http.StatusForbidden, "same-origin": http.StatusMethodNotAllowed} {
			site = s
			if rec := serve(method, oauth.CallbackPath+"?code=SECRET-code-3&state=SECRET-state-3", "same-origin", "empty"); rec.Code != want {
				t.Errorf("%s %s from %s: %d, want %d", method, oauth.CallbackPath, s, rec.Code, want)
			}
		}
	}
	site = "cross-site"
	for _, c := range []struct{ mode, dest string }{{"navigate", "document"}, {"no-cors", "image"}, {"navigate", "iframe"}} {
		if rec := serve("POST", oauthFlowFinishPath, c.mode, c.dest); rec.Code != http.StatusForbidden {
			t.Errorf("finish as %s/%s: %d", c.mode, c.dest, rec.Code)
		}
	}
	if strings.Contains(logs.String(), "SECRET-") {
		t.Fatalf("the log holds the query: %s", logs.String())
	}
}
