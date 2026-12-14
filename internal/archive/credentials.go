package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/keepia/archive/internal/crypto"
	"github.com/keepia/archive/internal/imapsync"
	"github.com/keepia/archive/internal/oauth"
	"github.com/keepia/archive/internal/store"
)

// A refresh token is sealed with the secret key and the account ID under
// a seal context of its own, so the password path (passwordContext and
// its legacy form, both "account-password:...") can never open one, and a
// ciphertext cannot be moved to another account.
func oauthTokenContext(accountID int64) []byte {
	return []byte("account-oauth-token:id:" + strconv.FormatInt(accountID, 10))
}

// OAuthToken is what an OAuth account stores sealed: the refresh token and
// the scopes granted with it.
type OAuthToken struct {
	Refresh oauth.Secret
	Scope   string
}

// sealedToken is the sealed form of an OAuthToken.
type sealedToken struct {
	Version int    `json:"v"`
	Refresh string `json:"refresh_token"`
	Scope   string `json:"scope,omitempty"`
}

// errTokenUnreadable hides why a token could not be read: a decoding
// error may quote what it read.
var errTokenUnreadable = errors.New("the stored OAuth token cannot be read")

// SealOAuthToken seals an OAuth account's refresh token and scope for
// storage (store.Account.OAuthTokenEnc).
func SealOAuthToken(sealer *crypto.Sealer, accountID int64, t OAuthToken) ([]byte, error) {
	if t.Refresh.IsZero() {
		return nil, errors.New("seal the OAuth token: no refresh token")
	}
	return sealToken(sealer, t, oauthTokenContext(accountID))
}

// sealToken seals t under the seal context assoc and checks that it opens.
func sealToken(sealer *crypto.Sealer, t OAuthToken, assoc []byte) ([]byte, error) {
	plain, err := json.Marshal(sealedToken{Version: 1, Refresh: t.Refresh.Reveal(), Scope: t.Scope})
	if err != nil {
		return nil, errors.New("seal the OAuth token: encoding failed")
	}
	enc, err := sealer.Seal(plain, assoc)
	if err != nil {
		return nil, err
	}
	// Never store a token that cannot be read back.
	if check, err := sealer.Open(enc, assoc); err != nil || !bytes.Equal(check, plain) {
		return nil, errors.New("encrypting the OAuth token failed")
	}
	return enc, nil
}

// errSealOpen: a sealed token does not open with the key and context.
var errSealOpen = errors.New("decrypt the OAuth token: wrong key or context")

// OpenOAuthToken opens a sealed refresh token of account accountID.
func OpenOAuthToken(sealer *crypto.Sealer, accountID int64, enc []byte) (OAuthToken, error) {
	if len(enc) == 0 {
		return OAuthToken{}, errors.New("the account has no stored OAuth token")
	}
	return openToken(sealer, enc, oauthTokenContext(accountID))
}

// openToken opens a token sealed under assoc.
func openToken(sealer *crypto.Sealer, enc, assoc []byte) (OAuthToken, error) {
	plain, err := sealer.Open(enc, assoc)
	if err != nil {
		return OAuthToken{}, fmt.Errorf("%w: %w", errSealOpen, err)
	}
	var t sealedToken
	if err := json.Unmarshal(plain, &t); err != nil || t.Version != 1 || t.Refresh == "" {
		return OAuthToken{}, errTokenUnreadable
	}
	return OAuthToken{Refresh: oauth.NewSecret(t.Refresh), Scope: t.Scope}, nil
}

// DialFunc connects to an IMAP server and logs in (imapsync.Dial).
type DialFunc func(context.Context, imapsync.Config) (*imapsync.Conn, error)

// Credentials signs accounts in to their IMAP servers: an account with its
// stored password, an OAuth account (keepia/archive#3) with an access
// token of its provider, refreshed when needed. The syncer, the web server
// and the CLI use it for every login with an account's stored
// credentials. Access tokens stay in memory, cached per process
// (oauth.Refresher); refresh tokens stay sealed in the store and are read
// fresh before each refresh. Safe for concurrent use.
type Credentials struct {
	store  *store.Store
	sealer *crypto.Sealer
	log    *slog.Logger
	// providers holds the configured providers by ID; the only ones an
	// OAuth account can sign in with.
	providers map[string]*providerCredentials
}

