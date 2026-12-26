package web

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/store"
)

// Session cookie names. Over HTTPS the __Host- prefix makes the browser
// insist on Secure, Path=/ and no Domain, so no other host can set it.
const (
	cookieName       = "mail_archive_session"
	secureCookieName = "__Host-" + cookieName
)

// touchInterval limits how often a session's last use is written.
const touchInterval = time.Minute

type sessionKey struct{}

// profilePasswordPath is the one endpoint a user with a generated password
// may use (besides the session endpoints).
const profilePasswordPath = "/api/profile/password" //nolint:gosec // a URL path, not a credential

// The passkey login endpoints, which need no session.
//
//nolint:gosec // URL paths, not credentials
const (
	passkeyLoginBeginPath  = "/api/session/passkey/begin"
	passkeyLoginFinishPath = "/api/session/passkey/finish"
)

type twoFactorSetupJSON struct {
	Error                  string `json:"error"`
	TwoFactorSetupRequired bool   `json:"twoFactorSetupRequired"`
}

type passwordChangeJSON struct {
	Error                  string `json:"error"`
	PasswordChangeRequired bool   `json:"passwordChangeRequired"`
}

// currentSession returns the session of a request that passed authenticate.
func currentSession(r *http.Request) *store.Session {
	sess, _ := r.Context().Value(sessionKey{}).(*store.Session)
	return sess
}

// userID returns the logged-in user of a request that passed authenticate.
// Without a session it returns 0, which matches no owner.
func userID(r *http.Request) int64 {
	if sess := currentSession(r); sess != nil {
		return sess.UserID
	}
	return 0
}

// secureRequest reports whether the browser reached the server over HTTPS,
// directly or through a reverse proxy or `tailscale serve`. X-Forwarded-Proto
// counts only from a trusted proxy (ARCHIVUM_TRUSTED_PROXIES) or from
// loopback, where `tailscale serve` and a proxy on the same host connect
// from: anybody else could set it.
func (s *Server) secureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if r.Header.Get("X-Forwarded-Proto") != "https" {
		return false
	}
	peer := peerAddr(r)
	return peer.IsLoopback() || s.trustedProxy(peer)
}

// warnUntrustedForwardedProto logs once per server (so once per process)
// when a request without TLS carries X-Forwarded-Proto: https from a peer
// that is neither loopback nor a trusted proxy: the header does not count
// (secureRequest), so the session cookie is not __Host-/Secure and no HSTS
// is sent. Behind a proxy that does not connect from loopback, such as one
// on the host of a Docker Compose installation, ARCHIVUM_TRUSTED_PROXIES
// must name it. Only the peer is logged; headers come from the client.
func (s *Server) warnUntrustedForwardedProto(r *http.Request) {
	if s.forwardedProtoWarned.Load() || r.TLS != nil || r.Header.Get("X-Forwarded-Proto") != "https" {
		return
	}
	peer := peerAddr(r)
	if peer.IsLoopback() || s.trustedProxy(peer) || !s.forwardedProtoWarned.CompareAndSwap(false, true) {
		return
	}
	s.log.Warn("X-Forwarded-Proto from a peer that is neither loopback nor a trusted proxy is ignored: the session cookie is not "+
		"__Host-/Secure and no HSTS is sent; behind a reverse proxy set "+config.EnvTrustedProxies+" to its address", "peer", peer)
}

// plainHTTPWarnings returns, for each of the allowed hosts that is not a
// loopback name (isLoopbackName), a flag for warnPlainHTTP. The map is built
// once and only read afterwards: its size is fixed by the configuration, and
// no request can make it grow.
func plainHTTPWarnings(hosts []string) map[string]*atomic.Bool {
	m := make(map[string]*atomic.Bool)
	for _, h := range hosts {
		if !isLoopbackName(h) {
			m[h] = new(atomic.Bool)
		}
	}
	return m
}

