// Package web serves the JSON API and the UI over HTTP.
package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/timerange"
)

// DefaultAllowedHosts are the host names accepted without configuration.
var DefaultAllowedHosts = []string{"localhost", "127.0.0.1", "::1"}

// Server holds the dependencies of the HTTP handlers.
type Server struct {
	store        *store.Store
	blobs        *blobstore.Store
	log          *slog.Logger
	allowedHosts []string
	syncer       *archive.Syncer
	runner       *archive.Runner
	fills        *archive.FillRunner
	hasher       *auth.Hasher
	sealer       *crypto.Sealer
	secretKey    []byte
	require2FA   bool
	now          func() time.Time
	limiter      *auth.Limiter
	// webauthn is nil without a public URL: no passkeys.
	webauthn      *webauthn.WebAuthn
	publicOrigin  string
	passkeyBegins *auth.Rate
	// passkeyOpen caps the passkey logins started per client and in total.
	passkeyOpen *auth.Quota
	// apiKeyRate limits requests per key, badKeyRate invalid keys per
	// client address. Not the login limiter: behind a reverse proxy all
	// clients may share an address, and a broken script must not block
	// everyone's password logins.
	apiKeyRate *auth.Rate
	badKeyRate *auth.Rate
	// deviceRefreshRate limits the refreshes per device.
	deviceRefreshRate *auth.Rate
	// annotationRate limits a user's write requests of tags and notes,
	// annotationDay the messages they change in a day, over all their keys
	// and devices.
	annotationRate *auth.Rate
	annotationDay  *auth.Rate
	// annotationTurns has the users whose write is being decoded, done
	// and answered.
	annotationTurns sync.Map
	// checks limits the IMAP login checks (loginCheck).
	checks *loginChecks
	// alertAfter failed syncs in a row make an account failing.
	alertAfter int
	// deviceOfflineDays is the lease of offline copies, in days.
	deviceOfflineDays int
	// offlineQueue gives out the turns of the bulk fetches (offlineTurn).
	offlineQueue *offlineQueue
	healthCache  syncHealthCache
	// jobsHealthCache holds the answer of /healthz/jobs.
	jobsHealthCache jobsHealthCache
	// metricsCache holds the answer of /api/metrics.
	metricsCache metricsCache
	// version is the binary's version, for /api/metrics.
	version string
	// storageQuota is the instance quota in bytes, 0 without one.
	storageQuota int64
	// diskUsage measures the data directory's file system; nil leaves the
	// disk out of /api/metrics.
	diskUsage func() (free, total uint64, err error)
	// smtpStorageDeferrals counts the SMTP recipients deferred for
	// storage since the start; nil counts none.
	smtpStorageDeferrals func() uint64
	// alertMail mails confirmation codes; nil when alert mail is off.
	alertMail AlertMailer
	// trustedProxies may name the client in X-Forwarded-For.
	trustedProxies []netip.Prefix
	// retention executes confirmed deletion runs; nil leaves them to the
	// next start of serve or to the command line.
	retention interface{ Wake() }
	// purgeGrace is how long the retention job keeps the files of deleted
	// messages; nil without the job.
	purgeGrace *time.Duration
	// beforeVerify, for tests, runs before every password check
	// (verifyPassword, verifyDummy).
	beforeVerify func()
	// beforeKeyLookup, for tests, runs before an API key is looked up.
	beforeKeyLookup func()
	// beforeDeviceCreate, for tests, runs inside a code exchange's
	// transaction after every check passed, while the user row is locked.
	beforeDeviceCreate func()
	// beforeDeviceAuthorizationStore, for tests, runs in a device
	// sign-in's confirm after the step-up passed, before the code is
	// stored.
	beforeDeviceAuthorizationStore func()
	// afterDeviceLock, for tests, runs in a refresh once the device row is
	// locked.
	afterDeviceLock func()
	// beforeConfirmPurge, for tests, runs after a purge's account was
	// loaded and before it is confirmed.
	beforeConfirmPurge func()
	// afterAccountsListed, for tests, runs after GET /api/accounts read
	// the user's accounts.
	afterAccountsListed func()
	// shareOnlyFails, for tests, makes the share-only lookup of shared
	// reads fail with its error when it returns one.
	shareOnlyFails func() error
	// smtpListen is ARCHIVUM_SMTP_LISTEN; empty when the SMTP server
	// is off.
	smtpListen string
	// smtpAuth is ARCHIVUM_SMTP_AUTH=required.
	smtpAuth bool
	// smtpHostname is ARCHIVUM_SMTP_HOSTNAME, the domain of journal
	// addresses; smtpMicrosoft is ARCHIVUM_SMTP_MICROSOFT_NETWORKS
	// set (pklnx/archivum#21).
	smtpHostname  string
	smtpMicrosoft bool
	// forwardedProtoWarned is set once warnUntrustedForwardedProto has
	// logged.
	forwardedProtoWarned atomic.Bool
	// plainHTTPWarned has a flag per allowed host that is not a loopback
	// name, set once warnPlainHTTP has logged for it. Built in New and
	// only read afterwards.
	plainHTTPWarned map[string]*atomic.Bool
	// contentKeyWrap creates the first content key (#22) when an account
	// is switched on or a group's encryption default is set on; nil
	// without an opened keyring.
	contentKeyWrap store.ContentKeyWrap
	// running ends when the server stops (Start); without Start, never.
	running context.Context //nolint:containedctx // the life of the server, not of a call
}

