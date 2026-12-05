package oauth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/keepia/archive/internal/imapsync"
	"github.com/keepia/archive/internal/oauth"
	"github.com/keepia/archive/internal/oauth/oauthtest"
	"github.com/keepia/archive/internal/testwait"
)

// memStore is a TokenStore in memory: one refresh token per account,
// replaced by compare-and-swap.
type memStore struct {
	mu    sync.Mutex
	v     map[int64]oauth.Secret
	swaps int
	err   error
}

func newMemStore() *memStore { return &memStore{v: map[int64]oauth.Secret{}} }

func (m *memStore) SwapRefreshToken(_ context.Context, account int64, prev, next oauth.Secret) (oauth.Secret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return oauth.Secret{}, m.err
	}
	if m.v[account].Equal(prev) {
		m.v[account] = next
		m.swaps++
	}
	return m.v[account], nil
}

func (m *memStore) get(account int64) oauth.Secret {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.v[account]
}

func (m *memStore) set(account int64, v oauth.Secret) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.v[account] = v
}

// clock is a test clock that only moves when told.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// fixture is a fake provider with a client on a test clock, a store and a
// refresher whose log goes to a buffer.
type fixture struct {
	srv    *oauthtest.Server
	client *oauth.Client
	clock  *clock
	store  *memStore
	ref    *oauth.Refresher
	logs   *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newFixture(t *testing.T, base oauth.Provider) *fixture {
	t.Helper()
	f := &fixture{srv: oauthtest.New(t), clock: newClock(), store: newMemStore(), logs: &syncBuffer{}}
	f.client = f.srv.Client(f.srv.Provider(base))
	f.client.Now = f.clock.Now
	log := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.ref = oauth.NewRefresher(f.client, f.store, log)
	return f
}

func microsoft(t *testing.T) oauth.Provider {
	t.Helper()
	p, err := oauth.MicrosoftProvider("")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// tokenRequests counts the fake's token requests.
func tokenRequests(s *oauthtest.Server) int {
	n := 0
	for _, r := range s.Requests() {
		if r.Endpoint == "token" {
			n++
		}
	}
	return n
}

func TestPresets(t *testing.T) {
	ms := microsoft(t)
	if ms.ID != oauth.Microsoft ||
		ms.AuthURL != "https://login.microsoftonline.com/common/oauth2/v2.0/authorize" ||
		ms.TokenURL != "https://login.microsoftonline.com/common/oauth2/v2.0/token" || ms.RevokeURL != "" ||
		strings.Join(ms.Scopes, " ") != "openid profile email offline_access https://outlook.office.com/IMAP.AccessAsUser.All" ||
		ms.IMAPScope != "https://outlook.office.com/IMAP.AccessAsUser.All" || len(ms.AuthParams) != 0 ||
		ms.IMAP != (oauth.IMAPServer{Host: "outlook.office365.com", Port: 993, TLSMode: imapsync.TLSModeTLS}) {
		t.Errorf("Microsoft preset: %+v", ms)
	}
	// Each tenant and the path segment its endpoints use (a domain in
	// lower case).
	tenants := [][2]string{
		{"organizations", "organizations"},
		{"Contoso.onmicrosoft.com", "contoso.onmicrosoft.com"},
		{"00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000001"},
	}
	for _, tc := range tenants {
		tenant, segment := tc[0], tc[1]
		base := "https://login.microsoftonline.com/" + segment + "/oauth2/v2.0/"
		p, err := oauth.MicrosoftProvider(tenant)
		if err != nil || p.TokenURL != base+"token" || p.AuthURL != base+"authorize" || p.IMAP != ms.IMAP {
			t.Errorf("tenant %q: %q %q %v", tenant, p.AuthURL, p.TokenURL, err)
		}
	}
	for _, tenant := range []string{"a/b", "..", "common/../x", "x?y", "x#", "-x", "x y", "x%2f", strings.Repeat("a", 64) + ".com"} {
		if _, err := oauth.MicrosoftProvider(tenant); err == nil {
			t.Errorf("tenant %q accepted", tenant)
		}
	}
	g := oauth.GoogleProvider()
	if g.ID != oauth.Google || g.AuthURL != "https://accounts.google.com/o/oauth2/v2/auth" ||
		g.TokenURL != "https://oauth2.googleapis.com/token" || g.RevokeURL != "https://oauth2.googleapis.com/revoke" ||
		strings.Join(g.Scopes, " ") != "openid email https://mail.google.com/" || g.IMAPScope != "https://mail.google.com/" ||
		fmt.Sprint(g.AuthParams) != "[[access_type offline] [prompt consent]]" ||
		g.IMAP != (oauth.IMAPServer{Host: "imap.gmail.com", Port: 993, TLSMode: imapsync.TLSModeTLS}) {
		t.Errorf("Google preset: %+v", g)
	}
}

// noRedirect is a browser that does not follow the fake's redirect to
// the (not existing) redirect URI.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// signIn runs the authorization request against the fake like a browser
// and returns the code. The redirect is not followed.
func signIn(t *testing.T, c *oauth.Client, state string, verifier oauth.Secret) (code string, authURL *url.URL) {
	t.Helper()
	u, err := url.Parse(c.AuthCodeURL(state, verifier))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := noRedirect.Get(u.String())
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: %s", resp.Status)
	}
	back, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || back.Query().Get("state") != state || !strings.HasPrefix(back.String(), c.RedirectURL+"?") {
		t.Fatalf("redirect %v %v", back, err)
	}
	return back.Query().Get("code"), u
}

func TestExchange(t *testing.T) {
	f := newFixture(t, oauth.GoogleProvider())
	verifier := oauth.NewVerifier()
	code, u := signIn(t, f.client, "state-1", verifier)
	q := u.Query()
	if q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Get("code_challenge_method") != "S256" ||
		q.Get("scope") != "openid email https://mail.google.com/" || q.Get("redirect_uri") != f.srv.RedirectURI {
		t.Errorf("authorization request: %v", q)
	}
	if q.Get("code_challenge") == "" || strings.Contains(u.String(), verifier.Reveal()) {
		t.Error("the authorization request lacks the challenge or carries the verifier")
	}
	tok, err := f.client.Exchange(t.Context(), code, verifier)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.AccessToken.Reveal(), oauthtest.AccessMarker) || !strings.HasPrefix(tok.RefreshToken.Reveal(), oauthtest.RefreshMarker) ||
		tok.Rotated || !tok.Expiry.Equal(f.clock.Now().Add(time.Hour)) || !tok.HasScope("https://mail.google.com/") || tok.HasScope("https://mail.google") {
		t.Errorf("token: %+v, scope %q", tok, tok.Scope)
	}
	if !f.srv.Valid(tok.RefreshToken.Reveal()) {
		t.Error("the refresh token is not the fake's")
	}
	// The code is used once.
	if _, err := f.client.Exchange(t.Context(), code, verifier); !errors.Is(err, oauth.ErrGrantRefused) {
		t.Errorf("second exchange: %v", err)
	}
}

