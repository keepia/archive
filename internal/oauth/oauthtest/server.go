// Package oauthtest has a fake OAuth2 provider for tests: an
// authorization endpoint, a token endpoint and a revoke endpoint on a local
// httptest server. Tests and tools/demo (NewHandler) import it; the server
// never does (cmd/keepia-archive, TestNoFakesInTheServer).
package oauthtest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/keepia/archive/internal/oauth"
)

// Markers every value the fake issues starts with, so leak tests find them
// in any output. Refresh tokens, codes and the client secret also hold
// "/" and "+" (as Google's do), so their form encoding differs from the
// value.
const (
	AccessMarker  = "at-SECRET-"
	RefreshMarker = "rt-SECRET-"
	CodeMarker    = "code-SECRET-"
	// SecretMarker starts the client secret of New.
	SecretMarker = "cs-SECRET-"
	// BodyMarker is in the body of every error answer outside the JSON
	// fields, so a test sees whether a message quotes the raw body.
	BodyMarker = "body-SECRET-"
)

// Request is one request the fake answered.
type Request struct {
	// Endpoint is "authorize", "token" or "revoke".
	Endpoint string
	// GrantType is the token request's grant_type.
	GrantType string
}

// Server is a fake OAuth2 provider. Like Microsoft and Google it checks the
// client ID and secret (form parameters or HTTP Basic), the redirect URI
// (registered, and the same as in the authorization request) and the PKCE
// verifier against the S256 challenge; codes are used once. By default it
// keeps the refresh token on refresh (as Google does); Rotate makes it
// issue a new one each time and keep the old one valid (as Microsoft
// does). Like Microsoft, it leaves oid, preferred_username and name out of
// a Microsoft-style id_token (one with a tid claim) unless the
// authorization request asked for the profile scope.
type Server struct {
	// URL is the base URL; the endpoints are URL+"/authorize", "/token"
	// and "/revoke".
	URL          string
	ClientID     string
	ClientSecret string
	// RedirectURI is the registered redirect URI.
	RedirectURI string

	srv *httptest.Server

	mu        sync.Mutex
	codes     map[string]codeGrant
	refresh   map[string]refreshGrant
	rotate    bool
	errCode   string
	errStatus int
	errDesc   string
	echo      bool
	expiresIn int
	revoked   []string
	requests  []Request
	signal    chan<- Request
	onIssue   func(accessToken string)
	onIssueID func(accessToken string, claims map[string]any)
	n         int
	// identity holds the claims of the id_token of codes issued from now
	// on; grantScope, if set, replaces the requested scope of those codes;
	// noRefresh leaves the refresh token out of code exchanges.
	identity   map[string]any
	grantScope *string
	noRefresh  bool
}

// refreshGrant is what a refresh token grants: the scope, and the identity
// of the sign-in that issued it (nil for GrantRefreshToken).
type refreshGrant struct {
	scope    string
	identity map[string]any
	// noProfile: the sign-in did not ask for the profile scope.
	noProfile bool
}

type codeGrant struct {
	challenge, redirectURI, scope string
	identity                      map[string]any
	noProfile                     bool
}

// profileClaims are the claims of a Microsoft id_token that need the
// profile scope (Microsoft's ID token claims reference).
var profileClaims = []string{"oid", "preferred_username", "name"}

// DefaultIdentity are the claims of the id_token until Identity sets
// others: a mailbox that both Google (sub) and Microsoft (tid, oid) name.
func DefaultIdentity() map[string]any {
	return map[string]any{
		"sub": "google-subject-1", "tid": "tenant-1", "oid": "object-1",
		"email": "kim@example.com", "email_verified": true, "preferred_username": "kim@example.com",
	}
}

// New starts a fake provider with a random client secret and the redirect
// URI https://archive.example/oauth/callback, until the test ends.
func New(t testing.TB) *Server {
	t.Helper()
	s := NewHandler("https://archive.example" + oauth.CallbackPath)
	s.srv = httptest.NewServer(s.Handler())
	s.URL = s.srv.URL
	t.Cleanup(s.srv.Close)
	return s
}