// isLoopbackName reports whether a host name (lowercase, without port and
// brackets) names this computer for a browser: localhost, a name under
// .localhost, or a loopback address (also IPv4-mapped). Browsers send Fetch
// Metadata there over plain HTTP, as over HTTPS. A trailing dot is ignored.
func isLoopbackName(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// warnPlainHTTP logs once per allowed host name when a browser uses the web
// UI over plain HTTP under a name that is not a loopback name: browsers
// send no Fetch Metadata (Sec-Fetch-*) there, so fetchMetadataAllowed lets
// everything through and the guard against requests from HTML mail does
// nothing ("Plain LAN access" in docs/reference/security.md).
//
// It runs after the Host check, so the host is an allowed one and the
// warnings are at most one per configured host. A browser is a Mozilla/
// user agent without an API key; one that sends Fetch Metadata treats the
// origin as trustworthy and needs no warning. X-Forwarded-Proto: https
// means HTTPS to a proxy: from loopback or a trusted proxy it counts, and
// from anybody else warnUntrustedForwardedProto covers it. Only the
// configured host name is logged, nothing the client sent.
func (s *Server) warnPlainHTTP(r *http.Request) {
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" ||
		!strings.HasPrefix(r.Header.Get("User-Agent"), "Mozilla/") ||
		r.Header.Get("Sec-Fetch-Site") != "" || r.Header.Get("Sec-Fetch-Mode") != "" {
		return
	}
	if kind, _ := bearerToken(r); kind != tokenNone {
		return
	}
	host := hostName(r.Host)
	warned, ok := s.plainHTTPWarned[host]
	if !ok || warned.Load() || !warned.CompareAndSwap(false, true) {
		return
	}
	s.log.Warn("the web UI is used over plain HTTP under a host name other than localhost or a loopback address: browsers send "+
		"no Fetch Metadata (Sec-Fetch-*) there, so the guard against requests from HTML mail does nothing; use HTTPS (a reverse proxy or "+
		"tailscale serve, with "+config.EnvTrustedProxies+" where it does not connect from loopback) or http://localhost "+
		"on this computer; see \"Plain LAN access\" in the security docs", "host", host)
}

// sessionTokenKey holds the token of the request's valid session, as found
// by authenticate.
type sessionTokenKey struct{}

// sessionTokens returns the tokens that may log the request in: over HTTPS
// (secureRequest) only those of the __Host- cookie, otherwise only those of
// the plain one. A plain cookie can be planted by anyone who reaches the
// browser over plain HTTP or from a sibling host name; on a secure request
// it would otherwise log the user into the planter's session (login CSRF)
// whenever the __Host- cookie's session has ended. A __Host- cookie on a
// plain request is one from a time the server saw HTTPS (the proxy no
// longer counts); the server does not set that name there, so it does not
// count either.
//
// Each token costs a database lookup, so at most maxSessionCookies distinct
// tokens are returned, however many cookies a request carries.
func (s *Server) sessionTokens(r *http.Request) []string {
	name := cookieName
	if s.secureRequest(r) {
		name = secureCookieName
	}
	return cookieValues(r, []string{name}, maxSessionCookies)
}

// allSessionTokens returns the tokens of all of the request's session
// cookies, the __Host- ones first: the sessions a login or logout ends. A
// browser can hold both names, for example after a proxy stopped or started
// counting. Ending a session whose token the browser sends never harms
// anyone else.
func allSessionTokens(r *http.Request) []string {
	return cookieValues(r, []string{secureCookieName, cookieName}, maxSessionCookies)
}

// maxSessionCookies is how many cookies of one session cookie name count.
// A browser sends one per name and path; more are junk or an attack.
const maxSessionCookies = 2

// cookieValues returns the values of the request's cookies with the given
// names, name by name in that order and each name in header order. Empty
// values and values already returned are skipped; at most perName values
// of one name are returned, the rest of that name is not read.
func cookieValues(r *http.Request, names []string, perName int) []string {
	var values []string
	seen := make(map[string]bool)
	cookies := r.Cookies()
	for _, name := range names {
		n := 0
		for _, c := range cookies {
			if c.Name != name || c.Value == "" || seen[c.Value] {
				continue
			}
			if n == perName {
				break
			}
			seen[c.Value] = true
			values = append(values, c.Value)
			n++
		}
	}
	return values
}

// sessionToken returns the token of the request's valid session, as found
// by authenticate, and without one the first token that may log the
// request in (sessionTokens).
func (s *Server) sessionToken(r *http.Request) string {
	if token, ok := r.Context().Value(sessionTokenKey{}).(string); ok {
		return token
	}
	if tokens := s.sessionTokens(r); len(tokens) > 0 {
		return tokens[0]
	}
	return ""
}

// deleteOldSessions ends the sessions of all of the request's session
// cookies before a login, so a token planted before the login is never
// promoted to a valid session.
func (s *Server) deleteOldSessions(r *http.Request) {
	for _, token := range allSessionTokens(r) {
		_ = s.store.DeleteSession(r.Context(), auth.HashSessionToken(token))
	}
}

// setSessionCookie sets the session cookie, over HTTPS (secureRequest) as
// the __Host- one; a negative maxAge expires it.
func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, maxAge time.Duration) {
	c := &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(maxAge.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
	if maxAge < 0 {
		c.MaxAge = -1 // expire now; a sub-second duration would round to no Max-Age
	}
	if s.secureRequest(r) {
		c.Name, c.Secure = secureCookieName, true
	}
	http.SetCookie(w, c)
	if !c.Secure {
		// Drop a __Host- cookie from a time the server saw HTTPS, so it
		// does not outlive its value next to the plain one. A browser that
		// is on HTTPS (behind a proxy that no longer counts) removes it;
		// one on plain HTTP ignores a Secure cookie, which does no harm.
		http.SetCookie(w, &http.Cookie{Name: secureCookieName, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	}
}

// clearSessionCookies expires both session cookies.
func (s *Server) clearSessionCookies(w http.ResponseWriter, r *http.Request) {
	s.setSessionCookie(w, r, "", -1)
	if s.secureRequest(r) {
		// Also drop a cookie set before HTTPS was in front of the server.
		http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	}
}

// session looks up the request's session; nil means none or not valid.
func (s *Server) session(r *http.Request) (*store.Session, error) {
	sess, _, err := s.sessionWithToken(r)
	return sess, err
}

// sessionWithToken looks up the request's session and returns it with its
// token. Only the cookie name of the request's scheme counts
// (sessionTokens); of two cookies of that name the first valid one counts,
// not the first present one.
func (s *Server) sessionWithToken(r *http.Request) (*store.Session, string, error) {
	for _, token := range s.sessionTokens(r) {
		hash := auth.HashSessionToken(token)
		sess, err := s.store.GetSession(r.Context(), hash, s.now().Add(-auth.IdleTimeout))
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if time.Since(sess.LastSeenAt) > touchInterval {
			if err := s.store.TouchSession(r.Context(), hash); err != nil {
				s.log.Warn("update session", "err", err)
			}
		}
		return sess, token, nil
	}
	return nil, "", nil
}

// authenticate lets requests under /api/ through only with a valid session
// or API key, except routes whose access in the route table is public, and
// login routes for requests without a key. A path without a route, or with
// a method no route takes, counts as session-only, so it answers 401
// without a login. New endpoints are protected by default (accessSession
// is the zero value). /healthz and the UI code (/, /assets/, the web app
// manifest and its icons: ui.RootPaths) are public; they contain no data.
//
// An auditor's session (#393) may call only the routes of the auditor
// allowlist (route.auditor), checked right after the password and 2FA
// gates: any other route answers 403 and writes auditor.denied. An
// auditor with several active grants must then pick one first
// (grantGateAllowed), once the password and 2FA setup are done. Every
// refusal of an auditor's request by these gates writes auditor.denied
// with its reason.
func (s *Server) authenticate(mux *http.ServeMux, rules map[string]route) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			mux.ServeHTTP(w, r)
			return
		}
		_, pattern := mux.Handler(r)
		rule := rules[pattern]
		a := rule.access
		if a == accessPublic {
			mux.ServeHTTP(w, r)
			return
		}
		// A token request (an API key or a device) never falls back to the
		// session cookie.
		if kind, token := bearerToken(r); kind != tokenNone {
			if r = s.authenticateToken(w, r, kind, token, a, pattern); r != nil {
				mux.ServeHTTP(w, r)
			}
			return
		}
		// The device client's endpoints take their credentials from the
		// body and never read the cookie.
		if a == accessLogin || a == accessDeviceClient {
			mux.ServeHTTP(w, r)
			return
		}
		sess, token, err := s.sessionWithToken(r)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, "internal error", err)
			return
		}
		if sess == nil {
			s.fail(w, r, http.StatusUnauthorized, "login required", nil)
			return
		}
		ctx := context.WithValue(r.Context(), sessionKey{}, sess)
		r = r.WithContext(context.WithValue(ctx, sessionTokenKey{}, token))
		// A generated password, and a required 2FA that is not set up yet,
		// both restrict the session to finishing the setup: first the
		// password, then 2FA. An auditor's refusal here is recorded like
		// every other refusal of an auditor (auditorDenied).
		setupPending := sess.MustChangePassword || (s.twoFactorRequired(sess.IsAdmin, sess.IsAuditor) && !sess.TwoFactorEnabled)
		if sess.MustChangePassword && (r.Method != http.MethodPut || r.URL.Path != profilePasswordPath) {
			s.auditorDeniedEntry(r, sess, pattern, reasonPasswordChangeRequired)
			s.writeJSON(w, http.StatusForbidden, passwordChangeJSON{Error: "choose your own password first", PasswordChangeRequired: true})
			return
		}
		if !sess.MustChangePassword && setupPending && !twoFactorSetupPathAllowed(r.Method, r.URL.Path) {
			s.auditorDeniedEntry(r, sess, pattern, reasonTwoFactorRequired)
			s.writeJSON(w, http.StatusForbidden, twoFactorSetupJSON{Error: "set up two-factor authentication first", TwoFactorSetupRequired: true})
			return
		}
		if sess.IsAuditor {
			if !rule.auditor {
				s.auditorDenied(w, r, pattern)
				return
			}
			// The grant gate comes only after the setup: while the password
			// or 2FA setup is pending, the gates above let through nothing
			// but the setup steps, and those need no grant. Every other
			// route stays closed until all three gates pass.
			if !setupPending && sess.GrantID == nil && !grantGateAllowed(r.Method, r.URL.Path) {
				s.auditorDeniedEntry(r, sess, pattern, reasonGrantSelectionRequired)
				s.writeJSON(w, http.StatusForbidden, grantSelectionJSON{Error: "choose an audit case first", GrantSelectionRequired: true})
				return
			}
		}
		if deviceOnly(a) {
			s.fail(w, r, http.StatusForbidden, errDeviceOnly, nil)
			return
		}
		if a == accessAnnotate {
			s.fail(w, r, http.StatusForbidden, errNoSession, nil)
			return
		}
		if adminOnlyLevel(a) && !sess.IsAdmin {
			s.fail(w, r, http.StatusForbidden, adminOnlyMetrics, nil)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type userJSON struct {
	Name  string `json:"name"`
	Admin bool   `json:"admin"`
	// MustChangePassword: the user logged in with a generated password and
	// must choose their own before anything else works.
	MustChangePassword bool `json:"mustChangePassword"`
	// TwoFactorEnabled and TwoFactorRequired: a user who must use 2FA but
	// has not set it up can only do that until it is on.
	TwoFactorEnabled  bool `json:"twoFactorEnabled"`
	TwoFactorRequired bool `json:"twoFactorRequired"`
	// Language and Locale are the user's web UI settings, "auto" or a tag.
	Language string `json:"language"`
	Locale   string `json:"locale"`
	// Auditor: the user reads only through auditor grants (#393).
	Auditor bool `json:"auditor,omitempty"`
}

func (s *Server) userJSON(name string, admin, mustChange, twoFactor bool, language, locale string) userJSON {
	return userJSON{
		Name: name, Admin: admin, MustChangePassword: mustChange, TwoFactorEnabled: twoFactor, TwoFactorRequired: s.twoFactorRequired(admin, false),
		Language: language, Locale: locale,
	}
}

type sessionJSON struct {
	User userJSON `json:"user"`
	// Auditor sessions only (#393): Grant is the grant the session reads
	// through, null until the auditor picks one; Grants are the auditor's
	// active grants to pick from; GrantSelectionRequired says that the
	// session must pick one first (PUT /api/session/grant).
	Grant                  *sessionGrantJSON  `json:"grant,omitempty"`
	Grants                 []sessionGrantJSON `json:"grants,omitempty"`
	GrantSelectionRequired bool               `json:"grantSelectionRequired,omitempty"`
}

// sessionBody is the answer of GET /api/session and of a completed login:
// the user, and for an auditor the grants (#393).
func (s *Server) sessionBody(ctx context.Context, sess *store.Session) (sessionJSON, error) {
	u := s.userJSON(sess.UserName, sess.IsAdmin, sess.MustChangePassword, sess.TwoFactorEnabled, sess.Language, sess.Locale)
	if !sess.IsAuditor {
		return sessionJSON{User: u}, nil
	}
	u.Auditor, u.TwoFactorRequired = true, true
	out := sessionJSON{User: u, Grants: []sessionGrantJSON{}, GrantSelectionRequired: sess.GrantID == nil}
	grants, err := s.store.ActiveGrants(ctx, sess.UserID)
	if err != nil {
		return out, err
	}
	for _, g := range grants {
		j := toSessionGrant(g)
		out.Grants = append(out.Grants, j)
		if sess.GrantID != nil && *sess.GrantID == g.ID {
			out.Grant = &j
		}
	}
	return out, nil
}

// loginBody is the answer of a completed login of u with the session
// whose token hashes to hash. An auditor's session is read back for the
// grant the login bound it to.
func (s *Server) loginBody(ctx context.Context, u *store.User, hash []byte, twoFactor bool) (sessionJSON, error) {
	if !u.IsAuditor {
		return sessionJSON{User: s.userJSON(u.Name, u.IsAdmin, u.MustChangePassword, twoFactor, u.Language, u.Locale)}, nil
	}
	sess, err := s.store.GetSession(ctx, hash, s.now().Add(-auth.IdleTimeout))
	if err != nil {
		return sessionJSON{}, err
	}
	return s.sessionBody(ctx, sess)
}

type noSessionJSON struct {
	Error string `json:"error"`
	// SetupRequired is true while no user exists; the UI then explains how
	// to create the first admin.
	SetupRequired bool `json:"setupRequired"`
	// Setup is how the first admin is created (#396, part 3): "cli" (user
	// add), "token" (the operator's setup link works), "expired" (its
	// token is too old) or "complete".
	Setup string `json:"setup"`
	// PasskeyOrigin is where passkey logins work; empty when they are off.
	PasskeyOrigin string `json:"passkeyOrigin,omitempty"`
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	sess, err := s.session(r)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	if sess != nil {
		body, err := s.sessionBody(r.Context(), sess)
		if err != nil {
			s.failStore(w, r, err)
			return
		}
		s.writeJSON(w, http.StatusOK, body)
		return
	}
	setup, err := s.store.SetupState(r.Context(), s.currentTime())
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	s.writeJSON(w, http.StatusUnauthorized, noSessionJSON{
		Error: "login required", SetupRequired: !setup.HasUsers, Setup: setup.State, PasskeyOrigin: s.publicOrigin,
	})
}

type loginInput struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

const errWrongLogin = "wrong user name or password"

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in loginInput
	if !s.decode(w, r, &in) {
		return
	}
	name := auth.NormalizeUserName(in.Username)
	a := s.beginAttempt(w, r, name, "too many failed logins; try again later")
	if a == nil {
		return
	}
	defer a.Release()
	if len(in.Password) > auth.MaxPasswordLength {
		// No stored password is that long; skip the hashing work.
		a.Fail()
		s.auditUnknownLogin(r, name, reasonWrongPassword)
		s.fail(w, r, http.StatusUnauthorized, errWrongLogin, nil)
		return
	}

	ctx := r.Context()
	u, err := s.store.GetUserByName(ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		a.Release()
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	ok, rehash := false, false
	if u == nil {
		s.verifyDummy(ctx, in.Password)
	} else {
		ok, rehash, err = s.verifyPassword(ctx, u.PasswordHash, in.Password)
		if err != nil {
			a.Release()
			s.fail(w, r, http.StatusInternalServerError, "internal error", err)
			return
		}
	}
	if !ok {
		a.Fail()
		// The name field may hold anything, also a password typed into
		// it: only a valid user name goes into the log.
		if auth.ValidateUserName(name) == nil {
			s.log.Info("login failed", "user", name, "addr", s.clientIP(r))
		} else {
			s.log.Info("login failed", "user_valid", false, "addr", s.clientIP(r))
		}
		if u == nil {
			s.auditUnknownLogin(r, name, reasonUnknownUser)
		} else {
			s.auditLoginFailed(r, "password", reasonWrongPassword, u)
		}
		s.fail(w, r, http.StatusUnauthorized, errWrongLogin, nil)
		return
	}
	if u.LockedAt != nil {
		a.Release()
		s.auditLoginFailed(r, "password", reasonLocked, u)
		s.fail(w, r, http.StatusForbidden, "this user is locked", nil)
		return
	}

	if rehash {
		if h, err := s.hasher.Hash(ctx, in.Password); err == nil {
			err = s.store.RehashUserPassword(ctx, u.ID, u.PasswordHash, h)
			if err != nil {
				s.log.Warn("renew password hash", "user", u.Name, "err", err)
			}
		}
	}
	// With 2FA on (required or voluntary), the password is only the first
	// step: the limiter is reset after the second one.
	if u.TwoFactorEnabled {
		a.Release()
		s.startTwoFactorLogin(w, r, u)
		return
	}
	a.Succeed()
	// A fresh token on every login: a token planted before the login is
	// never promoted to a valid session.
	s.deleteOldSessions(r)
	token, hash, err := auth.NewSessionToken()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	e := s.selfEntry(r, "auth.login")
	e.SetUser(u.ID, u.Name)
	e.Detail("method", "password")
	err = s.store.StartSession(withAudit(r, e), hash, u.ID, u.TwoFactorVersion, s.currentTime().Add(auth.MaxSessionAge), truncateUserAgent(r.UserAgent()))
	switch {
	case errors.Is(err, store.ErrUserLocked):
		// Locked after the check above.
		s.auditLoginFailed(r, "password", reasonLocked, u)
		s.fail(w, r, http.StatusForbidden, "this user is locked", nil)
		return
	case errors.Is(err, store.ErrCredentialsChanged), errors.Is(err, store.ErrNotFound):
		// The password was the user's when it was checked, not any more.
		s.fail(w, r, http.StatusUnauthorized, "the login has expired; log in again", nil)
		return
	case s.refuseNoGrant(w, r, "password", err, u):
		return
	case err != nil:
		s.failStore(w, r, err)
		return
	}
	body, err := s.loginBody(r.Context(), u, hash, false)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	s.log.Info("login", "user", u.Name, "addr", s.clientIP(r))
	s.setSessionCookie(w, r, token, auth.MaxSessionAge)
	s.writeJSON(w, http.StatusOK, body)
}

// verifyPassword is s.hasher.Verify with the test hook beforeVerify.
func (s *Server) verifyPassword(ctx context.Context, stored, password string) (ok, rehash bool, err error) {
	if s.beforeVerify != nil {
		s.beforeVerify()
	}
	return s.hasher.Verify(ctx, stored, password)
}

// verifyDummy is s.hasher.VerifyDummy with the test hook beforeVerify.
func (s *Server) verifyDummy(ctx context.Context, password string) {
	if s.beforeVerify != nil {
		s.beforeVerify()
	}
	s.hasher.VerifyDummy(ctx, password)
}

type retryJSON struct {
	Error string `json:"error"`
	// Code is set for a refused IMAP login check (errTooManyChecks).
	Code       string `json:"code,omitempty"`
	RetryAfter int    `json:"retryAfter"` // seconds
}

// handleLogout ends the session. A logout never fails because of the audit
// log: without its entry the session is deleted anyway.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	// Only a valid session writes a logout entry; every other session
	// cookie's session is deleted too, also one of the other name.
	sess, valid, err := s.sessionWithToken(r)
	if err != nil {
		sess = nil
	}
	for _, token := range allSessionTokens(r) {
		hash := auth.HashSessionToken(token)
		ctx := r.Context()
		if sess != nil && token == valid {
			e := s.selfEntry(r, "auth.logout")
			e.SetUser(sess.UserID, sess.UserName)
			s.tagAuditor(r.Context(), e, sess)
			ctx = withAudit(r, e)
		}
		err := s.store.EndSession(ctx, hash)
		if errors.Is(err, store.ErrAuditUnavailable) {
			s.log.Error("audit log entry lost", "action", "auth.logout", "err", err)
			err = s.store.DeleteSession(r.Context(), hash)
		}
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, "internal error", err)
			return
		}
	}
	s.clearSessionCookies(w, r)
	w.WriteHeader(http.StatusNoContent)
}

