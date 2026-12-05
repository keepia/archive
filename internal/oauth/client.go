package oauth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// TokenTimeout bounds a call to the token endpoint.
const TokenTimeout = 30 * time.Second

// RevokeTimeout bounds a call to the revoke endpoint.
const RevokeTimeout = 10 * time.Second

// Client is the server's app at one provider: the provider, the client
// credentials and the redirect URI. It exchanges codes, refreshes and
// revokes tokens. Safe for concurrent use.
type Client struct {
	Provider Provider
	ClientID string
	// ClientSecret is the app's secret.
	ClientSecret Secret
	// RedirectURL is the public URL plus CallbackPath.
	RedirectURL string
	// HTTPClient sends the requests; nil uses a client that follows no
	// redirect (a 307 would send the credentials on to another URL).
	HTTPClient *http.Client
	// Now is the clock for token expiry; nil is time.Now. Tests move it
	// instead of waiting.
	Now func() time.Time
	// Timeout bounds a token request; zero is TokenTimeout.
	Timeout time.Duration
}

// defaultHTTPClient refuses redirects: the token and revoke endpoints
// answer directly.
var defaultHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// NewClient returns the client of provider p with the given credentials;
// the redirect URI is publicURL plus CallbackPath.
func NewClient(p Provider, clientID string, clientSecret Secret, publicURL string) *Client {
	return &Client{
		Provider: p, ClientID: clientID, ClientSecret: clientSecret,
		RedirectURL: strings.TrimSuffix(publicURL, "/") + CallbackPath,
	}
}

// Token is the answer of the token endpoint.
type Token struct {
	AccessToken Secret
	// RefreshToken is the refresh token after the call: a new one if the
	// provider rotated it (Rotated), else the one the request sent (an
	// exchange without a refresh token leaves it empty).
	RefreshToken Secret
	Rotated      bool
	// Expiry is when the access token expires by the client's clock; zero
	// if the provider sent no lifetime.
	Expiry time.Time
	// Scope is the granted scopes as the provider sent them (space
	// separated); empty if it sent none.
	Scope string
	// Identity is who signed in, from the id_token; set by Exchange only.
	Identity *Identity
}

// HasScope reports whether the granted scopes contain s.
func (t *Token) HasScope(s string) bool {
	for f := range strings.FieldsSeq(t.Scope) {
		if f == s {
			return true
		}
	}
	return false
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) config() *oauth2.Config {
	return &oauth2.Config{
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret.Reveal(),
		RedirectURL:  c.RedirectURL,
		Scopes:       c.Provider.Scopes,
		// Both providers take the credentials as form parameters; a fixed
		// style also avoids the library's second try in the other style.
		Endpoint: oauth2.Endpoint{AuthURL: c.Provider.AuthURL, TokenURL: c.Provider.TokenURL, AuthStyle: oauth2.AuthStyleInParams},
	}
}

// requestContext bounds ctx by d and hands the HTTP client to the library.
func (c *Client) requestContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	hc := c.HTTPClient
	if hc == nil {
		hc = defaultHTTPClient
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	return context.WithValue(ctx, oauth2.HTTPClient, hc), cancel
}

func (c *Client) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return TokenTimeout
}

// NewVerifier returns a new PKCE code verifier (32 random bytes).
func NewVerifier() Secret { return NewSecret(oauth2.GenerateVerifier()) }

// AuthCodeURL returns the authorization URL the browser opens: the code
// flow with the S256 challenge of verifier, state, the provider's scopes
// and extra parameters.
func (c *Client) AuthCodeURL(state string, verifier Secret) string {
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier.Reveal())}
	for _, kv := range c.Provider.AuthParams {
		opts = append(opts, oauth2.SetAuthURLParam(kv[0], kv[1]))
	}
	return c.config().AuthCodeURL(state, opts...)
}

