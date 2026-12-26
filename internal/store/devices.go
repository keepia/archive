package store

import (
	"context"
	"crypto/subtle"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store/db"
)

// Devices are native clients (archivum for Mac, later Windows) signed in
// through the browser with the authorization code grant, PKCE and a
// loopback redirect (pklnx/archivum#184). The store keeps the SHA-256 of
// every token and code; the tokens themselves are made by the caller.
//
// Lock order: every path that changes a user's devices or sign-ins locks
// the user row first (lockUser), then authorization or device rows. A
// change by another user (an admin; revoked_by references their row) locks
// the owner's row and the actor's (FOR KEY SHARE) with lockOwnerAndActor,
// in the users lock order (users.go), so that it neither deadlocks with
// another admin acting on the actor's devices nor with keepAnAdmin
// (pklnx/archivum#199). The confirm, the code exchange and every hook that
// signs devices out therefore serialize on the user row. A refresh locks
// only its device row and reads the user row without a lock; a hook that
// revokes waits for that row.

// Device limits.
const (
	// MaxDevices is the number of active devices a user can have.
	MaxDevices = 20
	// MaxOpenDeviceSignIns and MaxOpenDeviceSignInsTotal bound the
	// confirmed sign-ins waiting for their code exchange, per user and in
	// total.
	MaxOpenDeviceSignIns      = 5
	MaxOpenDeviceSignInsTotal = 1000
)

// Device lifetimes, as the queries in queries/devices.sql write them.
const (
	DeviceAccessTTL  = 15 * time.Minute
	DeviceRefreshTTL = 60 * 24 * time.Hour
	DeviceCodeTTL    = 60 * time.Second
)

// Device clients: the allowlist of native apps.
const (
	DeviceClientMac     = "archivum-mac"
	DeviceClientWindows = "archivum-windows"
)

// DeviceScopes are the scopes a device can hold, in the order they are
// stored. metrics is never one.
var DeviceScopes = []string{ScopeRead, ScopeSync, ScopeAnnotate}

// actionDeviceCopyDelete is the entry of a requested deletion of a locked
// offline copy.
const actionDeviceCopyDelete = "device.copy_delete"

// DetailDeviceSignInsCancelled is the detail of a hook's entry that
// counts the sign-ins it cancelled ("sign-ins", not "signings").
const DetailDeviceSignInsCancelled = "device_signins_cancelled" //nolint:misspell // sign-ins

// Revoke reasons of a device.
const (
	DeviceRevokedByUser       = "user"
	DeviceRevokedByAdmin      = "admin"
	DeviceRevokedByDevice     = "device"
	DeviceRevokedPasswordSet  = "password_reset"
	DeviceRevokedPasswordOwn  = "password_change"
	DeviceRevokedPasskey      = "passkey_removed"
	DeviceRevoked2FAReset     = "2fa_reset"
	DeviceRevoked2FADisable   = "2fa_disable"
	DeviceRevokedRefreshReuse = "refresh_reuse"
	DeviceRevokedCodeReuse    = "code_reuse"
)

// The codes of a refused refresh (pklnx/archivum#283): why the sign-in
// ended, for the app to decide about its offline copy. An open list.
const (
	DeviceCodeRevoked            = "device_revoked"
	DeviceCodeCredentialsReset   = "credentials_reset"
	DeviceCodeUserRemoved        = "user_removed"
	DeviceCodeCredentialsChanged = "credentials_changed"
	DeviceCodeTokenReused        = "token_reused"
	DeviceCodeUserLocked         = "user_locked"
	DeviceCodeTokenExpired       = "expired"
	DeviceCodeTokenUnknown       = "unknown"
)

// deviceRevocation says what a stored revoke reason means: the code for the
// app, and whether the app deletes its offline copy (else it locks it until
// the next sign-in). byOwner: revoked_by is the device's owner; an own
// change only locks, the same change by an admin or the CLI (or by an admin
// who was removed later, which leaves revoked_by empty) deletes. A reason
// that is not listed has no code and only locks.
//
// A deleting reason replaces a locking one, never the other way round. The
// conditions in queries/devices.sql repeat the locking reasons.
func deviceRevocation(reason string, byOwner bool) (code string, deletes bool) {
	switch reason {
	case DeviceRevokedByUser, DeviceRevokedByAdmin, DeviceRevokedByDevice:
		return DeviceCodeRevoked, true
	case DeviceRevokedPasswordSet, DeviceRevoked2FAReset:
		return DeviceCodeCredentialsReset, true
	case DeviceRevokedPasskey:
		if byOwner {
			return DeviceCodeCredentialsChanged, false
		}
		return DeviceCodeCredentialsReset, true
	case DeviceRevokedPasswordOwn, DeviceRevoked2FADisable:
		return DeviceCodeCredentialsChanged, false
	case DeviceRevokedRefreshReuse, DeviceRevokedCodeReuse:
		return DeviceCodeTokenReused, false
	}
	return "", false
}