type providerCredentials struct {
	client    *oauth.Client
	refresher *oauth.Refresher
}

// NewCredentials returns the credentials of the accounts in st, whose
// secrets are sealed with sealer, with the OAuth apps clients (one per
// provider; none: OAuth accounts cannot sign in). log gets the refreshes'
// lines, naming accounts and providers only; nil discards.
func NewCredentials(st *store.Store, sealer *crypto.Sealer, log *slog.Logger, clients ...*oauth.Client) *Credentials {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := &Credentials{store: st, sealer: sealer, log: log, providers: map[string]*providerCredentials{}}
	ts := &tokenStore{store: st, sealer: sealer}
	for _, cl := range clients {
		c.providers[cl.Provider.ID] = &providerCredentials{client: cl, refresher: oauth.NewRefresher(cl, ts, log)}
	}
	return c
}

// Provider returns the configured provider with ID id.
func (c *Credentials) Provider(id string) (oauth.Provider, bool) {
	p, ok := c.providers[id]
	if !ok {
		return oauth.Provider{}, false
	}
	return p.client.Provider, true
}

// Forget drops the cached access token of an account at every provider:
// when its grant is replaced (reconnect) or removed. The process that
// replaces a grant calls it, so it is not served the old grant's token.
func (c *Credentials) Forget(accountID int64) {
	for _, p := range c.providers {
		p.refresher.Forget(accountID)
	}
}

// ProviderName is the name of provider id for messages, also when it is
// not configured.
func ProviderName(id string) string {
	switch id {
	case oauth.Microsoft:
		return "Microsoft"
	case oauth.Google:
		return "Google"
	}
	return strconv.Quote(id)
}

// ErrOAuthNotConfigured is returned for an OAuth account whose provider
// has no app configured on this server.
var ErrOAuthNotConfigured = errors.New("sign-in with this provider is not configured on this server")

// IMAPRefusedHint follows the IMAP server's refusal of a fresh access
// token: the grant works, but the mailbox cannot be read with it.
const IMAPRefusedHint = "IMAP may be off for this mailbox or blocked by the tenant"

// Dial connects to the account's IMAP server and logs in. base carries the
// limits (MaxFolders, IdleTimeout, MaxRead, ...); its server and
// credentials are replaced. A password account logs in to its own server
// with its stored password. An OAuth account logs in with an access token,
// to its provider's IMAP server only (host, port and TLS mode of the
// preset, never the account's columns) and without a password; if the
// server refuses a cached token, it drops it and tries once more with a
// fresh one. A refresh the provider refuses flags the grant (store.
// SetOAuthRefused), a successful one clears the flag; no IMAP connection
// is made then. dial nil is imapsync.Dial.
func (c *Credentials) Dial(ctx context.Context, a *store.Account, base imapsync.Config, dial DialFunc) (*imapsync.Conn, error) {
	if dial == nil {
		dial = imapsync.Dial
	}
	cfg := base
	cfg.Username = a.Username
	if !a.IsOAuth() {
		password, err := OpenPassword(c.sealer, a)
		if err != nil {
			return nil, err
		}
		cfg.Host, cfg.Port, cfg.TLSMode = a.Host, a.Port, string(a.TLSMode)
		cfg.Password, cfg.AccessToken = password, ""
		return dial(ctx, cfg)
	}
	p, ok := c.providers[a.OAuthProvider]
	if !ok {
		return nil, fmt.Errorf("%w (%s)", ErrOAuthNotConfigured, ProviderName(a.OAuthProvider))
	}
	imap := p.client.Provider.IMAP
	cfg.Host, cfg.Port, cfg.TLSMode, cfg.Password = imap.Host, imap.Port, imap.TLSMode, ""
	access, err := c.accessToken(ctx, a, p)
	if err != nil {
		return nil, err
	}
	cfg.AccessToken = access.Value.Reveal()
	conn, err := dial(ctx, cfg)
	if err == nil || !tokenRefused(err) {
		return conn, err
	}
	// The server refused the token. A cached one may have been revoked
	// early: drop it and try once with a fresh one.
	p.refresher.Forget(a.ID)
	if access.Cached {
		c.log.Info("oauth: the IMAP server refused a cached access token; trying a fresh one", "provider", a.OAuthProvider, "account", a.ID)
		if access, err = c.accessToken(ctx, a, p); err != nil {
			return nil, err
		}
		cfg.AccessToken = access.Value.Reveal()
		if conn, err = dial(ctx, cfg); err == nil || !tokenRefused(err) {
			return conn, err
		}
		p.refresher.Forget(a.ID)
	}
	return nil, fmt.Errorf("%w; %s", err, IMAPRefusedHint)
}

