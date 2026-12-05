package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/keepia/archive/internal/archive"
	"github.com/keepia/archive/internal/auth"
	"github.com/keepia/archive/internal/imapsync"
	"github.com/keepia/archive/internal/oauth"
	"github.com/keepia/archive/internal/store"
)

// Signing in with Microsoft or Google (keepia/archive#3, part 4). The
// session cookie is SameSite=Strict, so the browser does not send it on
// the provider's redirect to /oauth/callback: that route only serves the
// page, which sends code and state back with POST /api/oauth/flows/finish,
// a same-origin JSON request with the session. Every step is such a
// request; nothing happens on a GET.
//
// Never in an answer, log line, audit entry or error: a token, the code,
// the state, the verifier, the client secret or the authorize URL. The
// authorize URL goes only into the answer of the start, to the session
// that started the flow; the state reaches the server only in request
// bodies and is stored as its SHA-256.

// The paths of the flow endpoints.
const (
	oauthFlowsPath      = "/api/oauth/flows"
	oauthFlowFinishPath = "/api/oauth/flows/finish"
)

// Codes of the flow's answers.
const (
	// errOAuthOrigin: the archive was opened at another address than the
	// public URL, to which the provider sends the browser back.
	errOAuthOrigin = "oauth_origin"
	// errOAuthScope: the user did not grant access to mail.
	errOAuthScope = "oauth_scope"
	// errOAuthOtherMailbox: a reconnect or switch with another mailbox.
	errOAuthOtherMailbox = "oauth_other_mailbox"
	// errOAuthRefused: the provider refused the code (used, expired, or a
	// code of another flow).
	errOAuthRefused = "oauth_refused"
	// errOAuthFlow: no such flow (expired, used, of another user or
	// session).
	errOAuthFlow = "oauth_flow"
	// errOAuthFlows: too many flows in progress.
	errOAuthFlows = "oauth_flows"
)

// The longest state and code taken; real ones are far shorter.
const (
	maxOAuthState = 128
	maxOAuthCode  = 4096
)

// maxOAuthUsername is the longest user name taken from a sign-in.
const maxOAuthUsername = 254

// oauthBeginInput is the body of POST /api/oauth/flows.
type oauthBeginInput struct {
	Provider string `json:"provider"`
	// Account names one of the caller's accounts: an OAuth account to
	// reconnect, or a Gmail password account to switch to Google.
	Account *string `json:"account"`
}

// oauthBeginJSON is the answer of the start: the page opens AuthorizeURL
// in the same tab.
type oauthBeginJSON struct {
	AuthorizeURL string `json:"authorizeUrl"`
}

// oauthFinishInput is the body of POST /api/oauth/flows/finish: what the
// provider sent back to /oauth/callback.
type oauthFinishInput struct {
	State string `json:"state"`
	Code  string `json:"code"`
}

// oauthFinishJSON is the answer of the finish. Result is "pending" for a
// new account (saved with POST /api/accounts, auth oauth2 and the state as
// flow), "reconnected" or "switched" for an account.
type oauthFinishJSON struct {
	Result   string `json:"result"`
	Provider string `json:"provider"`
	// Account is the name of the reconnected or switched account.
	Account string `json:"account,omitempty"`
	// Username, SuggestedName and SuggestedExclusions prefill the new
	// account; ExpiresAt is when the sign-in must be saved by.
	Username            string     `json:"username,omitempty"`
	SuggestedName       string     `json:"suggestedName,omitempty"`
	SuggestedExclusions []string   `json:"suggestedExclusions,omitempty"`
	ExpiresAt           *time.Time `json:"expiresAt,omitempty"`
}

// oauthProviderJSON is a configured provider in GET /api/accounts.
type oauthProviderJSON struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// oauthFlowID is the stored id of a flow: the SHA-256 of its state.
func oauthFlowID(state string) []byte {
	sum := sha256.Sum256([]byte(state))
	return sum[:]
}

// sessionBinding is the SHA-256 of the request's session token, to which a
// flow's sealed values are bound; nil without a session.
func (s *Server) sessionBinding(r *http.Request) []byte {
	token, ok := r.Context().Value(sessionTokenKey{}).(string)
	if !ok || token == "" {
		return nil
	}
	return auth.HashSessionToken(token)
}