// NewHandler returns a fake provider with a random client secret and the
// registered redirectURI that serves nothing yet: tools/demo serves
// Handler on a listener of its own and sets URL to where it is reachable.
func NewHandler(redirectURI string) *Server {
	return &Server{
		ClientID:     "client-id-" + rand.Text()[:8],
		ClientSecret: SecretMarker + rand.Text() + "/+=",
		RedirectURI:  redirectURI,
		codes:        map[string]codeGrant{},
		refresh:      map[string]refreshGrant{},
		expiresIn:    3600,
		identity:     DefaultIdentity(),
	}
}

// Handler serves the endpoints: GET /authorize, POST /token and POST
// /revoke.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /authorize", s.authorize)
	mux.HandleFunc("POST /token", s.token)
	mux.HandleFunc("POST /revoke", s.revoke)
	return mux
}

// Close stops the server of New: later requests fail with a network error.
func (s *Server) Close() {
	if s.srv != nil {
		s.srv.Close()
	}
}

// Provider returns a provider whose endpoints are the fake's, with the
// scopes of base and its IMAP server (point it at an imaptest server).
func (s *Server) Provider(base oauth.Provider) oauth.Provider {
	p := base
	p.AuthURL, p.TokenURL = s.URL+"/authorize", s.URL+"/token"
	p.RevokeURL = s.URL + "/revoke"
	return p
}

// Client returns an oauth.Client of provider p (see Provider) with the
// fake's credentials and redirect URI.
func (s *Server) Client(p oauth.Provider) *oauth.Client {
	c := &oauth.Client{
		Provider: p, ClientID: s.ClientID, ClientSecret: oauth.NewSecret(s.ClientSecret),
		RedirectURL: s.RedirectURI,
	}
	if s.srv != nil {
		c.HTTPClient = s.srv.Client()
	}
	return c
}

// Identity sets the claims of the id_token that the exchange of codes
// issued from now on answers (nil: no id_token), as signing in as another
// user does.
func (s *Server) Identity(claims map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity = claims
}

// GrantScope makes the codes issued from now on grant scope instead of the
// requested scopes, as a user who unticks a scope on Google's consent page
// does. ResetGrantScope ends it.
func (s *Server) GrantScope(scope string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grantScope = &scope
}

// ResetGrantScope makes codes grant the requested scopes again.
func (s *Server) ResetGrantScope() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grantScope = nil
}

// NoRefreshToken makes code exchanges answer without a refresh token (on),
// as Google does for a sign-in without prompt=consent.
func (s *Server) NoRefreshToken(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noRefresh = on
}

// Rotate makes refreshes issue a new refresh token (on) or keep it (off,
// the default). The old one stays valid either way.
func (s *Server) Rotate(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rotate = on
}

// Fail makes every token request answer the OAuth error code with status
// (0: 400, or 401 for invalid_client) until Fail(""). A code of "" with a
// status answers that status with a non-JSON body (like a 5xx page).
func (s *Server) Fail(code string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errCode, s.errStatus = code, status
}

// Describe sets the description of the failures Fail injects (default
// "injected failure").
func (s *Server) Describe(desc string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errDesc = desc
}

// Echo makes error descriptions of the token and revoke endpoints quote
// the secrets the request sent (client secret, refresh token, code,
// verifier, revoked token) and the raw, form-encoded request body, as a
// careless provider might.
func (s *Server) Echo(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.echo = on
}

// ExpiresIn sets the access token lifetime in seconds (default 3600; 0
// sends none).
func (s *Server) ExpiresIn(seconds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expiresIn = seconds
}

// Signal sends each request on ch before it is answered; the handler
// waits until the test receives it, so a test can hold a request. nil
// stops it.
func (s *Server) Signal(ch chan<- Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.signal = ch
}

// OnIssue calls f with every access token the fake issues, before the
// answer is sent, so a test can grant it at a fake IMAP server
// (imaptest.XOAUTH2Server.Grant), as a provider's IMAP server accepts the
// provider's tokens. nil stops it.
func (s *Server) OnIssue(f func(accessToken string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onIssue = f
}

// OnIssueIdentity is OnIssue with the claims of the sign-in whose grant
// the token belongs to (nil for a token of GrantRefreshToken), so a test
// can grant it to that mailbox only. nil stops it.
func (s *Server) OnIssueIdentity(f func(accessToken string, claims map[string]any)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onIssueID = f
}

// Requests returns the requests answered so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Revoked returns the tokens revoked so far.
func (s *Server) Revoked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.revoked...)
}