// Device errors.
var (
	// ErrAuditorDevice: auditors cannot sign in devices.
	ErrAuditorDevice = errors.New("auditors cannot sign in devices")
	// ErrSessionGone: the session that confirmed a sign-in ended before
	// the code was stored.
	ErrSessionGone = errors.New("the session has ended")
	// ErrDeviceLimit: the user has MaxDevices active devices.
	ErrDeviceLimit = errors.New("this user has the maximum number of devices")
	// ErrDeviceSignInsOpen: too many confirmed sign-ins wait for their
	// code exchange, for the user or in total.
	ErrDeviceSignInsOpen = errors.New("too many device sign-ins are open")
)

// Device is a signed-in device, without its tokens.
type Device struct {
	ID         int64
	UserID     int64
	UserName   string
	Client     string
	Name       string
	Scopes     []string
	LastUsedAt *time.Time
	// OfflineCopy: the user confirmed the sign-in with the text that names
	// the offline copy (#245). Only DeviceLogin sets it.
	OfflineCopy bool
}

// HasScope reports whether the device has scope.
func (d *Device) HasScope(scope string) bool { return slices.Contains(d.Scopes, scope) }

// NewDeviceAuthorization is a sign-in confirmed with the step-up, waiting
// for the client's code exchange.
type NewDeviceAuthorization struct {
	CodeHash      []byte
	Client        string
	Name          string
	Scopes        []string // in the order of DeviceScopes
	RedirectURI   string
	CodeChallenge string
	// OfflineCopy lets the device keep an offline copy; it needs the scope
	// read.
	OfflineCopy bool
	// SessionHash is the hash of the confirming session's token and
	// IdleCutoff the idle cutoff GetSession applies: the session must
	// still be valid when the code is stored.
	SessionHash []byte
	IdleCutoff  time.Time
}

// CreateDeviceAuthorization stores a confirmed sign-in of userID, with the
// audit entry of ctx. In one transaction under the user's row lock: an
// auditor fails with ErrAuditorDevice; a confirming session that no longer
// exists (a hook ended it after the step-up was checked) with
// ErrSessionGone; credentials changed since version, the one the step-up was
// checked against, also by the confirming session itself, with
// ErrCredentialsChanged; MaxDevices active devices with ErrDeviceLimit; too many
// open sign-ins with ErrDeviceSignInsOpen.
func (s *Store) CreateDeviceAuthorization(ctx context.Context, userID, version int64, a NewDeviceAuthorization) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		u, err := lockUser(ctx, q, userID)
		if errors.Is(err, ErrNotFound) {
			return ErrSessionGone
		}
		if err != nil {
			return err
		}
		if u.IsAuditor {
			return ErrAuditorDevice
		}
		ok, err := q.SessionOfUserExists(ctx, db.SessionOfUserExistsParams{ID: a.SessionHash, UserID: userID, IdleCutoff: a.IdleCutoff})
		if err != nil {
			return err
		}
		if !ok || u.LockedAt != nil {
			return ErrSessionGone
		}
		if u.TwoFactorVersion != version {
			return ErrCredentialsChanged
		}
		n, err := q.CountActiveDevices(ctx, userID)
		if err != nil {
			return err
		}
		if n >= MaxDevices {
			return ErrDeviceLimit
		}
		open, err := q.CountOpenDeviceAuthorizations(ctx, userID)
		if err != nil {
			return err
		}
		if open.OfUser >= MaxOpenDeviceSignIns || open.Total >= MaxOpenDeviceSignInsTotal {
			return ErrDeviceSignInsOpen
		}
		return q.InsertDeviceAuthorization(ctx, db.InsertDeviceAuthorizationParams{
			CodeHash: a.CodeHash, UserID: userID, Client: a.Client, Name: a.Name, Scopes: a.Scopes,
			RedirectUri: a.RedirectURI, CodeChallenge: a.CodeChallenge,
			OfflineCopy: a.OfflineCopy && slices.Contains(a.Scopes, ScopeRead),
		})
	})
}

