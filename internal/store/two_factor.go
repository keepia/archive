package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/store/db"
)

// Two-factor authentication (TOTP, RFC 6238). The secret is stored encrypted
// with ARCHIVUM_SECRET_KEY and bound to the user ID; recovery codes are
// stored as keyed hashes. Every change to a user's 2FA state increments
// users.two_factor_version, as do the changes of the other credentials
// (endPendingLogins), which ends pending login challenges: a reset always
// wins against a login that is in progress.

// Errors of the second factor. Callers answer all of them alike, so that a
// response does not tell which part was wrong.
var (
	ErrTwoFactorInvalid = errors.New("invalid two-factor code")
	ErrTwoFactorExpired = errors.New("two-factor challenge expired or invalid")
	// ErrTwoFactorExhausted: the login challenge has no attempts left
	// (MaxTwoFactorAttempts). Alone it means that this request checked no
	// code; together with ErrTwoFactorInvalid (errTwoFactorLastInvalid)
	// that its code was wrong and used the last attempt.
	ErrTwoFactorExhausted = errors.New("two-factor challenge has no attempts left")

	errTwoFactorLastInvalid = fmt.Errorf("%w: %w", ErrTwoFactorInvalid, ErrTwoFactorExhausted)
)

// MaxTwoFactorAttempts is the number of codes a login challenge accepts.
// The wrong code that uses the last attempt ends the challenge.
const MaxTwoFactorAttempts = 3

// TwoFactorState is a user's 2FA setup.
type TwoFactorState struct {
	Enabled      bool
	SetupPending bool
	IsAdmin      bool
	Version      int64
}

func secretContext(userID int64) []byte {
	return []byte("totp-secret:user:" + strconv.FormatInt(userID, 10))
}

func pendingSecretContext(userID int64) []byte {
	return []byte("totp-secret:user:" + strconv.FormatInt(userID, 10) + ":pending")
}

// GetTwoFactorState returns a user's 2FA state, without secrets.
func (s *Store) GetTwoFactorState(ctx context.Context, id int64) (*TwoFactorState, error) {
	r, err := s.q.GetUserByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &TwoFactorState{
		Enabled: r.TwoFactorEnabled, SetupPending: len(r.TwoFactorPendingSecret) > 0,
		IsAdmin: r.IsAdmin, Version: r.TwoFactorVersion,
	}, nil
}

// BeginTwoFactorSetup stores a new pending secret, replacing an earlier
// pending one. It fails with ErrConflict if 2FA is already enabled.
func (s *Store) BeginTwoFactorSetup(ctx context.Context, id int64, secret string, sealer *crypto.Sealer) error {
	enc, err := sealer.Seal([]byte(secret), pendingSecretContext(id))
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(q *db.Queries) error {
		u, err := lockUser(ctx, q, id)
		if err != nil {
			return err
		}
		if u.TwoFactorEnabled {
			return ErrConflict
		}
		return q.BeginTwoFactorSetup(ctx, db.BeginTwoFactorSetupParams{ID: id, TwoFactorPendingSecret: enc})
	})
}

func lockUser(ctx context.Context, q *db.Queries, id int64) (db.User, error) {
	u, err := q.LockUser(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

// ConfirmTwoFactorSetup turns 2FA on if code is valid for the pending
// secret, and stores the recovery codes. The confirmation code counts as
// used: it cannot be used again for a login.
func (s *Store) ConfirmTwoFactorSetup(ctx context.Context, id int64, code string, now time.Time, sealer *crypto.Sealer, recovery []string, key []byte) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		u, err := lockUser(ctx, q, id)
		if err != nil {
			return err
		}
		if u.LockedAt != nil || u.TwoFactorEnabled || len(u.TwoFactorPendingSecret) == 0 {
			return ErrTwoFactorInvalid
		}
		secret, err := sealer.Open(u.TwoFactorPendingSecret, pendingSecretContext(id))
		if err != nil {
			return err
		}
		counter, ok, err := auth.ValidateTOTP(string(secret), code, now)
		if err != nil {
			return err
		}
		if !ok {
			return ErrTwoFactorInvalid
		}
		enc, err := sealer.Seal(secret, secretContext(id))
		if err != nil {
			return err
		}
		last := int64(counter) //nolint:gosec // time steps fit easily
		if err := q.EnableTwoFactor(ctx, db.EnableTwoFactorParams{ID: id, TwoFactorSecret: enc, TwoFactorLastCounter: &last}); err != nil {
			return err
		}
		if err := replaceRecoveryCodes(ctx, q, id, recovery, key); err != nil {
			return err
		}
		return deletePendingLogins(ctx, q, id)
	})
}