// GrantRefreshToken issues a valid refresh token for scope (empty: none),
// as after a sign-in.
func (s *Server) GrantRefreshToken(scope string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newRefresh(refreshGrant{scope: scope})
}

// RevokeGrant makes refresh token rt invalid, as a user revoking consent
// does: a refresh with it answers invalid_grant.
func (s *Server) RevokeGrant(rt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.refresh, rt)
}

// Valid reports whether refresh token rt is valid.
func (s *Server) Valid(rt string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.refresh[rt]
	return ok
}

func (s *Server) newRefresh(g refreshGrant) string {
	s.n++
	rt := RefreshMarker + "1//" + strconv.Itoa(s.n) + "-" + rand.Text() + "+"
	s.refresh[rt] = g
	return rt
}

// note records r and, with a signal channel, waits until the test takes it.
func (s *Server) note(r Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r)
	ch := s.signal
	s.mu.Unlock()
	if ch != nil {
		ch <- r
	}
}

// authorize is the authorization endpoint: the user consents at once. It
// checks the request as a provider does and redirects to the redirect URI
// with a code and the state.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	s.note(Request{Endpoint: "authorize"})
	q := r.URL.Query()
	switch {
	case q.Get("client_id") != s.ClientID:
		http.Error(w, "unknown client", http.StatusBadRequest)
		return
	case q.Get("redirect_uri") != s.RedirectURI:
		http.Error(w, "redirect URI not registered", http.StatusBadRequest)
		return
	case q.Get("response_type") != "code":
		http.Error(w, "response_type must be code", http.StatusBadRequest)
		return
	case q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		http.Error(w, "PKCE with S256 required", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.n++
	code := CodeMarker + "4/" + strconv.Itoa(s.n) + "-" + rand.Text() + "+"
	scope := q.Get("scope")
	noProfile := !slices.Contains(strings.Fields(scope), "profile")
	if s.grantScope != nil {
		scope = *s.grantScope
	}
	s.codes[code] = codeGrant{challenge: q.Get("code_challenge"), redirectURI: q.Get("redirect_uri"), scope: scope, identity: s.identity, noProfile: noProfile}
	s.mu.Unlock()
	// The registered URI, checked equal above.
	back := s.RedirectURI + "?" + url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
	http.Redirect(w, r, back, http.StatusFound)
}

// readForm parses the request's form and returns its raw body.
func readForm(r *http.Request) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		return "", err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	return string(raw), r.ParseForm()
}

// token is the token endpoint.
func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	raw, err := readForm(r)
	if err != nil {
		s.fail(w, "invalid_request", 0, "bad form", nil)
		return
	}
	grant := r.PostForm.Get("grant_type")
	s.note(Request{Endpoint: "token", GrantType: grant})
	sent := []string{r.PostForm.Get("client_secret"), r.PostForm.Get("refresh_token"), r.PostForm.Get("code"), r.PostForm.Get("code_verifier"), raw}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.echo {
		sent = nil
	}
	if s.errCode != "" || s.errStatus != 0 {
		desc := s.errDesc
		if desc == "" {
			desc = "injected failure"
		}
		s.fail(w, s.errCode, s.errStatus, desc, sent)
		return
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != s.ClientID || subtle.ConstantTimeCompare([]byte(secret), []byte(s.ClientSecret)) != 1 {
		s.fail(w, "invalid_client", 0, "client authentication failed", sent)
		return
	}
	switch grant {
	case "authorization_code":
		code := r.PostForm.Get("code")
		g, ok := s.codes[code]
		delete(s.codes, code) // used once, also when refused
		switch {
		case !ok:
			s.fail(w, "invalid_grant", 0, "unknown or used code", sent)
		case r.PostForm.Get("redirect_uri") != g.redirectURI:
			s.fail(w, "invalid_grant", 0, "redirect_uri does not match the authorization request", sent)
		case !verifierMatches(r.PostForm.Get("code_verifier"), g.challenge):
			s.fail(w, "invalid_grant", 0, "PKCE verification failed", sent)
		default:
			grant := refreshGrant{scope: g.scope, identity: g.identity, noProfile: g.noProfile}
			rt := ""
			if !s.noRefresh {
				rt = s.newRefresh(grant)
			}
			s.issueWith(w, rt, grant, true)
		}
	case "refresh_token":
		rt := r.PostForm.Get("refresh_token")
		g, ok := s.refresh[rt]
		if !ok {
			s.fail(w, "invalid_grant", 0, "refresh token expired or revoked", sent)
			return
		}
		if s.rotate {
			s.issueWith(w, s.newRefresh(g), g, false)
			return
		}
		s.issueWith(w, "", g, false)
	default:
		s.fail(w, "unsupported_grant_type", 0, "grant type "+grant, sent)
	}
}

