package web

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// The browser side of a device sign-in (#184, part 2a): the web UI takes
// the app's request from /device/authorize, checks it with the preview,
// and the user confirms it with the password (and 2FA code) or a passkey.
// The confirm stores a code for 60 seconds and answers the loopback
// redirect that carries it back to the app.

// deviceAuthorizePath is the page the app opens in the system browser
// with its request in the query: the web UI, like "/". The page takes the
// query out of the address before it sends anything (#184, part 3).
const deviceAuthorizePath = "/device/authorize"

// errDeviceSignInsOpen is the code of the confirm's 429 for too many
// confirmed sign-ins waiting for their app, so the page tells it apart
// from the login limiter's 429 (wrong passwords or codes).
const errDeviceSignInsOpen = "device_signins_open" //nolint:misspell // sign-ins

// deviceClientLabels are the clients a device may be and the names the
// confirm page shows: the label comes from the server, never from the
// request.
var deviceClientLabels = map[string]string{
	store.DeviceClientMac:     "archivum for Mac",
	store.DeviceClientWindows: "archivum for Windows",
}

// Bounds of a sign-in request.
const (
	maxDeviceState = 512
	maxDeviceName  = 64
)

// deviceAuthRequestJSON is the app's request, as the web UI took it from
// the address of /device/authorize (the OAuth parameter names).
type deviceAuthRequestJSON struct {
	ClientID            string `json:"client_id"`
	RedirectURI         string `json:"redirect_uri"`
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	Scope               string `json:"scope"`
	State               string `json:"state"`
	DeviceName          string `json:"device_name"`
}

// deviceAuthRequest is a checked request.
type deviceAuthRequest struct {
	client, redirect, challenge, state, name string
	scopes                                   []string
}

// parseDeviceAuthRequest checks the request against the rules of a
// device sign-in. The error names the parameter.
func parseDeviceAuthRequest(in deviceAuthRequestJSON) (*deviceAuthRequest, error) {
	if _, ok := deviceClientLabels[in.ClientID]; !ok {
		return nil, errors.New("client_id must be archivum-mac or archivum-windows")
	}
	redirect, ok := canonicalLoopbackRedirect(in.RedirectURI)
	if !ok {
		return nil, errors.New("redirect_uri must be http://127.0.0.1:PORT/callback or http://[::1]:PORT/callback")
	}
	if in.CodeChallengeMethod != "S256" {
		return nil, errors.New("code_challenge_method must be S256")
	}
	if !auth.ValidPKCEChallenge(in.CodeChallenge) {
		return nil, errors.New("code_challenge must be 43 characters of base64url (the SHA-256 of the verifier)")
	}
	scopes, ok := deviceScopes(in.Scope)
	if !ok {
		return nil, errors.New("scope must name read, sync or annotate, each at most once, separated by spaces")
	}
	if !validDeviceState(in.State) {
		return nil, errors.New("state must be 1 to 512 printable ASCII characters")
	}
	name := strings.TrimSpace(in.DeviceName)
	if !validDeviceName(name) {
		return nil, errors.New("device_name must be 1 to 64 characters, without control or format characters")
	}
	return &deviceAuthRequest{client: in.ClientID, redirect: redirect, challenge: in.CodeChallenge, state: in.State, name: name, scopes: scopes}, nil
}

// canonicalLoopbackRedirect accepts exactly http://127.0.0.1:PORT/callback
// and http://[::1]:PORT/callback with PORT 1 to 65535 in canonical decimal
// (RFC 8252 section 7.3): the parsed host and port are put together again
// and must give the same string, so that no other spelling of a host, a
// port, the path, a query or a fragment passes.
func canonicalLoopbackRedirect(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" {
		return "", false
	}
	host, port := u.Hostname(), u.Port()
	if host != "127.0.0.1" && host != "::1" {
		return "", false
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", false
	}
	canonical := "http://" + net.JoinHostPort(host, port) + "/callback"
	return canonical, raw == canonical
}

// deviceScopes parses a space-separated scope list into the canonical
// order of store.DeviceScopes.
func deviceScopes(s string) ([]string, bool) {
	if s == "" {
		return nil, false
	}
	seen := map[string]bool{}
	for _, sc := range strings.Split(s, " ") {
		if !slices.Contains(store.DeviceScopes, sc) || seen[sc] {
			return nil, false
		}
		seen[sc] = true
	}
	var out []string
	for _, sc := range store.DeviceScopes {
		if seen[sc] {
			out = append(out, sc)
		}
	}
	return out, true
}