// tokenRefused reports whether the IMAP server refused the login: an
// XOAUTH2 refusal, or another login error (Gmail may answer BAD to the
// client's answer to its challenge). Without XOAUTH2 at all, no token
// helps.
func tokenRefused(err error) bool {
	if errors.Is(err, imapsync.ErrNoXOAUTH2) {
		return false
	}
	if _, ok := errors.AsType[*imapsync.XOAUTH2Error](err); ok {
		return true
	}
	return imapsync.CategoryOf(err) == imapsync.CategoryLogin
}

// accessToken returns an access token for OAuth account a from the
// refresh token stored now, and flags or clears the refusal by the
// outcome.
func (c *Credentials) accessToken(ctx context.Context, a *store.Account, p *providerCredentials) (oauth.AccessToken, error) {
	name := p.client.Provider.Name
	state, err := c.store.OAuthToken(ctx, a.ID)
	if errors.Is(err, store.ErrNotFound) {
		return oauth.AccessToken{}, ErrAccountRemoved
	}
	if err != nil {
		return oauth.AccessToken{}, err
	}
	if state.TokenEnc == nil {
		return oauth.AccessToken{}, ErrAccountRemoved
	}
	if state.Provider != p.client.Provider.ID {
		return oauth.AccessToken{}, errors.New("the account's provider changed meanwhile")
	}
	tok, err := OpenOAuthToken(c.sealer, a.ID, state.TokenEnc)
	if err != nil {
		return oauth.AccessToken{}, err
	}
	access, err := p.refresher.AccessToken(ctx, a.ID, tok.Refresh)
	if err == nil {
		if state.RefusedAt != nil && !access.Cached {
			// The grant works again (the provider was wrong, or the flag
			// came from a refusal of this very token that it took back).
			// Only a refresh shows that: a token from this process's
			// cache says nothing about a refusal another process got.
			if _, err := c.store.ClearOAuthRefused(context.WithoutCancel(ctx), a.ID, state.TokenEnc); err != nil {
				c.log.Warn("oauth: clear the refusal flag", "account", a.ID, "err", err)
			}
		}
		return access, nil
	}
	switch oauth.ClassOf(err) {
	case oauth.ClassGrantRefused:
		// Only the token refused: if a reconnect replaced it meanwhile,
		// the new grant is not flagged.
		flagged, ferr := c.store.SetOAuthRefused(context.WithoutCancel(ctx), a.ID, state.TokenEnc)
		if ferr != nil {
			c.log.Warn("oauth: flag the refused grant", "account", a.ID, "err", ferr)
		} else if flagged {
			c.log.Warn("oauth: the provider refused the account's grant; it needs a reconnect", "provider", a.OAuthProvider, "account", a.ID)
		}
		return oauth.AccessToken{}, fmt.Errorf("sign-in with %s expired or was revoked; reconnect the account (%w)", name, err)
	case oauth.ClassConfig:
		return oauth.AccessToken{}, fmt.Errorf("sign-in with %s is not set up correctly on this server; tell the administrator (%w)", name, err)
	}
	return oauth.AccessToken{}, fmt.Errorf("sign-in with %s failed: %w", name, err)
}

