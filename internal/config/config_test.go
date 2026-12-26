package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseSyncInterval(t *testing.T) {
	for in, want := range map[string]time.Duration{"": DefaultSyncInterval, "0": 0, "6h": 6 * time.Hour, "5m": 5 * time.Minute} {
		got, err := parseSyncInterval(in)
		if err != nil || got != want {
			t.Errorf("parseSyncInterval(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"1m", "-1h", "abc", "6"} {
		if _, err := parseSyncInterval(in); err == nil {
			t.Errorf("parseSyncInterval(%q) succeeded, want error", in)
		}
	}
}

func TestSyncIntervalMin(t *testing.T) {
	for in, want := range map[string]time.Duration{"": MinSyncInterval, "5m": 5 * time.Minute, "1h": time.Hour, "720h": 720 * time.Hour} {
		if got, err := parseSyncIntervalMin(in); err != nil || got != want {
			t.Errorf("parseSyncIntervalMin(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"4m", "0", "721h", "abc"} {
		if _, err := parseSyncIntervalMin(in); err == nil || !strings.Contains(err.Error(), EnvSyncIntervalMin) {
			t.Errorf("parseSyncIntervalMin(%q) = %v, want an error naming the variable", in, err)
		}
	}
	load := func(interval, floor string) (*Config, error) {
		t.Setenv(EnvDatabaseURL, "postgres://x")
		t.Setenv(EnvSyncInterval, interval)
		t.Setenv(EnvSyncIntervalMin, floor)
		return Load()
	}
	if _, err := load("30m", "1h"); err == nil || err.Error() != "ARCHIVUM_SYNC_INTERVAL: 30m is below ARCHIVUM_SYNC_INTERVAL_MIN (1h)" {
		t.Errorf("default below the floor: %v", err)
	}
	if cfg, err := load("0", "1h"); err != nil || cfg.SyncInterval != 0 || cfg.SyncIntervalMin != time.Hour {
		t.Errorf("schedule off with a floor: %+v, %v", cfg, err)
	}
	if cfg, err := load("", ""); err != nil || cfg.SyncIntervalMin != MinSyncInterval {
		t.Errorf("defaults: %+v, %v", cfg, err)
	}
}

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Minute: "30m", time.Hour: "1h", 90 * time.Minute: "1h30m", 720 * time.Hour: "720h",
		10 * time.Second: "10s", 5*time.Minute + 30*time.Second: "5m30s", 10 * time.Hour: "10h", 20 * time.Minute: "20m",
	} {
		if got := FormatDuration(d); got != want {
			t.Errorf("FormatDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestParseReconcileInterval(t *testing.T) {
	parse := func(v string) (time.Duration, error) {
		return parseInterval(EnvReconcileInterval, v, DefaultReconcileInterval, MinReconcileInterval, "24h")
	}
	for in, want := range map[string]time.Duration{"": 24 * time.Hour, "0": 0, "1h": time.Hour, "72h": 72 * time.Hour} {
		if got, err := parse(in); err != nil || got != want {
			t.Errorf("parse(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"30m", "-1h", "daily"} {
		if _, err := parse(in); err == nil || !strings.Contains(err.Error(), EnvReconcileInterval) {
			t.Errorf("parse(%q) = %v, want an error naming the variable", in, err)
		}
	}
}

func TestParsePublicURL(t *testing.T) {
	for _, c := range []struct{ in, origin, rpID string }{
		{"https://archive.example.ts.net", "https://archive.example.ts.net", "archive.example.ts.net"},
		{"https://Archive.Example.ts.net:8443/", "https://archive.example.ts.net:8443", "archive.example.ts.net"},
		{"https://archive.example.ts.net:443", "https://archive.example.ts.net", "archive.example.ts.net"},
		{"http://localhost:8080", "http://localhost:8080", "localhost"},
	} {
		origin, rpID, err := ParsePublicURL(c.in)
		if err != nil || origin != c.origin || rpID != c.rpID {
			t.Errorf("%s: %q %q %v", c.in, origin, rpID, err)
		}
	}
	for _, in := range []string{
		"http://archive.example.ts.net", "https://192.168.1.10", "https://[::1]:8080", "http://127.0.0.1:8080",
		"https://archive.example.ts.net/mail", "https://archive.example.ts.net?x=1", "https://user@archive.example.ts.net",
		"archive.example.ts.net", "ftp://localhost",
	} {
		if _, _, err := ParsePublicURL(in); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
}

func TestParseAlertAfter(t *testing.T) {
	for in, want := range map[string]int{"": DefaultAlertAfterFailures, "1": 1, " 5 ": 5, "100": 100} {
		if got, err := parseAlertAfter(in); err != nil || got != want {
			t.Errorf("parseAlertAfter(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"0", "101", "-1", "three", "2.5"} {
		if _, err := parseAlertAfter(in); err == nil {
			t.Errorf("parseAlertAfter(%q) succeeded", in)
		}
	}
}

func TestParseJobWorkers(t *testing.T) {
	for in, want := range map[string]int{"": DefaultJobWorkers, "0": 0, " 2 ": 2, "8": 8} {
		if got, err := parseJobWorkers(in); err != nil || got != want {
			t.Errorf("parseJobWorkers(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"9", "-1", "one", "1.5"} {
		if _, err := parseJobWorkers(in); err == nil || !strings.Contains(err.Error(), EnvJobWorkers) {
			t.Errorf("parseJobWorkers(%q): %v", in, err)
		}
	}
}

// TestMigrateOnStart (#396): on or off in any case, off when empty;
// anything else is refused, naming the variable.
func TestMigrateOnStart(t *testing.T) {
	for in, want := range map[string]bool{"": false, "off": false, "OFF": false, "on": true, " On ": true} {
		if got, err := parseOnOff(EnvMigrateOnStart, in); err != nil || got != want {
			t.Errorf("parseOnOff(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"true", "1", "yes", "onn"} {
		if _, err := parseOnOff(EnvMigrateOnStart, in); err == nil || !strings.Contains(err.Error(), EnvMigrateOnStart) {
			t.Errorf("parseOnOff(%q): %v", in, err)
		}
	}
	t.Setenv(EnvDatabaseURL, "postgres://localhost/x")
	t.Setenv(EnvMigrateOnStart, "on")
	if cfg, err := Load(); err != nil || !cfg.MigrateOnStart {
		t.Errorf("Load with on: %v", err)
	}
	t.Setenv(EnvMigrateOnStart, "maybe")
	if _, err := Load(); err == nil {
		t.Error("Load accepted maybe")
	}
}

// TestOCRSetting (pklnx/archivum#23): on or off in any case, on when
// empty or unset; anything else is refused, naming the variable. It has
// no old name.
func TestOCRSetting(t *testing.T) {
	for in, want := range map[string]bool{"": true, "on": true, " ON ": true, "off": false, "Off": false} {
		if got, err := ParseOCR(in); err != nil || got != want {
			t.Errorf("ParseOCR(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"true", "0", "no", "offf"} {
		if _, err := ParseOCR(in); err == nil || !strings.Contains(err.Error(), EnvOCR) {
			t.Errorf("ParseOCR(%q): %v", in, err)
		}
	}
	if OldNames(EnvOCR) != nil {
		t.Errorf("old names of %s: %q", EnvOCR, OldNames(EnvOCR))
	}
	t.Setenv(EnvDatabaseURL, "postgres://localhost/x")
	t.Setenv(EnvOCR, "")
	if cfg, err := Load(); err != nil || !cfg.OCR {
		t.Errorf("Load without %s: OCR %v, %v", EnvOCR, cfg != nil && cfg.OCR, err)
	}
	t.Setenv(EnvOCR, "off")
	if cfg, err := Load(); err != nil || cfg.OCR {
		t.Errorf("Load with off: %v", err)
	}
	t.Setenv(EnvOCR, "maybe")
	if _, err := Load(); err == nil {
		t.Error("Load accepted maybe")
	}
}

// TestDeviceOfflineDays (pklnx/archivum#247): the lease of offline copies
// is 30 days when empty or unset, from 1 to 60; anything else is refused,
// naming the variable and the range. It has no old name. Counter-proofs:
// raise MaxDeviceOfflineDays to 61, or lower MinDeviceOfflineDays to 0: at
// "61" and "0"; drop the assignment in Load: at "Load".
func TestDeviceOfflineDays(t *testing.T) {
	t.Setenv(EnvDatabaseURL, "postgres://localhost/x")
	for in, want := range map[string]int{"": 30, "1": 1, " 45 ": 45, "60": 60} {
		t.Setenv(EnvDeviceOfflineDays, in)
		if cfg, err := Load(); err != nil || cfg.DeviceOfflineDays != want {
			t.Errorf("Load with %q: %+v, %v; want %d", in, cfg, err, want)
		}
	}
	for _, in := range []string{"0", "61", "-1", "30d", "1.5", "off"} {
		t.Setenv(EnvDeviceOfflineDays, in)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), EnvDeviceOfflineDays+": want a number from 1 to 60") {
			t.Errorf("Load with %q: %v", in, err)
		}
	}
	if OldNames(EnvDeviceOfflineDays) != nil {
		t.Errorf("old names: %q", OldNames(EnvDeviceOfflineDays))
	}
}

func TestParseWebhook(t *testing.T) {
	for _, format := range []string{"", "json", "ntfy"} {
		// Compose passes the default format without a URL.
		if w, err := ParseWebhook("", format, ""); w != nil || err != nil {
			t.Fatalf("no URL, format %q: %v %v", format, w, err)
		}
	}
	w, err := ParseWebhook("https://ntfy.example.org/secret-topic", "", "")
	if err != nil || w.Format != WebhookFormatJSON || w.Target() != "https://ntfy.example.org" || w.PlainHTTP() {
		t.Fatalf("https: %+v %v", w, err)
	}
	w, err = ParseWebhook("http://user:pw@192.168.1.5:8080/hook?token=x", "NTFY", "Bearer tk_abc")
	if err != nil || w.Format != WebhookFormatNtfy || w.Authorization != "Bearer tk_abc" || !w.PlainHTTP() {
		t.Fatalf("ntfy: %+v %v", w, err)
	}
	if strings.Contains(w.Target(), "pw") || strings.Contains(w.Target(), "token") {
		t.Fatalf("target leaks secrets: %s", w.Target())
	}
	for _, local := range []string{"http://localhost/x", "http://127.0.0.1:2586/x", "http://[::1]/x"} {
		if w, err := ParseWebhook(local, "", ""); err != nil || w.PlainHTTP() {
			t.Errorf("%s: %v %v", local, w, err)
		}
	}
	for _, c := range []struct{ url, format, auth string }{
		{"ftp://example.org/x", "", ""},
		{"https:///x", "", ""},
		{"https://example.org/x#frag", "", ""},
		{"https://example.org/x#", "", ""},
		{"example.org/x", "", ""},
		{"https://example.org/x", "slack", ""},
		{"https://example.org/x", "", "Bearer a\nX-Evil: 1"},
		{"", "", "Bearer x"},
	} {
		_, err := ParseWebhook(c.url, c.format, c.auth)
		if err == nil {
			t.Errorf("%+v accepted", c)
			continue
		}
		if c.url != "" && strings.Contains(err.Error(), "example.org") {
			t.Errorf("error shows the URL: %v", err)
		}
	}
}

// TestWebhookDetail: ids is the default, full is opt-in, anything else is
// refused, also without a webhook (Compose always passes a value).
func TestWebhookDetail(t *testing.T) {
	for v, want := range map[string]string{"": WebhookDetailIDs, "ids": WebhookDetailIDs, " IDS ": WebhookDetailIDs, "full": WebhookDetailFull} {
		if got, err := ParseWebhookDetail(v); got != want || err != nil {
			t.Errorf("%q: %q %v", v, got, err)
		}
	}
	if _, err := ParseWebhookDetail("names"); err == nil || !strings.Contains(err.Error(), EnvNotifyWebhookDetail) {
		t.Errorf("names: %v", err)
	}
	if w, err := ParseWebhook("https://ntfy.example.org/t", "", ""); err != nil || w.Detail != WebhookDetailIDs || w.Full() {
		t.Errorf("parsed webhook: %+v %v", w, err)
	}
	t.Setenv(EnvDatabaseURL, "postgres://localhost/x")
	t.Setenv(EnvNotifyWebhookURL, "https://ntfy.example.org/t")
	cfg, err := Load()
	if err != nil || cfg.Webhook.Detail != WebhookDetailIDs {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	t.Setenv(EnvNotifyWebhookDetail, "full")
	if cfg, err = Load(); err != nil || !cfg.Webhook.Full() {
		t.Fatalf("full: %+v %v", cfg, err)
	}
	t.Setenv(EnvNotifyWebhookURL, "")
	t.Setenv(EnvNotifyWebhookDetail, "nope")
	if _, err = Load(); err == nil {
		t.Fatal("Load accepted nope without a webhook")
	}
}

func TestParseSMTP(t *testing.T) {
	c, err := ParseSMTP(SMTPEnv{})
	if c != nil || err != nil {
		t.Fatalf("off: %+v, %v", c, err)
	}
	c, err = ParseSMTP(SMTPEnv{Listen: ":2525", AllowedNetworks: "172.16.0.0/12, 192.0.2.10,::ffff:198.51.100.0/120, 2001:db8::/32",
		Hostname: "archive.example", Auth: "off"})
	if err != nil {
		t.Fatal(err)
	}
	var nets []string
	for _, p := range c.AllowedNetworks {
		nets = append(nets, p.String())
	}
	if got := strings.Join(nets, " "); got != "172.16.0.0/12 192.0.2.10/32 198.51.100.0/24 2001:db8::/32" {
		t.Errorf("networks %s", got)
	}
	if c.MaxSize != DefaultSMTPMaxSize || c.Hostname != "archive.example" || c.Listen != ":2525" || c.Auth || c.MaxConnsPerAddr != 0 {
		t.Errorf("config %+v", c)
	}
	for in, want := range map[string]int64{"50M": 50 << 20, "52428800": 52428800, "1g": 1 << 30, "20MiB": 20 << 20, "2048K": 2 << 20} {
		c, err := ParseSMTP(SMTPEnv{Listen: ":2525", AllowedNetworks: "127.0.0.1", MaxSize: in, Auth: "off"})
		if err != nil || c.MaxSize != want {
			t.Errorf("max size %q: %+v, %v", in, c, err)
		}
	}

	// required, the default: a certificate, no allowlist needed.
	for _, mode := range []string{"", "required", " required "} {
		c, err := ParseSMTP(SMTPEnv{Listen: ":587", TLSCert: "/tls/cert.pem", TLSKey: "/tls/key.pem", Auth: mode})
		if err != nil || !c.Auth || len(c.AllowedNetworks) != 0 || c.MaxConnsPerAddr != DefaultSMTPMaxConnsPerAddr {
			t.Errorf("auth %q: %+v, %v", mode, c, err)
		}
	}
	c, err = ParseSMTP(SMTPEnv{Listen: ":587", AllowedNetworks: "192.0.2.0/24", TLSCert: "c", TLSKey: "k", MaxConnsPerAddr: "64"})
	if err != nil || !c.Auth || len(c.AllowedNetworks) != 1 || c.MaxConnsPerAddr != 64 {
		t.Errorf("required with an allowlist: %+v, %v", c, err)
	}
	// The default without a certificate names the way out.
	_, err = ParseSMTP(SMTPEnv{Listen: ":2525", AllowedNetworks: "127.0.0.1"})
	if err == nil || !strings.Contains(err.Error(), "ARCHIVUM_SMTP_AUTH=off") || !strings.Contains(err.Error(), EnvSMTPTLSCert) {
		t.Errorf("required without a certificate: %v", err)
	}

	for _, bad := range []SMTPEnv{
		{AllowedNetworks: "127.0.0.1"}, // settings without listen
		{Auth: "off"},                  // auth without listen
		{MaxConnsPerAddr: "8"},         // cap without listen
		{Listen: "2525", AllowedNetworks: "127.0.0.1", Auth: "off"},    // no host:port
		{Listen: ":2525", Auth: "off"},                                 // off without an allowlist
		{Listen: ":2525", AllowedNetworks: "10.0.0.0/33", Auth: "off"}, // bad network
		{Listen: ":2525", AllowedNetworks: "127.0.0.1", MaxSize: "100K", Auth: "off"},
		{Listen: ":2525", AllowedNetworks: "127.0.0.1", MaxSize: "2G", Auth: "off"},
		{Listen: ":2525", AllowedNetworks: "127.0.0.1", MaxSize: "fifty", Auth: "off"},
		{Listen: ":2525", AllowedNetworks: "127.0.0.1", TLSCert: "cert.pem", Auth: "off"}, // cert without key
		{Listen: ":2525", TLSCert: "c", TLSKey: "k", Auth: "on"},                          // not a mode
		{Listen: ":2525", TLSCert: "c", TLSKey: "k", Auth: "Required"},                    // case matters
		{Listen: ":2525", TLSCert: "c"},                                                   // required, key missing
		{Listen: ":2525", TLSCert: "c", TLSKey: "k", MaxConnsPerAddr: "0"},
		{Listen: ":2525", TLSCert: "c", TLSKey: "k", MaxConnsPerAddr: "65"},
		{Listen: ":2525", TLSCert: "c", TLSKey: "k", MaxConnsPerAddr: "eight"},
		{Listen: ":2525", AllowedNetworks: "127.0.0.1", Auth: "off", MaxConnsPerAddr: "8"}, // the cap needs auth
	} {
		if c, err := ParseSMTP(bad); err == nil {
			t.Errorf("accepted %+v: %+v", bad, c)
		}
	}
}

// ARCHIVUM_SMTP_MICROSOFT_NETWORKS (pklnx/archivum#21): unset is
// off, "builtin" the built-in ranges, a list those ranges; refused with
// off and without listen.
func TestParseSMTPMicrosoftNetworks(t *testing.T) {
	base := SMTPEnv{Listen: ":25", TLSCert: "c", TLSKey: "k"}
	for _, unset := range []string{"", "  "} {
		e := base
		e.MicrosoftNetworks = unset
		c, err := ParseSMTP(e)
		if err != nil || c.Microsoft || c.MicrosoftNetworks != nil {
			t.Errorf("unset %q: %+v, %v", unset, c, err)
		}
	}
	e := base
	e.MicrosoftNetworks = " builtin "
	if c, err := ParseSMTP(e); err != nil || !c.Microsoft || c.MicrosoftNetworks != nil {
		t.Errorf("builtin: %+v, %v", c, err)
	}
	e.MicrosoftNetworks = "23.103.191.0/24, 2001:489a:2202::/48"
	c, err := ParseSMTP(e)
	if err != nil || !c.Microsoft || fmt.Sprint(c.MicrosoftNetworks) != "[23.103.191.0/24 2001:489a:2202::/48]" {
		t.Errorf("list: %+v, %v", c, err)
	}
	if c.HostnameSet {
		t.Error("host name set without the variable")
	}
	e.Hostname = "archive.example"
	if c, err := ParseSMTP(e); err != nil || !c.HostnameSet {
		t.Errorf("host name: %+v, %v", c, err)
	}
	for _, bad := range []SMTPEnv{
		{Listen: ":25", TLSCert: "c", TLSKey: "k", MicrosoftNetworks: "Builtin"},
		{Listen: ":25", TLSCert: "c", TLSKey: "k", MicrosoftNetworks: "builtin,40.92.0.0/15"},
		{Listen: ":25", TLSCert: "c", TLSKey: "k", MicrosoftNetworks: "outlook.com"},
		{Listen: ":25", TLSCert: "c", TLSKey: "k", MicrosoftNetworks: ","},
		{Listen: ":25", AllowedNetworks: "40.92.0.0/15", Auth: "off", MicrosoftNetworks: "builtin"},
		{MicrosoftNetworks: "builtin"},
	} {
		if c, err := ParseSMTP(bad); err == nil {
			t.Errorf("accepted %+v: %+v", bad, c)
		}
	}
}

func TestParseNetworks(t *testing.T) {
	got, err := ParseNetworks(EnvTrustedProxies, " 172.16.0.0/12, 192.0.2.10 ,::ffff:10.0.0.1, fd00::/8,")
	if err != nil {
		t.Fatal(err)
	}
	want := "[172.16.0.0/12 192.0.2.10/32 10.0.0.1/32 fd00::/8]"
	if fmt.Sprint(got) != want {
		t.Errorf("got %v, want %s", got, want)
	}
	if got, err := ParseNetworks(EnvTrustedProxies, ""); err != nil || got != nil {
		t.Errorf("empty: %v, %v", got, err)
	}
	if _, err := ParseNetworks(EnvTrustedProxies, "proxy.local"); err == nil || !strings.Contains(err.Error(), EnvTrustedProxies) {
		t.Errorf("host name: %v", err)
	}
}

func TestLoadAttest(t *testing.T) {
	t.Setenv(EnvDatabaseURL, "postgres://localhost/x")
	t.Setenv(EnvDataDir, "/data")
	t.Setenv(EnvAttestKeyFile, "")
	t.Setenv(EnvAttestInterval, "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AttestKeyFile != "/data/attest/signing.key" || cfg.AttestDir() != "/data/attest" || cfg.AttestInterval != 24*time.Hour {
		t.Errorf("defaults: %q %q %v", cfg.AttestKeyFile, cfg.AttestDir(), cfg.AttestInterval)
	}

	t.Setenv(EnvAttestKeyFile, "/keys/attest.key")
	t.Setenv(EnvAttestInterval, "0")
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if cfg.AttestKeyFile != "/keys/attest.key" || cfg.AttestDir() != "/data/attest" || cfg.AttestInterval != 0 {
		t.Errorf("set: %q %q %v", cfg.AttestKeyFile, cfg.AttestDir(), cfg.AttestInterval)
	}

	for _, v := range []string{"30m", "daily"} {
		t.Setenv(EnvAttestInterval, v)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), EnvAttestInterval) {
			t.Errorf("%s: %v, want an error naming the variable", v, err)
		}
	}
}

// TestRequire2FAValues: every spelling of on and off is taken, and anything
// else stops the start instead of leaving 2FA off. Counter-proof: compare
// with "true" only.
func TestRequire2FAValues(t *testing.T) {
	t.Setenv(EnvDatabaseURL, "postgres://x")
	t.Setenv(EnvDataDir, t.TempDir())
	for v, want := range map[string]bool{
		"true": true, " TRUE ": true, "on": true, "1": true, "Yes": true,
		"": false, " ": false, "false": false, "Off": false, "0": false, "no": false,
	} {
		t.Setenv(EnvRequire2FA, v)
		if c, err := Load(); err != nil || c.Require2FA != want {
			t.Errorf("%q: %v, want %v", v, err, want)
		}
	}
	for _, v := range []string{"ture", "enabled", "2", "true false"} {
		t.Setenv(EnvRequire2FA, v)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), EnvRequire2FA+": want true or false") {
			t.Errorf("%q: %v", v, err)
		}
	}
}

// TestParseNetworksMapped: an IPv4-mapped network that is larger than the
// IPv4 addresses is refused; it became a network that matches nothing.
// Counter-proof: drop the check in ParseNetworks.
func TestParseNetworksMapped(t *testing.T) {
	for in, want := range map[string]string{"::ffff:10.0.0.0/104": "10.0.0.0/8", "::ffff:0:0/96": "0.0.0.0/0", "::/0": "::/0"} {
		if got, err := ParseNetworks(EnvTrustedProxies, in); err != nil || len(got) != 1 || got[0].String() != want {
			t.Errorf("%s: %v, %v; want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"::ffff:0.0.0.0/95", "10.0.0.0/8, ::ffff:10.0.0.0/8"} {
		for _, env := range []string{EnvTrustedProxies, EnvSMTPAllowedNetworks} {
			if got, err := ParseNetworks(env, in); err == nil || !strings.HasPrefix(err.Error(), env+": an IPv4-mapped network needs") {
				t.Errorf("%s: %v, %v", in, got, err)
			}
		}
	}
	if _, err := ParseSMTP(SMTPEnv{Listen: ":25", TLSCert: "c", TLSKey: "k", MicrosoftNetworks: "::ffff:10.0.0.0/8"}); err == nil || !strings.Contains(err.Error(), EnvSMTPMicrosoftNetworks) {
		t.Errorf("Microsoft networks: %v", err)
	}
}

// TestSMTPHostnameCharacters: the name in the greeting has no spaces and no
// control characters inside. Counter-proof: drop the check in ParseSMTP.
func TestSMTPHostnameCharacters(t *testing.T) {
	parse := func(name string) (*SMTP, error) {
		return ParseSMTP(SMTPEnv{Listen: ":2525", AllowedNetworks: "127.0.0.1", Auth: "off", Hostname: name})
	}
	for _, name := range []string{"archive.example.com", " archive.example.com\n", "mail_1", "käse.example"} {
		if c, err := parse(name); err != nil || c.Hostname != strings.TrimSpace(name) {
			t.Errorf("%q: %+v, %v", name, c, err)
		}
	}
	for _, name := range []string{"bad host", "a\r\nX: y", "a\tb", "a\x00b", "a\u00a0b", "a\x7fb"} {
		if _, err := parse(name); err == nil || !strings.HasPrefix(err.Error(), EnvSMTPHostname+": must not contain") {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// TestIMAPAllowedNetworks: the internal networks of IMAP servers. Unset
// allows none; a value that is no address or network stops the start.
// Counter-proof: do not read the variable in Load.
func TestIMAPAllowedNetworks(t *testing.T) {
	t.Setenv(EnvDatabaseURL, "postgres://localhost/x")
	t.Setenv(EnvDataDir, "/data")
	for in, want := range map[string]string{
		"":                                  "[]",
		" ":                                 "[]",
		"192.168.1.20":                      "[192.168.1.20/32]",
		" 192.168.1.0/24 , fd00:1234::/64":  "[192.168.1.0/24 fd00:1234::/64]",
		"::ffff:10.0.0.1,fd7a:115c:a1e0::1": "[10.0.0.1/32 fd7a:115c:a1e0::1/128]",
	} {
		t.Setenv(EnvIMAPAllowedNetworks, in)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if got := fmt.Sprint(cfg.IMAPAllowedNetworks); got != want || want == "[]" && cfg.IMAPAllowedNetworks != nil {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
	for _, bad := range []string{"nas.lan", "on", "off", "10.0.0.0/33", "192.168.1.1-192.168.1.50", "::ffff:0:0/90"} {
		t.Setenv(EnvIMAPAllowedNetworks, bad)
		if _, err := Load(); err == nil || !strings.HasPrefix(err.Error(), "ARCHIVUM_IMAP_ALLOWED_NETWORKS: ") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	t.Setenv(EnvIMAPAllowedNetworks, "192.168.1.20, nas.lan")
	want := `ARCHIVUM_IMAP_ALLOWED_NETWORKS: want CIDR networks or addresses like 172.16.0.0/12 or 192.0.2.10, got "nas.lan"`
	if _, err := Load(); err == nil || err.Error() != want {
		t.Errorf("host name: %v, want %s", err, want)
	}
}
