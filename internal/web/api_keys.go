package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// API keys let scripts call the read and sync routes with
// "Authorization: Bearer ma_…". A key request never reads cookies, also
// when the key is invalid, and needs no Origin header: the credential is
// the header itself, which a cross-origin page cannot set without a CORS
// preflight that the server never answers. A key does no more than a
// session of its owner could: the owner's role, lock state and gates are
// read on every request.

// Rates of key requests.
const (
	apiKeyLimit    = 600 // requests per key and minute
	badAPIKeyLimit = 30  // invalid keys per client address and minute
	apiKeyWindow   = time.Minute
)

// API key expiry, in days.
const maxAPIKeyDays = 3650

type apiKeyKey struct{}

// apiKeyRealm is the realm of the WWW-Authenticate answers to API keys.
const apiKeyRealm = "archivum"

// currentAPIKey returns the key of a request that passed authenticate with
// a key, or nil for a session.
func currentAPIKey(r *http.Request) *store.APIKey {
	k, _ := r.Context().Value(apiKeyKey{}).(*store.APIKey)
	return k
}

// tokenKind is the kind of credential in a request's Authorization
// header.
type tokenKind int

const (
	tokenNone          tokenKind = iota // no bearer token of this server
	tokenAPIKey                         // ma_…
	tokenDeviceAccess                   // mda_…, a device's access token
	tokenDeviceRefresh                  // mdr_…, a refresh token sent as a bearer: always refused
)

// bearerToken returns the kind and the token of a request whose
// Authorization header is "Bearer ma_…", "Bearer mda_…" or "Bearer mdr_…"
// (the scheme in any case). Other Authorization headers, such as Basic from
// a reverse proxy, are not token requests (tokenNone).
func bearerToken(r *http.Request) (tokenKind, string) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return tokenNone, ""
	}
	token = strings.TrimSpace(token)
	switch {
	case strings.HasPrefix(token, auth.DeviceAccessPrefix):
		return tokenDeviceAccess, token
	case strings.HasPrefix(token, auth.DeviceRefreshPrefix):
		return tokenDeviceRefresh, token
	case strings.HasPrefix(token, auth.APIKeyPrefix):
		return tokenAPIKey, token
	}
	return tokenNone, ""
}

// requiredScope is the scope a route needs from a key or a device; empty
// means that no token opens the route. A deviceOnly route takes no key,
// whatever its scopes.
func requiredScope(a access) string {
	switch a {
	case accessRead, accessOffline:
		return store.ScopeRead
	case accessSync:
		return store.ScopeSync
	case accessAnnotate:
		return store.ScopeAnnotate
	case accessMetrics:
		return store.ScopeMetrics
	}
	return ""
}

// adminOnlyMetrics is the 403 answer of the metrics route to a user who is
// not an admin, with a session or a key.
const adminOnlyMetrics = "only admins can read the metrics"

// adminOnlyLevel reports whether access a needs an admin, with a session
// as with a key: checked in authenticate, before the handler, so that no
// handler of such a route runs for anyone else.
func adminOnlyLevel(a access) bool { return a == accessMetrics }

// errDeviceOnly is the 403 answer of a deviceOnly route to a session.
const errDeviceOnly = "only a signed-in device can use this"

// errNoSession is the 403 answer of an accessAnnotate route to a session.
const errNoSession = "only with an API key or a device token"

// deviceOnly reports whether access a is for devices alone: no session and
// no API key opens such a route, and a device only if its sign-in was
// confirmed with the offline copy.
func deviceOnly(a access) bool { return a == accessOffline }

// bearerLogin is what authenticateToken needs of a credential that was
// found: an API key or a device. Both pass the same gates in the same
// order, so that the two cannot drift apart.
type bearerLogin struct {
	sess *store.Session
	// owner names the credential in the gate errors: "API key" or
	// "device".
	owner string
	// with completes "not available with …".
	with string
	// rateKey is the credential's key in apiKeyRate.
	rateKey  string
	hasScope func(string) bool
	// offline: a device that may keep an offline copy.
	offline  bool
	lastUsed *time.Time
	touch    func(context.Context) error
	// ctx adds the credential to a request's context.
	ctx func(context.Context) context.Context
}