// Outcomes of a code exchange or a refresh that did not issue tokens. The
// transaction commits with each of them: a code stays used up, a reuse
// stays revoked.
const (
	// DeviceUnknown: no such code or refresh token (counts as an invalid
	// credential).
	DeviceUnknown = "invalid"
	// DeviceInvalid: the code was used up or expired, or client, redirect
	// or PKCE verifier differ.
	DeviceInvalid = "invalid_grant"
	// DeviceCodeExpired and DeviceTokenExpired: the code or refresh token
	// expired.
	DeviceCodeExpired = "expired"
	// DeviceCancelled: a hook deleted the confirmed sign-in, or the user
	// was removed, after the exchange looked the code up.
	DeviceCancelled = "cancelled"
	// DeviceReused: a code exchanged already or a rotated refresh token was
	// presented again; the device is revoked.
	DeviceReused = "reused"
	// DeviceRevoked: the device is revoked or expired.
	DeviceRevoked = "revoked"
	// DeviceUserRemoved: a refresh token of a user who was removed.
	DeviceUserRemoved = "user_removed"
	// DeviceLocked: the user is locked; nothing is revoked.
	DeviceLocked = "locked"
	// DeviceAuditor: the user is an auditor.
	DeviceAuditor = "auditor"
	// DevicePasswordChange and DeviceTwoFactorSetup: the user must choose
	// a password or set up 2FA first; nothing is revoked or rotated.
	DevicePasswordChange = "password_change_required"
	DeviceTwoFactorSetup = "two_factor_setup_required"
	// DeviceLimitReached: MaxDevices active devices (code exchange).
	DeviceLimitReached = "device_limit"
	// DeviceRateLimited: too many refreshes of the device.
	DeviceRateLimited = "rate_limited"
)

// DeviceCodeExchange is the client's token request with a code.
type DeviceCodeExchange struct {
	CodeHash    []byte
	Client      string
	RedirectURI string
	// Challenge is BASE64URL(SHA-256(code_verifier)), compared in constant
	// time with the stored challenge.
	Challenge string
	// AccessHash and RefreshHash are the hashes of the new tokens.
	AccessHash, RefreshHash []byte
	// TwoFactorRequired says whether a user must have 2FA on.
	TwoFactorRequired func(admin, auditor bool) bool
	// BeforeCreate, for tests, runs inside the transaction after every
	// check passed, while the user row is locked.
	BeforeCreate func()
}

// DeviceGrant is the result of a code exchange or a refresh.
type DeviceGrant struct {
	// Outcome is empty when tokens were issued, else one of the Device*
	// outcomes.
	Outcome string
	// Code says why a refused refresh ended the sign-in (DeviceCode*);
	// empty where no code fits, and for a code exchange.
	Code string
	// UserID and UserName name the owner where known (not for
	// DeviceUnknown); Device the device where one exists.
	UserID   int64
	UserName string
	Device   *Device
	// RetryAfter is set with DeviceRateLimited.
	RetryAfter time.Duration
}

func (g *DeviceGrant) refuse(outcome string) *DeviceGrant {
	g.Outcome = outcome
	return g
}

// refreshCode is the code of a refused refresh whose device is not revoked.
func refreshCode(outcome string) string {
	switch outcome {
	case DeviceUnknown:
		return DeviceCodeTokenUnknown
	case DeviceUserRemoved:
		return DeviceCodeUserRemoved
	case DeviceReused:
		return DeviceCodeTokenReused
	case DeviceCodeExpired:
		return DeviceCodeTokenExpired
	case DeviceLocked:
		return DeviceCodeUserLocked
	}
	return ""
}

// unknownRefresh refuses a refresh token that is not stored: of a removed
// user, or unknown.
func unknownRefresh(ctx context.Context, q *db.Queries, hash []byte, g *DeviceGrant) error {
	removed, err := q.RemovedUserToken(ctx, hash)
	if err != nil {
		return err
	}
	if removed {
		g.refuse(DeviceUserRemoved)
	} else {
		g.refuse(DeviceUnknown)
	}
	return nil
}

