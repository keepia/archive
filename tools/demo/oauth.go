package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/keepia/archive/internal/archive"
	"github.com/keepia/archive/internal/auth"
	"github.com/keepia/archive/internal/crypto"
	"github.com/keepia/archive/internal/imapsync"
	"github.com/keepia/archive/internal/imaptest"
	"github.com/keepia/archive/internal/oauth"
	"github.com/keepia/archive/internal/oauth/oauthtest"
	"github.com/keepia/archive/internal/store"
)

// Sign-in with Microsoft and Google in the demo (keepia/archive#3, part 5):
// a fake provider for each (internal/oauth/oauthtest) behind one HTTP
// listener, with a page where the browser picks the mailbox to sign in
// as, and a fake IMAP server that logs in only with their access tokens
// (internal/imaptest, XOAUTH2). The demo builds its own oauth.Provider
// values pointing at them, as #3 decided; the server (cmd/keepia-archive)
// imports neither fake and has no setting that points a provider
// elsewhere (TestNoFakesInTheServer there).
//
// The fake provider runs on 127.0.0.1, the web UI on localhost: two sites,
// so the provider's redirect back to /oauth/callback is a cross-site
// navigation that carries no SameSite=Strict session cookie, as with a
// real provider.

// The user of the OAuth demo, and their mailboxes (web/e2e/demo.ts has the
// same values). morgan owns outlook, a Microsoft account whose grant the
// provider refuses ("Sign-in needed"), shared with jo, and gmail, a Gmail
// account with an app password that can switch to Google sign-in. casey's
// mailbox is not an account yet; the end-to-end tests add it.
const (
	oauthUserName     = "morgan"
	oauthUserPassword = "morgan-password" //nolint:gosec // public demo login
	outlookMailbox    = "morgan@outlook.example"
	gmailMailbox      = "morgan@gmail.example"
	caseyMailbox      = "casey@contoso.example"
	// oauthIMAPHost is the fake IMAP server's host name in the providers'
	// presets: not 127.0.0.1, the demo IMAP server's host, so only gmail
	// is a password account on Google's server.
	oauthIMAPHost = "localhost"
	// demoTenant is the Microsoft tenant of the fake sign-ins.
	demoTenant = "demo-tenant"
)

// oauthMailboxes are the fake IMAP server's mailboxes, in the order the
// sign-in page lists them.
var oauthMailboxes = []string{outlookMailbox, gmailMailbox, caseyMailbox}

// claimsFor are the claims of mailbox's id_token at provider id: Google's
// sub and verified email; Microsoft's tid and oid, and preferred_username
// (a work account without an email claim).
func claimsFor(id, mailbox string) map[string]any {
	if id == oauth.Google {
		return map[string]any{"sub": "google-" + mailbox, "email": mailbox, "email_verified": true}
	}
	return map[string]any{"tid": demoTenant, "oid": "oid-" + mailbox, "preferred_username": mailbox}
}

// subjectFor is the stored subject of mailbox's sign-in at provider id
// (oauth.Identity.Subject of claimsFor).
func subjectFor(id, mailbox string) string {
	if id == oauth.Google {
		return "google-" + mailbox
	}
	return demoTenant + "/oid-" + mailbox
}

// oauthDemo is the running fakes.
type oauthDemo struct {
	microsoft, google *oauthtest.Server
	mp, gp            oauth.Provider
	// URL is the fake provider's base URL.
	URL  string
	stop func()
}

// clients are the demo's apps at the fake providers, Microsoft first.
func (d *oauthDemo) clients() []*oauth.Client {
	return []*oauth.Client{d.microsoft.Client(d.mp), d.google.Client(d.gp)}
}

