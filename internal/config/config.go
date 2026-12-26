// Package config loads runtime configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/pklnx/archivum/internal/attest"
	"github.com/pklnx/archivum/internal/crypto"
)

// Environment variable names.
const (
	EnvDatabaseURL = "ARCHIVUM_DATABASE_URL"
	EnvDataDir     = "ARCHIVUM_DATA_DIR"
	EnvSecretKey   = "ARCHIVUM_SECRET_KEY" //nolint:gosec // variable name, not a credential
	EnvLogLevel    = "ARCHIVUM_LOG_LEVEL"
	// EnvAllowedHosts is a comma-separated list of host names the web server
	// accepts in the Host header (protection against DNS rebinding).
	EnvAllowedHosts = "ARCHIVUM_ALLOWED_HOSTS"
	// EnvSyncInterval is how often the web server syncs each enabled account
	// (Go duration like "6h"; "0" turns the schedule off).
	EnvSyncInterval = "ARCHIVUM_SYNC_INTERVAL"
	// EnvSyncIntervalMin is the shortest interval the schedule syncs an
	// account at, also for accounts with a shorter own interval.
	EnvSyncIntervalMin = "ARCHIVUM_SYNC_INTERVAL_MIN"
	EnvRequire2FA      = "ARCHIVUM_REQUIRE_2FA"
	// EnvReconcileInterval is how often each folder is compared with the
	// server to find deleted messages and changed flags ("0" turns it off).
	EnvReconcileInterval = "ARCHIVUM_RECONCILE_INTERVAL"
	// EnvPublicURL is the address users open in the browser, like
	// https://archive.example.ts.net. Passkeys need it: they are bound to
	// its host name.
	EnvPublicURL = "ARCHIVUM_PUBLIC_URL"
	// EnvAlertAfterFailures is how many syncs of an account in a row must
	// fail before it counts as failing (alert, banner, /healthz/sync).
	EnvAlertAfterFailures = "ARCHIVUM_ALERT_AFTER_FAILURES"
	// EnvNotifyWebhookURL is where alerts are posted; empty turns them off.
	EnvNotifyWebhookURL = "ARCHIVUM_NOTIFY_WEBHOOK_URL"
	// EnvNotifyWebhookFormat is "json" (default) or "ntfy".
	EnvNotifyWebhookFormat = "ARCHIVUM_NOTIFY_WEBHOOK_FORMAT"
	// EnvNotifyWebhookAuthorization is sent as the Authorization header.
	EnvNotifyWebhookAuthorization = "ARCHIVUM_NOTIFY_WEBHOOK_AUTHORIZATION"
	// EnvNotifyWebhookDetail is "ids" (default: IDs and counts only) or
	// "full" (names, mailboxes, errors and folders too).
	EnvNotifyWebhookDetail = "ARCHIVUM_NOTIFY_WEBHOOK_DETAIL"
	// EnvSMTPListen is the address the SMTP server for smtp accounts
	// listens on, like ":2525"; empty turns it off.
	EnvSMTPListen = "ARCHIVUM_SMTP_LISTEN"
	// EnvSMTPAllowedNetworks lists the networks (CIDR or single addresses,
	// comma-separated) the SMTP server accepts clients from.
	EnvSMTPAllowedNetworks = "ARCHIVUM_SMTP_ALLOWED_NETWORKS"
	// EnvSMTPMaxSize is the largest message the SMTP server accepts, in
	// bytes or with a K, M or G suffix.
	EnvSMTPMaxSize = "ARCHIVUM_SMTP_MAX_SIZE"
	// EnvSMTPTLSCert and EnvSMTPTLSKey are PEM files that turn STARTTLS on.
	EnvSMTPTLSCert = "ARCHIVUM_SMTP_TLS_CERT"
	EnvSMTPTLSKey  = "ARCHIVUM_SMTP_TLS_KEY"
	// EnvSMTPHostname is the name in the SMTP greeting; default: the
	// machine's host name.
	EnvSMTPHostname = "ARCHIVUM_SMTP_HOSTNAME"
	// EnvSMTPAuth is "required" (default: clients log in with an SMTP
	// secret over STARTTLS) or "off" (the allowlist is the only gate).
	EnvSMTPAuth = "ARCHIVUM_SMTP_AUTH"
	// EnvSMTPMaxConnsPerAddr caps the connections of one client address
	// (IPv6: one /64) with EnvSMTPAuth=required.
	EnvSMTPMaxConnsPerAddr = "ARCHIVUM_SMTP_MAX_CONNS_PER_ADDR"
	// EnvSMTPMicrosoftNetworks turns on Exchange Online journal reports
	// without a login (pklnx/archivum#21): "builtin" for Microsoft's
	// Worldwide sending ranges, or a comma-separated list of ranges (other
	// Microsoft clouds). Unset or empty: off. Only with
	// EnvSMTPAuth=required.
	EnvSMTPMicrosoftNetworks = "ARCHIVUM_SMTP_MICROSOFT_NETWORKS"
	// EnvTrustedProxies lists the reverse proxies (CIDR or single addresses)
	// whose X-Forwarded-For names the client; empty trusts none.
	EnvTrustedProxies = "ARCHIVUM_TRUSTED_PROXIES"
	// EnvOperator names who runs a command, for the audit log. The ./archivum
	// wrapper sets it to the host user; it is not verified.
	EnvOperator = "ARCHIVUM_OPERATOR"
	// EnvAttestKeyFile is the key file that signs attestations: an Ed25519
	// key and, in a hybrid key set, its ML-DSA-65 partner; default
	// <data dir>/attest/signing.key.
	EnvAttestKeyFile = "ARCHIVUM_ATTEST_KEY_FILE"
	// EnvAttestInterval is how often the web server writes an attestation
	// ("0" turns the schedule off).
	EnvAttestInterval = "ARCHIVUM_ATTEST_INTERVAL"
	// EnvRetentionFileGrace is how long the files of messages deleted by
	// retention outlive their rows ("0" removes them at the next sweep).
	EnvRetentionFileGrace = "ARCHIVUM_RETENTION_FILE_GRACE"
	// EnvJobWorkers is how many background jobs (attachment text) a
	// process runs at a time: `serve` (0 = none, they run in a separate
	// `worker`) or `worker`.
	EnvJobWorkers = "ARCHIVUM_JOB_WORKERS"
	// EnvArchiveKeyFile is the file holding the archive key (KEK) that
	// opens the keyring of encryption at rest; preferred over
	// EnvArchiveKey. Both set is refused.
	EnvArchiveKeyFile = "ARCHIVUM_ARCHIVE_KEY_FILE"
	// EnvArchiveKey is the archive key itself, base64.
	EnvArchiveKey = "ARCHIVUM_ARCHIVE_KEY"
	// EnvFillMaxFolderMessages caps the messages a fill lists of one IMAP
	// folder per pass.
	EnvFillMaxFolderMessages = "ARCHIVUM_FILL_MAX_FOLDER_MESSAGES"
	// EnvReconcileMaxMessages caps the messages of a folder a reconcile
	// compares with the server; larger folders are not reconciled.
	EnvReconcileMaxMessages = "ARCHIVUM_RECONCILE_MAX_MESSAGES"
	// EnvIMAPMaxFolders caps the folders one IMAP account may list.
	EnvIMAPMaxFolders = "ARCHIVUM_IMAP_MAX_FOLDERS"
	// EnvIMAPIdleTimeout is how long an IMAP server may send nothing while
	// a command is in flight.
	EnvIMAPIdleTimeout = "ARCHIVUM_IMAP_IDLE_TIMEOUT"
	// EnvIMAPAllowedNetworks lists the internal networks and addresses
	// (comma-separated) the archive may connect to for IMAP, in addition
	// to all public ones. New in 1.16.1: it has no old name.
	EnvIMAPAllowedNetworks = "ARCHIVUM_IMAP_ALLOWED_NETWORKS"
	// EnvMigrateOnStart ("on" or "off", default off) makes serve and
	// worker apply pending migrations at start, as `migrate` does (#396).
	EnvMigrateOnStart = "ARCHIVUM_MIGRATE_ON_START"
	// EnvOCR ("on" or "off", default on) recognises the text of scanned
	// PDF attachments in the background, in serve with jobs and in
	// worker (pklnx/archivum#23). New in 1.12: it has no old name.
	EnvOCR = "ARCHIVUM_OCR"
	// EnvDeviceOfflineDays is how many days a device may open its offline
	// copy without a successful check (pklnx/archivum#247). New in 1.16:
	// it has no old name.
	EnvDeviceOfflineDays = "ARCHIVUM_DEVICE_OFFLINE_DAYS"
)