// oauthClient returns the app of provider id, answering 400 for an
// unknown provider and 409 for one that is not configured.
func (s *Server) oauthClient(w http.ResponseWriter, r *http.Request, id string) (*oauth.Client, bool) {
	if c, ok := s.syncer.Creds().Client(id); ok {
		return c, true
	}
	switch id {
	case "":
		s.fail(w, r, http.StatusBadRequest, "provider is required", nil)
	case oauth.Microsoft, oauth.Google:
		s.fail(w, r, http.StatusConflict, fmt.Sprintf("sign-in with %s is not configured on this server", archive.ProviderName(id)), nil)
	default:
		s.fail(w, r, http.StatusBadRequest, `provider must be "microsoft" or "google"`, nil)
	}
	return nil, false
}

// failFlowGone answers a flow that does not exist for the request: never
// started, expired, used, of another user or of another session alike.
func (s *Server) failFlowGone(w http.ResponseWriter) {
	s.writeJSON(w, http.StatusNotFound, apiError{Error: store.ErrOAuthFlowGone.Error(), Code: errOAuthFlow})
}

// failProvider answers a failed call to the provider's token endpoint by
// its class (oauth.Class). The error names the provider, the OAuth error
// code and a cleaned description, never a token or secret; it is logged.
func (s *Server) failProvider(w http.ResponseWriter, r *http.Request, p oauth.Provider, err error) {
	s.log.Warn("oauth: sign-in at the provider failed", "provider", p.ID, "user", userID(r), "err", err)
	switch oauth.ClassOf(err) {
	case oauth.ClassGrantRefused:
		s.writeJSON(w, http.StatusConflict, apiError{
			Error: fmt.Sprintf("%s did not accept the sign-in; start it again", p.Name), Code: errOAuthRefused,
		})
	case oauth.ClassConfig:
		s.fail(w, r, http.StatusBadGateway, fmt.Sprintf("sign-in with %s is not set up correctly on this server; tell the administrator", p.Name), nil)
	default:
		s.fail(w, r, http.StatusBadGateway, fmt.Sprintf("sign-in with %s failed; try again", p.Name), nil)
	}
}

