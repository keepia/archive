package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// Devices (pklnx/archivum#184, part 2a): native clients sign in through
// the browser with the authorization code grant, PKCE and a loopback
// redirect (RFC 8252, RFC 7636), and then call the read and sync routes
// with "Authorization: Bearer mda_…" like an API key. This file holds the
// client's own endpoints, which carry their credentials in a form body
// (the token endpoint and RFC 7009 revocation), and the device side of
// the bearer gate (authenticateToken).

// Paths of the device client's endpoints (accessDeviceClient). protect
// exempts exactly these, for POST, from the Origin and JSON rules.
const (
	deviceTokenPath  = "/api/device/token" //nolint:gosec // a path, not a credential
	deviceRevokePath = "/api/device/revoke"
)

// Device client limits.
const (
	// maxDeviceFormBody bounds the form body of the token and revoke
	// endpoints.
	maxDeviceFormBody = 4 << 10
	// deviceRefreshLimit refreshes per device and deviceRefreshWindow.
	deviceRefreshLimit  = 10
	deviceRefreshWindow = time.Minute
)

// deviceFormContentType is the only content type of the device client's
// endpoints.
const deviceFormContentType = "application/x-www-form-urlencoded"

// deviceClientRequest reports whether r is a POST to one of the device
// client's endpoints, by its exact escaped path.
func deviceClientRequest(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	p := r.URL.EscapedPath()
	return p == deviceTokenPath || p == deviceRevokePath
}

type deviceKey struct{}

// currentDevice returns the device of a request that passed authenticate
// with a device's access token, or nil.
func currentDevice(r *http.Request) *store.Device {
	d, _ := r.Context().Value(deviceKey{}).(*store.Device)
	return d
}

// lookUpDevice finds the device of an access token. A refused token is
// recorded (auditRefusedDevice) unless it is the expired access token of
// a device that still works: the client refreshes, which is routine.
func (s *Server) lookUpDevice(r *http.Request, token string) (*bearerLogin, error) {
	hash := auth.HashToken(token)
	var sess *store.Session
	var d *store.Device
	err := store.ErrNotFound
	if auth.ValidDeviceAccessFormat(token) {
		sess, d, err = s.store.DeviceLogin(r.Context(), hash)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, s.auditRefusedDevice(r, hash)
	}
	if err != nil {
		return nil, err
	}
	return &bearerLogin{
		sess: sess, owner: "device", with: "a device token", rateKey: "d" + strconv.FormatInt(d.ID, 10),
		hasScope: d.HasScope, offline: d.OfflineCopy, lastUsed: d.LastUsedAt,
		touch: func(ctx context.Context) error { return s.store.TouchDevice(ctx, d.ID) },
		ctx:   func(ctx context.Context) context.Context { return context.WithValue(ctx, deviceKey{}, d) },
	}, nil
}

// auditRefusedDevice records a refused access token with its device and
// owner if the device exists, and returns the refusal. The token itself is
// never written anywhere.
func (s *Server) auditRefusedDevice(r *http.Request, hash []byte) *refusedToken {
	d, err := s.store.FindRefusedDevice(r.Context(), hash)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.log.Warn("look up refused device token", "err", err)
		}
		e := s.instanceEntry(r, "auth.login_failed")
		e.Detail("method", "device_token")
		e.Detail("reason", "invalid")
		s.auditBestEffort(r, e)
		return &refusedToken{msg: "invalid device token", counts: true}
	}
	switch d.Reason {
	case store.DeviceCodeExpired:
		return &refusedToken{msg: "the device token has expired"}
	case store.DeviceAuditor:
		return &refusedToken{auditor: &store.Session{UserID: d.UserID, UserName: d.UserName, IsAuditor: true}, counts: true}
	}
	e := s.selfEntry(r, "auth.login_failed")
	e.SetUser(d.UserID, d.UserName)
	e.Detail("method", "device_token")
	e.Detail("reason", d.Reason)
	e.Detail("device_id", d.ID)
	e.Detail("device_name", d.Name)
	s.auditBestEffort(r, e)
	return &refusedToken{msg: "invalid device token", counts: true}
}

// deviceTokenError is the error answer of the token endpoint (RFC 6749
// section 5.2).
type deviceTokenError struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
	// Code says why a refresh got invalid_grant (store.DeviceCode*), for the
	// app to decide about its offline copy. An open list.
	Code string `json:"code,omitempty"`
}