// ExchangeDeviceCode turns a confirmed sign-in into a device (RFC 6749
// 4.1.3 with PKCE, RFC 7636). The code is looked up without a lock to learn
// its user, then everything runs in one transaction that locks that user's
// row first: the exchange serializes with the confirm, with a second
// exchange of the same code and with every hook that signs devices out.
//
// ctx carries a pending entry for the outcome that writes one: it is
// completed and written as device.sign_in for a new device or as
// device.code_reused for a reused code (actor device, the device in its
// columns); every other outcome leaves it unwritten. A refusal is an
// outcome, not an error, and the transaction commits with it, so the code
// stays used up.
func (s *Store) ExchangeDeviceCode(ctx context.Context, x DeviceCodeExchange) (*DeviceGrant, error) {
	g := &DeviceGrant{}
	userID, err := s.q.DeviceAuthorizationUser(ctx, x.CodeHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return g.refuse(DeviceUnknown), nil
	}
	if err != nil {
		return nil, err
	}
	err = s.inTx(ctx, func(q *db.Queries) error {
		*g = DeviceGrant{UserID: userID}
		u, err := lockUser(ctx, q, userID)
		if errors.Is(err, ErrNotFound) {
			// Removed after the lookup; the sign-in went with the user.
			skipAudit(ctx)
			g.refuse(DeviceCancelled)
			return nil
		}
		if err != nil {
			return err
		}
		g.UserName = u.Name
		a, err := q.ConsumeDeviceAuthorization(ctx, x.CodeHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return s.refusedCode(ctx, q, x.CodeHash, g)
		}
		if err != nil {
			return err
		}
		skip := func(outcome string) error {
			skipAudit(ctx)
			g.refuse(outcome)
			return nil
		}
		if a.Client != x.Client || a.RedirectUri != x.RedirectURI ||
			subtle.ConstantTimeCompare([]byte(a.CodeChallenge), []byte(x.Challenge)) != 1 {
			return skip(DeviceInvalid)
		}
		switch {
		case u.LockedAt != nil:
			return skip(DeviceLocked)
		case u.IsAuditor:
			return skip(DeviceAuditor)
		case u.MustChangePassword:
			return skip(DevicePasswordChange)
		case x.TwoFactorRequired != nil && x.TwoFactorRequired(u.IsAdmin, u.IsAuditor) && !u.TwoFactorEnabled:
			return skip(DeviceTwoFactorSetup)
		}
		n, err := q.CountActiveDevices(ctx, userID)
		if err != nil {
			return err
		}
		if n >= MaxDevices {
			return skip(DeviceLimitReached)
		}
		if x.BeforeCreate != nil {
			x.BeforeCreate()
		}
		d, err := q.InsertDevice(ctx, db.InsertDeviceParams{
			UserID: userID, Client: a.Client, Name: a.Name, Scopes: a.Scopes, AccessHash: x.AccessHash,
			OfflineCopy: a.OfflineCopy,
		})
		if err != nil {
			return err
		}
		if err := q.InsertDeviceRefreshToken(ctx, db.InsertDeviceRefreshTokenParams{Hash: x.RefreshHash, DeviceID: d.ID}); err != nil {
			return err
		}
		if err := q.SetDeviceAuthorizationDevice(ctx, db.SetDeviceAuthorizationDeviceParams{DeviceID: &d.ID, CodeHash: x.CodeHash}); err != nil {
			return err
		}
		g.Device = &Device{ID: d.ID, UserID: userID, UserName: u.Name, Client: a.Client, Name: a.Name, Scopes: a.Scopes}
		deviceEntry(ctx, "device.sign_in", g.Device)
		if e := auditFrom(ctx); e != nil {
			e.Detail("client", a.Client)
			e.Detail("scopes", a.Scopes)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return g, nil
}

// refusedCode decides a code that ConsumeDeviceAuthorization did not take,
// under the user's lock: gone (a hook or the cascade deleted it), exchanged
// before (reuse: the device it made is revoked) or expired or used up by
// a failed check. A reuse whose device is revoked already is refused as
// revoked and writes no device.code_reused again.
func (s *Store) refusedCode(ctx context.Context, q *db.Queries, codeHash []byte, g *DeviceGrant) error {
	st, err := q.DeviceAuthorizationState(ctx, codeHash)
	if errors.Is(err, pgx.ErrNoRows) {
		skipAudit(ctx)
		g.refuse(DeviceCancelled)
		return nil
	}
	if err != nil {
		return err
	}
	if st.DeviceID == nil {
		skipAudit(ctx)
		if st.UsedAt == nil {
			g.refuse(DeviceCodeExpired)
		} else {
			g.refuse(DeviceInvalid)
		}
		return nil
	}
	d, err := q.GetDeviceOwner(ctx, *st.DeviceID)
	if errors.Is(err, pgx.ErrNoRows) {
		skipAudit(ctx)
		g.refuse(DeviceInvalid)
		return nil
	}
	if err != nil {
		return err
	}
	g.Device = &Device{ID: d.ID, UserID: d.UserID, UserName: d.UserName, Name: d.Name}
	if _, err := q.RevokeDevice(ctx, db.RevokeDeviceParams{ID: d.ID, Reason: ptr(DeviceRevokedCodeReuse)}); isNoRows(err) {
		// Revoked already (by an earlier reuse or otherwise): device.code_reused
		// is written once, when the reuse revokes.
		skipAudit(ctx)
		g.refuse(DeviceRevoked)
		return nil
	} else if err != nil {
		return err
	}
	g.refuse(DeviceReused)
	deviceEntry(ctx, "device.code_reused", g.Device)
	return nil
}

// deviceEntry completes the pending entry of ctx as action, with actor
// device and d in its columns and details, about d's owner.
func deviceEntry(ctx context.Context, action string, d *Device) {
	e := auditFrom(ctx)
	if e == nil {
		return
	}
	e.Action = action
	e.Actor = ActorDevice
	e.APIKeyID, e.APIKeyName = nil, ""
	e.DeviceID, e.DeviceName = &d.ID, d.Name
	e.SetUser(d.UserID, d.UserName)
	e.Detail("device_id", d.ID)
	e.Detail("device_name", d.Name)
}

// DeviceRefresh is the client's token request with a refresh token.
type DeviceRefresh struct {
	RefreshHash []byte
	Client      string
	// AccessHash and RefreshHash are the hashes of the new tokens.
	NewAccessHash, NewRefreshHash []byte
	TwoFactorRequired             func(admin, auditor bool) bool
	// Allow is the refresh rate of a device, asked once every other check
	// passed.
	Allow func(deviceID int64) (bool, time.Duration)
	// AfterLock, for tests, runs once the device row is locked.
	AfterLock func()
}

// RefreshDevice rotates a device's tokens (RFC 6749 section 6). The token
// row is looked up without a lock to learn the device; then the device row
// is locked and the token row read again, and only that second read
// decides.
//
// A replaced token is accepted once more while the pair issued for it is the
// current one and neither of its tokens was used (pklnx/archivum#283): the
// client that did not get the answer repeats its request. The unused pair is
// dropped: its refresh token stays stored as replaced, with nothing issued
// for it, so it is a reuse from then on. "Used" is, for the refresh token,
// that it was exchanged, and for the access token devices.access_unused,
// which DeviceLogin clears under the device's row lock. Of two refreshes
// with the same token at the same moment the later one wins. In every other
// case a replaced token is a reuse and revokes the device.
//
// ctx carries a pending entry that is written only for a reuse, as
// device.refresh_reused, and for a repetition, as device.refresh_repeated
// (actor device). A refusal is an outcome with its Code, and the transaction
// commits with it.
func (s *Store) RefreshDevice(ctx context.Context, x DeviceRefresh) (*DeviceGrant, error) {
	g := &DeviceGrant{}
	deviceID, err := s.q.RefreshTokenDevice(ctx, x.RefreshHash)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := unknownRefresh(ctx, s.q, x.RefreshHash, g); err != nil {
			return nil, err
		}
		g.Code = refreshCode(g.Outcome)
		return g, nil
	}
	if err != nil {
		return nil, err
	}
	err = s.inTx(ctx, func(q *db.Queries) error {
		*g = DeviceGrant{}
		skip := func(outcome string) error {
			skipAudit(ctx)
			g.refuse(outcome)
			return nil
		}
		d, err := q.LockDevice(ctx, deviceID)
		if errors.Is(err, pgx.ErrNoRows) {
			// Deleted meanwhile, with its user or by housekeeping.
			skipAudit(ctx)
			return unknownRefresh(ctx, q, x.RefreshHash, g)
		}
		if err != nil {
			return err
		}
		if x.AfterLock != nil {
			x.AfterLock()
		}
		g.UserID, g.UserName = d.UserID, d.UserName
		g.Device = &Device{ID: d.ID, UserID: d.UserID, UserName: d.UserName, Client: d.Client, Name: d.Name, Scopes: d.Scopes}
		t, err := q.GetDeviceRefreshToken(ctx, x.RefreshHash)
		if errors.Is(err, pgx.ErrNoRows) {
			// Deleted by housekeeping or the cascade meanwhile.
			return skip(DeviceUnknown)
		}
		if err != nil {
			return err
		}
		if d.RevokedAt != nil {
			g.Code, _ = deviceRevocation(deref(d.RevokeReason), d.RevokedBy != nil && *d.RevokedBy == d.UserID)
			return skip(DeviceRevoked)
		}
		repeated := t.RotatedAt != nil && t.ReplacedByCurrent && d.AccessUnused
		if t.RotatedAt != nil && !repeated {
			if _, err := q.RevokeDevice(ctx, db.RevokeDeviceParams{ID: d.ID, Reason: ptr(DeviceRevokedRefreshReuse)}); err != nil {
				return err
			}
			g.refuse(DeviceReused)
			deviceEntry(ctx, "device.refresh_reused", g.Device)
			return nil
		}
		// The current token expires with the device's refresh expiry (both
		// are set in the same statement's time); a repeated one has its own
		// expiry.
		if t.Expired {
			return skip(DeviceCodeExpired)
		}
		if d.Client != x.Client {
			return skip(DeviceInvalid)
		}
		switch {
		case d.LockedAt != nil:
			return skip(DeviceLocked)
		case d.IsAuditor:
			return skip(DeviceAuditor)
		case d.MustChangePassword:
			return skip(DevicePasswordChange)
		case x.TwoFactorRequired != nil && x.TwoFactorRequired(d.IsAdmin, d.IsAuditor) && !d.TwoFactorEnabled:
			return skip(DeviceTwoFactorSetup)
		}
		if x.Allow != nil {
			if ok, wait := x.Allow(d.ID); !ok {
				g.RetryAfter = wait
				return skip(DeviceRateLimited)
			}
		}
		if err := q.RotateDeviceRefreshToken(ctx, d.ID); err != nil {
			return err
		}
		if err := q.InsertDeviceRefreshToken(ctx, db.InsertDeviceRefreshTokenParams{
			Hash: x.NewRefreshHash, DeviceID: d.ID, Replaces: x.RefreshHash,
		}); err != nil {
			return err
		}
		if _, err := q.RenewDeviceTokens(ctx, db.RenewDeviceTokensParams{AccessHash: x.NewAccessHash, ID: d.ID}); err != nil {
			return err
		}
		if repeated {
			deviceEntry(ctx, "device.refresh_repeated", g.Device)
			return nil
		}
		// A normal refresh writes no entry: it happens every 15 minutes,
		// and last_used_at shows the activity.
		skipAudit(ctx)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if g.Code == "" {
		g.Code = refreshCode(g.Outcome)
	}
	return g, nil
}

// RevokeDeviceByToken revokes, with reason device, the device whose
// current access token or stored refresh token (current or rotated)
// hashes to hash, if its client is client (RFC 7009), with the audit entry
// of ctx completed as device.revoke with actor device. A device that is
// signed out with a locked offline copy gets the reason device instead (the
// app has a new sign-in and is done with this one), written as
// device.copy_delete. It reports whether one of both happened; an unknown
// token, another client's token and any other revoked device change nothing
// and write no entry.
//
// The token is looked up first without the entry: an unknown token or
// another client's returns before the transaction, which then writes no
// entry (the endpoint takes no login).
func (s *Store) RevokeDeviceByToken(ctx context.Context, hash []byte, client string) (bool, error) {
	t, err := s.q.DeviceOfToken(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && t.Client != client) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	revoked := false
	err = s.inTx(ctx, func(q *db.Queries) error {
		t, err := q.DeviceOfToken(ctx, hash)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && t.Client != client) {
			skipAudit(ctx)
			return nil
		}
		if err != nil {
			return err
		}
		r, err := q.GetDeviceOwner(ctx, t.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			skipAudit(ctx)
			return nil
		}
		if err != nil {
			return err
		}
		action := "device.revoke"
		_, err = q.RevokeDevice(ctx, db.RevokeDeviceParams{ID: t.ID, Reason: ptr(DeviceRevokedByDevice)})
		if errors.Is(err, pgx.ErrNoRows) {
			action = actionDeviceCopyDelete
			_, err = q.OverruleDeviceLock(ctx, db.OverruleDeviceLockParams{ID: t.ID, Owner: r.UserID, Reason: ptr(DeviceRevokedByDevice)})
		}
		if errors.Is(err, pgx.ErrNoRows) {
			skipAudit(ctx)
			return nil
		}
		if err != nil {
			return err
		}
		revoked = true
		d := &Device{ID: r.ID, UserID: r.UserID, UserName: r.UserName, Name: r.Name}
		deviceEntry(ctx, action, d)
		if e := auditFrom(ctx); e != nil {
			e.SetTarget(TargetUser, strconv.FormatInt(d.UserID, 10), d.UserName)
			e.Detail("reason", DeviceRevokedByDevice)
		}
		return nil
	})
	return revoked, err
}

// DeviceLogin finds the device whose current access token hashes to hash
// and returns its owner's state as a Session, like GetSession, and the
// device. It fails with ErrNotFound when the device does not exist, is
// revoked, its access or refresh token expired, or its owner is locked or
// an auditor.
//
// The first use of a new access token is written here, before any other
// check of the request and before its answer: from then on the refresh token
// it came for is not accepted again (RefreshDevice). A use that cannot be
// written fails the request; a token that a repeated refresh dropped
// meanwhile is ErrNotFound. A refused token counts as used too.
func (s *Store) DeviceLogin(ctx context.Context, hash []byte) (*Session, *Device, error) {
	r, err := s.q.GetDeviceLogin(ctx, hash)
	refused := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !refused {
		return nil, nil, err
	}
	if refused || r.AccessUnused {
		n, err := s.q.MarkDeviceAccessUsed(ctx, hash)
		if err != nil {
			return nil, nil, err
		}
		if refused || n == 0 {
			return nil, nil, ErrNotFound
		}
	}
	sess := &Session{
		UserID: r.UserID, UserName: r.UserName, IsAdmin: r.IsAdmin,
		MustChangePassword: r.MustChangePassword, TwoFactorEnabled: r.TwoFactorEnabled, GroupID: r.GroupID,
		IsAuditor: r.IsAuditor,
	}
	d := &Device{
		ID: r.ID, UserID: r.UserID, UserName: r.UserName, Client: r.Client, Name: r.Name, Scopes: r.Scopes,
		LastUsedAt: r.LastUsedAt, OfflineCopy: r.OfflineCopy,
	}
	return sess, d, nil
}

// RefusedDevice describes a device whose access token DeviceLogin refused,
// for the audit entry of the attempt.
type RefusedDevice struct {
	ID       int64
	UserID   int64
	UserName string
	Name     string
	// Reason is revoked, locked, auditor or expired (an expired access
	// token of an active device: routine, the client refreshes).
	Reason string
}

// FindRefusedDevice looks up the device of an access token that
// DeviceLogin did not accept. It fails with ErrNotFound for a token that is
// not a device's current access token.
func (s *Store) FindRefusedDevice(ctx context.Context, hash []byte) (*RefusedDevice, error) {
	r, err := s.q.GetDeviceByAccessHash(ctx, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := &RefusedDevice{ID: r.ID, UserID: r.UserID, UserName: r.UserName, Name: r.Name}
	switch {
	case r.RevokedAt != nil:
		out.Reason = DeviceRevoked
	case r.IsAuditor:
		out.Reason = DeviceAuditor
	case r.LockedAt != nil:
		out.Reason = DeviceLocked
	default:
		out.Reason = DeviceCodeExpired
	}
	return out, nil
}

// TouchDevice records that a device was used now, at most once a minute.
func (s *Store) TouchDevice(ctx context.Context, id int64) error {
	return s.q.TouchDevice(ctx, id)
}

// revokeUserDevices signs out every device of userID in q's transaction:
// it locks the user row and the actor's (lockOwnerAndActor; no-ops when
// the caller took them already, which a caller that locks the user row
// itself must do with lockOwnerAndActor), revokes the active devices and
// deletes the sign-ins confirmed but not yet exchanged, so that no device
// can be created from them afterwards. It writes devices_revoked (and the
// count of cancelled sign-ins when > 0) into the pending audit entry and
// returns the number of devices revoked. by is the user who revokes (nil
// for the CLI).
//
// A reason that deletes offline copies also replaces the locking reason of
// the devices signed out before (deviceRevocation) whose refresh token has
// not expired: the other apps cannot learn of it any more. copies_to_delete
// counts those whose locked copy goes with it, when > 0.
func revokeUserDevices(ctx context.Context, q *db.Queries, userID int64, by *int64, reason string) (int64, error) {
	if err := lockOwnerAndActor(ctx, q, userID, by); err != nil {
		return 0, err
	}
	n, err := q.RevokeUserDevices(ctx, db.RevokeUserDevicesParams{UserID: userID, RevokedBy: by, Reason: &reason})
	if err != nil {
		return 0, err
	}
	copies := 0
	if _, deletes := deviceRevocation(reason, by != nil && *by == userID); deletes {
		locked, err := q.OverruleDeviceLocks(ctx, db.OverruleDeviceLocksParams{UserID: userID, RevokedBy: by, Reason: &reason})
		if err != nil {
			return 0, err
		}
		for _, copyLocked := range locked {
			if copyLocked {
				copies++
			}
		}
	}
	cancelled, err := q.DeleteUnexchangedDeviceAuthorizations(ctx, userID)
	if err != nil {
		return 0, err
	}
	if e := auditFrom(ctx); e != nil {
		e.Detail("devices_revoked", n)
		if copies > 0 {
			e.Detail("copies_to_delete", copies)
		}
		if cancelled > 0 {
			e.Detail(DetailDeviceSignInsCancelled, cancelled)
		}
	}
	return n, nil
}

// RevokeUserDevices signs out all of a user's devices and cancels their
// confirmed sign-ins (revokeUserDevices), with the audit entry of ctx, and
// returns how many devices were revoked. by is the admin (nil for the
// CLI); reason is one of the Device* revoke reasons.
func (s *Store) RevokeUserDevices(ctx context.Context, userID int64, by *int64, reason string) (int64, error) {
	var n int64
	err := s.inTx(ctx, func(q *db.Queries) error {
		var err error
		n, err = revokeUserDevices(ctx, q, userID, by, reason)
		return err
	})
	return n, err
}

// keepRemovedUserTokens keeps the hashes of a user's refresh tokens before
// the user is deleted, so that their apps get DeviceUserRemoved until the
// tokens expire. The device rows are locked first, in a statement of its
// own: a refresh takes no user lock, and the token it just issued counts.
func keepRemovedUserTokens(ctx context.Context, q *db.Queries, userID int64) error {
	if err := q.LockUserDevices(ctx, userID); err != nil {
		return err
	}
	return q.KeepRemovedUserTokens(ctx, userID)
}

// Device states in a device list.
const (
	DeviceStateActive  = "active"
	DeviceStateExpired = "expired"
	DeviceStateRevoked = "revoked"
)

// DeviceInfo is a device as its owner and admins see it in a list, without
// its tokens.
type DeviceInfo struct {
	ID         int64
	Client     string
	Name       string
	Scopes     []string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	// LastFeedAt is the last successful check of the device's offline copy
	// (#245), nil without one.
	LastFeedAt *time.Time
	// ExpiresAt is the refresh token's expiry: the device ends then
	// unless it refreshes before.
	ExpiresAt time.Time
	RevokedAt *time.Time
	// State is one of the DeviceState* values, by the database clock.
	State string
	// CopyLocked: signed out for a reason that only locks the offline copy,
	// and the app can still learn that it has to delete it (RevokeDevice
	// requests that).
	CopyLocked bool
	// CopyDeletionRequested: signed out so that the app deletes its offline
	// copy at its next connection. Whether it did is not known.
	CopyDeletionRequested bool
}

// ListDevices returns a user's devices, newest first: active ones, expired
// and revoked ones for 30 days after their end, and a revoked one whose
// offline copy is locked or to be deleted until its refresh token expires.
func (s *Store) ListDevices(ctx context.Context, userID int64) ([]DeviceInfo, error) {
	rows, err := s.q.ListUserDevices(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]DeviceInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, DeviceInfo{
			ID: r.ID, Client: r.Client, Name: r.Name, Scopes: r.Scopes, CreatedAt: r.CreatedAt,
			LastUsedAt: r.LastUsedAt, LastFeedAt: r.FeedAt, ExpiresAt: r.RefreshExpiresAt, RevokedAt: r.RevokedAt, State: r.State,
			CopyLocked: r.CopyLocked, CopyDeletionRequested: r.CopyDeletionRequested,
		})
	}
	return out, nil
}

// RevokeDevice revokes one device of owner that is not revoked yet, with
// reason (DeviceRevokedByUser or DeviceRevokedByAdmin) and the audit entry
// of ctx completed as device.revoke about the owner. by is the user who
// revokes. For a device that is signed out with a locked offline copy
// (DeviceInfo.CopyLocked) it replaces the reason instead, so that the app
// deletes the copy, and the entry is device.copy_delete. It fails with
// ErrNotFound for an unknown device, another user's and any other revoked
// one. It locks the owner's row and the actor's first
// (lockOwnerAndActor), as every path that signs devices out (lock order
// above): setting revoked_by takes a KEY SHARE lock on a user row through
// its foreign key, so a device row locked before the owner's row would
// deadlock with a hook holding that row. A refresh or a sign-out of that
// device waits for it or is waited for, and either way the device ends
// revoked. Sign-ins confirmed but not yet exchanged stay: they are not
// this device (RevokeUserDevices cancels them).
func (s *Store) RevokeDevice(ctx context.Context, owner, id int64, by *int64, reason string) (*Device, error) {
	var out *Device
	err := s.inTx(ctx, func(q *db.Queries) error {
		if err := lockOwnerAndActor(ctx, q, owner, by); err != nil {
			return err
		}
		r, err := q.RevokeOwnedDevice(ctx, db.RevokeOwnedDeviceParams{ID: id, Owner: owner, RevokedBy: by, Reason: &reason})
		action := "device.revoke"
		if errors.Is(err, pgx.ErrNoRows) {
			action = actionDeviceCopyDelete
			var c db.OverruleDeviceLockRow
			c, err = q.OverruleDeviceLock(ctx, db.OverruleDeviceLockParams{ID: id, Owner: owner, RevokedBy: by, Reason: &reason})
			r = db.RevokeOwnedDeviceRow(c)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		out = &Device{ID: r.ID, UserID: r.UserID, UserName: r.UserName, Name: r.Name}
		if e := auditFrom(ctx); e != nil {
			e.Action = action
			e.SetTarget(TargetUser, strconv.FormatInt(r.UserID, 10), r.UserName)
			e.Detail("device_id", r.ID)
			e.Detail("device_name", r.Name)
			e.Detail("reason", reason)
		}
		return nil
	})
	return out, err
}

// DeleteExpiredDeviceSignIns deletes the confirmed sign-ins and the refresh
// tokens past their expiry (removed users' too), and the devices revoked or
// expired more than 30 days ago (with their refresh tokens), and returns how
// many devices were deleted. A revoked device stays until its refresh token
// has expired as well: its app learns the reason until then.
func (s *Store) DeleteExpiredDeviceSignIns(ctx context.Context) (int64, error) {
	if _, err := s.q.DeleteExpiredDeviceAuthorizations(ctx); err != nil {
		return 0, err
	}
	if _, err := s.q.DeleteExpiredDeviceRefreshTokens(ctx); err != nil {
		return 0, err
	}
	if _, err := s.q.DeleteExpiredRemovedUserTokens(ctx); err != nil {
		return 0, err
	}
	return s.q.DeleteOldDevices(ctx)
}