func replaceRecoveryCodes(ctx context.Context, q *db.Queries, id int64, codes []string, key []byte) error {
	if err := q.DeleteRecoveryCodes(ctx, id); err != nil {
		return err
	}
	for _, code := range codes {
		if err := q.InsertRecoveryCode(ctx, db.InsertRecoveryCodeParams{UserID: id, CodeHash: auth.RecoveryCodeHash(key, code)}); err != nil {
			return err
		}
	}
	return nil
}

// checkSecondFactor accepts a TOTP code newer than the last accepted one, or
// an unused recovery code, and records its use. u must be locked.
func checkSecondFactor(ctx context.Context, q *db.Queries, u db.User, code string, now time.Time, sealer *crypto.Sealer, key []byte) error {
	if u.LockedAt != nil || !u.TwoFactorEnabled || len(u.TwoFactorSecret) == 0 {
		return ErrTwoFactorInvalid
	}
	secret, err := sealer.Open(u.TwoFactorSecret, secretContext(u.ID))
	if err != nil {
		return err
	}
	// Only steps after the last accepted one count, so a code that also
	// matches the used step is checked against the unused one
	// (pklnx/archivum#18).
	last := int64(-1)
	if u.TwoFactorLastCounter != nil {
		last = *u.TwoFactorLastCounter
	}
	counter, ok, err := auth.ValidateTOTPAfter(string(secret), code, now, last)
	if err != nil {
		return err
	}
	if ok {
		// Replay protection: each time step is accepted once, and never an
		// older one than the last accepted.
		n, err := q.AcceptTwoFactorCounter(ctx, db.AcceptTwoFactorCounterParams{ID: u.ID, TwoFactorLastCounter: ptr(int64(counter))}) //nolint:gosec // time steps fit easily
		if err != nil {
			return err
		}
		if n == 1 {
			return nil
		}
		return ErrTwoFactorInvalid
	}
	n, err := q.ConsumeRecoveryCode(ctx, db.ConsumeRecoveryCodeParams{UserID: u.ID, CodeHash: auth.RecoveryCodeHash(key, code)})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrTwoFactorInvalid
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

// VerifyTwoFactorCode checks a second factor of a logged-in user (to turn
// 2FA off or to get new recovery codes) and returns the 2FA version it was
// checked against.
func (s *Store) VerifyTwoFactorCode(ctx context.Context, id int64, code string, now time.Time, sealer *crypto.Sealer, key []byte) (int64, error) {
	var version int64
	err := s.inTx(ctx, func(q *db.Queries) error {
		u, err := lockUser(ctx, q, id)
		if err != nil {
			return err
		}
		if err := checkSecondFactor(ctx, q, u, code, now, sealer, key); err != nil {
			return err
		}
		version = u.TwoFactorVersion
		return nil
	})
	return version, err
}

// ResetTwoFactor turns 2FA off for a user (by an admin or the CLI), removes
// the recovery codes, signs out all their devices (reason 2fa_reset) and
// ends all their sessions and pending logins. It also
// works for the last admin: a lost authenticator must never lock everyone
// out. An admin without 2FA can only set it up again after the next login.
func (s *Store) ResetTwoFactor(ctx context.Context, id int64) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		if err := lockOwnerAndActor(ctx, q, id, actorID(ctx)); err != nil {
			return err
		}
		if _, err := revokeUserDevices(ctx, q, id, actorID(ctx), DeviceRevoked2FAReset); err != nil {
			return err
		}
		return disableTwoFactor(ctx, q, id)
	})
}