// handleBeginOAuthFlow starts a sign-in: POST /api/oauth/flows.
func (s *Server) handleBeginOAuthFlow(w http.ResponseWriter, r *http.Request) {
	if !s.requireManage(w, r) {
		return
	}
	var in oauthBeginInput
	if !s.decode(w, r, &in) {
		return
	}
	c, ok := s.oauthClient(w, r, in.Provider)
	if !ok {
		return
	}
	// The provider sends the browser back to the public URL: a page opened
	// at another address would come back without its session.
	if s.publicOrigin == "" || !strings.EqualFold(r.Header.Get("Origin"), s.publicOrigin) {
		s.writeJSON(w, http.StatusConflict, apiError{
			Error: fmt.Sprintf("open the archive at %s to sign in with %s", s.publicOrigin, c.Provider.Name), Code: errOAuthOrigin,
		})
		return
	}
	session := s.sessionBinding(r)
	if session == nil {
		s.fail(w, r, http.StatusUnauthorized, "login required", nil)
		return
	}
	var accountID *int64
	if in.Account != nil {
		a, ok := s.pathOwnAccount(w, r, *in.Account)
		if !ok {
			return
		}
		if !s.oauthTargetAllowed(w, r, a, c.Provider) {
			return
		}
		accountID = &a.ID
	}
	state := rand.Text() + rand.Text() // 2 × 128 random bits
	id := oauthFlowID(state)
	verifier := oauth.NewVerifier()
	enc, err := archive.SealFlowVerifier(s.syncer.Sealer, id, session, verifier)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	err = s.store.BeginOAuthFlow(r.Context(), store.OAuthFlow{ID: id, UserID: userID(r), AccountID: accountID, Provider: c.Provider.ID, VerifierEnc: enc})
	switch {
	case errors.Is(err, store.ErrOAuthFlowsPerUser):
		s.writeJSON(w, http.StatusTooManyRequests, apiError{Error: err.Error(), Code: errOAuthFlows})
		return
	case errors.Is(err, store.ErrOAuthFlowsTotal):
		s.log.Warn("oauth: the limit of sign-ins in progress is reached", "limit", store.MaxOAuthFlows, "user", userID(r))
		s.writeJSON(w, http.StatusTooManyRequests, apiError{Error: err.Error(), Code: errOAuthFlows})
		return
	case err != nil:
		s.failStore(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, oauthBeginJSON{AuthorizeURL: c.AuthCodeURL(state, verifier)})
}

// pathOwnAccount loads one of the caller's accounts by name for a sign-in:
// 404 for an unknown name and for another user's account (a share
// recipient's too: reconnect and switch are the owner's), 409 for a
// removed account or one without a server.
func (s *Server) pathOwnAccount(w http.ResponseWriter, r *http.Request, name string) (*store.Account, bool) {
	a, err := s.store.GetOwnedAccount(r.Context(), userID(r), name)
	if err != nil {
		s.failStore(w, r, err)
		return nil, false
	}
	if a.RemovedAt != nil {
		s.fail(w, r, http.StatusConflict, "account was removed; its archived mail is kept, but it cannot be changed or synced", nil)
		return nil, false
	}
	if !a.Kind.HasServer() {
		s.fail(w, r, http.StatusConflict, store.ErrNoServer.Error(), nil)
		return nil, false
	}
	return a, true
}

// oauthTargetAllowed checks that a sign-in with p may replace the grant of
// account a: an OAuth account of the same provider (reconnect), or a
// password account on Google's IMAP server (switch to Google).
func (s *Server) oauthTargetAllowed(w http.ResponseWriter, r *http.Request, a *store.Account, p oauth.Provider) bool {
	switch {
	case a.IsOAuth() && a.OAuthProvider != p.ID:
		s.fail(w, r, http.StatusConflict, fmt.Sprintf("the account signs in with %s", archive.ProviderName(a.OAuthProvider)), nil)
		return false
	case !a.IsOAuth() && p.ID != oauth.Google:
		s.fail(w, r, http.StatusConflict, "only a Gmail account with a password can switch to a sign-in, with Google", nil)
		return false
	case !a.IsOAuth() && !onProviderServer(a, p):
		s.fail(w, r, http.StatusConflict, fmt.Sprintf("only an account on %s can switch to sign-in with %s", p.IMAP.Host, p.Name), nil)
		return false
	}
	return true
}

// onProviderServer reports whether a is a password account on provider
// p's IMAP server: one that can switch to sign-in with p.
func onProviderServer(a *store.Account, p oauth.Provider) bool {
	return !a.IsOAuth() && strings.EqualFold(strings.TrimSuffix(a.Host, "."), p.IMAP.Host)
}

// handleFinishOAuthFlow takes what the provider sent back: POST
// /api/oauth/flows/finish. It exchanges the code with the flow's verifier,
// checks the grant and logs in to IMAP; then it keeps the token in the
// flow for a new account, or replaces the grant of the flow's account.
func (s *Server) handleFinishOAuthFlow(w http.ResponseWriter, r *http.Request) {
	if !s.requireManage(w, r) {
		return
	}
	var in oauthFinishInput
	if !s.decode(w, r, &in) {
		return
	}
	if in.State == "" || in.Code == "" || len(in.State) > maxOAuthState || len(in.Code) > maxOAuthCode {
		s.fail(w, r, http.StatusBadRequest, "state and code are required", nil)
		return
	}
	ctx := r.Context()
	id := oauthFlowID(in.State)
	f, err := s.store.GetOAuthFlow(ctx, id, userID(r))
	if errors.Is(err, store.ErrOAuthFlowGone) || err == nil && f.TokenEnc != nil {
		s.failFlowGone(w)
		return
	}
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	verifier, err := archive.OpenFlowVerifier(s.syncer.Sealer, id, s.sessionBinding(r), f.VerifierEnc)
	if err != nil {
		// Another session of the user: as if there were no flow.
		s.failFlowGone(w)
		return
	}
	c, ok := s.oauthClient(w, r, f.Provider)
	if !ok {
		return
	}
	p := c.Provider
	var a *store.Account
	if f.AccountID != nil {
		if a, ok = s.flowAccount(w, r, *f.AccountID); !ok {
			return
		}
	}
	tok, err := c.Exchange(ctx, in.Code, verifier)
	if err != nil {
		s.failProvider(w, r, p, err)
		return
	}
	// Google's consent page lets the user untick access to mail.
	if !tok.HasScope(p.IMAPScope) {
		s.writeJSON(w, http.StatusConflict, apiError{Error: "grant access to mail to continue", Code: errOAuthScope})
		return
	}
	who := tok.Identity
	username := who.Username()
	if a != nil {
		username = a.Username
		if !sameMailbox(a, p, who) {
			s.writeJSON(w, http.StatusConflict, apiError{
				Error: fmt.Sprintf("%s; sign in as %s", store.ErrOAuthOtherMailbox, a.Username), Code: errOAuthOtherMailbox,
			})
			return
		}
	} else if err := checkOAuthUsername(username); err != nil {
		s.fail(w, r, http.StatusBadGateway, fmt.Sprintf("%s named no usable mail address", p.Name), nil)
		return
	}
	var folders []imapsync.Folder
	server := &store.Account{Host: p.IMAP.Host, Port: p.IMAP.Port, Username: username}
	if !s.loginCheck(w, r, server, false, http.StatusUnprocessableEntity, func(ctx context.Context) (err error) {
		folders, err = s.syncer.CheckOAuthLogin(ctx, p, username, tok.AccessToken)
		return err
	}) {
		return
	}
	grant := archive.OAuthToken{Refresh: tok.RefreshToken, Scope: tok.Scope}
	if a != nil {
		s.replaceGrant(w, r, a, f, p, who, grant)
		return
	}
	enc, err := archive.SealFlowToken(s.syncer.Sealer, id, s.sessionBinding(r), grant)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	if err := s.store.SetOAuthFlowToken(ctx, id, userID(r), enc, who.Subject, username); errors.Is(err, store.ErrOAuthFlowGone) {
		s.failFlowGone(w)
		return
	} else if err != nil {
		s.failStore(w, r, err)
		return
	}
	expires := f.ExpiresAt.UTC()
	s.writeJSON(w, http.StatusOK, oauthFinishJSON{
		Result: "pending", Provider: p.ID, Username: username, SuggestedName: s.suggestAccountName(ctx, userID(r), username),
		SuggestedExclusions: nonNilList(archive.SuggestExclusions(folders, nil, nil)), ExpiresAt: &expires,
	})
}

// flowAccount loads the account of a reconnect or switch: still the
// caller's, not removed.
func (s *Server) flowAccount(w http.ResponseWriter, r *http.Request, id int64) (*store.Account, bool) {
	a, err := s.store.GetAccount(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || err == nil && (a.OwnerID == nil || *a.OwnerID != userID(r) || a.RemovedAt != nil) {
		s.failFlowGone(w)
		return nil, false
	}
	if err != nil {
		s.failStore(w, r, err)
		return nil, false
	}
	return a, true
}

// sameMailbox reports whether the sign-in id is of account a's mailbox: a
// reconnect needs the stored provider and subject, a switch a verified
// e-mail address equal to the user name (without case). The store checks
// again under the account's lock.
func sameMailbox(a *store.Account, p oauth.Provider, id *oauth.Identity) bool {
	if a.IsOAuth() {
		return a.OAuthProvider == p.ID && a.OAuthSubject == id.Subject
	}
	return id.EmailVerified && id.Email != "" && strings.EqualFold(strings.TrimSpace(a.Username), id.Email)
}

// replaceGrant stores the new grant of account a from flow f: reconnect or
// switch, with an account.change entry (field oauth). The cached access
// token of the old grant is dropped and a sync is queued.
func (s *Server) replaceGrant(w http.ResponseWriter, r *http.Request, a *store.Account, f *store.OAuthFlow, p oauth.Provider,
	id *oauth.Identity, grant archive.OAuthToken) {
	enc, err := archive.SealOAuthToken(s.syncer.Sealer, a.ID, grant)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	switched := !a.IsOAuth()
	rc := store.OAuthReconnect{
		FlowID: f.ID, UserID: userID(r), Provider: p.ID, Subject: id.Subject, TokenEnc: enc,
		Switch: switched, Email: id.Email, Host: p.IMAP.Host, Port: p.IMAP.Port, TLSMode: store.TLSMode(p.IMAP.TLSMode),
	}
	e := s.targetedEntry(r, "account.change")
	auditAccount(e, a)
	err = s.store.ReconnectOAuth(withAudit(r, e), a.Ref(), rc)
	switch {
	case errors.Is(err, store.ErrOAuthFlowGone), errors.Is(err, store.ErrNotFound):
		s.failFlowGone(w)
		return
	case errors.Is(err, store.ErrOAuthOtherMailbox):
		s.writeJSON(w, http.StatusConflict, apiError{
			Error: fmt.Sprintf("%s; sign in as %s", store.ErrOAuthOtherMailbox, a.Username), Code: errOAuthOtherMailbox,
		})
		return
	case errors.Is(err, store.ErrOAuthSwitchServer), errors.Is(err, store.ErrStale):
		s.fail(w, r, http.StatusConflict, err.Error(), nil)
		return
	case err != nil:
		s.failStore(w, r, err)
		return
	}
	// This process may hold an access token of the old grant.
	s.syncer.Creds().Forget(a.ID)
	result := "reconnected"
	if switched {
		result = "switched"
	}
	s.log.Info("oauth: account "+result, "account", a.Name, "provider", p.ID)
	if a.Enabled && s.runner != nil {
		s.runner.Enqueue(a.ID)
	}
	s.writeJSON(w, http.StatusOK, oauthFinishJSON{Result: result, Provider: p.ID, Account: a.Name})
}

// checkOAuthUsername checks a user name from a sign-in: not empty, not too
// long, no spaces or control characters.
func checkOAuthUsername(u string) error {
	if u == "" || len(u) > maxOAuthUsername || !utf8.ValidString(u) ||
		strings.ContainsFunc(u, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return errors.New("username must be a mail address without spaces")
	}
	return nil
}

// suggestAccountName is the name suggested for a new account of the
// mailbox username: the address if it is a valid, free account name,
// else with " 2", " 3" ... appended; empty if none is found.
func (s *Server) suggestAccountName(ctx context.Context, owner int64, username string) string {
	base := username
	if archive.ValidateAccountName(base) != nil {
		return ""
	}
	for i := 1; i <= 10; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s %d", base, i)
		}
		if archive.ValidateAccountName(name) != nil {
			return ""
		}
		if _, err := s.store.GetOwnedAccount(ctx, owner, name); errors.Is(err, store.ErrNotFound) {
			return name
		} else if err != nil {
			return ""
		}
	}
	return ""
}