// Options configure a Server.
type Options struct {
	// AllowedHosts are host names (without port) accepted in the Host
	// header; empty means DefaultAllowedHosts.
	AllowedHosts []string
	// Syncer and Runner enable account management and sync. Without them
	// (no secret key configured) the archive can only be browsed.
	Syncer *archive.Syncer
	Runner *archive.Runner
	// Fills runs the fills of smtp accounts; set together with Syncer.
	Fills *archive.FillRunner
	// Hasher verifies passwords; nil means auth.DefaultParams.
	Hasher *auth.Hasher
	// Sealer protects TOTP secrets; nil keeps the existing browse-only mode.
	Sealer *crypto.Sealer
	// SecretKey is used only to key recovery-code hashes.
	SecretKey []byte
	// ContentKeyWrap creates the first content key (#22), wrapped with the
	// keyring of encryption at rest (archive.ContentKeyWrapFor); nil
	// without one, which refuses switching on before a key exists.
	ContentKeyWrap store.ContentKeyWrap
	// Require2FA requires TOTP for non-admin users as well. Admins always require it.
	Require2FA bool
	// Now is injectable for authentication tests.
	Now func() time.Time
	// PublicURL is the address users open (ARCHIVUM_PUBLIC_URL). It
	// turns passkeys on; its host is accepted in addition to AllowedHosts.
	PublicURL string
	// AlertAfterFailures is how many failed syncs in a row make an account
	// failing (ARCHIVUM_ALERT_AFTER_FAILURES); zero means the default.
	AlertAfterFailures int
	// DeviceOfflineDays is after how many days without a successful check a
	// device locks its offline copy (ARCHIVUM_DEVICE_OFFLINE_DAYS); zero
	// means the default.
	DeviceOfflineDays int
	// TrustedProxies are reverse proxies whose X-Forwarded-For names the
	// client (ARCHIVUM_TRUSTED_PROXIES), for the audit log and the
	// login limits.
	TrustedProxies []netip.Prefix
	// Retention executes deletion runs and account purges confirmed in the
	// web UI.
	Retention *archive.Retention
	// SMTPListen is where the SMTP server receives mail for smtp accounts
	// (ARCHIVUM_SMTP_LISTEN); empty when it is off.
	SMTPListen string
	// SMTPAuth is ARCHIVUM_SMTP_AUTH=required: mail servers log in with
	// an SMTP secret over STARTTLS.
	SMTPAuth bool
	// SMTPHostname is the SMTP server's host name
	// (ARCHIVUM_SMTP_HOSTNAME), the domain of the journal addresses
	// Exchange Online delivers to (pklnx/archivum#21); empty while the
	// variable is not set (pklnx/archivum#85).
	SMTPHostname string
	// SMTPMicrosoft is ARCHIVUM_SMTP_MICROSOFT_NETWORKS set: Exchange
	// Online may hand over journal reports without a login.
	SMTPMicrosoft bool
	// Version is the binary's version, shown in /api/metrics.
	Version string
	// StorageQuotaBytes is the instance quota (#397, part 2), 0 without
	// one, shown in /api/metrics.
	StorageQuotaBytes int64
	// DiskUsage measures the data directory's file system for
	// /api/metrics; nil leaves the disk out.
	DiskUsage func() (free, total uint64, err error)
	// SMTPStorageDeferrals counts the SMTP recipients deferred for
	// storage since the start (#397, part 2), for /api/metrics.
	SMTPStorageDeferrals func() uint64
	// AlertMail mails the confirmation codes of admins' notification
	// addresses (#397, part 5); nil when ARCHIVUM_MAIL_URL is not set,
	// which hides Profile → Notifications.
	AlertMail AlertMailer
}

