package archive

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/keepia/archive/internal/crypto"
	"github.com/keepia/archive/internal/imapsync"
	"github.com/keepia/archive/internal/oauth"
)

// A sign-in in progress (store.OAuthFlow, keepia/archive#3, part 4) keeps
// its PKCE verifier and, for a new account, the refresh token sealed with
// the secret key under seal contexts of their own, bound to the flow's id
// and to the session that started it. Another session, of the same user
// or not, cannot open them, so the flow cannot be finished or saved there;
// neither can the password or account token paths open them.
func flowContext(kind string, flowID, session []byte) []byte {
	return []byte("oauth-flow-" + kind + ":id:" + hex.EncodeToString(flowID) + ":session:" + hex.EncodeToString(session))
}

// ErrFlowSession is returned when a flow's sealed values do not open: the
// flow was started in another session (or under another secret key).
var ErrFlowSession = errors.New("the sign-in was started in another session")

// SealFlowVerifier seals the PKCE verifier of flow flowID started in the
// session whose token hash is session.
func SealFlowVerifier(sealer *crypto.Sealer, flowID, session []byte, verifier oauth.Secret) ([]byte, error) {
	if verifier.IsZero() || len(session) == 0 {
		return nil, errors.New("seal the verifier: no verifier or session")
	}
	return sealer.Seal([]byte(verifier.Reveal()), flowContext("verifier", flowID, session))
}

// OpenFlowVerifier opens the verifier of flow flowID in the session whose
// token hash is session; ErrFlowSession if it was sealed in another.
func OpenFlowVerifier(sealer *crypto.Sealer, flowID, session, enc []byte) (oauth.Secret, error) {
	plain, err := sealer.Open(enc, flowContext("verifier", flowID, session))
	if err != nil || len(plain) == 0 {
		return oauth.Secret{}, ErrFlowSession
	}
	return oauth.NewSecret(string(plain)), nil
}

// SealFlowToken seals the refresh token of a new account's sign-in in its
// flow, bound like the verifier.
func SealFlowToken(sealer *crypto.Sealer, flowID, session []byte, t OAuthToken) ([]byte, error) {
	if t.Refresh.IsZero() || len(session) == 0 {
		return nil, errors.New("seal the flow's token: no refresh token or session")
	}
	return sealToken(sealer, t, flowContext("token", flowID, session))
}

// OpenFlowToken opens the refresh token of flow flowID in the session
// whose token hash is session; ErrFlowSession if it was sealed in another.
func OpenFlowToken(sealer *crypto.Sealer, flowID, session, enc []byte) (OAuthToken, error) {
	if len(enc) == 0 {
		return OAuthToken{}, errors.New("the sign-in has no token yet")
	}
	t, err := openToken(sealer, enc, flowContext("token", flowID, session))
	if errors.Is(err, errSealOpen) {
		return OAuthToken{}, ErrFlowSession
	}
	return t, err
}

// Providers returns the configured providers, Microsoft first.
func (c *Credentials) Providers() []oauth.Provider {
	var out []oauth.Provider
	for _, id := range []string{oauth.Microsoft, oauth.Google} {
		if p, ok := c.providers[id]; ok {
			out = append(out, p.client.Provider)
		}
	}
	return out
}

// Client returns the app of the configured provider id.
func (c *Credentials) Client(id string) (*oauth.Client, bool) {
	p, ok := c.providers[id]
	if !ok {
		return nil, false
	}
	return p.client, true
}

// CheckOAuthLogin logs in to provider p's IMAP server (the preset's host,
// port and TLS mode, never another) as username with a fresh access token
// of a sign-in and lists the folders, within the limits of CheckLogin.
func (s *Syncer) CheckOAuthLogin(ctx context.Context, p oauth.Provider, username string, access oauth.Secret) ([]imapsync.Folder, error) {
	if access.IsZero() {
		return nil, errors.New("no access token")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cfg := s.IMAP.config(p.IMAP.Host, p.IMAP.Port, p.IMAP.TLSMode, username, "")
	cfg.AccessToken = access.Reveal()
	cfg.MaxRead = loginCheckMaxRead(s.IMAP.MaxFolders)
	conn, err := s.dialWith(ctx, cfg)
	if err != nil {
		if tokenRefused(err) {
			return nil, fmt.Errorf("%w; %s", nameSetting(err, ""), IMAPRefusedHint)
		}
		return nil, nameSetting(err, "")
	}
	defer func() { _ = conn.Close() }()
	folders, err := conn.ListFolders()
	return folders, nameSetting(err, "")
}