// RevokeRemoved ends at the provider the grant that removing or deleting
// an account cleared (store.RemoveAccountLockedGrant), best effort within
// oauth.RevokeTimeout: Google revokes it; Microsoft has no revoke
// endpoint, its users remove the app on their account page. It drops the
// cached access token. A grant still in use by another account of the
// archive (g.InUse) is kept: a revocation would end that account's grant
// too (keepia/archive#81). A failure is logged and returned; the removal
// stands. g nil does nothing.
func (c *Credentials) RevokeRemoved(ctx context.Context, g *store.OAuthGrant) error {
	if g == nil {
		return nil
	}
	c.Forget(g.AccountID)
	if g.InUse {
		c.log.Info("oauth: kept the grant of a removed account: another account of this archive signs in to the same provider account", "provider", g.Provider, "account", g.AccountID)
		return nil
	}
	p, ok := c.providers[g.Provider]
	if !ok {
		err := fmt.Errorf("%w (%s): the grant was not revoked", ErrOAuthNotConfigured, ProviderName(g.Provider))
		c.log.Warn("oauth: revoke the grant of a removed account", "provider", g.Provider, "account", g.AccountID, "err", err)
		return err
	}
	if p.client.Provider.RevokeURL == "" {
		c.log.Info("oauth: the provider has no revoke endpoint; the user removes the app's access on their account page", "provider", g.Provider, "account", g.AccountID)
		return nil
	}
	tok, err := OpenOAuthToken(c.sealer, g.AccountID, g.TokenEnc)
	if err == nil {
		err = p.client.Revoke(context.WithoutCancel(ctx), tok.Refresh)
	}
	if err != nil {
		c.log.Warn("oauth: revoke the grant of a removed account", "provider", g.Provider, "account", g.AccountID, "err", err)
		return fmt.Errorf("revoke the sign-in with %s: %w", p.client.Provider.Name, err)
	}
	c.log.Info("oauth: revoked the grant of a removed account", "provider", g.Provider, "account", g.AccountID)
	return nil
}

// tokenStore is the store of refresh tokens of the Refresher: the
// sealed tokens in the accounts table.
type tokenStore struct {
	store  *store.Store
	sealer *crypto.Sealer
}

// swapAttempts bounds the compare-and-swap loop: each lost swap means the
// row changed, and the next read sees the other value.
const swapAttempts = 3

// SwapRefreshToken stores next as account's refresh token if the stored
// one is still prev, keeping the stored scope, without a version change
// (store.ReplaceOAuthToken). It returns the token stored afterwards; empty
// for a removed account.
func (s *tokenStore) SwapRefreshToken(ctx context.Context, account int64, prev, next oauth.Secret) (oauth.Secret, error) {
	for range swapAttempts {
		state, err := s.store.OAuthToken(ctx, account)
		if errors.Is(err, store.ErrNotFound) {
			return oauth.Secret{}, nil
		}
		if err != nil {
			return oauth.Secret{}, err
		}
		if state.TokenEnc == nil {
			return oauth.Secret{}, nil
		}
		cur, err := OpenOAuthToken(s.sealer, account, state.TokenEnc)
		if err != nil {
			return oauth.Secret{}, err
		}
		if !cur.Refresh.Equal(prev) {
			return cur.Refresh, nil
		}
		enc, err := SealOAuthToken(s.sealer, account, OAuthToken{Refresh: next, Scope: cur.Scope})
		if err != nil {
			return oauth.Secret{}, err
		}
		swapped, err := s.store.ReplaceOAuthToken(ctx, account, state.TokenEnc, enc)
		if err != nil {
			return oauth.Secret{}, err
		}
		if swapped {
			return next, nil
		}
	}
	return oauth.Secret{}, errors.New("store the rotated refresh token: the stored token kept changing")
}