// EnvDeviceOfflineDays: default and range. A device ends after 60 days
// without a refresh (store.RenewDeviceTokens), so a longer lease would
// promise what the sign-in does not hold.
const (
	DefaultDeviceOfflineDays = 30
	MinDeviceOfflineDays     = 1
	MaxDeviceOfflineDays     = 60
)

// IMAP limits an honest large mailbox can reach (EnvFillMaxFolderMessages,
// EnvReconcileMaxMessages, EnvIMAPMaxFolders, EnvIMAPIdleTimeout): their
// defaults fit the memory budget of a 4 GB machine; raising them costs
// memory (docs/guide/operations.md, "IMAP limits").
const (
	DefaultFillMaxFolderMessages = 500_000
	MinFillMaxFolderMessages     = 10_000
	MaxFillMaxFolderMessages     = 10_000_000

	DefaultReconcileMaxMessages = 2_000_000
	MinReconcileMaxMessages     = 10_000
	MaxReconcileMaxMessages     = 20_000_000

	DefaultIMAPMaxFolders = 10_000
	MinIMAPMaxFolders     = 100
	MaxIMAPMaxFolders     = 200_000

	DefaultIMAPIdleTimeout = 2 * time.Minute
	MinIMAPIdleTimeout     = 30 * time.Second
	MaxIMAPIdleTimeout     = 30 * time.Minute
)

// DefaultJobWorkers is used when EnvJobWorkers is not set.
const DefaultJobWorkers = 1

// MaxJobWorkers is the largest accepted EnvJobWorkers.
const MaxJobWorkers = 8

// DefaultSMTPMaxSize is used when EnvSMTPMaxSize is not set.
const DefaultSMTPMaxSize = 50 << 20

// MaxSMTPMaxSize is the largest accepted EnvSMTPMaxSize.
const MaxSMTPMaxSize = 1 << 30

// Values of EnvSMTPAuth.
const (
	SMTPAuthRequired = "required"
	SMTPAuthOff      = "off"
	// SMTPMicrosoftBuiltin is the value of EnvSMTPMicrosoftNetworks for
	// the built-in ranges.
	SMTPMicrosoftBuiltin = "builtin"
)