// New creates a Server.
func New(st *store.Store, blobs *blobstore.Store, log *slog.Logger, opts Options) *Server {
	allowed := opts.AllowedHosts
	if len(allowed) == 0 {
		allowed = DefaultAllowedHosts
	}
	hosts := make([]string, 0, len(allowed))
	for _, h := range allowed {
		if h = strings.Trim(strings.ToLower(strings.TrimSpace(h)), "[]"); h != "" {
			hosts = append(hosts, h)
		}
	}
	hasher := opts.Hasher
	if hasher == nil {
		hasher = auth.NewHasher(auth.DefaultParams)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	alertAfter := opts.AlertAfterFailures
	if alertAfter <= 0 {
		alertAfter = config.DefaultAlertAfterFailures
	}
	offlineDays := opts.DeviceOfflineDays
	if offlineDays <= 0 {
		offlineDays = config.DefaultDeviceOfflineDays
	}
	wa, origin, err := newWebAuthn(opts.PublicURL)
	if err != nil {
		// config.Load checked the URL already; this is a programming error.
		log.Error("passkeys are off", "err", err)
	}
	if wa != nil && !slices.Contains(hosts, wa.Config.RPID) {
		hosts = append(hosts, wa.Config.RPID)
	}
	srv := &Server{
		store: st, blobs: blobs, log: log, allowedHosts: hosts, syncer: opts.Syncer, runner: opts.Runner, fills: opts.Fills,
		hasher: hasher, sealer: opts.Sealer, secretKey: opts.SecretKey, require2FA: opts.Require2FA, now: now, limiter: auth.NewLimiter(),
		webauthn: wa, publicOrigin: origin, passkeyBegins: auth.NewRate(passkeyBeginLimit, passkeyBeginWindow).WithClock(now),
		passkeyOpen: auth.NewQuota(passkeyCeremonyTTL, passkeyOpenTotal, now),
		apiKeyRate:  auth.NewRate(apiKeyLimit, apiKeyWindow), badKeyRate: auth.NewRate(badAPIKeyLimit, apiKeyWindow),
		deviceRefreshRate: auth.NewRate(deviceRefreshLimit, deviceRefreshWindow).WithClock(now),
		annotationRate:    auth.NewRate(annotationLimit, annotationWindow).WithClock(now),
		annotationDay:     auth.NewRate(annotationDayLimit, annotationDayWindow).WithClock(now),
		checks:            newLoginChecks(),
		offlineQueue:      newOfflineQueue(),
		alertAfter:        alertAfter, deviceOfflineDays: offlineDays, trustedProxies: opts.TrustedProxies, smtpListen: opts.SMTPListen, smtpAuth: opts.SMTPAuth,
		smtpHostname: opts.SMTPHostname, smtpMicrosoft: opts.SMTPMicrosoft,
		plainHTTPWarned: plainHTTPWarnings(hosts),
		contentKeyWrap:  opts.ContentKeyWrap,
		running:         context.Background(),
		version:         opts.Version, storageQuota: opts.StorageQuotaBytes, diskUsage: opts.DiskUsage,
		smtpStorageDeferrals: opts.SMTPStorageDeferrals,
		alertMail:            opts.AlertMail,
	}
	if opts.Retention != nil {
		srv.retention = opts.Retention
		grace := opts.Retention.Grace
		srv.purgeGrace = &grace
	}
	return srv
}

// currentTime returns the server clock, or the wall clock if none is set.
func (s *Server) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Handler returns the HTTP handler with all routes and protections.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	rules := make(map[string]route)
	for _, rt := range s.routes() {
		mux.Handle(rt.pattern, rt.handler)
		rules[rt.pattern] = route{pattern: rt.pattern, access: rt.access, auditor: rt.auditor}
	}
	return s.protect(s.authenticate(mux, rules))
}