func disableTwoFactor(ctx context.Context, q *db.Queries, id int64) error {
	if err := q.DisableTwoFactor(ctx, id); err != nil {
		return err
	}
	if err := q.DeleteRecoveryCodes(ctx, id); err != nil {
		return err
	}
	if err := deletePendingLogins(ctx, q, id); err != nil {
		return err
	}
	return q.DeleteUserSessions(ctx, id)
}

// DisableOwnTwoFactor turns 2FA off at a user's own request, if version, the
// one read with their session (Session.TwoFactorVersion), is still current.
// Admins cannot turn it off (ErrConflict). All their devices are signed out
// (reason 2fa_disable) and all other sessions end; keepSession stays.
func (s *Store) DisableOwnTwoFactor(ctx context.Context, id, version int64, keepSession []byte) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		u, err := lockUser(ctx, q, id)
		if err != nil {
			return err
		}
		if u.TwoFactorVersion != version || u.IsAdmin {
			return ErrConflict
		}
		if err := q.DisableTwoFactor(ctx, id); err != nil {
			return err
		}
		if err := q.DeleteRecoveryCodes(ctx, id); err != nil {
			return err
		}
		if err := deletePendingLogins(ctx, q, id); err != nil {
			return err
		}
		if _, err := revokeUserDevices(ctx, q, id, &id, DeviceRevoked2FADisable); err != nil {
			return err
		}
		return q.DeleteOtherSessions(ctx, db.DeleteOtherSessionsParams{UserID: id, ID: keepSession})
	})
}

// ReplaceRecoveryCodes stores a new set of recovery codes, if version, the
// one read with the user's session (Session.TwoFactorVersion), is still
// current.
func (s *Store) ReplaceRecoveryCodes(ctx context.Context, id, version int64, codes []string, key []byte) error {
	return s.inTx(ctx, func(q *db.Queries) error {
		u, err := lockUser(ctx, q, id)
		if err != nil {
			return err
		}
		if u.TwoFactorVersion != version || !u.TwoFactorEnabled {
			return ErrConflict
		}
		if err := replaceRecoveryCodes(ctx, q, id, codes, key); err != nil {
			return err
		}
		if err := q.BumpTwoFactorVersion(ctx, id); err != nil {
			return err
		}
		return q.DeleteUserTwoFactorChallenges(ctx, id)
	})
}

// CreateTwoFactorChallenge starts the second step of a login after a correct
// password. version is the one read with the password's hash: a challenge
// stored after a change of the credentials is stale from the start. It
// returns the token for the client; only its hash is stored.
func (s *Store) CreateTwoFactorChallenge(ctx context.Context, userID, version int64, expires time.Time) (string, error) {
	token, hash, err := auth.NewSessionToken()
	if err != nil {
		return "", err
	}
	err = s.q.CreateTwoFactorChallenge(ctx, db.CreateTwoFactorChallengeParams{ID: hash, UserID: userID, TwoFactorVersion: version, ExpiresAt: expires})
	return token, err
}

// TwoFactorChallengeUser returns the user of a valid challenge, for rate
// limiting before the code is checked.
func (s *Store) TwoFactorChallengeUser(ctx context.Context, token string) (*User, error) {
	id, err := s.q.GetTwoFactorChallengeUser(ctx, auth.HashSessionToken(token))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTwoFactorExpired
	}
	if err != nil {
		return nil, err
	}
	return s.GetUserByID(ctx, id)
}