// EnvSMTPMaxConnsPerAddr: default and range.
const (
	DefaultSMTPMaxConnsPerAddr = 8
	MaxSMTPMaxConnsPerAddr     = 64
)

// DefaultAlertAfterFailures is used when EnvAlertAfterFailures is not set.
const DefaultAlertAfterFailures = 3

// MaxAlertAfterFailures is the largest accepted threshold.
const MaxAlertAfterFailures = 100

// Webhook formats.
const (
	WebhookFormatJSON = "json"
	WebhookFormatNtfy = "ntfy"
)

// Webhook detail modes (#397, part 3). With ids, the default, alerts name
// accounts, fills and groups by ID only: no account or owner names, IMAP
// user names, folder names or error texts, and title and body are fixed
// text with IDs. Receivers are often third-party services. full sends
// those values too, for the operator's own test instances.
const (
	WebhookDetailIDs  = "ids"
	WebhookDetailFull = "full"
)

// DefaultSyncInterval is used when EnvSyncInterval is not set.
const DefaultSyncInterval = 6 * time.Hour

// MinSyncInterval protects mail servers from being polled too often.
const MinSyncInterval = 5 * time.Minute

// DefaultReconcileInterval is used when EnvReconcileInterval is not set.
const DefaultReconcileInterval = 24 * time.Hour

// MinReconcileInterval keeps reconciles rare: each lists every UID of a folder.
const MinReconcileInterval = time.Hour

// DefaultAttestInterval is used when EnvAttestInterval is not set.
const DefaultAttestInterval = 24 * time.Hour

// MinAttestInterval keeps the chain short: each attestation adds a line
// and a leaves file.
const MinAttestInterval = time.Hour

// DefaultRetentionFileGrace keeps the files of deleted messages for a week:
// a backup made meanwhile (dump first, then the files) is complete, and
// restoring the last dump undoes a wrong deletion.
const DefaultRetentionFileGrace = 7 * 24 * time.Hour

// Config holds the application configuration.
type Config struct {
	DatabaseURL string
	DataDir     string
	// SecretKey is nil if not configured (#396: from EnvSecretKeyFile or
	// EnvSecretKey). A secret: never log it.
	SecretKey []byte
	// SecretKeySource says where SecretKey came from, for messages.
	SecretKeySource string
	LogLevel        string
	// AllowedHosts for the web server; empty means the server's defaults.
	AllowedHosts []string
	// SyncInterval of the web server's schedule, the default for accounts
	// without their own; zero turns the schedule off.
	SyncInterval time.Duration
	// SyncIntervalMin is the floor for every account's interval.
	SyncIntervalMin time.Duration
	// ReconcileInterval: how old a folder's last reconcile may get before a
	// sync reconciles it again; zero means only on request.
	ReconcileInterval time.Duration
	Require2FA        bool
	// PublicURL is the web UI's origin (scheme, host and port, no path);
	// empty turns passkeys off.
	PublicURL string
	// AlertAfterFailures: failed syncs in a row that make an account failing.
	AlertAfterFailures int
	// Webhook for alerts; nil turns them off.
	Webhook *Webhook
	// Mail is the relay for alert mail to admins (#397, part 5); nil turns
	// alert mail off.
	Mail *Mail
	// SMTP is the server for smtp accounts; nil turns it off.
	SMTP *SMTP
	// TrustedProxies may name the client in X-Forwarded-For.
	TrustedProxies []netip.Prefix
	// AttestKeyFile signs attestations.
	AttestKeyFile string
	// AttestInterval of the web server's attestations; zero means off.
	AttestInterval time.Duration
	// RetentionFileGrace is how long the files of deleted messages stay.
	RetentionFileGrace time.Duration
	// JobWorkers is the size of the process's job pool; 0 runs no jobs.
	JobWorkers int
	// ArchiveKey is the archive key (KEK) of encryption at rest, nil if not
	// configured. A secret: never log it.
	ArchiveKey []byte
	// ArchiveKeySource says where ArchiveKey came from, for messages.
	ArchiveKeySource string
	// IMAP holds the IMAP limits an operator may raise.
	IMAP IMAPLimits
	// IMAPAllowedNetworks are the internal networks IMAP servers may be in
	// (EnvIMAPAllowedNetworks); nil allows public addresses only.
	IMAPAllowedNetworks []netip.Prefix
	// MigrateOnStart makes serve and worker apply pending migrations at
	// start.
	MigrateOnStart bool
	// OCR recognises scanned PDF attachments in the background (EnvOCR,
	// default on).
	OCR bool
	// DeviceOfflineDays is the lease of offline copies, in days
	// (EnvDeviceOfflineDays): after so long without a successful check a
	// device locks its copy.
	DeviceOfflineDays int
	// EncryptionAtSetup: a new instance turns encryption at rest on at its
	// first start (EnvEncryptionAtSetup, default on; #396).
	EncryptionAtSetup bool
	// SetupToken is the setup token of a new instance (#396), set by
	// serve only (SetupTokenFromEnv), empty without one. A secret: never
	// log it.
	SetupToken string
	// Storage holds the instance quota and the disk reserve (#397).
	Storage Storage
	// OAuth holds the apps for sign-in with Microsoft and Google
	// (pklnx/archivum#3); a provider without an app is off.
	OAuth OAuth
}