// OAuth error codes of the token endpoint.
const (
	oauthInvalidRequest       = "invalid_request"
	oauthInvalidGrant         = "invalid_grant"
	oauthUnsupportedGrantType = "unsupported_grant_type"
)

func (s *Server) deviceTokenFail(w http.ResponseWriter, code, description string) {
	s.writeJSON(w, http.StatusBadRequest, deviceTokenError{Error: code, Description: description})
}

// deviceGrantFail answers invalid_grant with the grant's code, if it has one.
func (s *Server) deviceGrantFail(w http.ResponseWriter, g *store.DeviceGrant, description string) {
	s.writeJSON(w, http.StatusBadRequest, deviceTokenError{Error: oauthInvalidGrant, Description: description, Code: g.Code})
}

// deviceTokenJSON is the token endpoint's answer (RFC 6749 section 5.1).
type deviceTokenJSON struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	DeviceID     int64  `json:"device_id"`
	// User is the device's owner.
	User deviceUserJSON `json:"user"`
}

type deviceUserJSON struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func newDeviceTokenJSON(access, refresh string, d *store.Device) deviceTokenJSON {
	return deviceTokenJSON{
		AccessToken: access, TokenType: "Bearer", ExpiresIn: int(store.DeviceAccessTTL.Seconds()),
		RefreshToken: refresh, Scope: strings.Join(d.Scopes, " "), DeviceID: d.ID,
		User: deviceUserJSON{ID: d.UserID, Name: d.UserName},
	}
}

// deviceForm reads the form body of a device client's request: no query
// string (credentials never go into a URL), at most maxDeviceFormBody, and
// no parameter twice (RFC 6749 section 3.1). It answers the request with
// invalid_request and returns nil when the form is refused.
func (s *Server) deviceForm(w http.ResponseWriter, r *http.Request) url.Values {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		s.deviceTokenFail(w, oauthInvalidRequest, "parameters belong in the request body, not in the URL")
		return nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDeviceFormBody))
	if err != nil {
		s.deviceTokenFail(w, oauthInvalidRequest, "the request body is too large or unreadable")
		return nil
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		s.deviceTokenFail(w, oauthInvalidRequest, "the request body is not a valid form")
		return nil
	}
	for k, v := range form {
		if len(v) > 1 {
			s.deviceTokenFail(w, oauthInvalidRequest, "the parameter "+strconv.Quote(k)+" is repeated")
			return nil
		}
	}
	return form
}

// noStore marks an answer that carries or concerns credentials as not to
// be cached (RFC 6749 section 5.1).
func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

// handleDeviceToken is the token endpoint: grant_type authorization_code
// (the code from the loopback redirect, with the PKCE verifier) or
// refresh_token. It never reads the session cookie and never sets one.
func (s *Server) handleDeviceToken(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	form := s.deviceForm(w, r)
	if form == nil {
		return
	}
	switch form.Get("grant_type") {
	case "authorization_code":
		s.deviceCodeGrant(w, r, form)
	case "refresh_token":
		s.deviceRefreshGrant(w, r, form)
	case "":
		s.deviceTokenFail(w, oauthInvalidRequest, "grant_type is missing")
	default:
		s.deviceTokenFail(w, oauthUnsupportedGrantType, "grant_type must be authorization_code or refresh_token")
	}
}

// missingParam returns the first of names that form lacks, or "".
func missingParam(form url.Values, names ...string) string {
	for _, n := range names {
		if form.Get(n) == "" {
			return n
		}
	}
	return ""
}