// TestExchangeChecks: the fake refuses what Microsoft and Google refuse,
// and the client classes it.
func TestExchangeChecks(t *testing.T) {
	f := newFixture(t, microsoft(t))
	verifier := oauth.NewVerifier()

	code, _ := signIn(t, f.client, "s", verifier)
	if _, err := f.client.Exchange(t.Context(), code, oauth.NewVerifier()); !errors.Is(err, oauth.ErrGrantRefused) ||
		!strings.Contains(err.Error(), "PKCE") {
		t.Errorf("wrong verifier: %v", err)
	}
	code, _ = signIn(t, f.client, "s", verifier)
	if _, err := f.client.Exchange(t.Context(), code, oauth.Secret{}); !errors.Is(err, oauth.ErrGrantRefused) {
		t.Errorf("no verifier: %v", err)
	}

	code, _ = signIn(t, f.client, "s", verifier)
	other := *f.client
	other.RedirectURL = "https://other.example" + oauth.CallbackPath
	if _, err := other.Exchange(t.Context(), code, verifier); !errors.Is(err, oauth.ErrGrantRefused) ||
		!strings.Contains(err.Error(), "redirect_uri") {
		t.Errorf("other redirect URI: %v", err)
	}
	// The authorization endpoint refuses a redirect URI not registered,
	// and a PKCE method other than S256.
	resp, err := noRedirect.Get(other.AuthCodeURL("s", verifier))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unregistered redirect URI: %s", resp.Status)
	}
	plain, err := url.Parse(f.client.AuthCodeURL("s", verifier))
	if err != nil {
		t.Fatal(err)
	}
	q := plain.Query()
	q.Set("code_challenge_method", "plain")
	plain.RawQuery = q.Encode()
	resp, err = noRedirect.Get(plain.String())
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("PKCE method plain: %s", resp.Status)
	}

	code, _ = signIn(t, f.client, "s", verifier)
	wrong := *f.client
	wrong.ClientSecret = oauth.NewSecret(oauthtest.SecretMarker + "wrong")
	if _, err := wrong.Exchange(t.Context(), code, verifier); !errors.Is(err, oauth.ErrConfig) ||
		!strings.Contains(err.Error(), "invalid_client") {
		t.Errorf("wrong client secret: %v", err)
	}
	wrong = *f.client
	wrong.ClientID = "someone-else"
	code, _ = signIn(t, f.client, "s", verifier)
	if _, err := wrong.Exchange(t.Context(), code, verifier); !errors.Is(err, oauth.ErrConfig) {
		t.Errorf("wrong client ID: %v", err)
	}
}

// TestRefreshCache: an access token is served from the cache until 5
// minutes before its expiry, by the injected clock.
func TestRefreshCache(t *testing.T) {
	f := newFixture(t, oauth.GoogleProvider())
	rt := oauth.NewSecret(f.srv.GrantRefreshToken("https://mail.google.com/"))
	f.store.set(1, rt)
	start := f.clock.Now()

	first, err := f.ref.AccessToken(t.Context(), 1, rt)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Expiry.Equal(start.Add(time.Hour)) || tokenRequests(f.srv) != 1 || first.Cached {
		t.Fatalf("first: expiry %v, %d requests", first.Expiry, tokenRequests(f.srv))
	}
	f.clock.set(start.Add(55*time.Minute - time.Second))
	again, err := f.ref.AccessToken(t.Context(), 1, rt)
	if err != nil || !again.Value.Equal(first.Value) || tokenRequests(f.srv) != 1 || !again.Cached {
		t.Fatalf("within the margin: same %v, cached %v, %d requests, %v", again.Value.Equal(first.Value), again.Cached, tokenRequests(f.srv), err)
	}
	f.clock.set(start.Add(55 * time.Minute))
	fresh, err := f.ref.AccessToken(t.Context(), 1, rt)
	if err != nil || fresh.Value.Equal(first.Value) || tokenRequests(f.srv) != 2 || fresh.Cached {
		t.Fatalf("at the margin: new %v, %d requests, %v", !fresh.Value.Equal(first.Value), tokenRequests(f.srv), err)
	}
	// Google does not rotate: nothing was stored.
	if f.store.swaps != 0 || !f.store.get(1).Equal(rt) {
		t.Errorf("store: %d swaps", f.store.swaps)
	}
	// Another account has its own cache.
	rt2 := oauth.NewSecret(f.srv.GrantRefreshToken(""))
	if _, err := f.ref.AccessToken(t.Context(), 2, rt2); err != nil || tokenRequests(f.srv) != 3 {
		t.Errorf("second account: %d requests, %v", tokenRequests(f.srv), err)
	}
	// Forget drops the cache.
	f.ref.Forget(1)
	if _, err := f.ref.AccessToken(t.Context(), 1, rt); err != nil || tokenRequests(f.srv) != 4 {
		t.Errorf("after Forget: %d requests, %v", tokenRequests(f.srv), err)
	}
	// A different refresh token (a reconnect) is not served the cache.
	rt3 := oauth.NewSecret(f.srv.GrantRefreshToken(""))
	if _, err := f.ref.AccessToken(t.Context(), 1, rt3); err != nil || tokenRequests(f.srv) != 5 {
		t.Errorf("new grant: %d requests, %v", tokenRequests(f.srv), err)
	}
}