// IMAPLimits are the IMAP limits an operator may raise, each checked
// against its range at start.
type IMAPLimits struct {
	// FillMaxFolderMessages: messages a fill lists of one folder per pass.
	FillMaxFolderMessages uint32
	// ReconcileMaxMessages: larger folders are not reconciled.
	ReconcileMaxMessages uint32
	// MaxFolders: folders one account may list.
	MaxFolders int
	// IdleTimeout: how long a server may send nothing during a command.
	IdleTimeout time.Duration
}

// AttestDir holds the attestation file, the leaves and the public keys:
// always <data dir>/attest, also when the key file is elsewhere.
func (c *Config) AttestDir() string { return filepath.Join(c.DataDir, "attest") }

// SMTP configures the SMTP server for smtp accounts.
type SMTP struct {
	Listen string
	// AllowedNetworks is required with Auth off; with Auth on, empty
	// means any address.
	AllowedNetworks []netip.Prefix
	MaxSize         int64
	TLSCert         string // empty: no STARTTLS; required with Auth
	TLSKey          string
	Hostname        string
	// Auth is EnvSMTPAuth=required: clients log in with an SMTP secret,
	// only over STARTTLS.
	Auth bool
	// MaxConnsPerAddr is the cap per client address with Auth; 0 without.
	MaxConnsPerAddr int
	// Microsoft is EnvSMTPMicrosoftNetworks set: Exchange Online may hand
	// over journal reports without a login. MicrosoftNetworks are the
	// ranges it names; nil with "builtin", for the server's built-in list.
	Microsoft         bool
	MicrosoftNetworks []netip.Prefix
	// HostnameSet tells that EnvSMTPHostname was set: Exchange Online
	// needs it to be the name in the certificate.
	HostnameSet bool
}

// SMTPEnv holds the raw values of the SMTP variables, for ParseSMTP.
type SMTPEnv struct {
	Listen, AllowedNetworks, MaxSize, TLSCert, TLSKey, Hostname string
	Auth, MaxConnsPerAddr, MicrosoftNetworks                    string
}

func smtpEnv() SMTPEnv {
	return SMTPEnv{
		Listen: Getenv(EnvSMTPListen), AllowedNetworks: Getenv(EnvSMTPAllowedNetworks),
		MaxSize: Getenv(EnvSMTPMaxSize), TLSCert: Getenv(EnvSMTPTLSCert), TLSKey: Getenv(EnvSMTPTLSKey),
		Hostname: Getenv(EnvSMTPHostname), Auth: Getenv(EnvSMTPAuth), MaxConnsPerAddr: Getenv(EnvSMTPMaxConnsPerAddr),
		MicrosoftNetworks: Getenv(EnvSMTPMicrosoftNetworks),
	}
}

// Webhook is where alerts are sent. The URL and the authorization value
// are secrets: never log them.
type Webhook struct {
	URL           *url.URL
	Format        string
	Authorization string
	// Detail is WebhookDetailIDs or WebhookDetailFull.
	Detail string
}

// Full reports whether alerts carry names, mailboxes, errors and folders.
func (w *Webhook) Full() bool { return w.Detail == WebhookDetailFull }

// defaultDataDir is the data directory when EnvDataDir is not set.
var defaultDataDir = "./data"

// SetDefaultDataDir sets the data directory used when EnvDataDir is not
// set; an empty dir keeps ./data. main calls it at start, before anything
// reads the configuration, with the value the build set: /data in the
// image (-X main.defaultDataDir=/data in the Dockerfile).
func SetDefaultDataDir(dir string) {
	if dir != "" {
		defaultDataDir = dir
	}
}

// DataDirFromEnv returns the data directory: EnvDataDir, or the default
// (./data; /data in the image).
func DataDirFromEnv() string {
	if d := Getenv(EnvDataDir); d != "" {
		return d
	}
	return defaultDataDir
}