// deviceGrantRefused answers and records a refused code exchange or
// refresh. method is device_code or refresh_token.
func (s *Server) deviceGrantRefused(w http.ResponseWriter, r *http.Request, method string, g *store.DeviceGrant) {
	switch g.Outcome {
	case store.DevicePasswordChange:
		s.writeJSON(w, http.StatusForbidden, passwordChangeJSON{Error: "the owner of this device must choose their own password first", PasswordChangeRequired: true})
		return
	case store.DeviceTwoFactorSetup:
		s.writeJSON(w, http.StatusForbidden, twoFactorSetupJSON{Error: "the owner of this device must set up two-factor authentication first", TwoFactorSetupRequired: true})
		return
	case store.DeviceRateLimited:
		s.tooMany(w, g.RetryAfter)
		return
	case store.DeviceReused:
		// The store revoked the device and wrote the entry.
		s.deviceGrantFail(w, g, "this grant was already used; the device is signed out")
		return
	case store.DeviceLimitReached:
		s.deviceGrantFail(w, g, "device limit reached")
		return
	case store.DeviceAuditor:
		sess := &store.Session{UserID: g.UserID, UserName: g.UserName, IsAuditor: true}
		ctx := context.WithValue(r.Context(), sessionKey{}, sess)
		s.auditorDeniedEntry(r.WithContext(ctx), sess, "POST "+deviceTokenPath, reasonNotAllowed)
		s.deviceGrantFail(w, g, errNotForAuditors)
		return
	}
	reason := g.Outcome
	if reason == store.DeviceInvalid || reason == store.DeviceUnknown {
		reason = "invalid"
	}
	var e *store.AuditEntry
	if g.UserID == 0 {
		e = s.instanceEntry(r, "auth.login_failed")
	} else {
		e = s.selfEntry(r, "auth.login_failed")
		e.SetUser(g.UserID, g.UserName)
	}
	e.Detail("method", method)
	e.Detail("reason", reason)
	if g.Device != nil {
		e.Detail("device_id", g.Device.ID)
		e.Detail("device_name", g.Device.Name)
	}
	s.auditBestEffort(r, e)
	desc := "the grant is invalid, expired or was cancelled"
	if g.Outcome == store.DeviceLocked {
		desc = "this user is locked"
	}
	s.deviceGrantFail(w, g, desc)
}

// deviceCodeGrant exchanges a code for a new device's tokens.
func (s *Server) deviceCodeGrant(w http.ResponseWriter, r *http.Request, form url.Values) {
	if p := missingParam(form, "code", "redirect_uri", "client_id", "code_verifier"); p != "" {
		s.deviceTokenFail(w, oauthInvalidRequest, p+" is missing")
		return
	}
	verifier := form.Get("code_verifier")
	if !auth.ValidPKCEVerifier(verifier) {
		s.deviceTokenFail(w, oauthInvalidRequest, "code_verifier must be 43 to 128 characters of A-Z, a-z, 0-9 and -._~")
		return
	}
	ka, wait, err := s.badKeyRate.Begin(r.Context(), s.clientAddr(r))
	if s.attemptRefused(w, r, wait, err, "too many attempts; try again later") {
		return
	}
	defer ka.Release()
	access, accessHash, refresh, refreshHash, err := auth.NewDeviceTokens()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	code := form.Get("code")
	g := &store.DeviceGrant{Outcome: store.DeviceUnknown}
	if auth.ValidDeviceCodeFormat(code) {
		e := s.requestEntry(r, store.SelfEntry(store.ActorSession, "device.sign_in"))
		g, err = s.store.ExchangeDeviceCode(withAudit(r, e), store.DeviceCodeExchange{
			CodeHash: auth.HashToken(code), Client: form.Get("client_id"), RedirectURI: form.Get("redirect_uri"),
			Challenge: auth.PKCEChallenge(verifier), AccessHash: accessHash, RefreshHash: refreshHash,
			TwoFactorRequired: s.twoFactorRequired, BeforeCreate: s.beforeDeviceCreate,
		})
		// A user or sign-in removed under the exchange is a refusal, not
		// an error (delta note N3).
		if errors.Is(err, store.ErrNotFound) {
			g, err = &store.DeviceGrant{Outcome: store.DeviceCancelled}, nil
		}
		if err != nil {
			ka.Release()
			s.failStore(w, r, err)
			return
		}
	}
	if countsAsBadCredential(g.Outcome) {
		ka.Fail()
	} else {
		ka.Release()
	}
	if g.Outcome != "" {
		s.deviceGrantRefused(w, r, "device_code", g)
		return
	}
	s.log.Info("device signed in", "user", g.UserName, "device", g.Device.ID, "client", g.Device.Client)
	s.writeJSON(w, http.StatusOK, newDeviceTokenJSON(access, refresh, g.Device))
}