// CompleteTwoFactorLogin checks the second factor for a challenge and, in
// the same transaction, uses up the challenge and creates the session. The
// challenge fails if the user's 2FA state changed since it was issued.
//
// Each call first reserves one of the challenge's MaxTwoFactorAttempts in
// its own autocommit statement: the count must survive the rollback of a
// wrong code, and it cannot be part of the login transaction, which writes
// the pending audit entry of a successful login on commit. The row lock of
// that statement orders parallel requests, so at most MaxTwoFactorAttempts
// codes are ever checked per challenge, whatever happens in front of the
// store. A call that finds no attempt left returns ErrTwoFactorExhausted
// and checks nothing. A wrong code that used the last attempt deletes the
// challenge and returns an error that is both ErrTwoFactorInvalid and
// ErrTwoFactorExhausted; a request still in flight on it then finds the
// challenge gone (ErrTwoFactorExpired).
func (s *Store) CompleteTwoFactorLogin(ctx context.Context, token, code string, now time.Time, sealer *crypto.Sealer, key []byte, sessionHash []byte, expiresAt time.Time, userAgent string) (*User, error) {
	challengeID := auth.HashSessionToken(token)
	used, err := s.q.ReserveTwoFactorAttempt(ctx, db.ReserveTwoFactorAttemptParams{ID: challengeID, MaxAttempts: MaxTwoFactorAttempts})
	if errors.Is(err, pgx.ErrNoRows) {
		// Expired, gone, or out of attempts. Between the two statements the
		// challenge may be deleted (used or exhausted by a parallel
		// request): then it answers as expired, which is just as final.
		exhausted, err := s.q.TwoFactorChallengeExhausted(ctx, db.TwoFactorChallengeExhaustedParams{ID: challengeID, MaxAttempts: MaxTwoFactorAttempts})
		if err != nil {
			return nil, err
		}
		if exhausted {
			return nil, ErrTwoFactorExhausted
		}
		return nil, ErrTwoFactorExpired
	}
	if err != nil {
		return nil, err
	}
	out, err := s.completeTwoFactorLogin(ctx, challengeID, code, now, sealer, key, sessionHash, expiresAt, userAgent)
	if errors.Is(err, ErrTwoFactorInvalid) && used >= MaxTwoFactorAttempts {
		// Best effort: the challenge accepts no code anyway, and
		// DeleteExpiredTwoFactorChallenges removes it once it expires.
		_ = s.q.DeleteExhaustedTwoFactorChallenge(ctx, db.DeleteExhaustedTwoFactorChallengeParams{ID: challengeID, MaxAttempts: MaxTwoFactorAttempts})
		return nil, errTwoFactorLastInvalid
	}
	return out, err
}

func (s *Store) completeTwoFactorLogin(ctx context.Context, challengeID []byte, code string, now time.Time, sealer *crypto.Sealer, key []byte, sessionHash []byte, expiresAt time.Time, userAgent string) (*User, error) {
	var out *User
	err := s.inTx(ctx, func(q *db.Queries) error {
		userID, err := q.GetTwoFactorChallengeUser(ctx, challengeID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTwoFactorExpired
		}
		if err != nil {
			return err
		}
		// Lock order: user, then challenge (as every 2FA change locks the user
		// first).
		u, err := lockUser(ctx, q, userID)
		if errors.Is(err, ErrNotFound) {
			return ErrTwoFactorExpired
		}
		if err != nil {
			return err
		}
		ch, err := q.LockTwoFactorChallenge(ctx, challengeID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTwoFactorExpired
		}
		if err != nil {
			return err
		}
		if ch.UserID != u.ID || ch.TwoFactorVersion != u.TwoFactorVersion {
			return ErrTwoFactorExpired
		}
		if err := checkSecondFactor(ctx, q, u, code, now, sealer, key); err != nil {
			return err
		}
		if err := q.DeleteTwoFactorChallenge(ctx, challengeID); err != nil {
			return err
		}
		// An auditor without an active grant: a NoGrantError (#393).
		if err := createLoginSession(ctx, q, u.ID, u.IsAuditor, u.Name, sessionHash, expiresAt, userAgent); err != nil {
			return err
		}
		if err := q.RecordLogin(ctx, u.ID); err != nil {
			return err
		}
		out = userFromDB(u)
		if e := auditFrom(ctx); e != nil {
			e.SetUser(u.ID, u.Name)
		}
		return nil
	})
	return out, err
}

// DeleteExpiredTwoFactorChallenges removes challenges nobody completed.
func (s *Store) DeleteExpiredTwoFactorChallenges(ctx context.Context) error {
	return s.q.DeleteExpiredTwoFactorChallenges(ctx)
}