// Load reads the configuration from the environment. A variable set under
// its new and its old name to different values is refused
// (*EnvConflictError).
func Load() (*Config, error) {
	if _, err := ScanEnv(os.Environ()); err != nil {
		return nil, err
	}
	cfg := &Config{
		DatabaseURL: Getenv(EnvDatabaseURL),
		DataDir:     DataDirFromEnv(),
		LogLevel:    Getenv(EnvLogLevel),
	}
	if cfg.DatabaseURL == "" {
		return nil, errors.New(EnvDatabaseURL + " is not set")
	}
	for _, h := range strings.Split(Getenv(EnvAllowedHosts), ",") {
		if h = strings.TrimSpace(h); h != "" {
			cfg.AllowedHosts = append(cfg.AllowedHosts, h)
		}
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}
	interval, err := parseSyncInterval(Getenv(EnvSyncInterval))
	if err != nil {
		return nil, err
	}
	cfg.SyncInterval = interval
	if cfg.SyncIntervalMin, err = parseSyncIntervalMin(Getenv(EnvSyncIntervalMin)); err != nil {
		return nil, err
	}
	if cfg.SyncInterval > 0 && cfg.SyncInterval < cfg.SyncIntervalMin {
		return nil, fmt.Errorf("%s: %s is below %s (%s)", EnvSyncInterval,
			FormatDuration(cfg.SyncInterval), EnvSyncIntervalMin, FormatDuration(cfg.SyncIntervalMin))
	}
	cfg.ReconcileInterval, err = parseInterval(EnvReconcileInterval, Getenv(EnvReconcileInterval),
		DefaultReconcileInterval, MinReconcileInterval, "24h")
	if err != nil {
		return nil, err
	}
	if cfg.Require2FA, err = parseSwitch(EnvRequire2FA, Getenv(EnvRequire2FA)); err != nil {
		return nil, err
	}
	if v := strings.TrimSpace(Getenv(EnvPublicURL)); v != "" {
		origin, _, err := ParsePublicURL(v)
		if err != nil {
			return nil, err
		}
		cfg.PublicURL = origin
	}
	if cfg.OAuth, err = ParseOAuth(oauthEnv(), cfg.PublicURL); err != nil {
		return nil, err
	}
	cfg.AlertAfterFailures, err = parseAlertAfter(Getenv(EnvAlertAfterFailures))
	if err != nil {
		return nil, err
	}
	cfg.Webhook, err = ParseWebhook(Getenv(EnvNotifyWebhookURL), Getenv(EnvNotifyWebhookFormat),
		Getenv(EnvNotifyWebhookAuthorization))
	if err != nil {
		return nil, err
	}
	detail, err := ParseWebhookDetail(Getenv(EnvNotifyWebhookDetail))
	if err != nil {
		return nil, err
	}
	if cfg.Webhook != nil {
		cfg.Webhook.Detail = detail
	}
	if cfg.Mail, err = ParseMail(Getenv(EnvMailURL), Getenv(EnvMailPasswordFile), Getenv(EnvMailFrom), cfg.DataDir); err != nil {
		return nil, err
	}
	cfg.SMTP, err = ParseSMTP(smtpEnv())
	if err != nil {
		return nil, err
	}
	cfg.TrustedProxies, err = ParseNetworks(EnvTrustedProxies, Getenv(EnvTrustedProxies))
	if err != nil {
		return nil, err
	}
	cfg.AttestKeyFile = strings.TrimSpace(Getenv(EnvAttestKeyFile))
	if cfg.AttestKeyFile == "" {
		cfg.AttestKeyFile = filepath.Join(cfg.AttestDir(), attest.DefaultKeyFile)
	}
	cfg.AttestInterval, err = parseInterval(EnvAttestInterval, strings.TrimSpace(Getenv(EnvAttestInterval)),
		DefaultAttestInterval, MinAttestInterval, "24h")
	if err != nil {
		return nil, err
	}
	cfg.RetentionFileGrace, err = parseInterval(EnvRetentionFileGrace, strings.TrimSpace(Getenv(EnvRetentionFileGrace)),
		DefaultRetentionFileGrace, time.Hour, "168h")
	if err != nil {
		return nil, err
	}
	if cfg.JobWorkers, err = parseJobWorkers(Getenv(EnvJobWorkers)); err != nil {
		return nil, err
	}
	if cfg.IMAP, err = ParseIMAPLimits(Getenv); err != nil {
		return nil, err
	}
	if cfg.IMAPAllowedNetworks, err = ParseNetworks(EnvIMAPAllowedNetworks, Getenv(EnvIMAPAllowedNetworks)); err != nil {
		return nil, err
	}
	if cfg.Storage, err = ParseStorage(Getenv); err != nil {
		return nil, err
	}
	if cfg.MigrateOnStart, err = parseOnOff(EnvMigrateOnStart, Getenv(EnvMigrateOnStart)); err != nil {
		return nil, err
	}
	if cfg.EncryptionAtSetup, err = ParseEncryptionAtSetup(Getenv(EnvEncryptionAtSetup)); err != nil {
		return nil, err
	}
	if cfg.OCR, err = ParseOCR(Getenv(EnvOCR)); err != nil {
		return nil, err
	}
	days, err := parseCount(EnvDeviceOfflineDays, Getenv(EnvDeviceOfflineDays),
		DefaultDeviceOfflineDays, MinDeviceOfflineDays, MaxDeviceOfflineDays)
	if err != nil {
		return nil, err
	}
	if days > MaxDeviceOfflineDays { // parseCount checked it; repeated so the int conversion is visibly bounded
		return nil, fmt.Errorf("%s: want at most %d", EnvDeviceOfflineDays, MaxDeviceOfflineDays)
	}
	cfg.DeviceOfflineDays = int(days)
	if cfg.SecretKey, cfg.SecretKeySource, err = LoadSecretKey(Getenv(EnvSecretKeyFile), Getenv(EnvSecretKey), cfg.DataDir); err != nil {
		return nil, err
	}
	cfg.ArchiveKey, cfg.ArchiveKeySource, err = LoadArchiveKey(Getenv(EnvArchiveKeyFile), Getenv(EnvArchiveKey),
		cfg.DataDir, cfg.SecretKey)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// ParsePublicURL checks a public URL and returns its origin (scheme, host
// and port) and the WebAuthn relying party ID (the host name alone). Only
// https is allowed, or http on localhost: browsers offer passkeys nowhere
// else. Paths, queries and IP addresses are refused.
func ParsePublicURL(v string) (origin, rpID string, err error) {
	bad := func(why string) (string, string, error) {
		return "", "", fmt.Errorf("%s: %s, got %q (example: https://archive.example.ts.net)", EnvPublicURL, why, v)
	}
	u, err := url.Parse(v)
	if err != nil {
		return bad("not a URL")
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case u.Scheme != "https" && (u.Scheme != "http" || host != "localhost"):
		return bad("want https://, or http://localhost")
	case host == "":
		return bad("no host name")
	case net.ParseIP(host) != nil:
		return bad("passkeys need a host name, not an IP address")
	case u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "":
		return bad("want only scheme, host and port")
	}
	origin = u.Scheme + "://" + host
	if port := u.Port(); port != "" {
		defaultPort := u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80"
		if !defaultPort {
			origin += ":" + port
		}
	}
	return origin, host, nil
}

// ParseOCR reads EnvOCR: "on" or "off", in any case; empty is on.
func ParseOCR(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, fmt.Errorf("%s: want on or off, got %q", EnvOCR, v)
}

// parseOnOff reads a switch: "on" or "off", in any case; empty is off.
func parseOnOff(name, v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	}
	return false, fmt.Errorf("%s: want on or off, got %q", name, v)
}