func validDeviceState(s string) bool {
	if len(s) < 1 || len(s) > maxDeviceState {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// validDeviceName refuses control characters and format characters
// (Unicode Cf, such as bidi overrides, which could reverse the name on the
// confirm page).
func validDeviceName(name string) bool {
	if !utf8.ValidString(name) {
		return false
	}
	n := utf8.RuneCountInString(name)
	if n < 1 || n > maxDeviceName {
		return false
	}
	for _, c := range name {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			return false
		}
	}
	return true
}

// deviceRedirect is the loopback redirect with the code and the state,
// built with url.Values so that a state such as "x&code=y#z" comes back as
// one escaped value.
func deviceRedirect(req *deviceAuthRequest, code string) string {
	q := url.Values{}
	q.Set("code", code)
	q.Set("state", req.state)
	return req.redirect + "?" + q.Encode()
}

// devicePreviewJSON is what the confirm page shows.
type devicePreviewJSON struct {
	Client       string   `json:"client"`
	ClientLabel  string   `json:"clientLabel"`
	DeviceName   string   `json:"deviceName"`
	Scopes       []string `json:"scopes"`
	MatchingCode string   `json:"matchingCode"`
	User         string   `json:"user"`
	// TwoFactor: the user has 2FA on, so the password step-up needs a
	// code too.
	TwoFactor bool `json:"twoFactor"`
	// Passkeys: passkeys are on and the user has one.
	Passkeys bool `json:"passkeys"`
}

// handleDeviceAuthorizePreview checks a sign-in request for the confirm
// page. It stores nothing and records nothing.
func (s *Server) handleDeviceAuthorizePreview(w http.ResponseWriter, r *http.Request) {
	var in deviceAuthRequestJSON
	if !s.decode(w, r, &in) {
		return
	}
	req, err := parseDeviceAuthRequest(in)
	if err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	sess := currentSession(r)
	passkeys := false
	if s.webauthn != nil {
		list, err := s.store.ListPasskeys(r.Context(), sess.UserID)
		if err != nil {
			s.failStore(w, r, err)
			return
		}
		passkeys = len(list) > 0
	}
	s.writeJSON(w, http.StatusOK, devicePreviewJSON{
		Client: req.client, ClientLabel: deviceClientLabels[req.client], DeviceName: req.name, Scopes: req.scopes,
		MatchingCode: auth.DeviceMatchingCode(req.challenge), User: sess.UserName,
		TwoFactor: sess.TwoFactorEnabled, Passkeys: passkeys,
	})
}

// handleDeviceAuthorizePasskey starts a passkey step-up for the confirm:
// a ceremony with the logged-in user's passkeys, user verification
// required, with the limits of a passkey login start.
func (s *Server) handleDeviceAuthorizePasskey(w http.ResponseWriter, r *http.Request) {
	if !s.passkeysReady(w, r) {
		return
	}
	addr := s.clientAddr(r)
	if wait := s.limiter.AddrBlocked(addr); wait > 0 {
		s.tooMany(w, wait)
		return
	}
	if ok, wait := s.passkeyBegins.Allow(addr); !ok {
		s.tooMany(w, wait)
		return
	}
	slot, wait, full := s.passkeyOpen.Begin(s.passkeyOpenKeys(r)...)
	if slot == nil {
		if full {
			s.log.Warn("too many passkey logins in progress", "addr", s.clientIP(r), "key", addr)
		}
		s.tooMany(w, wait)
		return
	}
	defer slot.Release()
	sess := currentSession(r)
	var assertion *protocol.CredentialAssertion
	token, err := s.store.BeginPasskeyStepUp(r.Context(), sess.UserID, s.currentTime().Add(passkeyCeremonyTTL),
		func(handle []byte, records [][]byte) ([]byte, error) {
			user := &passkeyUser{handle: handle, name: sess.UserName}
			for _, rec := range records {
				var c webauthn.Credential
				if err := json.Unmarshal(rec, &c); err != nil {
					return nil, err
				}
				user.creds = append(user.creds, c)
			}
			a, session, err := s.webauthn.BeginLogin(user, webauthn.WithUserVerification(protocol.VerificationRequired))
			if err != nil {
				return nil, err
			}
			assertion = a
			return json.Marshal(session)
		})
	if errors.Is(err, store.ErrNoPasskey) {
		s.fail(w, r, http.StatusConflict, "you have no passkey; confirm with your password", nil)
		return
	}
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	slot.Succeed()
	s.writeJSON(w, http.StatusOK, ceremonyJSON{Token: token, PublicKey: assertion.Response})
}

// deviceAuthorizeJSON is the confirm: the request and the step-up, the
// password (and the 2FA code when 2FA is on) or a passkey.
//
// OfflineCopy comes from the confirm page, which sends it when it showed
// the text that names the offline copy (#245). It is not a part of the
// app's request: the app cannot ask for it past the user, and a page from
// before it does not send it.
type deviceAuthorizeJSON struct {
	deviceAuthRequestJSON
	OfflineCopy     bool            `json:"offlineCopy"`
	CurrentPassword string          `json:"currentPassword"`
	Code            string          `json:"code"`
	Passkey         *ceremonyResult `json:"passkey"`
}

type deviceRedirectJSON struct {
	Redirect string `json:"redirect"`
}

// handleDeviceAuthorize confirms a sign-in: the request is checked first
// (400 before any password is), then the step-up, then the code is stored
// under the user's row lock, if the confirming session still exists and the
// credentials did not change since the step-up.
func (s *Server) handleDeviceAuthorize(w http.ResponseWriter, r *http.Request) {
	var in deviceAuthorizeJSON
	if !s.decode(w, r, &in) {
		return
	}
	req, err := parseDeviceAuthRequest(in.deviceAuthRequestJSON)
	if err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	method := "password"
	var version int64 // of the credentials the step-up was checked against
	var ok bool
	if in.Passkey != nil {
		method = "passkey"
		version, ok = s.checkPasskeyStepUp(w, r, in.Passkey)
	} else {
		version, ok = s.checkOwnLogin(w, r, in.CurrentPassword, in.Code)
	}
	if !ok {
		return
	}
	if s.beforeDeviceAuthorizationStore != nil {
		s.beforeDeviceAuthorizationStore()
	}
	code, codeHash, err := auth.NewDeviceCode()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	sess := currentSession(r)
	e := s.selfEntry(r, "device.authorize")
	e.Detail("client", req.client)
	e.Detail("device_name", req.name)
	e.Detail("scopes", req.scopes)
	e.Detail("method", method)
	err = s.store.CreateDeviceAuthorization(withAudit(r, e), sess.UserID, version, store.NewDeviceAuthorization{
		CodeHash: codeHash, Client: req.client, Name: req.name, Scopes: req.scopes,
		RedirectURI: req.redirect, CodeChallenge: req.challenge, OfflineCopy: in.OfflineCopy,
		SessionHash: auth.HashSessionToken(s.sessionToken(r)), IdleCutoff: s.now().Add(-auth.IdleTimeout),
	})
	switch {
	case errors.Is(err, store.ErrSessionGone):
		s.fail(w, r, http.StatusUnauthorized, "login required", nil)
		return
	case errors.Is(err, store.ErrDeviceLimit):
		s.fail(w, r, http.StatusConflict, "you already have "+strconv.Itoa(store.MaxDevices)+" devices; revoke one first", nil)
		return
	case errors.Is(err, store.ErrDeviceSignInsOpen):
		secs := int(store.DeviceCodeTTL.Seconds())
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		s.writeJSON(w, http.StatusTooManyRequests, retryJSON{Error: "too many sign-ins are waiting for their app; try again later", Code: errDeviceSignInsOpen, RetryAfter: secs})
		return
	case errors.Is(err, store.ErrAuditorDevice):
		s.fail(w, r, http.StatusForbidden, errNotForAuditors, nil)
		return
	case err != nil:
		s.failStore(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, deviceRedirectJSON{Redirect: deviceRedirect(req, code)})
}

// checkPasskeyStepUp checks a passkey step-up of the logged-in user with
// the login limits: a failed one counts like a wrong password. It answers
// the request when it fails. version is as for checkOwnLogin.
func (s *Server) checkPasskeyStepUp(w http.ResponseWriter, r *http.Request, in *ceremonyResult) (version int64, ok bool) {
	if !s.passkeysReady(w, r) {
		return 0, false
	}
	sess := currentSession(r)
	a := s.beginAttempt(w, r, sess.UserName, errTooManyAttempts)
	if a == nil {
		return 0, false
	}
	defer a.Release()
	parsed, err := protocol.ParseCredentialRequestResponseBytes(in.Credential)
	if err != nil {
		a.Fail()
		s.fail(w, r, http.StatusBadRequest, "invalid passkey response", nil)
		return 0, false
	}
	verify := func(data, handle, credential []byte) ([]byte, error) {
		var session webauthn.SessionData
		var cred webauthn.Credential
		if err := json.Unmarshal(data, &session); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(credential, &cred); err != nil {
			return nil, err
		}
		user := &passkeyUser{handle: handle, name: sess.UserName, creds: []webauthn.Credential{cred}}
		got, err := s.webauthn.ValidateLogin(user, session, parsed)
		if err != nil {
			return nil, err
		}
		if got.Authenticator.CloneWarning {
			return nil, errors.New("sign count did not increase")
		}
		return json.Marshal(got)
	}
	_, version, err = s.store.CompletePasskeyStepUp(r.Context(), sess.UserID, in.Token, parsed.RawID, verify)
	switch {
	case errors.Is(err, store.ErrCeremonyExpired):
		a.Release()
		s.fail(w, r, http.StatusUnauthorized, "the passkey confirmation has expired; try again", nil)
		return 0, false
	case errors.Is(err, store.ErrPasskeyUnknown), errors.Is(err, store.ErrPasskeyInvalid):
		a.Fail()
		s.log.Info("device sign-in: passkey not accepted", "user", sess.UserName, "addr", s.clientIP(r))
		s.fail(w, r, http.StatusUnauthorized, "the passkey was not accepted", nil)
		return 0, false
	case errors.Is(err, store.ErrUserLocked):
		a.Release()
		s.fail(w, r, http.StatusForbidden, "this user is locked", nil)
		return 0, false
	case err != nil:
		a.Release()
		s.failStore(w, r, err)
		return 0, false
	}
	a.Succeed()
	return version, true
}