// newHTTPServer is the HTTP server for handler. A request has 10 seconds
// for its headers (at most 64 KiB) and 30 for its body.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // large .eml and attachment downloads
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

// ListenAndServe serves until ctx is cancelled, then shuts down gracefully.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	if addr == "" {
		addr = ":http"
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

// Serve serves on ln until ctx is cancelled, then shuts down gracefully.
// It closes ln. serve itself uses Starting, Swap and the package's Serve
// instead, so that it answers while it starts (#396).
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	h, err := s.Start(ctx)
	if err != nil {
		_ = ln.Close()
		return err
	}
	return Serve(ctx, ln, h)
}

// apiTimes writes every time.Time of an answer in UTC, within the years 1 to
// 9999.
var apiTimes = jsonv2.WithMarshalers(jsonv2.MarshalFunc(func(t time.Time) ([]byte, error) {
	return timerange.In(t, time.UTC).MarshalJSON()
}))

// encodeJSON is json.Marshal with apiTimes: it applies to every time.Time in
// v, whatever holds it (a field, a pointer, a slice, a map, an any). It does
// not reach a time that is already text or encoded JSON, nor one inside a
// type with its own MarshalJSON, which a struct that embeds time.Time has.
func encodeJSON(v any) (json.RawMessage, error) {
	return jsonv2.Marshal(v, json.DefaultOptionsV1(), apiTimes)
}