// TestShortLived: a token that lives less than the margin (expires_in=1)
// or has no lifetime is used once, never cached.
func TestShortLived(t *testing.T) {
	for _, seconds := range []int{1, 0} {
		f := newFixture(t, oauth.GoogleProvider())
		f.srv.ExpiresIn(seconds)
		rt := oauth.NewSecret(f.srv.GrantRefreshToken(""))
		for i := 1; i <= 2; i++ {
			if _, err := f.ref.AccessToken(t.Context(), 1, rt); err != nil {
				t.Fatal(err)
			}
			if tokenRequests(f.srv) != i {
				t.Errorf("expires_in=%d, call %d: %d requests", seconds, i, tokenRequests(f.srv))
			}
		}
	}
}

// TestRotation: a rotated refresh token is swapped into the store; the
// cache then serves a caller holding the new one.
func TestRotation(t *testing.T) {
	f := newFixture(t, microsoft(t))
	f.srv.Rotate(true)
	old := oauth.NewSecret(f.srv.GrantRefreshToken(""))
	f.store.set(7, old)

	at, err := f.ref.AccessToken(t.Context(), 7, old)
	if err != nil {
		t.Fatal(err)
	}
	stored := f.store.get(7)
	if f.store.swaps != 1 || stored.Equal(old) || !strings.HasPrefix(stored.Reveal(), oauthtest.RefreshMarker) || !f.srv.Valid(stored.Reveal()) {
		t.Fatalf("store after rotation: %d swaps, changed %v", f.store.swaps, !stored.Equal(old))
	}
	again, err := f.ref.AccessToken(t.Context(), 7, stored)
	if err != nil || !again.Value.Equal(at.Value) || tokenRequests(f.srv) != 1 {
		t.Errorf("cache with the new token: %d requests, %v", tokenRequests(f.srv), err)
	}
	if !strings.Contains(f.logs.String(), "stored the rotated refresh token") || !strings.Contains(f.logs.String(), "account=7") {
		t.Errorf("log: %s", f.logs.String())
	}
}

// TestLostSwap: another process rotated first; its value stays, and the
// cache belongs to it.
func TestLostSwap(t *testing.T) {
	f := newFixture(t, microsoft(t))
	f.srv.Rotate(true)
	old := oauth.NewSecret(f.srv.GrantRefreshToken(""))
	theirs := oauth.NewSecret(f.srv.GrantRefreshToken(""))
	f.store.set(3, theirs)

	at, err := f.ref.AccessToken(t.Context(), 3, old)
	if err != nil {
		t.Fatal(err)
	}
	if f.store.swaps != 0 || !f.store.get(3).Equal(theirs) {
		t.Fatalf("a lost swap changed the store: %d swaps", f.store.swaps)
	}
	if got, err := f.ref.AccessToken(t.Context(), 3, theirs); err != nil || !got.Value.Equal(at.Value) || tokenRequests(f.srv) != 1 {
		t.Errorf("cache for the stored value: %d requests, %v", tokenRequests(f.srv), err)
	}
	if !strings.Contains(f.logs.String(), "kept it") {
		t.Errorf("log: %s", f.logs.String())
	}
}

// TestStoreFailure: a store that fails after a rotation fails the call and
// caches nothing.
func TestStoreFailure(t *testing.T) {
	f := newFixture(t, microsoft(t))
	f.srv.Rotate(true)
	old := oauth.NewSecret(f.srv.GrantRefreshToken(""))
	f.store.set(1, old)
	f.store.err = errors.New("database down")
	if _, err := f.ref.AccessToken(t.Context(), 1, old); err == nil || err.Error() != "database down" {
		t.Fatalf("store failure: %v", err)
	}
	f.store.err = nil
	if _, err := f.ref.AccessToken(t.Context(), 1, old); err != nil || tokenRequests(f.srv) != 2 || f.store.swaps != 1 {
		t.Errorf("after the failure: %d requests, %d swaps, %v", tokenRequests(f.srv), f.store.swaps, err)
	}
}