// startOAuth starts the fake IMAP server on imapListen and the fake
// providers on listen; the providers send the browser back to publicURL.
func startOAuth(ctx context.Context, listen, imapListen, publicURL string, now time.Time) (_ *oauthDemo, err error) {
	var stops []func()
	stopAll := func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}
	defer func() {
		if err != nil {
			stopAll()
		}
	}()
	imapLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", imapListen)
	if err != nil {
		return nil, err
	}
	x, stopIMAP := imaptest.ServeXOAUTH2(imapLn, oauthMailboxes...)
	stops = append(stops, stopIMAP)
	if err := fillOAuthMailboxes(x, now); err != nil {
		return nil, err
	}
	server := oauth.IMAPServer{Host: oauthIMAPHost, Port: x.Port, TLSMode: imapsync.TLSModeNone}

	redirect := strings.TrimSuffix(publicURL, "/") + oauth.CallbackPath
	d := &oauthDemo{microsoft: oauthtest.NewHandler(redirect), google: oauthtest.NewHandler(redirect)}
	// An access token logs in to the mailbox of the sign-in it belongs to.
	grant := func(token string, claims map[string]any) {
		for _, k := range []string{"email", "preferred_username"} {
			if mailbox, ok := claims[k].(string); ok {
				x.Grant(mailbox, token)
				return
			}
		}
	}
	d.microsoft.OnIssueIdentity(grant)
	d.google.OnIssueIdentity(grant)

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
	if err != nil {
		return nil, err
	}
	d.URL = "http://" + ln.Addr().String()
	d.microsoft.URL, d.google.URL = d.URL+"/microsoft", d.URL+"/google"
	mux := http.NewServeMux()
	mux.Handle("/microsoft/", http.StripPrefix("/microsoft", signInPage(d.microsoft, oauth.Microsoft, "Microsoft")))
	mux.Handle("/google/", http.StripPrefix("/google", signInPage(d.google, oauth.Google, "Google")))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	stops = append(stops, func() { _ = srv.Close() })

	ms, err := oauth.MicrosoftProvider("")
	if err != nil {
		return nil, err
	}
	d.mp = d.microsoft.Provider(ms)
	d.mp.IMAP = server
	d.gp = d.google.Provider(oauth.GoogleProvider())
	d.gp.IMAP = server
	d.stop = stopAll
	return d, nil
}

// fillOAuthMailboxes gives each mailbox of the fake IMAP server an INBOX
// with a few messages.
func fillOAuthMailboxes(x *imaptest.XOAUTH2Server, now time.Time) error {
	day := func(days int) time.Time { return now.Add(-time.Duration(days) * 24 * time.Hour) }
	mail := map[string][]string{
		outlookMailbox: {
			plain("Contoso Travel <bookings@contoso.example>", outlookMailbox, "Your booking: Hamburg, 12–14 March", day(3), "Your hotel booking is confirmed."),
			plain("Jamie Fischer <jamie@fabrikam.example>", outlookMailbox, "Quarterly figures", day(9), "Here are the figures for the last quarter."),
		},
		gmailMailbox: {
			plain("Bookshop <orders@bookshop.example>", gmailMailbox, "Your order has shipped", day(2), "Your order is on its way."),
			plain("Sports club <info@club.example>", gmailMailbox, "Training times in spring", day(12), "Training starts again on Monday at 6 pm."),
		},
		caseyMailbox: {
			plain("Contoso IT <it@contoso.example>", caseyMailbox, "Welcome to Contoso", day(1), "Your mailbox is ready."),
		},
	}
	for _, mailbox := range oauthMailboxes {
		u := x.User(mailbox)
		if err := u.Create("INBOX", nil); err != nil {
			return err
		}
		for _, raw := range mail[mailbox] {
			if _, err := u.Append("INBOX", bytes.NewReader([]byte(raw)), &imap.AppendOptions{Time: now}); err != nil {
				return fmt.Errorf("append to %s: %w", mailbox, err)
			}
		}
	}
	return nil
}

// signInPage is the fake provider of id with a sign-in page in front of
// its authorization endpoint: GET /authorize lists the mailboxes, and each
// link repeats the request with demo_mailbox, which signs in as that
// mailbox and consents at once (the fake's redirect back with a code).
// Cancel sends the browser back with error=access_denied, as a provider
// does when the user declines.
func signInPage(fake *oauthtest.Server, id, name string) http.Handler {
	h := fake.Handler()
	// The fake's identity is the one for the next code: setting it and
	// issuing the code happen under one lock.
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/authorize" {
			h.ServeHTTP(w, r)
			return
		}
		q := r.URL.Query()
		mailbox := q.Get("demo_mailbox")
		if mailbox == "" {
			writeSignInPage(w, r, fake, name)
			return
		}
		known := false
		for _, m := range oauthMailboxes {
			known = known || m == mailbox
		}
		if !known {
			http.Error(w, "unknown mailbox", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		fake.Identity(claimsFor(id, mailbox))
		h.ServeHTTP(w, r)
	})
}