func parseSyncInterval(v string) (time.Duration, error) {
	return parseInterval(EnvSyncInterval, v, DefaultSyncInterval, MinSyncInterval, "6h")
}

// FormatDuration shows d without trailing zero units: "30m", "1h30m", "6h".
func FormatDuration(d time.Duration) string {
	s := d.String()
	for _, suffix := range []string{"0s", "0m"} {
		if len(s) > len(suffix)+1 && s[len(s)-len(suffix):] == suffix && s[len(s)-len(suffix)-1] >= 'a' {
			s = s[:len(s)-len(suffix)]
		}
	}
	return s
}

// MaxSyncIntervalMin is the largest floor: the longest own interval.
const MaxSyncIntervalMin = 720 * time.Hour

func parseSyncIntervalMin(v string) (time.Duration, error) {
	if v == "" {
		return MinSyncInterval, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < MinSyncInterval || d > MaxSyncIntervalMin {
		return 0, fmt.Errorf("%s: want a duration from %s to %s (like 15m), got %q",
			EnvSyncIntervalMin, MinSyncInterval, MaxSyncIntervalMin, v)
	}
	return d, nil
}

// parseInterval reads a duration of at least minimum, or "0" for off.
func parseInterval(env, v string, def, minimum time.Duration, example string) (time.Duration, error) {
	if v == "" {
		return def, nil
	}
	if v == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < minimum {
		return 0, fmt.Errorf("%s: want a duration of at least %s (like %s) or 0 to turn it off, got %q",
			env, minimum, example, v)
	}
	return d, nil
}

func parseJobWorkers(v string) (int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultJobWorkers, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > MaxJobWorkers {
		return 0, fmt.Errorf("%s: want a number from 0 to %d, got %q", EnvJobWorkers, MaxJobWorkers, v)
	}
	return n, nil
}

// ParseIMAPLimits reads the four IMAP limits through getenv; an unset
// variable gives the default, a value out of range is an error.
func ParseIMAPLimits(getenv func(string) string) (IMAPLimits, error) {
	var l IMAPLimits
	fill, err := parseCount(EnvFillMaxFolderMessages, getenv(EnvFillMaxFolderMessages),
		DefaultFillMaxFolderMessages, MinFillMaxFolderMessages, MaxFillMaxFolderMessages)
	if err != nil {
		return l, err
	}
	reconcile, err := parseCount(EnvReconcileMaxMessages, getenv(EnvReconcileMaxMessages),
		DefaultReconcileMaxMessages, MinReconcileMaxMessages, MaxReconcileMaxMessages)
	if err != nil {
		return l, err
	}
	folders, err := parseCount(EnvIMAPMaxFolders, getenv(EnvIMAPMaxFolders),
		DefaultIMAPMaxFolders, MinIMAPMaxFolders, MaxIMAPMaxFolders)
	if err != nil {
		return l, err
	}
	l.FillMaxFolderMessages, l.ReconcileMaxMessages = fill, reconcile
	if folders > MaxIMAPMaxFolders { // parseCount checked it; repeated so the int conversion is visibly bounded
		return l, fmt.Errorf("%s: want at most %d", EnvIMAPMaxFolders, MaxIMAPMaxFolders)
	}
	l.MaxFolders = int(folders)
	l.IdleTimeout = DefaultIMAPIdleTimeout
	if v := strings.TrimSpace(getenv(EnvIMAPIdleTimeout)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < MinIMAPIdleTimeout || d > MaxIMAPIdleTimeout {
			return l, fmt.Errorf("%s: want a duration from %s to %s (like 5m), got %q",
				EnvIMAPIdleTimeout, FormatDuration(MinIMAPIdleTimeout), FormatDuration(MaxIMAPIdleTimeout), v)
		}
		l.IdleTimeout = d
	}
	return l, nil
}

// parseCount reads a whole number from minimum to maximum. It parses a
// count that fits in 32 bits, so callers may convert it to uint32 or int
// without a further check.
func parseCount(env, v string, def, minimum, maximum uint32) (uint32, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseUint(v, 10, 32)
	if err != nil || n < uint64(minimum) || n > uint64(maximum) {
		return 0, fmt.Errorf("%s: want a number from %d to %d, got %q", env, minimum, maximum, v)
	}
	return uint32(n), nil
}

func parseAlertAfter(v string) (int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultAlertAfterFailures, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > MaxAlertAfterFailures {
		return 0, fmt.Errorf("%s: want a number from 1 to %d, got %q", EnvAlertAfterFailures, MaxAlertAfterFailures, v)
	}
	return n, nil
}

// ParseWebhook checks the webhook settings. An empty URL means no webhook
// (Compose always passes a format); an authorization without a URL is an
// error. Errors never contain the URL or the authorization value: both may
// hold tokens.
func ParseWebhook(rawURL, format, authorization string) (*Webhook, error) {
	rawURL, format = strings.TrimSpace(rawURL), strings.ToLower(strings.TrimSpace(format))
	authorization = strings.TrimSpace(authorization)
	if rawURL == "" {
		if authorization != "" {
			return nil, fmt.Errorf("%s is set, but %s is not", EnvNotifyWebhookAuthorization, EnvNotifyWebhookURL)
		}
		return nil, nil
	}
	bad := func(why string) (*Webhook, error) {
		return nil, fmt.Errorf("%s: %s (the value is not shown, it may contain a token)", EnvNotifyWebhookURL, why)
	}
	u, err := url.Parse(rawURL)
	switch {
	case err != nil:
		return bad("not a URL")
	case u.Scheme != "http" && u.Scheme != "https":
		return bad("want an http:// or https:// URL")
	case u.Host == "" || u.Hostname() == "":
		return bad("no host name")
	case u.Fragment != "" || strings.Contains(rawURL, "#"):
		return bad("a URL with a #fragment is not allowed")
	}
	switch format {
	case "":
		format = WebhookFormatJSON
	case WebhookFormatJSON, WebhookFormatNtfy:
	default:
		return nil, fmt.Errorf("%s: want %s or %s, got %q", EnvNotifyWebhookFormat, WebhookFormatJSON, WebhookFormatNtfy, format)
	}
	for _, r := range authorization {
		if r < 0x20 || r == 0x7f {
			return nil, fmt.Errorf("%s: contains a control character", EnvNotifyWebhookAuthorization)
		}
	}
	return &Webhook{URL: u, Format: format, Authorization: authorization, Detail: WebhookDetailIDs}, nil
}

// ParseWebhookDetail checks EnvNotifyWebhookDetail: empty is ids. It is
// checked also without a webhook, so a typo does not go unnoticed (Compose
// always passes a value).
func ParseWebhookDetail(v string) (string, error) {
	switch v = strings.ToLower(strings.TrimSpace(v)); v {
	case "", WebhookDetailIDs:
		return WebhookDetailIDs, nil
	case WebhookDetailFull:
		return WebhookDetailFull, nil
	}
	return "", fmt.Errorf("%s: want %s or %s, got %q", EnvNotifyWebhookDetail, WebhookDetailIDs, WebhookDetailFull, v)
}

// ParseSMTP checks the SMTP server settings. An empty listen address
// turns the server off; then the other settings must be empty too, so that
// a typo in the listen variable does not go unnoticed.
//
// With EnvSMTPAuth=required (the default) a certificate is required and the
// allowlist is optional; with off the allowlist is required, as the only
// gate. EnvSMTPMicrosoftNetworks needs required.
func ParseSMTP(e SMTPEnv) (*SMTP, error) {
	listen, networks, maxSize := strings.TrimSpace(e.Listen), strings.TrimSpace(e.AllowedNetworks), strings.TrimSpace(e.MaxSize)
	cert, key, hostname := strings.TrimSpace(e.TLSCert), strings.TrimSpace(e.TLSKey), strings.TrimSpace(e.Hostname)
	authMode, perAddr := strings.TrimSpace(e.Auth), strings.TrimSpace(e.MaxConnsPerAddr)
	microsoft := strings.TrimSpace(e.MicrosoftNetworks)
	if listen == "" {
		if networks != "" || maxSize != "" || cert != "" || key != "" || hostname != "" || authMode != "" || perAddr != "" ||
			microsoft != "" {
			return nil, fmt.Errorf("SMTP settings are set, but %s is not", EnvSMTPListen)
		}
		return nil, nil
	}
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return nil, fmt.Errorf("%s: want host:port or :port, got %q", EnvSMTPListen, listen)
	}
	// The name goes into the SMTP greeting as it is.
	if strings.ContainsFunc(hostname, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, fmt.Errorf("%s: must not contain spaces or control characters", EnvSMTPHostname)
	}
	c := &SMTP{Listen: listen, MaxSize: DefaultSMTPMaxSize, TLSCert: cert, TLSKey: key, Hostname: hostname, HostnameSet: hostname != ""}
	switch authMode {
	case "", SMTPAuthRequired:
		c.Auth = true
	case SMTPAuthOff:
	default:
		return nil, fmt.Errorf("%s: want %s or %s, got %q", EnvSMTPAuth, SMTPAuthRequired, SMTPAuthOff, authMode)
	}
	var err error
	if c.AllowedNetworks, err = ParseNetworks(EnvSMTPAllowedNetworks, networks); err != nil {
		return nil, err
	}
	if len(c.AllowedNetworks) == 0 && !c.Auth {
		return nil, fmt.Errorf("%s=%s, so %s is required: the SMTP server then accepts mail only from these networks",
			EnvSMTPAuth, SMTPAuthOff, EnvSMTPAllowedNetworks)
	}
	if maxSize != "" {
		n, err := parseSize(maxSize)
		if err != nil || n < 1<<20 || n > MaxSMTPMaxSize {
			return nil, fmt.Errorf("%s: want a size from 1M to 1G (like 50M or 52428800), got %q", EnvSMTPMaxSize, maxSize)
		}
		c.MaxSize = n
	}
	if (cert == "") != (key == "") {
		return nil, fmt.Errorf("set both %s and %s, or neither", EnvSMTPTLSCert, EnvSMTPTLSKey)
	}
	if c.Auth && cert == "" {
		return nil, fmt.Errorf("%s is %s (the default), so %s and %s are required: mail servers log in over STARTTLS only. "+
			"For a mail server on a network you control, with %s as the only gate, set %s=%s",
			EnvSMTPAuth, SMTPAuthRequired, EnvSMTPTLSCert, EnvSMTPTLSKey, EnvSMTPAllowedNetworks, EnvSMTPAuth, SMTPAuthOff)
	}
	switch {
	case perAddr != "" && !c.Auth:
		return nil, fmt.Errorf("%s applies only with %s=%s", EnvSMTPMaxConnsPerAddr, EnvSMTPAuth, SMTPAuthRequired)
	case perAddr != "":
		n, err := strconv.Atoi(perAddr)
		if err != nil || n < 1 || n > MaxSMTPMaxConnsPerAddr {
			return nil, fmt.Errorf("%s: want 1 to %d, got %q", EnvSMTPMaxConnsPerAddr, MaxSMTPMaxConnsPerAddr, perAddr)
		}
		c.MaxConnsPerAddr = n
	case c.Auth:
		c.MaxConnsPerAddr = DefaultSMTPMaxConnsPerAddr
	}
	switch {
	case microsoft == "":
	case !c.Auth:
		return nil, fmt.Errorf("%s applies only with %s=%s: Exchange Online journal reports come without a login, "+
			"and with %s every client in %s may deliver anyway", EnvSMTPMicrosoftNetworks, EnvSMTPAuth, SMTPAuthRequired,
			SMTPAuthOff, EnvSMTPAllowedNetworks)
	case microsoft == SMTPMicrosoftBuiltin:
		c.Microsoft = true
	default:
		nets, err := ParseNetworks(EnvSMTPMicrosoftNetworks, microsoft)
		if err != nil {
			return nil, fmt.Errorf("%w, or %s for Microsoft's Worldwide ranges", err, SMTPMicrosoftBuiltin)
		}
		if len(nets) == 0 {
			return nil, fmt.Errorf("%s: want %s or a list of ranges, got %q", EnvSMTPMicrosoftNetworks, SMTPMicrosoftBuiltin, microsoft)
		}
		c.Microsoft, c.MicrosoftNetworks = true, nets
	}
	if c.Hostname == "" {
		h, err := os.Hostname()
		if err != nil || h == "" {
			h = "localhost"
		}
		c.Hostname = h
	}
	return c, nil
}