// TestConcurrentRefresh: two callers of one account; the second waits for
// the first's refresh and takes its token, so one request rotates once.
// The fake holds the first caller's request (Signal) until the second
// waits at the lock.
func TestConcurrentRefresh(t *testing.T) {
	f := newFixture(t, microsoft(t))
	f.srv.Rotate(true)
	old := oauth.NewSecret(f.srv.GrantRefreshToken(""))
	f.store.set(5, old)
	requests := make(chan oauthtest.Request)
	f.srv.Signal(requests)
	// A request still held when the test fails is let go, so the server
	// can close.
	t.Cleanup(func() {
		go func() {
			for range requests {
			}
		}()
	})
	waiting := make(chan struct{}, 2)
	oauth.SetWaitingHook(f.ref, func() { waiting <- struct{}{} })

	type result struct {
		at  oauth.AccessToken
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			at, err := f.ref.AccessToken(t.Context(), 5, old)
			results <- result{at, err}
		}()
	}
	limit := time.NewTimer(testwait.Limit(t))
	defer limit.Stop()
	select {
	case <-waiting:
	case <-limit.C:
		t.Fatal("no caller waited for the other's refresh")
	}
	select {
	case r := <-requests:
		if r.Endpoint != "token" || r.GrantType != "refresh_token" {
			t.Errorf("request %+v", r)
		}
	case <-limit.C:
		t.Fatal("no request")
	}
	f.srv.Signal(nil)
	var tokens []oauth.AccessToken
	for range 2 {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatal(r.err)
			}
			tokens = append(tokens, r.at)
		case <-limit.C:
			t.Fatal("a caller hangs")
		}
	}
	if !tokens[0].Value.Equal(tokens[1].Value) || tokenRequests(f.srv) != 1 || f.store.swaps != 1 {
		t.Errorf("same token %v, %d requests, %d swaps", tokens[0].Value.Equal(tokens[1].Value), tokenRequests(f.srv), f.store.swaps)
	}
}

// gateTransport signals each request on entered and holds it until gate
// is closed.
type gateTransport struct {
	entered chan struct{}
	gate    chan struct{}
	next    http.RoundTripper
}

func (g *gateTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	g.entered <- struct{}{}
	<-g.gate
	return g.next.RoundTrip(r)
}

// TestWaitGivesUp: a caller waiting for another's refresh returns when its
// context ends; the other's refresh goes on.
func TestWaitGivesUp(t *testing.T) {
	f := newFixture(t, oauth.GoogleProvider())
	gt := &gateTransport{entered: make(chan struct{}, 2), gate: make(chan struct{}), next: f.client.HTTPClient.Transport}
	hc := *f.client.HTTPClient
	hc.Transport = gt
	f.client.HTTPClient = &hc
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(gt.gate) }) })
	waiting := make(chan struct{}, 1)
	oauth.SetWaitingHook(f.ref, func() { waiting <- struct{}{} })
	rt := oauth.NewSecret(f.srv.GrantRefreshToken(""))

	limit := time.NewTimer(testwait.Limit(t))
	defer limit.Stop()
	wait := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-limit.C:
			t.Fatal(what)
		}
	}
	result := func(what string, ch <-chan error) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-limit.C:
			t.Fatal(what)
			return nil
		}
	}

	first := make(chan error, 1)
	go func() {
		_, err := f.ref.AccessToken(t.Context(), 1, rt)
		first <- err
	}()
	wait("the first caller sent no request", gt.entered) // it holds the lock
	ctx, cancel := context.WithCancel(t.Context())
	second := make(chan error, 1)
	go func() {
		_, err := f.ref.AccessToken(ctx, 1, rt)
		second <- err
	}()
	wait("the second caller did not wait", waiting)
	cancel()
	if err := result("the second caller did not give up", second); !errors.Is(err, context.Canceled) {
		t.Errorf("second caller: %v", err)
	}
	once.Do(func() { close(gt.gate) })
	if err := result("the first caller hangs", first); err != nil {
		t.Errorf("first caller: %v", err)
	}
	if tokenRequests(f.srv) != 1 {
		t.Errorf("%d requests", tokenRequests(f.srv))
	}
}