// deviceRefreshGrant rotates a device's tokens.
func (s *Server) deviceRefreshGrant(w http.ResponseWriter, r *http.Request, form url.Values) {
	if form.Has("scope") {
		s.deviceTokenFail(w, oauthInvalidRequest, "the scopes of a device cannot change on a refresh")
		return
	}
	if p := missingParam(form, "refresh_token", "client_id"); p != "" {
		s.deviceTokenFail(w, oauthInvalidRequest, p+" is missing")
		return
	}
	ka, wait, err := s.badKeyRate.Begin(r.Context(), s.clientAddr(r))
	if s.attemptRefused(w, r, wait, err, "too many attempts; try again later") {
		return
	}
	defer ka.Release()
	access, accessHash, refresh, refreshHash, err := auth.NewDeviceTokens()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	token := form.Get("refresh_token")
	g := &store.DeviceGrant{Outcome: store.DeviceUnknown, Code: store.DeviceCodeTokenUnknown}
	if auth.ValidDeviceRefreshFormat(token) {
		e := s.requestEntry(r, store.SelfEntry(store.ActorSession, "device.refresh_reused"))
		g, err = s.store.RefreshDevice(withAudit(r, e), store.DeviceRefresh{
			RefreshHash: auth.HashToken(token), Client: form.Get("client_id"),
			NewAccessHash: accessHash, NewRefreshHash: refreshHash, TwoFactorRequired: s.twoFactorRequired,
			Allow: func(id int64) (bool, time.Duration) {
				return s.deviceRefreshRate.Allow("d" + strconv.FormatInt(id, 10))
			},
			AfterLock: s.afterDeviceLock,
		})
		if err != nil {
			ka.Release()
			s.failStore(w, r, err)
			return
		}
	}
	if countsAsBadCredential(g.Outcome) {
		ka.Fail()
	} else {
		ka.Release()
	}
	if g.Outcome != "" {
		s.deviceGrantRefused(w, r, "refresh_token", g)
		return
	}
	s.writeJSON(w, http.StatusOK, newDeviceTokenJSON(access, refresh, g.Device))
}

// handleDeviceRevoke is the client's sign-out (RFC 7009): token is the
// device's current access token or any of its refresh tokens still stored,
// client_id its client. It answers 200 also when nothing was revoked, so
// that the answer tells nothing about a token. For a device already revoked
// it ends the locked state of the offline copy. A token that does nothing
// (unknown, malformed, another client's or of any other revoked device)
// counts in the per-address limit for invalid credentials, as at the token
// endpoint; over the limit the answer is 429.
func (s *Server) handleDeviceRevoke(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	form := s.deviceForm(w, r)
	if form == nil {
		return
	}
	if p := missingParam(form, "token", "client_id"); p != "" {
		s.deviceTokenFail(w, oauthInvalidRequest, p+" is missing")
		return
	}
	ka, wait, err := s.badKeyRate.Begin(r.Context(), s.clientAddr(r))
	if s.attemptRefused(w, r, wait, err, "too many attempts; try again later") {
		return
	}
	defer ka.Release()
	token := form.Get("token")
	revoked := false
	if auth.ValidDeviceAccessFormat(token) || auth.ValidDeviceRefreshFormat(token) {
		e := s.requestEntry(r, store.TargetedEntry(store.ActorSession, "device.revoke"))
		revoked, err = s.store.RevokeDeviceByToken(withAudit(r, e), auth.HashToken(token), form.Get("client_id"))
		if err != nil {
			ka.Release()
			s.failStore(w, r, err)
			return
		}
		if revoked {
			s.log.Info("device signed out", "user", e.UserName, "device", *e.DeviceID)
		}
	}
	if revoked {
		ka.Release()
	} else {
		ka.Fail()
	}
	w.WriteHeader(http.StatusOK)
}

// countsAsBadCredential reports whether a refused grant counts in the
// per-address limit for invalid credentials: every refusal of the code or
// refresh token itself (unknown, invalid, expired, used, cancelled,
// revoked, reused, locked owner, auditor), as every refused API key and
// device token counts at use. A forced password change or 2FA setup, the
// device limit and the refresh rate do not: the credential is good and
// the client is told what to do.
func countsAsBadCredential(outcome string) bool {
	switch outcome {
	case "", store.DevicePasswordChange, store.DeviceTwoFactorSetup, store.DeviceLimitReached, store.DeviceRateLimited:
		return false
	}
	return true
}