// writeSignInPage writes the page that lists the mailboxes to sign in as.
func writeSignInPage(w http.ResponseWriter, r *http.Request, fake *oauthtest.Server, name string) {
	q := r.URL.Query()
	cancel := fake.RedirectURI + "?" + url.Values{"error": {"access_denied"}, "state": {q.Get("state")}}.Encode()
	var b strings.Builder
	fmt.Fprintf(&b, "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><link rel=\"icon\" href=\"data:,\"><title>Sign in with %s (demo)</title></head><body>", html.EscapeString(name))
	fmt.Fprintf(&b, "<main><h1>Sign in with %s (demo)</h1><p>A made-up provider of the demo. Choose the mailbox to sign in as:</p><ul>", html.EscapeString(name))
	for _, m := range oauthMailboxes {
		// Relative to the page: the provider's path prefix stays.
		v := r.URL.Query()
		v.Set("demo_mailbox", m)
		fmt.Fprintf(&b, "<li><a href=\"authorize?%s\">%s</a></li>", html.EscapeString(v.Encode()), html.EscapeString(m))
	}
	fmt.Fprintf(&b, "</ul><p><a href=\"%s\">Cancel</a></p></main></body></html>", html.EscapeString(cancel))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(b.String()))
}

// oauthAccounts creates morgan with the accounts outlook (Microsoft, its
// grant refused) and gmail (an app password on Google's server), and
// shares outlook with jo.
func oauthAccounts(ctx context.Context, st *store.Store, sealer *crypto.Sealer, syncer *archive.Syncer, d *oauthDemo) error {
	hash, err := auth.NewHasher(auth.DefaultParams).Hash(ctx, oauthUserPassword)
	if err != nil {
		return err
	}
	morgan, err := st.CreateUser(ctx, oauthUserName, hash, false)
	if err != nil {
		return err
	}
	// outlook signed in with Microsoft once; then the grant was revoked
	// (a changed password, say). Its first sync fails at the token
	// endpoint and flags it: "Sign-in needed".
	rt := d.microsoft.GrantRefreshToken(d.mp.IMAPScope)
	outlook := &store.Account{
		Name: "outlook", Host: d.mp.IMAP.Host, Port: d.mp.IMAP.Port, TLSMode: store.TLSMode(d.mp.IMAP.TLSMode),
		Username: outlookMailbox, Enabled: true, OwnerID: &morgan.ID,
		Auth: store.AuthOAuth2, OAuthProvider: oauth.Microsoft, OAuthSubject: subjectFor(oauth.Microsoft, outlookMailbox),
	}
	seal := func(id int64) ([]byte, error) {
		return archive.SealOAuthToken(sealer, id, archive.OAuthToken{Refresh: oauth.NewSecret(rt), Scope: d.mp.IMAPScope})
	}
	if err := st.CreateAccountSealed(ctx, outlook, seal); err != nil {
		return err
	}
	d.microsoft.RevokeGrant(rt)
	if res := syncer.SyncAccount(ctx, outlook); res.Err == nil {
		return errors.New("outlook synced with a revoked grant")
	}
	flagged, err := st.GetAccount(ctx, outlook.ID)
	if err != nil {
		return err
	}
	if flagged.OAuthRefusedAt == nil {
		return errors.New("outlook is not flagged for a reconnect")
	}
	// gmail logs in with an app password, which the fake server refuses
	// (as after a Workspace admin turned app passwords off); it was never
	// synced.
	gmail := &store.Account{
		Name: "gmail", Host: d.gp.IMAP.Host, Port: d.gp.IMAP.Port, TLSMode: store.TLSMode(d.gp.IMAP.TLSMode),
		Username: gmailMailbox, Enabled: true, OwnerID: &morgan.ID,
	}
	if err := st.CreateAccountSealed(ctx, gmail, func(id int64) ([]byte, error) { return archive.SealPassword(sealer, id, "app-password") }); err != nil {
		return err
	}
	jo, err := st.GetUserByName(ctx, readerName)
	if err != nil {
		return err
	}
	_, err = st.ShareAccount(ctx, flagged.Ref(), jo.ID)
	return err
}
