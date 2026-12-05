package config

import (
	"fmt"
	"strings"

	"github.com/keepia/archive/internal/oauth"
)

// OAuth apps of the providers (keepia/archive#3). They have no old names.
const (
	EnvOAuthMicrosoftClientID     = "KEEPIA_ARCHIVE_OAUTH_MICROSOFT_CLIENT_ID"
	EnvOAuthMicrosoftClientSecret = "KEEPIA_ARCHIVE_OAUTH_MICROSOFT_CLIENT_SECRET" //nolint:gosec // variable name, not a credential
	// EnvOAuthMicrosoftTenant is the tenant of the Microsoft endpoints,
	// default common.
	EnvOAuthMicrosoftTenant    = "KEEPIA_ARCHIVE_OAUTH_MICROSOFT_TENANT"
	EnvOAuthGoogleClientID     = "KEEPIA_ARCHIVE_OAUTH_GOOGLE_CLIENT_ID"
	EnvOAuthGoogleClientSecret = "KEEPIA_ARCHIVE_OAUTH_GOOGLE_CLIENT_SECRET" //nolint:gosec // variable name, not a credential
)

// OAuthApp is the app registered at one provider: the preset and the
// client credentials. ClientSecret is a secret: it prints as [redacted].
type OAuthApp struct {
	Provider     oauth.Provider
	ClientID     string
	ClientSecret oauth.Secret
}

// OAuth holds the configured providers; nil means not configured.
type OAuth struct {
	Microsoft *OAuthApp
	Google    *OAuthApp
}

// Apps returns the configured apps, Microsoft first.
func (o OAuth) Apps() []*OAuthApp {
	var apps []*OAuthApp
	for _, a := range []*OAuthApp{o.Microsoft, o.Google} {
		if a != nil {
			apps = append(apps, a)
		}
	}
	return apps
}

// OAuthEnv holds the raw values of the OAuth variables, for ParseOAuth.
type OAuthEnv struct {
	MicrosoftClientID, MicrosoftClientSecret, MicrosoftTenant string
	GoogleClientID, GoogleClientSecret                        string
}

func oauthEnv() OAuthEnv {
	return OAuthEnv{
		MicrosoftClientID: Getenv(EnvOAuthMicrosoftClientID), MicrosoftClientSecret: Getenv(EnvOAuthMicrosoftClientSecret),
		MicrosoftTenant: Getenv(EnvOAuthMicrosoftTenant),
		GoogleClientID:  Getenv(EnvOAuthGoogleClientID), GoogleClientSecret: Getenv(EnvOAuthGoogleClientSecret),
	}
}

// ParseOAuth checks the OAuth settings. A provider is configured with its
// client ID and secret, both or neither: an ID without a secret and a
// secret without an ID are refused (a half-configured app is a typo, not
// "off"), as is the Microsoft tenant without the Microsoft app. A
// configured provider needs publicURL (checked by ParsePublicURL: https
// with a host name, or http://localhost): the redirect URI is publicURL
// plus /oauth/callback. Errors name variables, never the secret.
func ParseOAuth(e OAuthEnv, publicURL string) (OAuth, error) {
	var o OAuth
	msID, msSecret, tenant := strings.TrimSpace(e.MicrosoftClientID), strings.TrimSpace(e.MicrosoftClientSecret), strings.TrimSpace(e.MicrosoftTenant)
	gID, gSecret := strings.TrimSpace(e.GoogleClientID), strings.TrimSpace(e.GoogleClientSecret)

	app := func(idName, secretName, id, secret string) (bool, error) {
		switch {
		case id == "" && secret == "":
			return false, nil
		case secret == "":
			return false, fmt.Errorf("%s is set, but %s is not: set both, or neither", idName, secretName)
		case id == "":
			return false, fmt.Errorf("%s is set, but %s is not: set both, or neither", secretName, idName)
		case hasControl(id):
			return false, fmt.Errorf("%s contains a space or control character", idName)
		case hasControl(secret):
			return false, fmt.Errorf("%s contains a space or control character (the value is not shown)", secretName)
		}
		return true, nil
	}

	ok, err := app(EnvOAuthMicrosoftClientID, EnvOAuthMicrosoftClientSecret, msID, msSecret)
	if err != nil {
		return o, err
	}
	if ok {
		p, err := oauth.MicrosoftProvider(tenant)
		if err != nil {
			return o, fmt.Errorf("%s: want common, organizations, consumers, a tenant ID or a domain name, got %q", EnvOAuthMicrosoftTenant, tenant)
		}
		o.Microsoft = &OAuthApp{Provider: p, ClientID: msID, ClientSecret: oauth.NewSecret(msSecret)}
	} else if tenant != "" {
		return o, fmt.Errorf("%s is set, but %s is not", EnvOAuthMicrosoftTenant, EnvOAuthMicrosoftClientID)
	}
	ok, err = app(EnvOAuthGoogleClientID, EnvOAuthGoogleClientSecret, gID, gSecret)
	if err != nil {
		return o, err
	}
	if ok {
		o.Google = &OAuthApp{Provider: oauth.GoogleProvider(), ClientID: gID, ClientSecret: oauth.NewSecret(gSecret)}
	}
	if (o.Microsoft != nil || o.Google != nil) && publicURL == "" {
		return o, fmt.Errorf("sign-in with Microsoft or Google is configured, but %s is not set: the providers send the browser back to it", EnvPublicURL)
	}
	return o, nil
}

// hasControl reports whether s has a space or control character; client
// IDs and secrets have neither.
func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f })
}