// parseSwitch reads a setting that is on or off; empty is off. Any other
// value is an error: a typo must not silently turn a protection off.
func parseSwitch(env, v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "on", "1", "yes":
		return true, nil
	case "", "false", "off", "0", "no":
		return false, nil
	}
	return false, fmt.Errorf("%s: want true or false, got %q", env, v)
}

// ParseNetworks parses a comma-separated list of CIDR networks and single
// addresses of the variable env. IPv4-mapped IPv6 forms become IPv4.
func ParseNetworks(env, v string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, n := range strings.Split(v, ",") {
		if n = strings.TrimSpace(n); n == "" {
			continue
		}
		p, err := netip.ParsePrefix(n)
		if err != nil {
			a, aerr := netip.ParseAddr(n)
			if aerr != nil {
				return nil, fmt.Errorf("%s: want CIDR networks or addresses like 172.16.0.0/12 or 192.0.2.10, got %q", env, n)
			}
			p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
		}
		if p.Bits() < unmapBits(p) {
			// More than the IPv4 addresses: there is no IPv4 network for it.
			return nil, fmt.Errorf("%s: an IPv4-mapped network needs a prefix of /96 or longer, got %q", env, n)
		}
		out = append(out, netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-unmapBits(p)).Masked())
	}
	return out, nil
}