// TestErrorClasses: every answer of the table in keepia/archive#3, the
// network error and the timeout, by errors.Is and ClassOf.
func TestErrorClasses(t *testing.T) {
	cases := []struct {
		code   string
		status int
		class  oauth.Class
		is     error
		text   string
	}{
		{"invalid_grant", 0, oauth.ClassGrantRefused, oauth.ErrGrantRefused, "invalid_grant"},
		{"interaction_required", 0, oauth.ClassGrantRefused, oauth.ErrGrantRefused, "interaction_required"},
		{"consent_required", 0, oauth.ClassGrantRefused, oauth.ErrGrantRefused, "consent_required"},
		{"invalid_client", 0, oauth.ClassConfig, oauth.ErrConfig, "invalid_client"},
		{"unauthorized_client", 0, oauth.ClassConfig, oauth.ErrConfig, "unauthorized_client"},
		{"invalid_scope", 0, oauth.ClassConfig, oauth.ErrConfig, "invalid_scope"},
		{"invalid_request", 0, oauth.ClassConfig, oauth.ErrConfig, "invalid_request"},
		{"invalid_resource", 0, oauth.ClassConfig, oauth.ErrConfig, "invalid_resource"},
		{"temporarily_unavailable", 503, oauth.ClassFailure, oauth.ErrFailure, "temporarily_unavailable"},
		{"server_error", 500, oauth.ClassFailure, oauth.ErrFailure, "server_error"},
		{"", 503, oauth.ClassFailure, oauth.ErrFailure, "HTTP 503"},
		{"", 500, oauth.ClassFailure, oauth.ErrFailure, "HTTP 500"},
	}
	for _, c := range cases {
		f := newFixture(t, microsoft(t))
		rt := oauth.NewSecret(f.srv.GrantRefreshToken(""))
		f.srv.Fail(c.code, c.status)
		_, err := f.ref.AccessToken(t.Context(), 1, rt)
		e, ok := errors.AsType[*oauth.Error](err)
		if !ok || e.Class != c.class || oauth.ClassOf(err) != c.class || !errors.Is(err, c.is) ||
			!strings.Contains(err.Error(), c.text) || !strings.HasPrefix(err.Error(), "Microsoft token endpoint: "+c.class.String()) {
			t.Errorf("%s/%d: %v (class %v)", c.code, c.status, err, oauth.ClassOf(err))
			continue
		}
		for _, other := range []error{oauth.ErrGrantRefused, oauth.ErrConfig, oauth.ErrFailure} {
			if !errors.Is(other, c.is) && errors.Is(err, other) {
				t.Errorf("%s: also %v", c.code, other)
			}
		}
		// A failure caches nothing: the next call asks again.
		f.srv.Fail("", 0)
		if _, err := f.ref.AccessToken(t.Context(), 1, rt); err != nil || tokenRequests(f.srv) != 2 {
			t.Errorf("%s: after the failure %d requests, %v", c.code, tokenRequests(f.srv), err)
		}
	}

	// A revoked grant is invalid_grant from the fake itself.
	f := newFixture(t, oauth.GoogleProvider())
	rt := f.srv.GrantRefreshToken("")
	f.srv.RevokeGrant(rt)
	if _, err := f.ref.AccessToken(t.Context(), 1, oauth.NewSecret(rt)); oauth.ClassOf(err) != oauth.ClassGrantRefused {
		t.Errorf("revoked grant: %v", err)
	}
	// No refresh token at all.
	if _, err := f.ref.AccessToken(t.Context(), 1, oauth.Secret{}); !errors.Is(err, oauth.ErrGrantRefused) || tokenRequests(f.srv) != 1 {
		t.Errorf("no refresh token: %v", err)
	}

	// Network error: the endpoint is gone.
	f.srv.Close()
	_, err := f.ref.AccessToken(t.Context(), 1, oauth.NewSecret(rt))
	if !errors.Is(err, oauth.ErrFailure) || oauth.ClassOf(err) != oauth.ClassFailure || strings.Contains(err.Error(), f.srv.URL) {
		t.Errorf("network error: %v", err)
	}
	if oauth.ClassOf(errors.New("other")) != oauth.ClassFailure || oauth.ClassOf(nil) != 0 {
		t.Error("ClassOf of other errors")
	}
}

// deadlineTransport records the deadline of each request's context.
type deadlineTransport struct {
	mu        sync.Mutex
	deadlines []time.Time
	next      http.RoundTripper
}

func (d *deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	dl, ok := r.Context().Deadline()
	d.mu.Lock()
	if ok {
		d.deadlines = append(d.deadlines, dl)
	} else {
		d.deadlines = append(d.deadlines, time.Time{})
	}
	d.mu.Unlock()
	return d.next.RoundTrip(r)
}

// TestTimeouts: the token requests (refresh and exchange) run under a 30 s
// deadline, the revoke
// request under 10 s; a request past its deadline is an ordinary failure.
func TestTimeouts(t *testing.T) {
	f := newFixture(t, oauth.GoogleProvider())
	rec := &deadlineTransport{next: f.client.HTTPClient.Transport}
	hc := *f.client.HTTPClient
	hc.Transport = rec
	f.client.HTTPClient = &hc
	rt := oauth.NewSecret(f.srv.GrantRefreshToken(""))

	verifier := oauth.NewVerifier()
	code, _ := signIn(t, f.client, "s", verifier)

	before := time.Now()
	if _, err := f.client.Refresh(t.Context(), rt); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Exchange(t.Context(), code, verifier); err != nil {
		t.Fatal(err)
	}
	if err := f.client.Revoke(t.Context(), rt); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	if len(rec.deadlines) != 3 {
		t.Fatalf("%d requests", len(rec.deadlines))
	}
	for i, want := range []time.Duration{oauth.TokenTimeout, oauth.TokenTimeout, oauth.RevokeTimeout} {
		dl := rec.deadlines[i]
		if dl.Before(before.Add(want)) || dl.After(after.Add(want)) {
			t.Errorf("request %d: deadline %v after the start, want %v", i, dl.Sub(before), want)
		}
	}
	if oauth.TokenTimeout != 30*time.Second || oauth.RevokeTimeout != 10*time.Second {
		t.Error("timeouts changed")
	}

	f.client.Timeout = time.Nanosecond // already over when the request starts
	_, err := f.client.Refresh(t.Context(), rt)
	if !errors.Is(err, oauth.ErrFailure) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("past the deadline: %v", err)
	}
}

func TestRevoke(t *testing.T) {
	f := newFixture(t, oauth.GoogleProvider())
	rt := f.srv.GrantRefreshToken("")
	if err := f.client.Revoke(t.Context(), oauth.NewSecret(rt)); err != nil {
		t.Fatal(err)
	}
	if got := f.srv.Revoked(); len(got) != 1 || got[0] != rt || f.srv.Valid(rt) {
		t.Errorf("revoked: %d calls, still valid %v", len(got), f.srv.Valid(rt))
	}
	// A second revoke of the same token is refused (invalid_token): an
	// ordinary failure.
	if err := f.client.Revoke(t.Context(), oauth.NewSecret(rt)); !errors.Is(err, oauth.ErrFailure) || !strings.Contains(err.Error(), "revoke endpoint") {
		t.Errorf("second revoke: %v", err)
	}
	// Microsoft has no revoke endpoint.
	ms := oauth.NewClient(microsoft(t), "id", oauth.NewSecret("s"), "https://archive.example")
	if err := ms.Revoke(t.Context(), oauth.NewSecret(rt)); !errors.Is(err, oauth.ErrNoRevoke) {
		t.Errorf("Microsoft revoke: %v", err)
	}
	if ms.RedirectURL != "https://archive.example/oauth/callback" {
		t.Errorf("redirect URL %q", ms.RedirectURL)
	}
}