// writeJSON sends v with status. It encodes before it sends the status, so
// a value that cannot be encoded gives a 500 and an error in the log, never
// a success without a body. For a request that changes something, that 500
// comes after the change was committed.
func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := encodeJSON(v)
	if err != nil {
		s.log.Error("encode response", "err", err)
		status, body = http.StatusInternalServerError, json.RawMessage(`{"error":"internal error"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.WriteHeader(status)
	// JSON sent as application/json, with <, > and & escaped as by json.Marshal.
	if _, err := w.Write(append(body, '\n')); err != nil { //nolint:gosec // see comment above
		s.log.Debug("write response", "err", err)
	}
}

// apiError is the body of every error answer. Code is a stable,
// machine-readable reason where a client may need one (errOnHold,
// errConflict, errReleased, errFilterHoldCLI and the codes of customer
// groups below); HoldIDs names the legal holds of an on_hold
// answer when they are known.
type apiError struct {
	Error   string  `json:"error"`
	Code    string  `json:"code,omitempty"`
	HoldIDs []int64 `json:"holdIds,omitempty"`
}

// The codes of apiError.
const (
	errOnHold   = "on_hold"
	errConflict = "conflict"
	errReleased = "released"
	// errCredentialsChanged: the user's password, 2FA or passkeys changed
	// after this request checked them, so it stored nothing.
	errCredentialsChanged = "credentials_changed"
	// errFilterHoldCLI: a legal hold with a search filter over mail that is
	// not the caller's is added by the operator on the command line (#538).
	errFilterHoldCLI = "filter_hold_cli"
	// errGroupSettingFixed: a group's deduplication setting is fixed once
	// an account entered the group (#35).
	errGroupSettingFixed = "group_setting_fixed"
	// errGroupChoiceCLI: a group that waits for its deduplication choice
	// gets it on the command line (#35).
	errGroupChoiceCLI = "group_choice_cli"
	// errSeparateStorage: an account on its group's message store cannot
	// leave the group before its storage is separated (#35).
	errSeparateStorage = "separate_storage"
	// errStorageSplit: an account whose store still shares a row with
	// another store cannot leave its group before the storage split (#35).
	errStorageSplit = "storage_split_pending"
	// errOfflineNotConfirmed: the device's sign-in was confirmed without
	// the offline copy, as every one from before it (#245).
	errOfflineNotConfirmed = "offline_not_confirmed"
	// errResyncRequired: a cursor or an after value of the offline copy
	// cannot be continued (#245).
	errResyncRequired = "resync_required"
)

func (s *Server) fail(w http.ResponseWriter, r *http.Request, status int, msg string, err error) {
	if status >= 500 {
		s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	}
	s.writeJSON(w, status, apiError{Error: msg})
}

// failStore answers a store error. Its text is never sent: it can name
// internals. A conflict gets a fixed text and a code, a legal hold also
// the IDs of the holds when the store names them.
func (s *Server) failStore(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrAuditUnavailable) {
		s.failAudit(w, r, err)
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		s.fail(w, r, http.StatusNotFound, "not found", err)
		return
	}
	if errors.Is(err, store.ErrOnHold) {
		var held *store.HoldError
		var ids []int64
		if errors.As(err, &held) {
			ids = held.IDs
		}
		s.writeJSON(w, http.StatusConflict, apiError{Error: "named by a legal hold", Code: errOnHold, HoldIDs: ids})
		return
	}
	if errors.Is(err, store.ErrConflict) {
		s.writeJSON(w, http.StatusConflict, apiError{Error: "already exists", Code: errConflict})
		return
	}
	if errors.Is(err, store.ErrCredentialsChanged) {
		s.writeJSON(w, http.StatusConflict, apiError{
			Error: "your password, 2FA or passkeys were changed meanwhile; try again", Code: errCredentialsChanged,
		})
		return
	}
	// A move out of the customer group that the message stores refuse
	// (#35): the texts name the step that comes first.
	if errors.Is(err, store.ErrSeparateStorage) {
		s.writeJSON(w, http.StatusConflict, apiError{Error: store.ErrSeparateStorage.Error(), Code: errSeparateStorage})
		return
	}
	if errors.Is(err, store.ErrStorageShared) {
		s.writeJSON(w, http.StatusConflict, apiError{Error: store.ErrStorageShared.Error(), Code: errStorageSplit})
		return
	}
	s.fail(w, r, http.StatusInternalServerError, "internal error", err)
}

// handleUnknownAPI answers paths under /api/ without a route, and methods
// no route of a known path takes, in JSON, not with the mux's text. It is
// session-only, so without a login it answers 401 and does not reveal
// which paths exist.
func (s *Server) handleUnknownAPI(w http.ResponseWriter, r *http.Request) {
	s.fail(w, r, http.StatusNotFound, "not found", nil)
}

var shaPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// pathSHA validates the {sha} path parameter. Only valid hashes reach the
// blob store, so user input never forms a file path.
func (s *Server) pathSHA(w http.ResponseWriter, r *http.Request) (string, bool) {
	sha := r.PathValue("sha")
	if !shaPattern.MatchString(sha) {
		s.fail(w, r, http.StatusBadRequest, "invalid message id", nil)
		return "", false
	}
	return sha, true
}

// Cursors encode the last row of a page as "<position>|<sha256>", with the
// exact time of the row (timerange.FormatPosition).
func encodeCursor(at time.Time, sha string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(timerange.FormatPosition(at) + "|" + sha))
}

func decodeCursor(c string) (time.Time, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", err
	}
	ts, sha, ok := strings.Cut(string(b), "|")
	if !ok || !shaPattern.MatchString(sha) {
		return time.Time{}, "", errors.New("malformed cursor")
	}
	at, err := timerange.ParsePosition(ts)
	return at, sha, err
}

// parseDate accepts YYYY-MM-DD (UTC midnight) or RFC 3339. The web UI sends
// the first instant of the user's local day with its offset, such as
// 2026-10-07T00:00:00+02:00 (the + encoded as %2B in the query).
func parseDate(v string) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	for _, layout := range []string{time.DateOnly, time.RFC3339} {
		if t, err := time.Parse(layout, v); err == nil {
			return &t, nil
		}
	}
	return nil, fmt.Errorf("invalid date %q (use YYYY-MM-DD)", v)
}

func parseLimit(v string, def, maxLimit int) (int, error) {
	if v == "" {
		return def, nil
	}
	// Bit size 32: the limit ends up as an int32 query parameter.
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < 1 || n > int64(maxLimit) {
		return 0, fmt.Errorf("limit must be between 1 and %d", maxLimit)
	}
	return int(n), nil
}
