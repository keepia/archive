package archive_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/pklnx/archivum/internal/testwait"
)

// oauthUser is the mailbox of the fake XOAUTH2 server.
const oauthUser = "user@example.com"

// oauthClock is a clock that moves only when told.
type oauthClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *oauthClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *oauthClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// tokenGate holds every token request until the test releases it, after
// telling the test that it started: by then the caller has read the
// stored refresh token.
type tokenGate struct {
	next     http.RoundTripper
	started  chan struct{}
	release  chan struct{}
	disabled atomic.Bool
}

func (g *tokenGate) RoundTrip(r *http.Request) (*http.Response, error) {
	if !g.disabled.Load() && strings.HasSuffix(r.URL.Path, "/token") {
		g.started <- struct{}{}
		<-g.release
	}
	return g.next.RoundTrip(r)
}

// oauthFixture syncs OAuth accounts: a fake token endpoint (oauthtest) and
// a fake IMAP server that accepts only XOAUTH2 with the tokens the token
// endpoint issued (while grantIssued).
type oauthFixture struct {
	t        *testing.T
	ctx      context.Context
	st       *store.Store
	dbURL    string
	sealer   *crypto.Sealer
	blobs    *blobstore.Store
	srv      *oauthtest.Server
	imap     *imaptest.XOAUTH2Server
	provider oauth.Provider
	client   *oauth.Client
	clock    *oauthClock
	logs     *logBuffer
	creds    *archive.Credentials
	syncer   *archive.Syncer
	owner    *int64
	// grantIssued: the IMAP server accepts each issued access token.
	grantIssued atomic.Bool
}

// newOAuthFixture serves one mailbox with one message, for provider base
// (its scopes and ID; endpoints and IMAP server are the fakes').
func newOAuthFixture(t *testing.T, base oauth.Provider) *oauthFixture {
	t.Helper()
	st, dbURL := storetest.NewWithURL(t)
	blobs, err := blobstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keyStr, _ := crypto.GenerateKey()
	key, _ := crypto.ParseKey(keyStr)
	sealer, err := crypto.NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	x := imaptest.StartXOAUTH2(t, oauthUser)
	createMailboxes(t, x.User(oauthUser), "INBOX")
	appendMsg(t, x.User(oauthUser), "INBOX", rawMessage("m1", "one"))
	f := &oauthFixture{
		t: t, ctx: context.Background(), st: st, dbURL: dbURL, sealer: sealer, blobs: blobs, imap: x,
		srv: oauthtest.New(t), clock: &oauthClock{now: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}, logs: &logBuffer{},
	}
	f.grantIssued.Store(true)
	f.srv.OnIssue(func(at string) {
		if f.grantIssued.Load() {
			x.Grant(oauthUser, at)
		}
	})
	f.provider = f.srv.Provider(base)
	f.provider.IMAP = oauth.IMAPServer{Host: x.Host, Port: x.Port, TLSMode: imapsync.TLSModeNone}
	f.client = f.newClient()
	f.creds = f.newCredentials(f.client)
	f.syncer = f.newSyncer(f.creds)
	return f
}

func (f *oauthFixture) newClient() *oauth.Client {
	cl := f.srv.Client(f.provider)
	cl.Now = f.clock.Now
	return cl
}

func (f *oauthFixture) newCredentials(clients ...*oauth.Client) *archive.Credentials {
	return archive.NewCredentials(f.st, f.sealer, slog.New(slog.NewTextHandler(f.logs, nil)), clients...)
}

func (f *oauthFixture) newSyncer(creds *archive.Credentials) *archive.Syncer {
	return &archive.Syncer{
		Store: f.st, Blobs: f.blobs, Sealer: f.sealer, BatchSize: 2, Credentials: creds, IMAP: archive.IMAPSettings{AllowedNetworks: imaptest.Loopback},
		Logger: slog.New(slog.NewTextHandler(f.logs, nil)),
	}
}

// gate makes cl's token requests wait for the test.
func gate(cl *oauth.Client) *tokenGate {
	g := &tokenGate{next: cl.HTTPClient.Transport, started: make(chan struct{}), release: make(chan struct{})}
	if g.next == nil {
		g.next = http.DefaultTransport
	}
	hc := *cl.HTTPClient
	hc.Transport = g
	cl.HTTPClient = &hc
	return g
}

// addAccount creates an OAuth account of the fixture's provider whose
// row names another server than the provider's, with a new grant.
func (f *oauthFixture) addAccount(name string) (*store.Account, string) {
	f.t.Helper()
	return f.addAccountSubject(name, "subject-"+name)
}