// auditMonthsAhead is how many months of audit log partitions serve keeps
// ready beyond the current one.
const auditMonthsAhead = 3

// offlineFeedStalled is how long a change may wait for an older transaction
// before housekeep says so in the log: longer than the archive's own
// batches of writes take.
const offlineFeedStalled = 15 * time.Minute

// housekeeping runs housekeep at start and then every hour until ctx ends.
func (s *Server) housekeeping(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		s.housekeep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// housekeep is one pass of housekeeping: it creates the audit log partitions
// ahead and deletes expired sessions, challenges and ceremonies, expired
// sign-ins with Microsoft or Google, expired device sign-ins and refresh
// tokens, API keys, devices and SMTP secrets revoked or expired 30 days
// ago, and old entries of the offline change log, and warns when the feed of
// that log is held back. Journal addresses stay until their account is
// purged (pklnx/archivum#21).
func (s *Server) housekeep(ctx context.Context) {
	if n, err := s.store.EnsureAuditPartitions(ctx, auditMonthsAhead); err != nil {
		if ctx.Err() == nil {
			s.log.Error("create audit log partitions", "err", err)
		}
	} else if n > 0 {
		s.log.Info("created audit log partitions", "count", n)
	}
	if err := s.store.DeleteExpiredTwoFactorChallenges(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("delete expired two-factor challenges", "err", err)
	}
	if err := s.store.DeleteExpiredWebAuthnCeremonies(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("delete expired passkey ceremonies", "err", err)
	}
	if err := s.store.DeleteExpiredOAuthFlows(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("delete expired OAuth sign-ins", "err", err)
	}
	if n, err := s.store.DeleteOldAPIKeys(ctx); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("delete old API keys", "err", err)
		}
	} else if n > 0 {
		s.log.Debug("deleted API keys revoked or expired 30 days ago", "count", n)
	}
	if n, err := s.store.DeleteExpiredDeviceSignIns(ctx); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("delete expired device sign-ins", "err", err)
		}
	} else if n > 0 {
		s.log.Debug("deleted devices revoked or expired 30 days ago", "count", n)
	}
	if n, err := s.store.DeleteOldSMTPCredentials(ctx, s.currentTime()); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("delete old SMTP secrets", "err", err)
		}
	} else if n > 0 {
		s.log.Debug("deleted SMTP secrets revoked or expired 30 days ago", "count", n)
	}
	if n, err := s.store.DeleteExpiredSessions(ctx, time.Now().Add(-auth.IdleTimeout)); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("delete expired sessions", "err", err)
		}
	} else if n > 0 {
		s.log.Debug("deleted expired sessions", "count", n)
	}
	if n, err := s.store.PruneOfflineChanges(ctx); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("delete old entries of the offline change log", "err", err)
		}
	} else if n > 0 {
		s.log.Debug("deleted entries of the offline change log older than 70 days", "count", n)
	}
	// The log alone names the count: what ended the access is audited.
	n, err := s.store.SweepAnnotations(ctx)
	if n > 0 {
		s.log.Info("deleted tags and notes on messages their users no longer see", "count", n)
	}
	if err != nil && ctx.Err() == nil {
		s.log.Warn("delete tags and notes on messages their users no longer see", "err", err)
	}
	if d, err := s.store.OfflineFeedWaiting(ctx); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("check the feed of offline copies", "err", err)
		}
	} else if d >= offlineFeedStalled {
		s.log.Warn("the feed of offline copies is held back by an open database transaction: devices get newer changes only after it ends", "waiting", d.Round(time.Second))
	}
}

// auditUnknownLogin records a failed password login without a known user.
// The name is kept only if it is a valid user name, so that a password
// typed into the name field is not stored.
func (s *Server) auditUnknownLogin(r *http.Request, name, reason string) {
	e := s.instanceEntry(r, "auth.login_failed")
	e.Detail("method", "password")
	e.Detail("reason", reason)
	if auth.ValidateUserName(name) == nil {
		e.Detail("name", name)
	}
	s.auditBestEffort(r, e)
}
