// Package oauth signs in to mailboxes of Microsoft (Microsoft 365,
// Outlook.com) and Google (Gmail, Workspace) with OAuth2 (keepia/archive#3,
// part 2): the provider presets, the authorization code flow with PKCE, the
// refresh of access tokens with their cache, and the classes of the
// token endpoint's errors. Package oauthtest has a fake token endpoint.
//
// Nothing here logs, returns or formats a client secret, a refresh token,
// an access token, a code or a verifier: they are Secret values, and errors
// carry the provider's error code and a shortened description, never the
// response body.
package oauth

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Provider IDs, as stored with an account.
const (
	Microsoft = "microsoft"
	Google    = "google"
)

// DefaultTenant is the Microsoft tenant when none is configured: work,
// school and personal accounts alike.
const DefaultTenant = "common"

// CallbackPath is where a provider sends the browser back; the redirect URI
// is always the public URL plus this path.
const CallbackPath = "/oauth/callback"

// TLSModeTLS is TLS from the start of the IMAP connection; the value of
// imapsync.TLSModeTLS and store.TLSMode.
const TLSModeTLS = "tls"

// IMAPServer is where an OAuth account's mail is read.
type IMAPServer struct {
	Host    string
	Port    int
	TLSMode string
}

// Provider describes an OAuth provider: its endpoints, the scopes and
// extra parameters of the authorization request, and its IMAP server. The
// presets (MicrosoftProvider, GoogleProvider) are the only providers of a
// running server; tests and tools/demo build their own values pointing at
// fakes. The host, port and TLS mode of an OAuth account come from its
// provider's IMAP field only, so an access token never reaches a server the
// user chose.
type Provider struct {
	// ID is Microsoft or Google.
	ID string
	// Name is the provider's name for messages ("Microsoft", "Google").
	Name string
	// AuthURL is the authorization endpoint, TokenURL the token endpoint;
	// RevokeURL revokes a refresh token, empty if the provider has none.
	AuthURL, TokenURL, RevokeURL string
	// Scopes are requested in the authorization request.
	Scopes []string
	// IMAPScope is the scope of Scopes that grants IMAP access; a grant
	// without it cannot read mail.
	IMAPScope string
	// AuthParams are extra parameters of the authorization request, in
	// order (name, value).
	AuthParams [][2]string
	// IMAP is the provider's IMAP server.
	IMAP IMAPServer
}

// The scopes that grant IMAP access.
const (
	microsoftIMAPScope = "https://outlook.office.com/IMAP.AccessAsUser.All"
	googleIMAPScope    = "https://mail.google.com/"
)

// tenantRE is a Microsoft tenant: "common", "organizations", "consumers",
// a tenant ID (GUID) or a domain name. It becomes a path segment of the
// endpoints, so no slash, dot-dot or other special character gets in.
var tenantRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

// ValidTenant reports whether t is a usable Microsoft tenant: a name like
// common, organizations or consumers, a tenant ID or a domain name.
func ValidTenant(t string) bool { return len(t) <= 253 && tenantRE.MatchString(t) }

// MicrosoftProvider is the Microsoft preset (Microsoft 365 and Outlook.com):
// the v2.0 endpoints of tenant (empty: DefaultTenant), the IMAP scope with
// offline access, and outlook.office365.com:993 with TLS. The id_token
// carries oid and preferred_username only with the profile scope.
func MicrosoftProvider(tenant string) (Provider, error) {
	if tenant == "" {
		tenant = DefaultTenant
	}
	if !ValidTenant(tenant) {
		return Provider{}, fmt.Errorf("oauth: Microsoft tenant %q: want common, organizations, consumers, a tenant ID or a domain name", tenant)
	}
	base := "https://login.microsoftonline.com/" + url.PathEscape(strings.ToLower(tenant)) + "/oauth2/v2.0/"
	return Provider{
		ID:        Microsoft,
		Name:      "Microsoft",
		AuthURL:   base + "authorize",
		TokenURL:  base + "token",
		Scopes:    []string{"openid", "profile", "email", "offline_access", microsoftIMAPScope},
		IMAPScope: microsoftIMAPScope,
		IMAP:      IMAPServer{Host: "outlook.office365.com", Port: 993, TLSMode: TLSModeTLS},
	}, nil
}

// GoogleProvider is the Google preset (Gmail and Workspace): offline
// access with a consent prompt, so every sign-in returns a refresh token,
// the full mail scope, imap.gmail.com:993 with TLS, and the revoke
// endpoint.
func GoogleProvider() Provider {
	return Provider{ //nolint:gosec // endpoint URLs and scopes, no credential
		ID:         Google,
		Name:       "Google",
		AuthURL:    "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:   "https://oauth2.googleapis.com/token",
		RevokeURL:  "https://oauth2.googleapis.com/revoke",
		Scopes:     []string{"openid", "email", googleIMAPScope},
		IMAPScope:  googleIMAPScope,
		AuthParams: [][2]string{{"access_type", "offline"}, {"prompt", "consent"}},
		IMAP:       IMAPServer{Host: "imap.gmail.com", Port: 993, TLSMode: TLSModeTLS},
	}
}