// unmapBits is how many prefix bits an IPv4-mapped IPv6 prefix loses when
// it is turned into an IPv4 prefix.
func unmapBits(p netip.Prefix) int {
	if p.Addr().Is4In6() {
		return 96
	}
	return 0
}

// parseSize reads a byte count with an optional K, M or G suffix (powers
// of 1024; a trailing "B" or "iB" is allowed).
func parseSize(v string) (int64, error) {
	s := strings.ToUpper(v)
	s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "I")
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "K"):
		mult, s = 1<<10, strings.TrimSuffix(s, "K")
	case strings.HasSuffix(s, "M"):
		mult, s = 1<<20, strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "G"):
		mult, s = 1<<30, strings.TrimSuffix(s, "G")
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n < 0 || n > MaxSMTPMaxSize/mult+1 {
		return 0, fmt.Errorf("invalid size %q", v)
	}
	return n * mult, nil
}

// Target names the webhook's scheme and host, for logs. The path, query and
// user info are left out: they may hold tokens.
func (w *Webhook) Target() string {
	return w.URL.Scheme + "://" + w.URL.Host
}

// PlainHTTP reports whether the webhook sends alerts unencrypted to a host
// other than this machine.
func (w *Webhook) PlainHTTP() bool {
	if w.URL.Scheme != "http" {
		return false
	}
	host := w.URL.Hostname()
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

// Sealer returns a Sealer for the configured secret key.
func (c *Config) Sealer() (*crypto.Sealer, error) {
	if c.SecretKey == nil {
		return nil, errors.New(EnvSecretKey + " is not set (generate one with `archivum keygen`)")
	}
	return crypto.NewSealer(c.SecretKey)
}