// idToken is an unsigned compact JWT of claims: the archive reads the
// id_token it got straight from the token endpoint and checks no
// signature, so the fake signs nothing.
func idToken(claims map[string]any) string {
	header, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding.EncodeToString
	return enc(header) + "." + enc(payload) + "." + enc([]byte("unsigned"))
}

// idClaims are the claims of g's id_token: its identity, without the
// claims that need the profile scope if it is Microsoft-style (has tid)
// and the sign-in did not ask for profile.
func idClaims(g refreshGrant) map[string]any {
	if _, ms := g.identity["tid"]; !ms || !g.noProfile {
		return g.identity
	}
	claims := maps.Clone(g.identity)
	for _, c := range profileClaims {
		delete(claims, c)
	}
	return claims
}

// verifierMatches checks a PKCE verifier against its S256 challenge.
func verifierMatches(verifier, challenge string) bool {
	if verifier == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(want), []byte(challenge)) == 1
}

// issueWith answers a new access token of grant g, with rt as refresh
// token if not empty, and with an id_token of g's identity (if not nil)
// for a code exchange (withID). s.mu is held.
func (s *Server) issueWith(w http.ResponseWriter, rt string, g refreshGrant, withID bool) {
	s.n++
	access := AccessMarker + strconv.Itoa(s.n) + "-" + rand.Text()
	if s.onIssue != nil {
		s.onIssue(access)
	}
	if s.onIssueID != nil {
		s.onIssueID(access, g.identity)
	}
	scope := g.scope
	answer := map[string]any{
		"access_token": access,
		"token_type":   "Bearer",
	}
	if s.expiresIn > 0 {
		answer["expires_in"] = s.expiresIn
	}
	if rt != "" {
		answer["refresh_token"] = rt
	}
	if scope != "" {
		answer["scope"] = scope
	}
	if withID && g.identity != nil {
		answer["id_token"] = idToken(idClaims(g))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(answer)
}

// fail answers an OAuth error. With code "" it answers status with an HTML
// body. Every body carries BodyMarker outside the JSON fields that a
// client may read. The description quotes sent (Echo).
func (s *Server) fail(w http.ResponseWriter, code string, status int, desc string, sent []string) {
	if status == 0 {
		status = http.StatusBadRequest
		if code == "invalid_client" {
			status = http.StatusUnauthorized
		}
	}
	if code == "" {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "<html><body>%s upstream error</body></html>", BodyMarker)
		return
	}
	if sent != nil {
		desc += ": " + strings.Join(sent, " ")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": code, "error_description": desc, "trace": BodyMarker,
	})
}

// revoke is the revoke endpoint (as Google's): the token in the form,
// no client authentication. Revoking a refresh token makes it invalid.
func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	raw, err := readForm(r)
	if err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	s.note(Request{Endpoint: "revoke"})
	tok := r.PostForm.Get("token")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked = append(s.revoked, tok)
	if _, ok := s.refresh[tok]; !ok {
		var sent []string
		if s.echo {
			sent = []string{tok, raw}
		}
		s.fail(w, "invalid_token", 0, "token unknown", sent)
		return
	}
	delete(s.refresh, tok)
	w.WriteHeader(http.StatusOK)
}