// addAccountSubject is addAccount with the provider account's subject.
func (f *oauthFixture) addAccountSubject(name, subject string) (*store.Account, string) {
	f.t.Helper()
	rt := f.srv.GrantRefreshToken(f.provider.IMAPScope)
	a := &store.Account{
		Name: name, Host: "account-row.invalid", Port: 1, TLSMode: store.TLSModeNone, Username: oauthUser, Enabled: true,
		Auth: store.AuthOAuth2, OAuthProvider: f.provider.ID, OAuthSubject: subject, OwnerID: f.owner,
	}
	seal := func(id int64) ([]byte, error) {
		return archive.SealOAuthToken(f.sealer, id, archive.OAuthToken{Refresh: oauth.NewSecret(rt), Scope: f.provider.IMAPScope})
	}
	if err := f.st.CreateAccountSealed(f.ctx, a, seal); err != nil {
		f.t.Fatal(err)
	}
	return a, rt
}

func (f *oauthFixture) account(id int64) *store.Account {
	f.t.Helper()
	a, err := f.st.GetAccount(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

// storedToken opens the refresh token stored for account id.
func (f *oauthFixture) storedToken(id int64) string {
	f.t.Helper()
	tok, err := archive.OpenOAuthToken(f.sealer, id, f.account(id).OAuthTokenEnc)
	if err != nil {
		f.t.Fatal(err)
	}
	return tok.Refresh.Reveal()
}

func (f *oauthFixture) tokenRequests() int {
	n := 0
	for _, r := range f.srv.Requests() {
		if r.Endpoint == "token" {
			n++
		}
	}
	return n
}

// runErrors returns the errors of the account's finished runs, oldest
// first.
func (f *oauthFixture) runErrors(id int64) []string {
	f.t.Helper()
	conn, err := pgx.Connect(f.ctx, f.dbURL)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = conn.Close(f.ctx) }()
	rows, err := conn.Query(f.ctx, `SELECT coalesce(error, '') FROM sync_runs WHERE account_id = $1 ORDER BY id`, id)
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func mustMicrosoft(t *testing.T) oauth.Provider {
	t.Helper()
	p, err := oauth.MicrosoftProvider("")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestOAuthSyncRefreshesAndRotates: a sync of an OAuth account refreshes
// its access token, stores the rotated refresh token by compare-and-swap
// without a version change, logs in with XOAUTH2 only, at the provider's
// server, and archives the mail. The next sync takes the cached token;
// once it nears its expiry, the rotated token is refreshed and rotated
// again.
func TestOAuthSyncRefreshesAndRotates(t *testing.T) {
	f := newOAuthFixture(t, mustMicrosoft(t))
	f.srv.Rotate(true)
	a, rt := f.addAccount("work")

	expectResult(t, f.syncer.SyncAccount(f.ctx, a), 1, 1)
	stored := f.storedToken(a.ID)
	if stored == rt || !f.srv.Valid(stored) || f.tokenRequests() != 1 {
		t.Fatalf("after the first sync: rotated %v, valid %v, %d token requests", stored != rt, f.srv.Valid(stored), f.tokenRequests())
	}
	if got := f.account(a.ID); got.Version != a.Version || got.OAuthRefusedAt != nil {
		t.Fatalf("version %d, was %d; refused %v", got.Version, a.Version, got.OAuthRefusedAt)
	}
	seen := f.imap.Seen()
	if len(seen) != 1 || seen[0].Mechanism != "XOAUTH2" || !seen[0].OK || seen[0].User != oauthUser {
		t.Fatalf("logins: %+v", seen)
	}

	// Cached: no refresh, the same token.
	expectResult(t, f.syncer.SyncAccount(f.ctx, f.account(a.ID)), 0, 0)
	if seen = f.imap.Seen(); f.tokenRequests() != 1 || len(seen) != 2 || seen[1].Token != seen[0].Token || !seen[1].OK {
		t.Fatalf("second sync: %d token requests, logins %d", f.tokenRequests(), len(seen))
	}

	// Within 5 minutes of the expiry: refreshed with the stored token.
	f.clock.Advance(55 * time.Minute)
	expectResult(t, f.syncer.SyncAccount(f.ctx, f.account(a.ID)), 0, 0)
	again := f.storedToken(a.ID)
	if f.tokenRequests() != 2 || again == stored || !f.srv.Valid(again) || f.account(a.ID).Version != a.Version {
		t.Fatalf("third sync: %d token requests, rotated %v", f.tokenRequests(), again != stored)
	}
	if seen = f.imap.Seen(); len(seen) != 3 || seen[2].Token == seen[1].Token || !seen[2].OK {
		t.Fatalf("third sync logins: %d", len(seen))
	}
}

// TestOAuthRetryAfterRefusedCachedToken: when the IMAP server refuses a
// cached access token (as Google does, with a challenge, and as Microsoft
// does, with a plain NO), the sync drops it and logs in once more with a
// fresh one.
func TestOAuthRetryAfterRefusedCachedToken(t *testing.T) {
	for _, tc := range []struct {
		name    string
		plainNO bool
	}{{"google", false}, {"microsoft", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOAuthFixture(t, oauth.GoogleProvider())
			f.imap.PlainNO(tc.plainNO)
			a, _ := f.addAccount("mail")
			expectResult(t, f.syncer.SyncAccount(f.ctx, a), 1, 1)
			cached := f.imap.Seen()[0].Token
			f.imap.Revoke(cached)

			expectResult(t, f.syncer.SyncAccount(f.ctx, f.account(a.ID)), 0, 0)
			seen := f.imap.Seen()
			if len(seen) != 3 || seen[1].Token != cached || seen[1].OK || seen[2].Token == cached || !seen[2].OK {
				t.Fatalf("logins: %d", len(seen))
			}
			if f.tokenRequests() != 2 {
				t.Fatalf("%d token requests", f.tokenRequests())
			}
			if !strings.Contains(f.logs.String(), "refused a cached access token") {
				t.Fatalf("log: %s", f.logs)
			}
		})
	}
}

// TestOAuthFreshTokenRefused: a fresh access token the IMAP server
// refuses is not tried again: the run fails with the hint that IMAP may be
// off, and the account is not flagged (the grant works).
func TestOAuthFreshTokenRefused(t *testing.T) {
	f := newOAuthFixture(t, mustMicrosoft(t))
	f.imap.PlainNO(true)
	f.grantIssued.Store(false)
	a, _ := f.addAccount("mail")

	for i := 1; i <= 2; i++ {
		r := f.syncer.SyncAccount(f.ctx, f.account(a.ID))
		if r.Err == nil || !strings.Contains(r.Err.Error(), archive.IMAPRefusedHint) {
			t.Fatalf("sync %d: %v", i, r.Err)
		}
		// One login per sync, each with a token refreshed for it.
		if seen := f.imap.Seen(); len(seen) != i || f.tokenRequests() != i {
			t.Fatalf("sync %d: %d logins, %d token requests", i, len(seen), f.tokenRequests())
		}
	}
	runs := f.runErrors(a.ID)
	want := "the IMAP server refused the login; " + archive.IMAPRefusedHint
	if len(runs) != 2 || runs[1] != want {
		t.Fatalf("run errors %q, want %q", runs, want)
	}
	if got := f.account(a.ID); got.OAuthRefusedAt != nil {
		t.Fatal("flagged although the grant works")
	}
}

// TestOAuthNoXOAUTH2NotRetried: a server without AUTH=XOAUTH2 refuses
// every token, so a cached one is not dropped and retried: one dial, the
// server's error as it is, without the hint for a refused token.
func TestOAuthNoXOAUTH2NotRetried(t *testing.T) {
	f := newOAuthFixture(t, oauth.GoogleProvider())
	a, _ := f.addAccount("mail")
	creds := f.newCredentials(f.client)
	var ok recordingDial
	if _, err := creds.Dial(f.ctx, f.account(a.ID), imapsync.Config{}, ok.dial); !errors.Is(err, errNoNetwork) {
		t.Fatalf("first dial: %v", err)
	}
	// The token is cached now; the server turns out to have no XOAUTH2.
	var dials int
	noXOAUTH2 := func(context.Context, imapsync.Config) (*imapsync.Conn, error) {
		dials++
		return nil, &imapsync.Error{Category: imapsync.CategoryLogin, Op: "login", Err: imapsync.ErrNoXOAUTH2}
	}
	_, err := creds.Dial(f.ctx, f.account(a.ID), imapsync.Config{}, noXOAUTH2)
	if !errors.Is(err, imapsync.ErrNoXOAUTH2) || strings.Contains(err.Error(), archive.IMAPRefusedHint) || dials != 1 {
		t.Fatalf("%d dials: %v", dials, err)
	}
	if f.tokenRequests() != 1 {
		t.Fatalf("%d token requests", f.tokenRequests())
	}
}

// TestOAuthRevokedGrant: with the grant revoked, every scheduled sync
// fails fast at the token endpoint, without an IMAP connection, with the
// reconnect message; the account is flagged from the first refusal, the
// failure streak grows, the alert is due at the threshold, and the
// health is failing (as /healthz/sync reports it).
func TestOAuthRevokedGrant(t *testing.T) {
	f := newOAuthFixture(t, mustMicrosoft(t))
	u, err := f.st.CreateUser(f.ctx, "kim", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	f.owner = &u.ID
	a, rt := f.addAccount("work")
	f.srv.RevokeGrant(rt)

	const threshold = 3
	var firstFlag time.Time
	for i := 1; i <= threshold; i++ {
		r := f.syncer.SyncAccount(f.ctx, f.account(a.ID))
		if !errors.Is(r.Err, oauth.ErrGrantRefused) ||
			!strings.Contains(r.Err.Error(), "sign-in with Microsoft expired or was revoked; reconnect the account") {
			t.Fatalf("sync %d: %v", i, r.Err)
		}
		got := f.account(a.ID)
		if got.OAuthRefusedAt == nil || got.Version != a.Version {
			t.Fatalf("sync %d: refused %v, version %d", i, got.OAuthRefusedAt, got.Version)
		}
		if i == 1 {
			firstFlag = *got.OAuthRefusedAt
		} else if !got.OAuthRefusedAt.Equal(firstFlag) {
			t.Fatalf("the first refusal's time changed")
		}
		if i < threshold {
			if due, err := f.st.ClaimNotifications(f.ctx, []byte("lease"), time.Minute, threshold, 10); err != nil || len(due) != 0 {
				t.Fatalf("sync %d: alert due early: %+v %v", i, due, err)
			}
		}
	}
	if seen := f.imap.Seen(); len(seen) != 0 {
		t.Fatalf("connected to IMAP: %d logins", len(seen))
	}
	health, err := f.st.SyncHealth(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := health[a.ID]
	if h == nil || h.FailureStreak != threshold || h.State(threshold, time.Hour, nil, time.Now()) != store.HealthFailing {
		t.Fatalf("health: %+v", h)
	}
	due, err := f.st.ClaimNotifications(f.ctx, []byte("lease"), time.Minute, threshold, 10)
	if err != nil || len(due) != 1 || due[0].AccountID != a.ID || !strings.Contains(due[0].LastError, "reconnect the account") {
		t.Fatalf("alert: %+v %v", due, err)
	}
	for _, e := range f.runErrors(a.ID) {
		if !strings.HasPrefix(e, "sign-in with Microsoft expired or was revoked; reconnect the account (") {
			t.Fatalf("run error %q", e)
		}
	}
}

// TestOAuthRefusalFlagClearedOnSuccess: a successful refresh clears the
// flag of the stored token.
func TestOAuthRefusalFlagClearedOnSuccess(t *testing.T) {
	f := newOAuthFixture(t, oauth.GoogleProvider())
	a, _ := f.addAccount("mail")
	if ok, err := f.st.SetOAuthRefused(f.ctx, a.ID, a.OAuthTokenEnc); err != nil || !ok {
		t.Fatalf("flag: %v %v", ok, err)
	}
	expectResult(t, f.syncer.SyncAccount(f.ctx, f.account(a.ID)), 1, 1)
	if got := f.account(a.ID); got.OAuthRefusedAt != nil || got.Version != a.Version {
		t.Fatalf("after a successful refresh: refused %v, version %d", got.OAuthRefusedAt, got.Version)
	}
}

// TestOAuthStaleRefusal: a sync that read the token before a reconnect
// replaced it, and whose refresh the provider refuses, does not flag the
// new grant.
func TestOAuthStaleRefusal(t *testing.T) {
	f := newOAuthFixture(t, mustMicrosoft(t))
	g := gate(f.client)
	a, rt := f.addAccount("work")
	f.srv.RevokeGrant(rt)

	done := make(chan archive.AccountResult, 1)
	go func() { done <- f.syncer.SyncAccount(f.ctx, f.account(a.ID)) }()
	select {
	case <-g.started:
	case <-time.After(testwait.Limit(t)):
		t.Fatal("no token request")
	}
	// The reconnect: a new grant replaces the old one (part 4 also bumps
	// the version and clears the flag).
	rt2 := f.srv.GrantRefreshToken(f.provider.IMAPScope)
	enc, err := archive.SealOAuthToken(f.sealer, a.ID, archive.OAuthToken{Refresh: oauth.NewSecret(rt2), Scope: f.provider.IMAPScope})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.ReplaceOAuthToken(f.ctx, a.ID, a.OAuthTokenEnc, enc); err != nil || !ok {
		t.Fatalf("reconnect: %v %v", ok, err)
	}
	g.disabled.Store(true)
	close(g.release)
	var r archive.AccountResult
	select {
	case r = <-done:
	case <-time.After(testwait.Limit(t)):
		t.Fatal("sync did not end")
	}
	if !errors.Is(r.Err, oauth.ErrGrantRefused) {
		t.Fatalf("sync: %v", r.Err)
	}
	if got := f.account(a.ID); got.OAuthRefusedAt != nil {
		t.Fatal("the new grant was flagged")
	}
	// The next sync uses the new grant.
	expectResult(t, f.syncer.SyncAccount(f.ctx, f.account(a.ID)), 1, 1)
}

// failingTransport fails every request with a network error while fail
// is set.
type failingTransport struct {
	next http.RoundTripper
	fail atomic.Bool
}

func (t *failingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.fail.Load() {
		return nil, errors.New("dial tcp: connection refused")
	}
	return t.next.RoundTrip(r)
}

// TestOAuthProviderFailureNotFlagged: a configuration error at the
// provider (invalid_client) and an ordinary failure (a network error, a
// 5xx, temporarily_unavailable) fail the sync but leave the account
// unflagged: neither says that the user's grant is gone.
func TestOAuthProviderFailureNotFlagged(t *testing.T) {
	f := newOAuthFixture(t, oauth.GoogleProvider())
	ft := &failingTransport{next: f.client.HTTPClient.Transport}
	if ft.next == nil {
		ft.next = http.DefaultTransport
	}
	hc := *f.client.HTTPClient
	hc.Transport = ft
	f.client.HTTPClient = &hc
	a, _ := f.addAccount("mail")

	for _, tc := range []struct {
		name    string
		code    string
		status  int
		network bool
		want    string
	}{
		{name: "invalid_client", code: "invalid_client", want: "sign-in with Google is not set up correctly on this server"},
		{name: "5xx", status: http.StatusServiceUnavailable, want: "sign-in with Google failed: "},
		{name: "temporarily_unavailable", code: "temporarily_unavailable", status: http.StatusServiceUnavailable, want: "sign-in with Google failed: "},
		{name: "network", network: true, want: "sign-in with Google failed: "},
	} {
		f.srv.Fail(tc.code, tc.status)
		ft.fail.Store(tc.network)
		r := f.syncer.SyncAccount(f.ctx, f.account(a.ID))
		if r.Err == nil || !strings.Contains(r.Err.Error(), tc.want) {
			t.Fatalf("%s: sync: %v", tc.name, r.Err)
		}
		if got := f.account(a.ID); got.OAuthRefusedAt != nil || got.Version != a.Version {
			t.Fatalf("%s: refused %v, version %d", tc.name, got.OAuthRefusedAt, got.Version)
		}
	}
	if seen := f.imap.Seen(); len(seen) != 0 {
		t.Fatalf("connected to IMAP: %d logins", len(seen))
	}
	// The grant was never refused: once the provider answers, it syncs.
	f.srv.Fail("", 0)
	ft.fail.Store(false)
	expectResult(t, f.syncer.SyncAccount(f.ctx, f.account(a.ID)), 1, 1)
}

// TestOAuthCachedTokenKeepsRefusalFlag: one process (the server) holds a
// cached access token that the IMAP server still accepts, as Microsoft
// does until it expires; another process (./archivum sync) refreshes after the
// grant was revoked and flags the account. The server's next sync works
// with its cached token without a refresh and leaves the flag, with the
// time of the first refusal.
func TestOAuthCachedTokenKeepsRefusalFlag(t *testing.T) {
	f := newOAuthFixture(t, mustMicrosoft(t))
	a, rt := f.addAccount("work")
	expectResult(t, f.syncer.SyncAccount(f.ctx, a), 1, 1)

	f.srv.RevokeGrant(rt)
	other := f.newSyncer(f.newCredentials(f.newClient()))
	if r := other.SyncAccount(f.ctx, f.account(a.ID)); !errors.Is(r.Err, oauth.ErrGrantRefused) {
		t.Fatalf("the other process's sync: %v", r.Err)
	}
	flagged := f.account(a.ID).OAuthRefusedAt
	if flagged == nil {
		t.Fatal("the other process did not flag the account")
	}

	requests := f.tokenRequests()
	expectResult(t, f.syncer.SyncAccount(f.ctx, f.account(a.ID)), 0, 0)
	if f.tokenRequests() != requests {
		t.Fatalf("token requests %d -> %d: not served from the cache", requests, f.tokenRequests())
	}
	if got := f.account(a.ID).OAuthRefusedAt; got == nil || !got.Equal(*flagged) {
		t.Fatalf("flag after a sync with a cached token: %v, was %v", got, *flagged)
	}
}

// TestOAuthConcurrentRotation: two processes (each its own Credentials)
// refresh the same refresh token at once and both get a rotated one: the
// first compare-and-swap wins, the other keeps the stored value; both
// connect, and the version stays.
func TestOAuthConcurrentRotation(t *testing.T) {
	f := newOAuthFixture(t, mustMicrosoft(t))
	f.srv.Rotate(true)
	a, rt := f.addAccount("work")
	clA, clB := f.newClient(), f.newClient()
	gA, gB := gate(clA), gate(clB)
	syncers := []*archive.Syncer{f.newSyncer(f.newCredentials(clA)), f.newSyncer(f.newCredentials(clB))}

	errs := make(chan error, 2)
	for _, s := range syncers {
		go func() {
			_, err := s.ListFolders(f.ctx, f.account(a.ID))
			errs <- err
		}()
	}
	// Both have read the same stored token before either answer.
	for _, g := range []*tokenGate{gA, gB} {
		select {
		case <-g.started:
		case <-time.After(testwait.Limit(t)):
			t.Fatal("no token request")
		}
	}
	close(gA.release)
	close(gB.release)
	for range 2 {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(testwait.Limit(t)):
			t.Fatal("list did not end")
		}
	}
	stored := f.storedToken(a.ID)
	if stored == rt || !f.srv.Valid(stored) || f.tokenRequests() != 2 || f.account(a.ID).Version != a.Version {
		t.Fatalf("stored rotated %v, valid %v, %d token requests", stored != rt, f.srv.Valid(stored), f.tokenRequests())
	}
	logs := f.logs.String()
	if strings.Count(logs, "stored the rotated refresh token") != 1 || strings.Count(logs, "stored its rotated refresh token first; kept it") != 1 {
		t.Fatalf("log: %s", logs)
	}
}

// recordingDial records the configuration of each dial and connects
// nowhere.
type recordingDial struct {
	mu   sync.Mutex
	cfgs []imapsync.Config
}

var errNoNetwork = errors.New("test: no network")

func (d *recordingDial) dial(_ context.Context, cfg imapsync.Config) (*imapsync.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cfgs = append(d.cfgs, cfg)
	return nil, errNoNetwork
}

// TestOAuthDialsOnlyTheProviderServer: an OAuth account is dialled only at
// its provider's IMAP server (host, port and TLS mode of the preset),
// whatever its row says and whatever the base configuration holds, with
// an access token and never a password; the password login check refuses
// it. A password account dials its own server with its password. An
// account of a provider without a configured app dials nothing.
func TestOAuthDialsOnlyTheProviderServer(t *testing.T) {
	f := newOAuthFixture(t, oauth.GoogleProvider())
	// The real preset's server: the recording dial never connects.
	f.provider.IMAP = oauth.GoogleProvider().IMAP
	f.client = f.newClient()
	creds := f.newCredentials(f.client)
	base := imapsync.Config{Host: "base.invalid", Port: 2, TLSMode: imapsync.TLSModeNone, Password: "base-password", MaxFolders: 7}

	for _, mode := range []store.TLSMode{store.TLSModeNone, store.TLSModeSTARTTLS} {
		a, _ := f.addAccount("mail-" + string(mode))
		if err := f.st.UpdateAccount(f.ctx, a.Ref(), store.AccountChange{Connection: &store.Connection{Host: "evil.invalid", Port: 143, TLSMode: mode, Username: oauthUser}}); !errors.Is(err, store.ErrOAuthAccount) {
			t.Fatalf("change the server: %v", err)
		}
		var d recordingDial
		if _, err := creds.Dial(f.ctx, f.account(a.ID), base, d.dial); !errors.Is(err, errNoNetwork) {
			t.Fatalf("dial: %v", err)
		}
		s := &archive.Syncer{Store: f.st, Sealer: f.sealer, Credentials: creds, Dial: d.dial}
		if _, err := s.ListFolders(f.ctx, f.account(a.ID)); !errors.Is(err, errNoNetwork) {
			t.Fatalf("list folders: %v", err)
		}
		if r := (&archive.Syncer{Store: f.st, Blobs: f.blobs, Sealer: f.sealer, Credentials: creds, Dial: d.dial}).SyncAccount(f.ctx, f.account(a.ID)); !errors.Is(r.Err, errNoNetwork) {
			t.Fatalf("sync: %v", r.Err)
		}
		if len(d.cfgs) != 3 {
			t.Fatalf("%d dials", len(d.cfgs))
		}
		for _, cfg := range d.cfgs {
			if cfg.Host != "imap.gmail.com" || cfg.Port != 993 || cfg.TLSMode != imapsync.TLSModeTLS || cfg.Password != "" ||
				!strings.HasPrefix(cfg.AccessToken, oauthtest.AccessMarker) || cfg.Username != oauthUser {
				t.Fatalf("row %s: dialled %s:%d %s, password %v, token %v", mode, cfg.Host, cfg.Port, cfg.TLSMode, cfg.Password != "", cfg.AccessToken != "")
			}
		}
		if d.cfgs[0].MaxFolders != 7 {
			t.Fatal("the base's limits were not kept")
		}
		if _, err := s.CheckLogin(f.ctx, f.account(a.ID), "a-password"); !errors.Is(err, store.ErrOAuthAccount) || len(d.cfgs) != 3 {
			t.Fatalf("password check of an OAuth account: %v, %d dials", err, len(d.cfgs))
		}
	}

	// A password account: its own server and password.
	pw := &store.Account{Name: "pw", Host: "own.invalid", Port: 143, TLSMode: store.TLSModeSTARTTLS, Username: "u", Enabled: true}
	if err := f.st.CreateAccountSealed(f.ctx, pw, func(id int64) ([]byte, error) { return archive.SealPassword(f.sealer, id, "pw-1") }); err != nil {
		t.Fatal(err)
	}
	var d recordingDial
	if _, err := creds.Dial(f.ctx, pw, base, d.dial); !errors.Is(err, errNoNetwork) {
		t.Fatal(err)
	}
	if c := d.cfgs[0]; c.Host != "own.invalid" || c.Port != 143 || c.TLSMode != imapsync.TLSModeSTARTTLS || c.Password != "pw-1" || c.AccessToken != "" {
		t.Fatalf("password account dialled %s:%d %s", c.Host, c.Port, c.TLSMode)
	}

	// Google is not configured: nothing is dialled or requested.
	requests := f.tokenRequests()
	ms := f.newCredentials(f.srv.Client(f.srv.Provider(mustMicrosoft(t))))
	a, _ := f.addAccount("unconfigured")
	if _, err := ms.Dial(f.ctx, a, base, d.dial); !errors.Is(err, archive.ErrOAuthNotConfigured) || len(d.cfgs) != 1 || f.tokenRequests() != requests {
		t.Fatalf("unconfigured provider: %v, %d dials", err, len(d.cfgs))
	}
}

// TestOAuthTokenSeal: a refresh token is sealed bound to its account under
// its own context: the password path cannot open it, nor can another
// account's, and a password cannot be opened as a token.
func TestOAuthTokenSeal(t *testing.T) {
	keyStr, _ := crypto.GenerateKey()
	key, _ := crypto.ParseKey(keyStr)
	sealer, err := crypto.NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	const rt = oauthtest.RefreshMarker + "seal-test"
	enc, err := archive.SealOAuthToken(sealer, 5, archive.OAuthToken{Refresh: oauth.NewSecret(rt), Scope: "s1 s2"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := archive.OpenOAuthToken(sealer, 5, enc)
	if err != nil || got.Refresh.Reveal() != rt || got.Scope != "s1 s2" {
		t.Fatalf("open: %+v %v", got, err)
	}
	if _, err := archive.OpenOAuthToken(sealer, 6, enc); err == nil {
		t.Fatal("opened with another account")
	}
	// The password path, also with the legacy context of names like
	// "id:5".
	for _, name := range []string{"x", "id:5", "oauth-token:id:5"} {
		if pw, err := archive.OpenPassword(sealer, &store.Account{ID: 5, Name: name, PasswordEnc: enc}); err == nil {
			t.Fatalf("opened as a password (name %q): %d bytes", name, len(pw))
		}
	}
	pwEnc, err := archive.SealPassword(sealer, 5, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.OpenOAuthToken(sealer, 5, pwEnc); err == nil {
		t.Fatal("opened a password as a token")
	}
	if _, err := archive.SealOAuthToken(sealer, 5, archive.OAuthToken{}); err == nil {
		t.Fatal("sealed an empty token")
	}
}

// TestOAuthRemoveRevokes: removing an OAuth account clears its token and
// revokes the grant at Google; Microsoft has no revoke endpoint; a failed
// revocation is reported and logged without the token, and the removal
// stands.
func TestOAuthRemoveRevokes(t *testing.T) {
	f := newOAuthFixture(t, oauth.GoogleProvider())
	// Two accounts sign in to the same Google account (pklnx/archivum#81).
	a, rt := f.addAccountSubject("mail", subjectMarker81)
	a2, rt2 := f.addAccountSubject("mail2", subjectMarker81)
	expectResult(t, f.syncer.SyncAccount(f.ctx, a), 1, 1) // archived mail: removed, not deleted
	res, grant, ok, err := f.st.RemoveAccountLockedGrant(f.ctx, f.account(a.ID).Ref())
	if err != nil || !ok || res != store.AccountRemoved {
		t.Fatalf("remove: %v %v %v", res, ok, err)
	}
	if got := f.account(a.ID); got.OAuthTokenEnc != nil {
		t.Fatal("token kept")
	}
	// The other account still uses the grant: it is kept.
	if err := f.creds.RevokeRemoved(f.ctx, grant); err != nil {
		t.Fatal(err)
	}
	if revoked := f.srv.Revoked(); len(revoked) != 0 || !f.srv.Valid(rt2) {
		t.Fatalf("revoked %d tokens while another account uses the grant", len(revoked))
	}
	if !strings.Contains(f.logs.String(), "oauth: kept the grant of a removed account") {
		t.Fatalf("log: %s", f.logs)
	}
	// The last one revokes.
	res, grant2, ok, err := f.st.RemoveAccountLockedGrant(f.ctx, f.account(a2.ID).Ref())
	if err != nil || !ok || res != store.AccountDeleted {
		t.Fatalf("remove the second: %v %v %v", res, ok, err)
	}
	if err := f.creds.RevokeRemoved(f.ctx, grant2); err != nil {
		t.Fatal(err)
	}
	if revoked := f.srv.Revoked(); len(revoked) != 1 || revoked[0] != rt2 || f.srv.Valid(rt2) {
		t.Fatalf("revoked %d tokens", len(revoked))
	}
	for _, secret := range []string{rt, rt2, subjectMarker81} {
		if strings.Contains(f.logs.String(), secret) {
			t.Fatalf("log names a token or the subject: %s", f.logs)
		}
	}
	// A sync of the removed account does not run.
	if r := f.syncer.SyncAccount(f.ctx, f.account(a.ID)); !errors.Is(r.Err, archive.ErrAccountRemoved) {
		t.Fatalf("sync after removal: %v", r.Err)
	}

	// Microsoft: no revoke endpoint, nothing sent.
	ms := mustMicrosoft(t)
	msp := f.srv.Provider(ms)
	msp.RevokeURL = ""
	msCreds := f.newCredentials(f.srv.Client(msp))
	if err := msCreds.RevokeRemoved(f.ctx, &store.OAuthGrant{AccountID: a.ID, Provider: oauth.Microsoft, TokenEnc: grant.TokenEnc}); err != nil {
		t.Fatal(err)
	}
	if len(f.srv.Revoked()) != 1 {
		t.Fatal("revoked at Microsoft")
	}

	// The provider cannot be reached.
	b, rtB := f.addAccount("other")
	_, grant, _, err = f.st.RemoveAccountLockedGrant(f.ctx, b.Ref())
	if err != nil {
		t.Fatal(err)
	}
	f.srv.Close()
	err = f.creds.RevokeRemoved(f.ctx, grant)
	if err == nil || strings.Contains(err.Error(), rtB) {
		t.Fatalf("revoke without the provider: %v", err)
	}
	if _, err := f.st.GetAccount(f.ctx, b.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the deletion did not stand: %v", err)
	}
	if !strings.Contains(f.logs.String(), "revoke the grant of a removed account") || strings.Contains(f.logs.String(), rtB) {
		t.Fatalf("log: %s", f.logs)
	}
}

// subjectMarker81 is the subject of accounts that sign in to one
// provider account; it must appear in no log line.
const subjectMarker81 = "SUBJECT-MARKER-81"

// TestOAuthRemoveKeepsMicrosoftGrantInUse (pklnx/archivum#81): at
// Microsoft, which has no revoke endpoint, the removal of an account whose
// provider account another account still uses logs that the grant is
// kept, not that the user should remove the app; the last removal does.
func TestOAuthRemoveKeepsMicrosoftGrantInUse(t *testing.T) {
	f := newOAuthFixture(t, mustMicrosoft(t))
	f.provider.RevokeURL = ""
	f.client = f.newClient()
	f.creds = f.newCredentials(f.client)
	a, _ := f.addAccountSubject("mail", subjectMarker81)
	b, _ := f.addAccountSubject("mail2", subjectMarker81)
	const kept, noEndpoint = "oauth: kept the grant of a removed account", "the provider has no revoke endpoint"
	remove := func(acc *store.Account) {
		t.Helper()
		_, grant, ok, err := f.st.RemoveAccountLockedGrant(f.ctx, acc.Ref())
		if err != nil || !ok || grant == nil {
			t.Fatalf("remove %s: %+v %v %v", acc.Name, grant, ok, err)
		}
		if err := f.creds.RevokeRemoved(f.ctx, grant); err != nil {
			t.Fatal(err)
		}
	}
	remove(a)
	if l := f.logs.String(); !strings.Contains(l, kept) || strings.Contains(l, noEndpoint) {
		t.Fatalf("first removal, log: %s", l)
	}
	remove(b)
	if l := f.logs.String(); !strings.Contains(l, noEndpoint) || strings.Contains(l, subjectMarker81) {
		t.Fatalf("last removal, log: %s", l)
	}
	if len(f.srv.Revoked()) != 0 {
		t.Fatal("revoked at Microsoft")
	}
}

// TestOAuthNoTokenInOutput: tokens, codes, the client secret and the
// provider's raw answer appear in no sync result, run error, alert text
// or log line, also from a provider that echoes them.
func TestOAuthNoTokenInOutput(t *testing.T) {
	f := newOAuthFixture(t, oauth.GoogleProvider())
	f.srv.Echo(true)
	a, rt := f.addAccount("mail")
	var out []string
	sync := func() {
		r := f.syncer.SyncAccount(f.ctx, f.account(a.ID))
		if r.Err == nil {
			t.Fatal("sync did not fail")
		}
		out = append(out, r.Err.Error(), archive.DescribeError(r.Err))
	}
	// A configuration problem, a provider failure without JSON, a
	// refused grant, and an access token the IMAP server refuses.
	f.srv.Fail("invalid_client", 0)
	sync()
	f.srv.Fail("", http.StatusServiceUnavailable)
	sync()
	f.srv.Fail("", 0)
	f.srv.RevokeGrant(rt)
	sync()
	b, rt2 := f.addAccount("second")
	f.grantIssued.Store(false)
	r := f.syncer.SyncAccount(f.ctx, b)
	if r.Err == nil || !strings.Contains(r.Err.Error(), archive.IMAPRefusedHint) {
		t.Fatalf("sync with a refused access token: %v", r.Err)
	}
	out = append(out, r.Err.Error(), archive.DescribeError(r.Err))
	out = append(out, f.runErrors(b.ID)...)
	out = append(out, f.runErrors(a.ID)...)
	out = append(out, f.logs.String())
	for _, s := range out {
		for _, marker := range []string{oauthtest.AccessMarker, oauthtest.RefreshMarker, oauthtest.SecretMarker, oauthtest.BodyMarker, oauthtest.CodeMarker, rt, rt2} {
			if strings.Contains(s, marker) {
				t.Fatalf("output holds %q: %s", marker, s)
			}
		}
	}
	if len(out) < 9 {
		t.Fatalf("only %d outputs", len(out))
	}
}