// TestNoSecretInOutput is the marker test: no client secret, refresh
// token, access token, code or verifier, and nothing of a raw error body,
// in any error, log line or fmt output of the values involved, also when
// the provider echoes them, as they are or form-encoded (the fake's values
// hold "/" and "+"), in its error description or its error code, at the
// token and the revoke endpoint.
func TestNoSecretInOutput(t *testing.T) {
	f := newFixture(t, microsoft(t))
	f.srv.Rotate(true)
	f.srv.Echo(true)
	var out []string
	add := func(vs ...any) {
		for _, v := range vs {
			for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
				out = append(out, fmt.Sprintf(verb, v))
			}
		}
	}
	verifier := oauth.NewVerifier()
	code, _ := signIn(t, f.client, "s", verifier)
	tok, err := f.client.Exchange(t.Context(), code, verifier)
	if err != nil {
		t.Fatal(err)
	}
	add(f.client, *f.client, tok, *tok, verifier, f.ref)
	if _, err := json.Marshal(tok); err == nil {
		t.Error("a token was encoded as JSON")
	}

	f.store.set(1, tok.RefreshToken)
	at, err := f.ref.AccessToken(t.Context(), 1, tok.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	add(at, f.store.get(1), f.ref)
	slog.New(slog.NewJSONHandler(f.logs, nil)).Info("values", "token", tok.AccessToken, "refresh", tok.RefreshToken, "at", at.Value)

	// Errors with the request's secrets echoed back.
	code, _ = signIn(t, f.client, "s", verifier)
	_, err = f.client.Exchange(t.Context(), code, oauth.NewVerifier())
	add(err)
	for _, c := range []string{"invalid_grant", "invalid_client", "temporarily_unavailable", ""} {
		f.srv.Fail(c, 503)
		f.ref.Forget(1)
		_, err := f.ref.AccessToken(t.Context(), 1, f.store.get(1))
		if err == nil {
			t.Fatalf("%q: no error", c)
		}
		add(err)
	}
	// A provider that puts the refresh token into the error code, as it
	// is and form-encoded.
	for _, c := range []string{"invalid_grant " + f.store.get(1).Reveal(), "invalid_grant " + url.QueryEscape(f.store.get(1).Reveal())} {
		f.srv.Fail(c, 400)
		f.ref.Forget(1)
		_, err := f.ref.AccessToken(t.Context(), 1, f.store.get(1))
		if err == nil {
			t.Fatal("echo in the code: no error")
		}
		add(err)
	}
	f.srv.Fail("", 0)
	wrong := *f.client
	wrong.ClientSecret = oauth.NewSecret(oauthtest.SecretMarker + "wrong-one")
	_, err = wrong.Refresh(t.Context(), f.store.get(1))
	add(err, wrong)
	err = f.client.Revoke(t.Context(), oauth.NewSecret(oauthtest.RefreshMarker+"unknown"))
	add(err)
	f.srv.Close()
	_, err = f.ref.AccessToken(t.Context(), 1, f.store.get(1))
	add(err)
	out = append(out, f.logs.String())

	all := strings.Join(out, "\n")
	for _, marker := range []string{oauthtest.AccessMarker, oauthtest.RefreshMarker, oauthtest.CodeMarker, oauthtest.SecretMarker, oauthtest.BodyMarker,
		verifier.Reveal(), f.srv.ClientSecret} {
		if i := strings.Index(all, marker); i >= 0 {
			t.Errorf("%q in the output: …%s…", marker, all[max(0, i-80):min(len(all), i+80)])
		}
	}
	if !strings.Contains(all, "[redacted]") {
		t.Error("no redacted value in the output: the test looks at nothing")
	}
}

func TestSecret(t *testing.T) {
	s := oauth.NewSecret("value-SECRET")
	if s.Reveal() != "value-SECRET" || s.IsZero() || !s.Equal(oauth.NewSecret("value-SECRET")) || s.Equal(oauth.NewSecret("other")) {
		t.Error("Secret basics")
	}
	var zero oauth.Secret
	if !zero.IsZero() || !oauth.NewSecret("").IsZero() || zero.Reveal() != "" || zero.String() != "" || !zero.Equal(oauth.NewSecret("")) {
		t.Error("empty secret")
	}
	type holder struct {
		hidden oauth.Secret
		Shown  oauth.Secret
	}
	h := holder{hidden: s, Shown: s}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		for _, v := range []any{s, &s, h, &h, []oauth.Secret{s}, map[string]oauth.Secret{"k": s}} {
			if got := fmt.Sprintf(verb, v); strings.Contains(got, "SECRET") || strings.Contains(got, fmt.Sprintf("%x", "value-SECRET")) {
				t.Errorf("%s of %T: %s", verb, v, got)
			}
		}
	}
	if _, err := json.Marshal(h); err == nil {
		t.Error("JSON encoded a secret")
	}
	if b, err := s.MarshalText(); err == nil || b != nil {
		t.Error("MarshalText")
	}
}