// authenticateToken checks the bearer token of a request for a route with
// access a: an API key (ma_) or a device's access token (mda_). It answers
// the request and returns nil when the token is refused. A refresh token
// (mdr_) is never a bearer credential.
//
// A key or device of an auditor is refused like a route outside the
// allowlist (#393): auditors hold neither, and the store already finds
// none of theirs, so this is defense in depth.
func (s *Server) authenticateToken(w http.ResponseWriter, r *http.Request, kind tokenKind, token string, a access, pattern string) *http.Request {
	if kind == tokenDeviceRefresh {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+apiKeyRealm+`", error="invalid_token"`)
		s.fail(w, r, http.StatusUnauthorized, "a refresh token is not an access token", nil)
		return nil
	}
	// Every lookup holds a place in the invalid-credential limit while it
	// runs; only an invalid credential is counted, a valid one releases
	// its place.
	ka, wait, err := s.badKeyRate.Begin(r.Context(), s.clientAddr(r))
	if s.attemptRefused(w, r, wait, err, "too many attempts; try again later") {
		return nil
	}
	defer ka.Release()
	var login *bearerLogin
	if kind == tokenDeviceAccess {
		login, err = s.lookUpDevice(r, token)
	} else {
		login, err = s.lookUpKey(r, token)
	}
	var refused *refusedToken
	if errors.As(err, &refused) {
		if refused.counts {
			ka.Fail()
		} else {
			ka.Release()
		}
		if refused.auditor != nil {
			s.auditorDeniedEntry(r.WithContext(context.WithValue(r.Context(), sessionKey{}, refused.auditor)), refused.auditor, pattern, reasonNotAllowed)
			s.fail(w, r, http.StatusForbidden, errNotForAuditors, nil)
			return nil
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+apiKeyRealm+`", error="invalid_token"`)
		s.fail(w, r, http.StatusUnauthorized, refused.msg, nil)
		return nil
	}
	ka.Release()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return nil
	}
	sess := login.sess
	if sess.IsAuditor {
		ctx := context.WithValue(r.Context(), sessionKey{}, sess)
		s.auditorDenied(w, r.WithContext(login.ctx(ctx)), pattern)
		return nil
	}
	if ok, wait := s.apiKeyRate.Allow(login.rateKey); !ok {
		s.tooMany(w, wait)
		return nil
	}
	if sess.MustChangePassword {
		s.writeJSON(w, http.StatusForbidden, passwordChangeJSON{Error: "the owner of this " + login.owner + " must choose their own password first", PasswordChangeRequired: true})
		return nil
	}
	if s.twoFactorRequired(sess.IsAdmin, sess.IsAuditor) && !sess.TwoFactorEnabled {
		s.writeJSON(w, http.StatusForbidden, twoFactorSetupJSON{Error: "the owner of this " + login.owner + " must set up two-factor authentication first", TwoFactorSetupRequired: true})
		return nil
	}
	scope := requiredScope(a)
	if scope == "" || deviceOnly(a) && kind != tokenDeviceAccess {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+apiKeyRealm+`", error="insufficient_scope"`)
		s.fail(w, r, http.StatusForbidden, "not available with "+login.with, nil)
		return nil
	}
	if !login.hasScope(scope) {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q, error="insufficient_scope", scope=%q`, apiKeyRealm, scope))
		s.writeJSON(w, http.StatusForbidden, scopeJSON{Error: "this " + login.owner + " lacks the " + scope + " scope", Scope: scope})
		return nil
	}
	if deviceOnly(a) && !login.offline {
		s.writeJSON(w, http.StatusForbidden, apiError{
			Error: "this device was signed in without the offline copy; sign it in again", Code: errOfflineNotConfirmed,
		})
		return nil
	}
	// A metrics key of an owner who is no longer an admin opens nothing:
	// the role is read on every request, as for a session.
	if adminOnlyLevel(a) && !sess.IsAdmin {
		s.fail(w, r, http.StatusForbidden, adminOnlyMetrics, nil)
		return nil
	}
	if login.lastUsed == nil || s.currentTime().Sub(*login.lastUsed) > touchInterval {
		if err := login.touch(r.Context()); err != nil {
			s.log.Warn("update the last use of a "+login.owner, "err", err)
		}
	}
	ctx := context.WithValue(r.Context(), sessionKey{}, sess)
	return r.WithContext(login.ctx(ctx))
}

// refusedToken is the error of a lookup that refused its token: msg is
// the 401 answer, counts says whether it counts in the invalid-credential
// limit, and auditor is set for an auditor's credential (403 instead).
// The refusal is already recorded.
type refusedToken struct {
	msg     string
	counts  bool
	auditor *store.Session
}

func (e *refusedToken) Error() string { return e.msg }

// lookUpKey finds the API key token. A refused key is recorded
// (auditRefusedKey) and counts in the invalid-credential limit.
func (s *Server) lookUpKey(r *http.Request, key string) (*bearerLogin, error) {
	hash := auth.HashAPIKey(key)
	var sess *store.Session
	var k *store.APIKey
	err := store.ErrNotFound
	if auth.ValidAPIKeyFormat(key) {
		if s.beforeKeyLookup != nil {
			s.beforeKeyLookup()
		}
		sess, k, err = s.store.APIKeyLogin(r.Context(), hash)
	}
	if errors.Is(err, store.ErrNotFound) {
		s.auditRefusedKey(r, hash)
		return nil, &refusedToken{msg: "invalid API key", counts: true}
	}
	if err != nil {
		return nil, err
	}
	return &bearerLogin{
		sess: sess, owner: "API key", with: "an API key", rateKey: "k" + strconv.FormatInt(k.ID, 10),
		hasScope: k.HasScope, lastUsed: k.LastUsedAt,
		touch: func(ctx context.Context) error { return s.store.TouchAPIKey(ctx, k.ID) },
		ctx:   func(ctx context.Context) context.Context { return context.WithValue(ctx, apiKeyKey{}, k) },
	}, nil
}

type scopeJSON struct {
	Error string `json:"error"`
	Scope string `json:"scope"`
}

// auditRefusedKey records a refused key, with its name and owner if it
// exists. The key itself is never written anywhere.
func (s *Server) auditRefusedKey(r *http.Request, hash []byte) {
	k, err := s.store.FindRefusedAPIKey(r.Context(), hash)
	// A refused key of a known user is about that user; otherwise the
	// attempt names no one.
	var e *store.AuditEntry
	if err == nil {
		e = s.selfEntry(r, "auth.login_failed")
	} else {
		e = s.instanceEntry(r, "auth.login_failed")
	}
	e.Detail("method", "api_key")
	e.Detail("reason", "invalid")
	switch {
	case err == nil:
		e.SetUser(k.UserID, k.UserName)
		e.Detail("reason", k.Reason)
		e.Detail("key_id", k.ID)
		e.Detail("key_name", k.Name)
	case !errors.Is(err, store.ErrNotFound):
		s.log.Warn("look up refused API key", "err", err)
	}
	s.auditBestEffort(r, e)
}

// apiKeyJSON describes a key, never the key itself except in the answer
// to its creation.
type apiKeyJSON struct {
	ID         int64      `json:"id"`
	User       string     `json:"user,omitempty"`
	Name       string     `json:"name"`
	Hint       string     `json:"hint"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  *time.Time `json:"expiresAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	RevokedAt  *time.Time `json:"revokedAt"`
	State      string     `json:"state"`
}

func (s *Server) apiKeyJSON(k *store.APIKey, withUser bool) apiKeyJSON {
	out := apiKeyJSON{
		ID: k.ID, Name: k.Name, Hint: k.Hint, Scopes: k.Scopes, CreatedAt: k.CreatedAt,
		ExpiresAt: k.ExpiresAt, LastUsedAt: k.LastUsedAt, RevokedAt: k.RevokedAt, State: k.State(s.currentTime()),
	}
	if withUser {
		out.User = k.UserName
	}
	return out
}

type apiKeysJSON struct {
	Max  int          `json:"max,omitempty"`
	Keys []apiKeyJSON `json:"keys"`
}

func (s *Server) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := s.store.ListAPIKeys(r.Context(), userID(r))
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	out := apiKeysJSON{Max: store.MaxAPIKeys, Keys: make([]apiKeyJSON, 0, len(keys))}
	for i := range keys {
		out.Keys = append(out.Keys, s.apiKeyJSON(&keys[i], false))
	}
	s.writeJSON(w, http.StatusOK, out)
}

type newAPIKeyInput struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
	// ExpiresInDays is 1 to 3650, or null for a key that does not expire.
	ExpiresInDays   *int   `json:"expiresInDays"`
	CurrentPassword string `json:"currentPassword"`
	// Code is a TOTP or recovery code, needed when the user has 2FA on.
	Code string `json:"code"`
}

type newAPIKeyJSON struct {
	apiKeyJSON
	// Key is shown only here, once.
	Key string `json:"key"`
}

func (s *Server) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	var in newAPIKeyInput
	if !s.decode(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if !validCredentialName(in.Name) {
		s.fail(w, r, http.StatusBadRequest, fmt.Sprintf("give the API key a name of 1 to %d characters", maxCredentialName), nil)
		return
	}
	scopes, err := store.NormalizeScopes(in.Scopes)
	switch {
	case errors.Is(err, store.ErrMetricsScopeAlone):
		s.fail(w, r, http.StatusBadRequest, "the metrics scope must be the key's only scope", nil)
		return
	case err != nil:
		s.fail(w, r, http.StatusBadRequest, "choose one or more of the scopes read, sync and annotate, or metrics alone", nil)
		return
	}
	// Only admins hold metrics keys; refused before the password check, as
	// the answer depends on nothing but the session's own role.
	if slices.Contains(scopes, store.ScopeMetrics) && !currentSession(r).IsAdmin {
		s.fail(w, r, http.StatusForbidden, "only admins can create a metrics key", nil)
		return
	}
	var expires *time.Time
	if in.ExpiresInDays != nil {
		if *in.ExpiresInDays < 1 || *in.ExpiresInDays > maxAPIKeyDays {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf("expiresInDays must be 1 to %d, or null for no expiry", maxAPIKeyDays), nil)
			return
		}
		t := s.currentTime().Add(time.Duration(*in.ExpiresInDays) * 24 * time.Hour)
		expires = &t
	}
	version, ok := s.checkOwnLogin(w, r, in.CurrentPassword, in.Code)
	if !ok {
		return
	}
	key, hash, hint, err := auth.NewAPIKey()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	sess := currentSession(r)
	e := s.targetedEntry(r, "api_key.create")
	e.SetTarget(store.TargetUser, strconv.FormatInt(sess.UserID, 10), sess.UserName)
	e.Detail("key_name", in.Name)
	e.Detail("scopes", scopes)
	if expires != nil {
		e.Detail("expires_at", expires.UTC().Format(time.RFC3339))
	}
	k, err := s.store.CreateAPIKey(withAudit(r, e), sess.UserID, version, store.NewAPIKey{
		Hash: hash, Hint: hint, Name: in.Name, Scopes: scopes, ExpiresAt: expires,
	})
	switch {
	case errors.Is(err, store.ErrAPIKeyLimit):
		s.fail(w, r, http.StatusConflict, fmt.Sprintf("you already have %d API keys; revoke one first", store.MaxAPIKeys), nil)
		return
	case errors.Is(err, store.ErrAPIKeyName):
		s.fail(w, r, http.StatusConflict, "you already have an API key with this name", nil)
		return
	case errors.Is(err, store.ErrMetricsKeyAdmin):
		// Demoted between the check above and the store's locked read.
		s.fail(w, r, http.StatusForbidden, "only admins can create a metrics key", nil)
		return
	case err != nil:
		s.failStore(w, r, err)
		return
	}
	s.log.Info("API key created", "user", sess.UserName, "key", k.Name, "scopes", strings.Join(scopes, ","))
	s.writeJSON(w, http.StatusCreated, newAPIKeyJSON{apiKeyJSON: s.apiKeyJSON(k, false), Key: key})
}

// handleRevokeOwnAPIKey revokes one of the user's keys. It needs no
// password: revoking only takes power away.
func (s *Server) handleRevokeOwnAPIKey(w http.ResponseWriter, r *http.Request) {
	uid := userID(r)
	s.revokeAPIKey(w, r, &uid, "user")
}

func (s *Server) handleListAllAPIKeys(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	keys, err := s.store.ListAllAPIKeys(r.Context())
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	out := apiKeysJSON{Keys: make([]apiKeyJSON, 0, len(keys))}
	for i := range keys {
		out.Keys = append(out.Keys, s.apiKeyJSON(&keys[i], true))
	}
	s.writeJSON(w, http.StatusOK, out)
}

// handleRevokeAnyAPIKey lets an admin revoke any key, also their own.
func (s *Server) handleRevokeAnyAPIKey(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	s.revokeAPIKey(w, r, nil, "admin")
}

func (s *Server) revokeAPIKey(w http.ResponseWriter, r *http.Request, owner *int64, reason string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "not found", nil)
		return
	}
	e := s.targetedEntry(r, "api_key.revoke")
	e.Detail("reason", reason)
	by := userID(r)
	k, err := s.store.RevokeAPIKey(withAudit(r, e), id, owner, &by)
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	s.log.Info("API key revoked", "user", k.UserName, "key", k.Name, "by", currentSession(r).UserName)
	w.WriteHeader(http.StatusNoContent)
}
