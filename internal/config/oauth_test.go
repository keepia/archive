package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/keepia/archive/internal/oauth"
)

// secretMarker is in every client secret of these tests, so the leak
// checks find it.
const secretMarker = "cs-SECRET-"

// setOAuthEnv sets the five OAuth variables and the public URL for a Load.
func setOAuthEnv(t *testing.T, publicURL string, e OAuthEnv) {
	t.Helper()
	clearEnv(t)
	t.Setenv(EnvDatabaseURL, "postgres://x")
	t.Setenv(EnvPublicURL, publicURL)
	t.Setenv(EnvOAuthMicrosoftClientID, e.MicrosoftClientID)
	t.Setenv(EnvOAuthMicrosoftClientSecret, e.MicrosoftClientSecret)
	t.Setenv(EnvOAuthMicrosoftTenant, e.MicrosoftTenant)
	t.Setenv(EnvOAuthGoogleClientID, e.GoogleClientID)
	t.Setenv(EnvOAuthGoogleClientSecret, e.GoogleClientSecret)
}

// TestOAuthStartupChecks: Load refuses an ID without its secret, a secret
// without its ID, a tenant without the Microsoft app, a bad tenant and a
// configured provider without the public URL; no message shows a secret.
func TestOAuthStartupChecks(t *testing.T) {
	const url = "https://archive.example.ts.net"
	for _, c := range []struct {
		desc      string
		publicURL string
		env       OAuthEnv
		want      string // part of the error
	}{
		{"Microsoft ID without secret", url, OAuthEnv{MicrosoftClientID: "ms-id"},
			EnvOAuthMicrosoftClientID + " is set, but " + EnvOAuthMicrosoftClientSecret + " is not"},
		{"Microsoft secret without ID", url, OAuthEnv{MicrosoftClientSecret: secretMarker + "ms"},
			EnvOAuthMicrosoftClientSecret + " is set, but " + EnvOAuthMicrosoftClientID + " is not"},
		{"Google ID without secret", url, OAuthEnv{GoogleClientID: "g-id"},
			EnvOAuthGoogleClientID + " is set, but " + EnvOAuthGoogleClientSecret + " is not"},
		{"Google secret without ID", url, OAuthEnv{GoogleClientSecret: secretMarker + "g"},
			EnvOAuthGoogleClientSecret + " is set, but " + EnvOAuthGoogleClientID + " is not"},
		{"tenant without Microsoft app", url, OAuthEnv{MicrosoftTenant: "organizations"},
			EnvOAuthMicrosoftTenant + " is set, but " + EnvOAuthMicrosoftClientID + " is not"},
		{"bad tenant", url, OAuthEnv{MicrosoftClientID: "ms-id", MicrosoftClientSecret: secretMarker + "ms", MicrosoftTenant: "../x"},
			EnvOAuthMicrosoftTenant + ": want common"},
		{"secret with a space", url, OAuthEnv{GoogleClientID: "g-id", GoogleClientSecret: secretMarker + "a b"},
			EnvOAuthGoogleClientSecret + " contains a space"},
		{"Microsoft without public URL", "", OAuthEnv{MicrosoftClientID: "ms-id", MicrosoftClientSecret: secretMarker + "ms"},
			EnvPublicURL + " is not set"},
		{"Google without public URL", "", OAuthEnv{GoogleClientID: "g-id", GoogleClientSecret: secretMarker + "g"},
			EnvPublicURL + " is not set"},
		{"public URL with an IP", "https://192.0.2.10", OAuthEnv{GoogleClientID: "g-id", GoogleClientSecret: secretMarker + "g"},
			EnvPublicURL + ": passkeys need a host name"},
		{"plain http on a host name", "http://archive.example", OAuthEnv{GoogleClientID: "g-id", GoogleClientSecret: secretMarker + "g"},
			EnvPublicURL + ": want https://"},
	} {
		setOAuthEnv(t, c.publicURL, c.env)
		cfg, err := Load()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, %+v", c.desc, err, cfg)
			continue
		}
		if strings.Contains(err.Error(), secretMarker) {
			t.Errorf("%s: the secret is in the error: %v", c.desc, err)
		}
	}
}

func TestOAuthConfigured(t *testing.T) {
	// Nothing set: both off.
	setOAuthEnv(t, "", OAuthEnv{})
	cfg, err := Load()
	if err != nil || cfg.OAuth.Microsoft != nil || cfg.OAuth.Google != nil || len(cfg.OAuth.Apps()) != 0 {
		t.Fatalf("unset: %+v, %v", cfg.OAuth, err)
	}

	setOAuthEnv(t, "https://archive.example.ts.net", OAuthEnv{
		MicrosoftClientID: " ms-id ", MicrosoftClientSecret: secretMarker + "ms",
		GoogleClientID: "g-id", GoogleClientSecret: secretMarker + "g",
	})
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	ms, g := cfg.OAuth.Microsoft, cfg.OAuth.Google
	if ms == nil || g == nil || len(cfg.OAuth.Apps()) != 2 || cfg.OAuth.Apps()[0] != ms {
		t.Fatalf("apps: %+v", cfg.OAuth)
	}
	wantMS, err := oauth.MicrosoftProvider(oauth.DefaultTenant)
	if err != nil {
		t.Fatal(err)
	}
	if ms.ClientID != "ms-id" || ms.ClientSecret.Reveal() != secretMarker+"ms" || ms.Provider.TokenURL != wantMS.TokenURL ||
		ms.Provider.IMAP != wantMS.IMAP {
		t.Errorf("Microsoft: %+v", ms)
	}
	if g.ClientID != "g-id" || g.ClientSecret.Reveal() != secretMarker+"g" || g.Provider.TokenURL != oauth.GoogleProvider().TokenURL {
		t.Errorf("Google: %+v", g)
	}
	// No config output shows a secret.
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		for _, v := range []any{cfg, *cfg, cfg.OAuth, ms, *ms} {
			if out := fmt.Sprintf(verb, v); strings.Contains(out, secretMarker) {
				t.Errorf("%s of %T shows a secret: %s", verb, v, out)
			}
		}
	}

	// The tenant; http://localhost is a valid public URL.
	setOAuthEnv(t, "http://localhost:8080", OAuthEnv{
		MicrosoftClientID: "ms-id", MicrosoftClientSecret: secretMarker + "ms", MicrosoftTenant: "contoso.onmicrosoft.com",
	})
	cfg, err = Load()
	if err != nil || cfg.OAuth.Google != nil || cfg.OAuth.Microsoft == nil ||
		cfg.OAuth.Microsoft.Provider.TokenURL != "https://login.microsoftonline.com/contoso.onmicrosoft.com/oauth2/v2.0/token" {
		t.Errorf("tenant: %+v, %v", cfg, err)
	}
}