// createOAuthAccount handles POST /api/accounts with auth "oauth2": a new
// account from a finished sign-in (flow, the state of the sign-in). Its
// server is the provider's, never one of the request; the user name is
// the sign-in's unless the request sets one. The login check and the
// folder confirmation are those of a password account; saving uses up
// the flow.
func (s *Server) createOAuthAccount(w http.ResponseWriter, r *http.Request, in *accountInput) {
	if in.Host != nil || in.Port != nil || in.TLS != nil || in.Password != nil {
		s.fail(w, r, http.StatusBadRequest, "an account that signs in with Microsoft or Google has no server or password to set", nil)
		return
	}
	if in.Flow == nil || *in.Flow == "" || len(*in.Flow) > maxOAuthState {
		s.fail(w, r, http.StatusBadRequest, "flow is required: the state of the finished sign-in", nil)
		return
	}
	ctx := r.Context()
	owner := userID(r)
	a := &store.Account{Enabled: true, OwnerID: &owner, Auth: store.AuthOAuth2}
	if in.Name != nil {
		a.Name = *in.Name
	}
	if err := archive.ValidateAccountName(a.Name); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	if own, err := s.ownIntervalChange(in, nil); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	} else if own != nil {
		a.SyncInterval = own.D
	}
	if in.ExcludedFolders != nil {
		a.ExcludedFolders = *in.ExcludedFolders
	}
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	}
	id := oauthFlowID(*in.Flow)
	f, err := s.store.GetOAuthFlow(ctx, id, owner)
	if errors.Is(err, store.ErrOAuthFlowGone) || err == nil && f.AccountID != nil {
		s.failFlowGone(w)
		return
	}
	if err != nil {
		s.failStore(w, r, err)
		return
	}
	if f.TokenEnc == nil {
		s.writeJSON(w, http.StatusConflict, apiError{Error: "the sign-in has not come back yet; finish it first", Code: errOAuthFlow})
		return
	}
	grant, err := archive.OpenFlowToken(s.syncer.Sealer, id, s.sessionBinding(r), f.TokenEnc)
	if errors.Is(err, archive.ErrFlowSession) {
		s.failFlowGone(w)
		return
	}
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	c, ok := s.oauthClient(w, r, f.Provider)
	if !ok {
		return
	}
	p := c.Provider
	a.Username = f.Username
	if in.Username != nil {
		a.Username = strings.TrimSpace(*in.Username)
	}
	if err := checkOAuthUsername(a.Username); err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	// The preset's server, whatever the request or the flow says.
	a.Host, a.Port, a.TLSMode = p.IMAP.Host, p.IMAP.Port, store.TLSMode(p.IMAP.TLSMode)
	a.OAuthProvider, a.OAuthSubject = p.ID, f.Subject
	if _, err := s.store.GetOwnedAccount(ctx, owner, a.Name); err == nil {
		s.fail(w, r, http.StatusConflict, fmt.Sprintf("an account named %q already exists (removed accounts keep their name)", a.Name), nil)
		return
	}
	tok, err := c.Refresh(ctx, grant.Refresh)
	if err != nil {
		s.failProvider(w, r, p, err)
		return
	}
	if tok.Rotated {
		// The provider issued a new refresh token: that one is stored.
		grant.Refresh = tok.RefreshToken
	}
	var folders []imapsync.Folder
	if !s.loginCheck(w, r, a, false, http.StatusUnprocessableEntity, func(ctx context.Context) (err error) {
		folders, err = s.syncer.CheckOAuthLogin(ctx, p, a.Username, tok.AccessToken)
		return err
	}) {
		return
	}
	if suggest := archive.SuggestExclusions(folders, a.IncludedFolders, a.ExcludedFolders); len(suggest) > 0 && !in.ConfirmFolders {
		s.writeJSON(w, http.StatusConflict, folderConfirmation{
			Error:               "the server marks these folders as trash or spam; confirm whether to archive them",
			SuggestedExclusions: suggest,
		})
		return
	}
	seal := func(accountID int64) ([]byte, error) {
		return archive.SealOAuthToken(s.syncer.Sealer, accountID, grant)
	}
	e := s.targetedEntry(r, "account.add")
	e.SetTarget(store.TargetAccount, "", a.Name) // the ID is set when it exists
	e.Detail("kind", string(store.KindIMAP))
	e.Detail("auth", string(store.AuthOAuth2))
	e.Detail("provider", p.ID)
	err = s.store.CreateAccountFromOAuthFlow(withAudit(r, e), a, id, owner, f.TokenEnc, seal)
	switch {
	case errors.Is(err, store.ErrOAuthFlowGone):
		s.failFlowGone(w)
		return
	case errors.Is(err, store.ErrConflict):
		s.fail(w, r, http.StatusConflict, fmt.Sprintf("an account named %q already exists", a.Name), nil)
		return
	case err != nil:
		s.failStore(w, r, err)
		return
	}
	s.log.Info("account added", "account", a.Name, "provider", p.ID)
	if a.Enabled && s.runner != nil {
		s.runner.Enqueue(a.ID)
	}
	s.writeJSON(w, http.StatusCreated, map[string]string{"name": a.Name})
}