// TestDefaultClientNoRedirect: the default HTTP client (HTTPClient nil, the
// production path) follows no redirect, so a 307 from the token or revoke
// endpoint does not re-post the credentials to another server. Both
// servers are local.
func TestDefaultClientNoRedirect(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"at-SECRET-redirected","token_type":"Bearer","expires_in":3600}`)
	}))
	t.Cleanup(target.Close)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(front.Close)
	p := oauth.GoogleProvider()
	p.TokenURL, p.RevokeURL = front.URL+"/token", front.URL+"/revoke"
	c := oauth.NewClient(p, "id", oauth.NewSecret("cs-SECRET-redirect"), "https://archive.example")
	if c.HTTPClient != nil {
		t.Fatal("NewClient set an HTTP client")
	}
	_, err := c.Refresh(t.Context(), oauth.NewSecret("rt-SECRET-redirect"))
	if !errors.Is(err, oauth.ErrFailure) || !strings.Contains(err.Error(), "HTTP 307") {
		t.Errorf("refresh: %v", err)
	}
	_, err = c.Exchange(t.Context(), "code-SECRET-redirect", oauth.NewVerifier())
	if !errors.Is(err, oauth.ErrFailure) || !strings.Contains(err.Error(), "HTTP 307") {
		t.Errorf("exchange: %v", err)
	}
	err = c.Revoke(t.Context(), oauth.NewSecret("rt-SECRET-redirect"))
	if !errors.Is(err, oauth.ErrFailure) || !strings.Contains(err.Error(), "HTTP 307") {
		t.Errorf("revoke: %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the redirect target got %d requests", n)
	}
}

// TestForgetDuringRefresh: a refresh that runs across Forget does not fill
// the cache; the next call refreshes again. The refresh is held in a
// gating transport while Forget runs.
func TestForgetDuringRefresh(t *testing.T) {
	f := newFixture(t, oauth.GoogleProvider())
	gt := &gateTransport{entered: make(chan struct{}, 2), gate: make(chan struct{}), next: f.client.HTTPClient.Transport}
	hc := *f.client.HTTPClient
	hc.Transport = gt
	f.client.HTTPClient = &hc
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(gt.gate) }) })
	rt := oauth.NewSecret(f.srv.GrantRefreshToken(""))

	limit := time.NewTimer(testwait.Limit(t))
	defer limit.Stop()
	done := make(chan error, 1)
	go func() {
		_, err := f.ref.AccessToken(t.Context(), 1, rt)
		done <- err
	}()
	select {
	case <-gt.entered:
	case <-limit.C:
		t.Fatal("no request")
	}
	f.ref.Forget(1)
	once.Do(func() { close(gt.gate) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-limit.C:
		t.Fatal("the refresh hangs")
	}
	if _, err := f.ref.AccessToken(t.Context(), 1, rt); err != nil || tokenRequests(f.srv) != 2 {
		t.Errorf("after Forget during a refresh: %d requests, %v", tokenRequests(f.srv), err)
	}
	// Without Forget the cache is filled: the third call is served from it.
	if _, err := f.ref.AccessToken(t.Context(), 1, rt); err != nil || tokenRequests(f.srv) != 2 {
		t.Errorf("cache: %d requests, %v", tokenRequests(f.srv), err)
	}
}

// TestDescriptionShortened: an error description is cut to 200 characters
// (not bytes) plus an ellipsis.
func TestDescriptionShortened(t *testing.T) {
	f := newFixture(t, oauth.GoogleProvider())
	f.srv.Describe(strings.Repeat("ä", 300))
	f.srv.Fail("invalid_grant", 0)
	_, err := f.client.Refresh(t.Context(), oauth.NewSecret(f.srv.GrantRefreshToken("")))
	e, ok := errors.AsType[*oauth.Error](err)
	if !ok {
		t.Fatalf("not an *oauth.Error: %v", err)
	}
	want := strings.Repeat("ä", 200) + "…"
	if e.Description != want || !strings.HasSuffix(err.Error(), "(invalid_grant: "+want+")") {
		t.Errorf("description of %d characters: %v", utf8.RuneCountInString(e.Description), err)
	}
}

// TestUnusableAnswer: a 200 answer the library cannot use (no access
// token, not JSON) is an ordinary failure whose message does not quote
// the answer.
func TestUnusableAnswer(t *testing.T) {
	answers := []string{
		`{"refresh_token":"rt-SECRET-answer","token_type":"Bearer"}`,
		`at-SECRET-answer rt-SECRET-answer`,
	}
	var answer atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer.Load().(string))
	}))
	t.Cleanup(srv.Close)
	p := oauth.GoogleProvider()
	p.TokenURL = srv.URL + "/token"
	c := oauth.NewClient(p, "id", oauth.NewSecret("cs-SECRET-x"), "https://archive.example")
	c.HTTPClient = srv.Client()
	for _, a := range answers {
		answer.Store(a)
		_, err := c.Refresh(t.Context(), oauth.NewSecret("rt-SECRET-x"))
		if !errors.Is(err, oauth.ErrFailure) || !strings.HasSuffix(err.Error(), "(unusable answer)") || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("answer %s: %v", a, err)
		}
	}
}

// TestEmptyRefreshTokenNotServed: when a lost swap finds the stored token
// cleared, a later caller without a refresh token is refused, not served
// the cached access token.
func TestEmptyRefreshTokenNotServed(t *testing.T) {
	f := newFixture(t, microsoft(t))
	f.srv.Rotate(true)
	old := oauth.NewSecret(f.srv.GrantRefreshToken(""))
	f.store.set(1, oauth.Secret{}) // cleared meanwhile
	if _, err := f.ref.AccessToken(t.Context(), 1, old); err != nil {
		t.Fatal(err)
	}
	if !f.store.get(1).IsZero() {
		t.Fatal("the lost swap changed the store")
	}
	if _, err := f.ref.AccessToken(t.Context(), 1, oauth.Secret{}); !errors.Is(err, oauth.ErrGrantRefused) || tokenRequests(f.srv) != 1 {
		t.Errorf("no refresh token: %d requests, %v", tokenRequests(f.srv), err)
	}
}

// TestExchangeIdentity: an exchange reads who signed in from the
// id_token: Google's sub, Microsoft's tid/oid, the email claim or else
// preferred_username, and whether the email is verified.
func TestExchangeIdentity(t *testing.T) {
	g := newFixture(t, oauth.GoogleProvider())
	g.srv.Identity(map[string]any{"sub": "g-123", "email": "Kim@Example.com", "email_verified": true})
	verifier := oauth.NewVerifier()
	code, _ := signIn(t, g.client, "state-g", verifier)
	tok, err := g.client.Exchange(t.Context(), code, verifier)
	if err != nil {
		t.Fatal(err)
	}
	if id := tok.Identity; id == nil || id.Subject != "g-123" || id.Username() != "Kim@Example.com" || !id.EmailVerified {
		t.Fatalf("Google identity: %+v", tok.Identity)
	}

	m := newFixture(t, microsoft(t))
	// A work account without an email claim; sub is ignored for Microsoft.
	m.srv.Identity(map[string]any{"sub": "pairwise", "tid": "t-1", "oid": "o-2", "preferred_username": "kim@contoso.example"})
	code, _ = signIn(t, m.client, "state-m", verifier)
	tok, err = m.client.Exchange(t.Context(), code, verifier)
	if err != nil {
		t.Fatal(err)
	}
	if id := tok.Identity; id == nil || id.Subject != "t-1/o-2" || id.Username() != "kim@contoso.example" || id.EmailVerified {
		t.Fatalf("Microsoft identity: %+v", tok.Identity)
	}

	// Without the profile scope Microsoft's id_token has no oid (nor
	// preferred_username), so the preset needs it.
	noProfile := microsoft(t)
	noProfile.Scopes = slices.DeleteFunc(slices.Clone(noProfile.Scopes), func(s string) bool { return s == "profile" })
	np := newFixture(t, noProfile)
	np.srv.Identity(map[string]any{"sub": "pairwise", "tid": "t-1", "oid": "o-2", "preferred_username": "kim@contoso.example"})
	code, _ = signIn(t, np.client, "state-np", verifier)
	if tok, err := np.client.Exchange(t.Context(), code, verifier); !errors.Is(err, oauth.ErrFailure) || tok != nil || !strings.Contains(err.Error(), "id_token") {
		t.Errorf("Microsoft without the profile scope: %v %+v", err, tok)
	}

	// No usable identity: refused, nothing of the answer kept.
	for _, claims := range []map[string]any{nil, {"email": "kim@contoso.example"}, {"tid": "t-1"}, {"tid": "t/1", "oid": "o"}} {
		m.srv.Identity(claims)
		code, _ = signIn(t, m.client, "state-x", verifier)
		tok, err := m.client.Exchange(t.Context(), code, verifier)
		if !errors.Is(err, oauth.ErrFailure) || tok != nil || !strings.Contains(err.Error(), "id_token") {
			t.Errorf("claims %v: %v %+v", claims, err, tok)
		}
		if err != nil && strings.Contains(err.Error(), "SECRET-") {
			t.Errorf("claims %v: the error holds a secret: %v", claims, err)
		}
	}
}

// TestExchangeWithoutRefreshToken: an exchange whose answer has no
// refresh token is refused; an account could not sync with it.
func TestExchangeWithoutRefreshToken(t *testing.T) {
	f := newFixture(t, oauth.GoogleProvider())
	f.srv.NoRefreshToken(true)
	verifier := oauth.NewVerifier()
	code, _ := signIn(t, f.client, "state-1", verifier)
	tok, err := f.client.Exchange(t.Context(), code, verifier)
	if !errors.Is(err, oauth.ErrFailure) || tok != nil || !strings.Contains(err.Error(), "no refresh token") || strings.Contains(err.Error(), "SECRET-") {
		t.Fatalf("exchange: %v %+v", err, tok)
	}
	f.srv.NoRefreshToken(false)
	code, _ = signIn(t, f.client, "state-2", verifier)
	if tok, err := f.client.Exchange(t.Context(), code, verifier); err != nil || tok.RefreshToken.IsZero() {
		t.Fatalf("with a refresh token: %v", err)
	}
}

// TestGrantScope: the fake grants a narrower scope when told, as Google's
// granular consent does; HasScope then misses the IMAP scope.
func TestGrantScope(t *testing.T) {
	f := newFixture(t, oauth.GoogleProvider())
	f.srv.GrantScope("openid email")
	verifier := oauth.NewVerifier()
	code, _ := signIn(t, f.client, "state-1", verifier)
	tok, err := f.client.Exchange(t.Context(), code, verifier)
	if err != nil {
		t.Fatal(err)
	}
	if tok.HasScope(f.client.Provider.IMAPScope) || !tok.HasScope("email") {
		t.Fatalf("scope %q", tok.Scope)
	}
}