// Exchange trades an authorization code and its PKCE verifier for tokens,
// within the client's timeout. The answer must carry a refresh token (an
// account cannot sync without one) and an id_token naming the mailbox
// (Token.Identity); otherwise it fails with ClassFailure and nothing of
// the answer is kept.
func (c *Client) Exchange(ctx context.Context, code string, verifier Secret) (*Token, error) {
	ctx, cancel := c.requestContext(ctx, c.timeout())
	defer cancel()
	sent := []Secret{c.ClientSecret, NewSecret(code), verifier}
	tok, err := c.config().Exchange(ctx, code, oauth2.VerifierOption(verifier.Reveal()))
	if err != nil {
		return nil, wrapError(c.Provider, "token", err, sent)
	}
	if tok.RefreshToken == "" {
		return nil, &Error{Provider: c.Provider.Name, Op: "token", Class: ClassFailure, err: errNoRefreshToken}
	}
	idToken, _ := tok.Extra("id_token").(string)
	id, err := parseIdentity(c.Provider, idToken)
	if err != nil {
		return nil, &Error{Provider: c.Provider.Name, Op: "token", Class: ClassFailure, err: err}
	}
	t := c.token(tok, Secret{})
	t.Identity = id
	return t, nil
}

// errNoRefreshToken is the cause of an exchange whose answer has no
// refresh token.
var errNoRefreshToken = errors.New("the answer has no refresh token")

// Refresh gets a new access token for refreshToken, within the client's
// timeout (TokenTimeout by default). The provider may rotate the refresh
// token (Microsoft does): then Token.Rotated is set and the caller must
// store the new one (Refresher does, by compare-and-swap).
func (c *Client) Refresh(ctx context.Context, refreshToken Secret) (*Token, error) {
	if refreshToken.IsZero() {
		return nil, &Error{Provider: c.Provider.Name, Op: "token", Class: ClassGrantRefused, Code: "invalid_grant", Description: "no refresh token"}
	}
	ctx, cancel := c.requestContext(ctx, c.timeout())
	defer cancel()
	sent := []Secret{c.ClientSecret, refreshToken}
	// A token without an access token makes the source refresh at once.
	tok, err := c.config().TokenSource(ctx, &oauth2.Token{RefreshToken: refreshToken.Reveal()}).Token()
	if err != nil {
		return nil, wrapError(c.Provider, "token", err, sent)
	}
	return c.token(tok, refreshToken), nil
}

// token converts the library's token; sent is the refresh token of the
// request (empty for an exchange).
func (c *Client) token(tok *oauth2.Token, sent Secret) *Token {
	t := &Token{AccessToken: NewSecret(tok.AccessToken), RefreshToken: sent}
	if tok.RefreshToken != "" && tok.RefreshToken != sent.Reveal() {
		t.RefreshToken = NewSecret(tok.RefreshToken)
		t.Rotated = !sent.IsZero()
	}
	// The library computes Expiry by the wall clock; the lifetime is taken
	// from expires_in and counted on the client's clock instead.
	if tok.ExpiresIn > 0 {
		t.Expiry = c.now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	}
	if s, ok := tok.Extra("scope").(string); ok {
		t.Scope = s
	}
	return t
}

// Revoke revokes token (a refresh token) at the provider's revoke
// endpoint, within RevokeTimeout. ErrNoRevoke if the provider has none.
func (c *Client) Revoke(ctx context.Context, token Secret) error {
	if c.Provider.RevokeURL == "" {
		return ErrNoRevoke
	}
	ctx, cancel := c.requestContext(ctx, RevokeTimeout)
	defer cancel()
	hc := ctx.Value(oauth2.HTTPClient).(*http.Client)
	sent := []Secret{c.ClientSecret, token}
	body := url.Values{"token": {token.Reveal()}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Provider.RevokeURL, strings.NewReader(body))
	if err != nil {
		return &Error{Provider: c.Provider.Name, Op: "revoke", Class: ClassConfig, err: errors.New("bad revoke URL")}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return wrapError(c.Provider, "revoke", err, sent)
	}
	defer resp.Body.Close() //nolint:errcheck // read-only
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return revokeError(c.Provider, resp, sent)
}
