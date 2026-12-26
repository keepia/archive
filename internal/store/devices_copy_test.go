package store_test

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// The refresh whose answer was lost, the reasons of an ended sign-in and the
// deletion of a locked offline copy (pklnx/archivum#283).

// copyFixture has alice with a session and the admin root.
type copyFixture struct {
	t           *testing.T
	ctx         context.Context
	st          *store.Store
	conn        *pgx.Conn
	url         string
	alice, root *store.User
	session     []byte
}

func newCopyFixture(t *testing.T) *copyFixture {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	f := &copyFixture{t: t, ctx: context.Background(), st: st, conn: connect(t, url), url: url}
	var err error
	if f.root, err = st.CreateUser(f.ctx, "root", "h", true); err != nil {
		t.Fatal(err)
	}
	if f.alice, err = st.CreateUser(f.ctx, "alice", "h", false); err != nil {
		t.Fatal(err)
	}
	f.session = testSession(t, st, f.alice.ID)
	return f
}

func (f *copyFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.conn.Exec(f.ctx, q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

// pair is what a client holds: the hashes stand for the tokens.
type pair struct {
	id              int64
	access, refresh []byte
}

// device signs in a device of alice with an offline copy.
func (f *copyFixture) device() pair {
	f.t.Helper()
	p := pair{access: randomHash(f.t), refresh: randomHash(f.t)}
	g, err := f.st.ExchangeDeviceCode(store.WithAudit(f.ctx, storetest.Entry(store.ActorSession, "device.sign_in")), store.DeviceCodeExchange{
		CodeHash: confirm(f.t, f.st, f.alice.ID, f.session), Client: store.DeviceClientMac, RedirectURI: "http://127.0.0.1:5000/callback",
		Challenge: testChallenge, AccessHash: p.access, RefreshHash: p.refresh,
	})
	if err != nil || g.Outcome != "" {
		f.t.Fatalf("exchange: %+v %v", g, err)
	}
	p.id = g.Device.ID
	f.exec(`UPDATE devices SET offline_copy = true WHERE id = $1`, p.id)
	return p
}

// refresh presents a refresh token; change alters the request.
func (f *copyFixture) refresh(token []byte, change func(*store.DeviceRefresh)) (*store.DeviceGrant, pair) {
	f.t.Helper()
	next := pair{access: randomHash(f.t), refresh: randomHash(f.t)}
	x := store.DeviceRefresh{RefreshHash: token, Client: store.DeviceClientMac, NewAccessHash: next.access, NewRefreshHash: next.refresh}
	if change != nil {
		change(&x)
	}
	g, err := f.st.RefreshDevice(store.WithAudit(f.ctx, storetest.Entry(store.ActorSession, "device.refresh_reused")), x)
	if err != nil {
		f.t.Fatal(err)
	}
	if g.Device != nil {
		next.id = g.Device.ID
	}
	return g, next
}

// renew is a refresh that must issue tokens.
func (f *copyFixture) renew(token []byte) pair {
	f.t.Helper()
	g, next := f.refresh(token, nil)
	if g.Outcome != "" || g.Code != "" {
		f.t.Fatalf("refresh: %+v", g)
	}
	return next
}

// refused presents a refresh token that must be refused with outcome and code.
func (f *copyFixture) refused(what string, token []byte, outcome, code string) {
	f.t.Helper()
	if g, _ := f.refresh(token, nil); g.Outcome != outcome || g.Code != code {
		f.t.Errorf("%s: outcome %q code %q, want %q %q", what, g.Outcome, g.Code, outcome, code)
	}
}

// use makes a request with an access token.
func (f *copyFixture) use(p pair) error {
	_, _, err := f.st.DeviceLogin(f.ctx, p.access)
	return err
}

func (f *copyFixture) worked(what string, p pair) {
	f.t.Helper()
	if err := f.use(p); err != nil {
		f.t.Fatalf("%s: %v", what, err)
	}
}

func (f *copyFixture) dead(what string, p pair) {
	f.t.Helper()
	if err := f.use(p); !errors.Is(err, store.ErrNotFound) {
		f.t.Fatalf("%s: %v, want ErrNotFound", what, err)
	}
}

func (f *copyFixture) reason(id int64) string {
	f.t.Helper()
	var reason *string
	if err := f.conn.QueryRow(f.ctx, `SELECT revoke_reason FROM devices WHERE id = $1`, id).Scan(&reason); err != nil {
		f.t.Fatal(err)
	}
	if reason == nil {
		return ""
	}
	return *reason
}

func (f *copyFixture) entries(action string, id int64) int64 {
	f.t.Helper()
	return count(f.t, f.conn, `SELECT count(*) FROM audit_log WHERE action = $1 AND device_id = $2 AND actor = 'device'`, action, id)
}

// TestDeviceRefreshRepeated: a client that did not get the answer sends the
// replaced token again, any number of times, and stays signed in; the pairs
// dropped on the way do not work. Counter-proofs: refuse every replaced
// token (repeated := false): the first repetition is a reuse; keep the
// dropped pair current (RotateDeviceRefreshToken by the presented hash): the
// repetition fails on the unique index.
func TestDeviceRefreshRepeated(t *testing.T) {
	f := newCopyFixture(t)
	first := f.device()
	f.worked("the first pair", first)
	lost := f.renew(first.refresh)
	lostToo := f.renew(first.refresh)
	got := f.renew(first.refresh)
	f.dead("the first lost access token", lost)
	f.dead("the second lost access token", lostToo)
	f.worked("the pair that arrived", got)
	if n := f.entries("device.refresh_repeated", first.id); n != 2 {
		t.Fatalf("device.refresh_repeated entries: %d, want 2", n)
	}
	// The next refresh of the arrived pair is a normal one.
	next := f.renew(got.refresh)
	f.worked("the pair after it", next)
	if n := f.entries("device.refresh_repeated", first.id); n != 2 || f.reason(first.id) != "" {
		t.Fatalf("after a normal refresh: %d entries, reason %q", n, f.reason(first.id))
	}
}

// TestDeviceRefreshReuse: every other use of a replaced or dropped token
// revokes the device. Counter-proofs: leave access_unused out of repeated in
// RefreshDevice: "after the new access token was used" and "thief first,
// both in use" issue tokens; leave ReplacedByCurrent out: "a dropped pair's
// token" does; let a NULL replaces count as a match in
// GetDeviceRefreshToken: "a token from before the update" does.
func TestDeviceRefreshReuse(t *testing.T) {
	for _, c := range []struct {
		name string
		// run returns the token that must revoke the device, and pairs
		// that must not work afterwards.
		run func(f *copyFixture, first pair) (token []byte, dead []pair)
	}{
		{"after the new access token was used", func(f *copyFixture, first pair) ([]byte, []pair) {
			next := f.renew(first.refresh)
			f.worked("the new access token", next)
			return first.refresh, []pair{next}
		}},
		{"after the new refresh token was used", func(f *copyFixture, first pair) ([]byte, []pair) {
			next := f.renew(first.refresh)
			last := f.renew(next.refresh)
			return first.refresh, []pair{next, last}
		}},
		{"a dropped pair's token", func(f *copyFixture, first pair) ([]byte, []pair) {
			dropped := f.renew(first.refresh)
			cur := f.renew(first.refresh)
			return dropped.refresh, []pair{dropped, cur}
		}},
		// The app has its answer but did nothing with it yet; the thief
		// repeats the replaced token. The app's next contact ends it.
		{"thief first, then the app", func(f *copyFixture, first pair) ([]byte, []pair) {
			app := f.renew(first.refresh)
			thief := f.renew(first.refresh)
			f.worked("the thief's access token", thief)
			thief2 := f.renew(thief.refresh)
			f.worked("the thief's next access token", thief2)
			f.dead("the app's dropped access token", app)
			return app.refresh, []pair{app, thief, thief2}
		}},
		// The app never got its answer and repeats after the thief did.
		{"thief first, both in use", func(f *copyFixture, first pair) ([]byte, []pair) {
			f.renew(first.refresh)
			thief := f.renew(first.refresh)
			f.worked("the thief's access token", thief)
			return first.refresh, []pair{thief}
		}},
		{"a token from before the update", func(f *copyFixture, first pair) ([]byte, []pair) {
			next := f.renew(first.refresh)
			// As the migration leaves a pair issued before it.
			f.exec(`UPDATE device_refresh_tokens SET replaces = NULL`)
			return first.refresh, []pair{next}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCopyFixture(t)
			first := f.device()
			token, dead := c.run(f, first)
			f.refused("the token", token, store.DeviceReused, store.DeviceCodeTokenReused)
			if r := f.reason(first.id); r != store.DeviceRevokedRefreshReuse {
				t.Fatalf("reason %q", r)
			}
			for _, p := range dead {
				f.dead("a token after the reuse", p)
			}
			if n := f.entries("device.refresh_reused", first.id); n != 1 {
				t.Fatalf("device.refresh_reused entries: %d", n)
			}
		})
	}
}

// TestDeviceRefreshRepeatedChecks: a repetition passes every other check of a
// refresh, and a refused one changes nothing: once the check passes, the
// replaced token works. Counter-proof: issue the tokens of a repetition
// before the checks: "locked" issues tokens.
func TestDeviceRefreshRepeatedChecks(t *testing.T) {
	f := newCopyFixture(t)
	first := f.device()
	f.renew(first.refresh)
	try := func(what, outcome, code string, change func(*store.DeviceRefresh)) {
		t.Helper()
		if g, _ := f.refresh(first.refresh, change); g.Outcome != outcome || g.Code != code {
			t.Errorf("%s: %q %q, want %q %q", what, g.Outcome, g.Code, outcome, code)
		}
	}
	try("another client", store.DeviceInvalid, "", func(x *store.DeviceRefresh) { x.Client = store.DeviceClientWindows })
	try("the rate", store.DeviceRateLimited, "", func(x *store.DeviceRefresh) {
		x.Allow = func(int64) (bool, time.Duration) { return false, time.Second }
	})
	f.exec(`UPDATE users SET locked_at = now() WHERE id = $1`, f.alice.ID)
	try("locked", store.DeviceLocked, store.DeviceCodeUserLocked, nil)
	f.exec(`UPDATE users SET locked_at = NULL, must_change_password = true WHERE id = $1`, f.alice.ID)
	try("password change", store.DevicePasswordChange, "", nil)
	f.exec(`UPDATE users SET must_change_password = false WHERE id = $1`, f.alice.ID)
	f.worked("the pair after the repetition", f.renew(first.refresh))

	// The replaced token has an expiry of its own.
	second := f.device()
	cur := f.renew(second.refresh)
	f.exec(`UPDATE device_refresh_tokens SET created_at = now() - interval '61 days', expires_at = now() - interval '1 second' WHERE hash = $1`, second.refresh)
	f.refused("an expired replaced token", second.refresh, store.DeviceCodeExpired, store.DeviceCodeTokenExpired)
	f.worked("the current pair", cur)
}

// TestDeviceAccessUse: the first use of a new access token is on record
// before the request goes on: also when the request is refused (the user is
// locked), and a use that cannot be written fails the request. Counter-proofs:
// mark only an accepted token in DeviceLogin: the locked case issues tokens;
// ignore the error of MarkDeviceAccessUsed: the request succeeds.
func TestDeviceAccessUse(t *testing.T) {
	f := newCopyFixture(t)
	first := f.device()
	next := f.renew(first.refresh)
	f.exec(`UPDATE users SET locked_at = now() WHERE id = $1`, f.alice.ID)
	f.dead("a locked user's access token", next)
	f.exec(`UPDATE users SET locked_at = NULL WHERE id = $1`, f.alice.ID)
	f.refused("the replaced token after a refused use", first.refresh, store.DeviceReused, store.DeviceCodeTokenReused)

	second := f.device()
	next = f.renew(second.refresh)
	f.exec(`CREATE FUNCTION fail_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no write'; END $$`)
	f.exec(`CREATE TRIGGER fail_write BEFORE UPDATE ON devices FOR EACH ROW EXECUTE FUNCTION fail_write()`)
	if err := f.use(next); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a use that cannot be written: %v", err)
	}
	f.exec(`DROP TRIGGER fail_write ON devices`)
	f.worked("the same token once it can", next)
	f.refused("the replaced token then", second.refresh, store.DeviceReused, store.DeviceCodeTokenReused)
}

// TestDeviceAccessUseDuringRepeat: a repetition holds the device row while
// the pair it drops is used for the first time: the use waits and is
// refused. Counter-proof: ignore the row count of MarkDeviceAccessUsed in
// DeviceLogin: the dropped access token opens the request.
func TestDeviceAccessUseDuringRepeat(t *testing.T) {
	f := newCopyFixture(t)
	first := f.device()
	dropped := f.renew(first.refresh)
	used := make(chan error, 1)
	watch := connect(t, f.url)
	g, cur := f.refresh(first.refresh, func(x *store.DeviceRefresh) {
		x.AfterLock = func() {
			go func() { used <- f.use(dropped) }()
			waitForLockWait(t, watch, used)
		}
	})
	if g.Outcome != "" {
		t.Fatalf("repetition: %+v", g)
	}
	if err := <-used; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the dropped access token: %v", err)
	}
	f.worked("the pair of the repetition", cur)
}

// revocations is what each stored reason means, by who revoked: the owner,
// another user, nobody. It is written out here, not taken from the code.
var revocations = []struct {
	reason              string
	owner, other, empty string // the code
}{
	{"user", "device_revoked", "device_revoked", "device_revoked"},
	{"admin", "device_revoked", "device_revoked", "device_revoked"},
	{"device", "device_revoked", "device_revoked", "device_revoked"},
	{"password_reset", "credentials_reset", "credentials_reset", "credentials_reset"},
	{"2fa_reset", "credentials_reset", "credentials_reset", "credentials_reset"},
	{"passkey_removed", "credentials_changed", "credentials_reset", "credentials_reset"},
	{"password_change", "credentials_changed", "credentials_changed", "credentials_changed"},
	{"2fa_disable", "credentials_changed", "credentials_changed", "credentials_changed"},
	{"refresh_reuse", "token_reused", "token_reused", "token_reused"},
	{"code_reuse", "token_reused", "token_reused", "token_reused"},
}

// deletingCodes are the codes on which the app deletes its copy.
var deletingCodes = []string{"device_revoked", "credentials_reset"}

// TestDeviceRevocationSQL: every reason the database allows, with each kind
// of revoked_by, gives its code with the current and with a replaced token,
// and the conditions in queries/devices.sql agree with deviceRevocation:
// what the list calls locked, what a request for the deletion takes, and
// what a deleting act of an admin and a sign-out by the app replace.
// Counter-proofs: leave a reason out of deviceRevocation: its code is empty;
// leave one out of any of the three conditions in devices.sql: that
// statement disagrees; treat every passkey_removed as the owner's, or an
// empty revoked_by as the owner: the passkey_removed cases differ; look at
// the token before the device in RefreshDevice: the replaced token gives
// token_reused for every reason.
func TestDeviceRevocationSQL(t *testing.T) {
	f := newCopyFixture(t)
	other, err := f.st.CreateUser(f.ctx, "other", "h", true)
	if err != nil {
		t.Fatal(err)
	}
	// Every reason of the check constraint is in the table above.
	var def string
	if err := f.conn.QueryRow(f.ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = 'devices'::regclass AND conname = 'devices_revoke_reason_check'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	var allowed, listed []string
	for _, m := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(def, -1) {
		allowed = append(allowed, m[1])
	}
	for _, r := range revocations {
		listed = append(listed, r.reason)
	}
	slices.Sort(allowed)
	slices.Sort(listed)
	if !slices.Equal(allowed, listed) {
		t.Fatalf("reasons %v, the test has %v", allowed, listed)
	}

	first := f.device()
	f.worked("the first pair", first)
	cur := f.renew(first.refresh)
	f.worked("the current pair", cur)
	// revoke sets the reason past the store; the reset between two cases.
	revoke := func(reason string, by *int64) {
		t.Helper()
		f.exec(`UPDATE devices SET revoked_at = now(), revoke_reason = $1, revoked_by = $2 WHERE id = $3`, reason, by, first.id)
	}
	for _, r := range revocations {
		for _, k := range []struct {
			name string
			by   *int64
			code string
		}{{"owner", &f.alice.ID, r.owner}, {"another user", &other.ID, r.other}, {"nobody", nil, r.empty}} {
			name := r.reason + " by " + k.name
			deletes := slices.Contains(deletingCodes, k.code)
			if code, d := store.DeviceRevocationForTest(r.reason, k.name == "owner"); code != k.code || d != deletes {
				t.Errorf("%s: deviceRevocation %q %v, want %q %v", name, code, d, k.code, deletes)
			}
			revoke(r.reason, k.by)
			f.refused(name+", current token", cur.refresh, store.DeviceRevoked, k.code)
			f.refused(name+", replaced token", first.refresh, store.DeviceRevoked, k.code)

			list, err := f.st.ListDevices(f.ctx, f.alice.ID)
			if err != nil || len(list) != 1 {
				t.Fatalf("%s: list %v %v", name, list, err)
			}
			if list[0].CopyLocked == deletes || list[0].CopyDeletionRequested != (deletes && r.reason != "device") {
				t.Errorf("%s: copyLocked %v, copyDeletionRequested %v", name, list[0].CopyLocked, list[0].CopyDeletionRequested)
			}
			_, err = f.st.RevokeDevice(f.ctx, f.alice.ID, first.id, &f.alice.ID, store.DeviceRevokedByUser)
			if deletes != errors.Is(err, store.ErrNotFound) || !deletes && err != nil {
				t.Errorf("%s: a request for the deletion: %v", name, err)
			}
			replaced := func(what, want string) {
				t.Helper()
				if deletes {
					want = r.reason
				}
				if got := f.reason(first.id); got != want {
					t.Errorf("%s: reason %q after %s, want %q", name, got, what, want)
				}
			}
			replaced("the request", "user")
			revoke(r.reason, k.by)
			if n, err := f.st.RevokeUserDevices(f.ctx, f.alice.ID, &f.root.ID, store.DeviceRevokedByAdmin); err != nil || n != 0 {
				t.Fatalf("%s: revoke all: %d %v", name, n, err)
			}
			replaced("an admin's Revoke all", "admin")
			revoke(r.reason, k.by)
			ended, err := f.st.RevokeDeviceByToken(f.ctx, first.refresh, store.DeviceClientMac)
			if err != nil || ended == deletes {
				t.Errorf("%s: sign-out by the app: %v %v", name, ended, err)
			}
			replaced("the app's sign-out", "device")
		}
	}
	// A reason this version does not know has no code and only locks.
	if code, deletes := store.DeviceRevocationForTest("other", false); code != "" || deletes {
		t.Fatalf("unknown reason: %q %v", code, deletes)
	}
}

// TestDeviceLaterAct: a deleting act after a locking one changes the answer
// to the app and is counted on the entry of the act; the time of the
// sign-out stays; a locking act after a deleting one changes nothing.
// Counter-proofs: skip OverruleDeviceLocks in revokeUserDevices: every reset
// leaves credentials_changed; run it for every reason: "own password after
// the admin" turns into credentials_changed.
func TestDeviceLaterAct(t *testing.T) {
	type act func(f *copyFixture, ctx context.Context) error
	ownPassword := func(f *copyFixture, ctx context.Context) error {
		return f.st.ChangeOwnPassword(ctx, f.alice.ID, storetest.CredentialVersion(f.t, f.st, f.alice.ID), "h2", f.session)
	}
	own2FA := func(f *copyFixture, ctx context.Context) error {
		u, err := f.st.GetUserByID(f.ctx, f.alice.ID)
		if err != nil {
			return err
		}
		return f.st.DisableOwnTwoFactor(ctx, f.alice.ID, u.TwoFactorVersion, f.session)
	}
	ownPasskey := func(f *copyFixture, ctx context.Context) error {
		pk, err := f.st.ListPasskeys(f.ctx, f.alice.ID)
		if err != nil {
			return err
		}
		_, err = f.st.RemoveOwnPasskey(ctx, f.alice.ID, pk[0].ID, f.session)
		return err
	}
	adminPasskeys := func(f *copyFixture, ctx context.Context) error {
		_, err := f.st.RemovePasskeys(ctx, f.alice.ID)
		return err
	}
	revokeAll := func(f *copyFixture, ctx context.Context) error {
		_, err := f.st.RevokeUserDevices(ctx, f.alice.ID, &f.root.ID, store.DeviceRevokedByAdmin)
		return err
	}
	for _, c := range []struct {
		name          string
		first, second act
		bySecond      string // alice, root or nobody
		before, after string // the code
		copies        any    // copies_to_delete of the second act
	}{
		{"password reset", ownPassword, func(f *copyFixture, ctx context.Context) error {
			return f.st.SetUserPassword(ctx, f.alice.ID, "h3", store.PasswordReset{By: &f.root.ID})
		}, "root", "credentials_changed", "credentials_reset", 1},
		{"password reset by the command line", ownPassword, func(f *copyFixture, ctx context.Context) error {
			return f.st.SetUserPassword(ctx, f.alice.ID, "h3", store.PasswordReset{})
		}, "nobody", "credentials_changed", "credentials_reset", 1},
		{"2FA reset", own2FA, func(f *copyFixture, ctx context.Context) error {
			return f.st.ResetTwoFactor(ctx, f.alice.ID)
		}, "root", "credentials_changed", "credentials_reset", 1},
		{"passkeys removed by an admin", ownPassword, adminPasskeys, "root", "credentials_changed", "credentials_reset", 1},
		{"passkeys removed by the command line", ownPasskey, adminPasskeys, "nobody", "credentials_changed", "credentials_reset", 1},
		{"revoke all", ownPasskey, revokeAll, "root", "credentials_changed", "device_revoked", 1},
		{"own password after revoke all", revokeAll, ownPassword, "alice", "device_revoked", "device_revoked", nil},
		{"own passkey after revoke all", revokeAll, ownPasskey, "alice", "device_revoked", "device_revoked", nil},
		{"own 2FA after an admin's passkey removal", adminPasskeys, own2FA, "alice", "credentials_reset", "credentials_reset", nil},
		{"own password after own 2FA", own2FA, ownPassword, "alice", "credentials_changed", "credentials_changed", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCopyFixture(t)
			for _, k := range []string{"one", "two"} {
				if err := registerFake(t, f.st, f.alice.ID, k, "cred-"+k); err != nil {
					t.Fatal(err)
				}
			}
			d := f.device()
			as := func(who string) (context.Context, *store.AuditEntry) {
				e := storetest.Entry(store.ActorSession, "user.change")
				switch who {
				case "alice":
					e.SetUser(f.alice.ID, "alice")
				case "root":
					e.SetUser(f.root.ID, "root")
				default:
					e = storetest.Entry(store.ActorCLI, "user.change")
				}
				return store.WithAudit(f.ctx, e), e
			}
			byFirst := "root"
			if c.before == "credentials_changed" {
				byFirst = "alice"
			}
			ctx, _ := as(byFirst)
			if err := c.first(f, ctx); err != nil {
				t.Fatal(err)
			}
			f.refused("after the first act", d.refresh, store.DeviceRevoked, c.before)
			var at, then time.Time
			if err := f.conn.QueryRow(f.ctx, `SELECT revoked_at FROM devices`).Scan(&at); err != nil {
				t.Fatal(err)
			}
			ctx, e := as(c.bySecond)
			if err := c.second(f, ctx); err != nil {
				t.Fatal(err)
			}
			f.refused("after the second act", d.refresh, store.DeviceRevoked, c.after)
			if err := f.conn.QueryRow(f.ctx, `SELECT revoked_at FROM devices`).Scan(&then); err != nil || !then.Equal(at) {
				t.Fatalf("revoked at %v, then %v (%v)", at, then, err)
			}
			if e.Details["copies_to_delete"] != c.copies || e.Details["devices_revoked"] != int64(0) {
				t.Fatalf("details %v, want copies_to_delete %v", e.Details, c.copies)
			}
		})
	}
}

// TestDeviceLaterActAfterExpiry: an admin's reset and Revoke all leave a
// locked device alone whose refresh token has expired: its app cannot learn
// of a deletion any more, so the list must not say that one was requested,
// and copies_to_delete counts only the live device's copy, not the device
// without one. Counter-proofs: drop refresh_expires_at > now() from
// OverruleDeviceLocks: the expired device has the new reason, the note and a
// place in the count; return true instead of offline_copy there: the count
// is 2.
func TestDeviceLaterActAfterExpiry(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		act          func(f *copyFixture, ctx context.Context) error
	}{
		{"password reset", store.DeviceRevokedPasswordSet, func(f *copyFixture, ctx context.Context) error {
			return f.st.SetUserPassword(ctx, f.alice.ID, "h3", store.PasswordReset{By: &f.root.ID})
		}},
		{"revoke all", store.DeviceRevokedByAdmin, func(f *copyFixture, ctx context.Context) error {
			_, err := f.st.RevokeUserDevices(ctx, f.alice.ID, &f.root.ID, store.DeviceRevokedByAdmin)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newCopyFixture(t)
			live, expired, noCopy := f.device(), f.device(), f.device()
			f.exec(`UPDATE devices SET offline_copy = false WHERE id = $1`, noCopy.id)
			if err := f.st.ChangeOwnPassword(f.ctx, f.alice.ID, storetest.CredentialVersion(t, f.st, f.alice.ID), "h2", f.session); err != nil {
				t.Fatal(err)
			}
			// Signed out 10 days ago, the refresh token expired yesterday.
			f.exec(`UPDATE devices SET created_at = now() - interval '61 days', access_expires_at = now() - interval '60 days',
				revoked_at = now() - interval '10 days', refresh_expires_at = now() - interval '1 day' WHERE id = $1`, expired.id)
			e := storetest.Entry(store.ActorSession, "user.change")
			e.SetUser(f.root.ID, "root")
			if err := c.act(f, store.WithAudit(f.ctx, e)); err != nil {
				t.Fatal(err)
			}
			if got := f.reason(expired.id); got != store.DeviceRevokedPasswordOwn {
				t.Errorf("expired device: reason %q", got)
			}
			for _, d := range []pair{live, noCopy} {
				if got := f.reason(d.id); got != c.reason {
					t.Errorf("device %d: reason %q, want %q", d.id, got, c.reason)
				}
			}
			if e.Details["copies_to_delete"] != 1 {
				t.Errorf("copies_to_delete %v, want 1", e.Details["copies_to_delete"])
			}
			list, err := f.st.ListDevices(f.ctx, f.alice.ID)
			if err != nil || len(list) != 3 {
				t.Fatalf("list: %d %v", len(list), err)
			}
			for _, d := range list {
				if d.CopyLocked || d.CopyDeletionRequested != (d.ID == live.id) {
					t.Errorf("device %d (expired: %v): copyLocked %v, copyDeletionRequested %v", d.ID, d.ID == expired.id, d.CopyLocked, d.CopyDeletionRequested)
				}
			}
		})
	}
}

// TestDeviceCopyDeleteRefusals: the deletion of a copy can be requested only
// for the owner's device whose copy is locked and whose app can still learn
// it, and once; the list offers it under the same conditions, and a request
// is on record. Counter-proofs: drop d.user_id = @owner, d.offline_copy or
// d.refresh_expires_at > now() from OverruleDeviceLock: "another user's",
// "no copy" or "expired" is accepted; keep device.revoke as the action in
// RevokeDevice: no device.copy_delete entry.
func TestDeviceCopyDeleteRefusals(t *testing.T) {
	f := newCopyFixture(t)
	locked, noCopy, expired, active := f.device(), f.device(), f.device(), f.device()
	f.exec(`UPDATE devices SET offline_copy = false WHERE id = $1`, noCopy.id)
	f.exec(`UPDATE devices SET revoked_at = now(), revoke_reason = 'password_change', revoked_by = user_id WHERE id <> $1`, active.id)
	f.exec(`UPDATE devices SET created_at = now() - interval '61 days', access_expires_at = now() - interval '60 days',
		refresh_expires_at = now() - interval '1 second' WHERE id = $1`, expired.id)
	offered := func() (ids, requested []int64) {
		t.Helper()
		list, err := f.st.ListDevices(f.ctx, f.alice.ID)
		if err != nil || len(list) != 4 {
			t.Fatalf("list: %d %v", len(list), err)
		}
		for _, d := range list {
			if d.CopyLocked {
				ids = append(ids, d.ID)
			}
			if d.CopyDeletionRequested {
				requested = append(requested, d.ID)
			}
		}
		return ids, requested
	}
	if ids, req := offered(); !slices.Equal(ids, []int64{locked.id}) || req != nil {
		t.Fatalf("offered %v, requested %v", ids, req)
	}
	request := func(owner, id int64) (*store.AuditEntry, error) {
		e := storetest.Entry(store.ActorSession, "device.revoke")
		e.SetUser(f.root.ID, "root")
		_, err := f.st.RevokeDevice(store.WithAudit(f.ctx, e), owner, id, &f.root.ID, store.DeviceRevokedByAdmin)
		return e, err
	}
	for name, try := range map[string][2]int64{
		"another user's": {f.root.ID, locked.id}, "no copy": {f.alice.ID, noCopy.id}, "expired": {f.alice.ID, expired.id},
	} {
		if _, err := request(try[0], try[1]); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
		if r := f.reason(try[1]); r != "password_change" {
			t.Errorf("%s: reason %q", name, r)
		}
	}
	if n := count(t, f.conn, `SELECT count(*) FROM audit_log WHERE action IN ('device.copy_delete', 'device.revoke')`); n != 0 {
		t.Fatalf("%d entries of refused requests", n)
	}
	if _, err := request(f.alice.ID, locked.id); err != nil {
		t.Fatal(err)
	}
	if ids, req := offered(); ids != nil || !slices.Equal(req, []int64{locked.id}) {
		t.Fatalf("after the request: offered %v, requested %v", ids, req)
	}
	if _, err := request(f.alice.ID, locked.id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a second request: %v", err)
	}
	if n := count(t, f.conn, `SELECT count(*) FROM audit_log WHERE action = 'device.copy_delete' AND user_name = 'root' AND target_name = 'alice'
		AND details->>'reason' = 'admin' AND (details->>'device_id')::bigint = $1 AND details->>'device_name' = 'Mac'`, locked.id); n != 1 {
		t.Fatalf("device.copy_delete entries: %d", n)
	}
	if n := count(t, f.conn, `SELECT count(*) FROM audit_log WHERE action = 'device.revoke'`); n != 0 {
		t.Fatalf("%d device.revoke entries", n)
	}
}

// TestDeviceUserRemovedTokens: the refresh tokens of a removed user, current
// and replaced, answer user_removed until they expire; housekeeping then
// deletes them; an expired one was never kept, and nothing names the user.
// Counter-proofs: skip keepRemovedUserTokens in DeleteUser: unknown; keep
// expired tokens too: 3 rows; never delete: rows left after housekeeping.
func TestDeviceUserRemovedTokens(t *testing.T) {
	f := newCopyFixture(t)
	first := f.device()
	cur := f.renew(first.refresh)
	old := f.device()
	f.exec(`UPDATE device_refresh_tokens SET created_at = now() - interval '61 days', expires_at = now() - interval '1 second' WHERE device_id = $1`, old.id)
	if err := f.st.DeleteUser(f.ctx, f.alice.ID); err != nil {
		t.Fatal(err)
	}
	f.refused("the current token", cur.refresh, store.DeviceUserRemoved, store.DeviceCodeUserRemoved)
	f.refused("a replaced token", first.refresh, store.DeviceUserRemoved, store.DeviceCodeUserRemoved)
	f.refused("an expired token", old.refresh, store.DeviceUnknown, store.DeviceCodeTokenUnknown)
	f.refused("no token", randomHash(t), store.DeviceUnknown, store.DeviceCodeTokenUnknown)
	if n := count(t, f.conn, `SELECT count(*) FROM removed_user_tokens`); n != 2 {
		t.Fatalf("%d tokens kept, want 2", n)
	}
	if n := count(t, f.conn, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'removed_user_tokens' AND column_name NOT IN ('hash', 'expires_at')`); n != 0 {
		t.Fatal("removed_user_tokens has another column")
	}
	f.exec(`UPDATE removed_user_tokens SET expires_at = now() - interval '1 second' WHERE hash = $1`, first.refresh)
	f.refused("a token after its expiry", first.refresh, store.DeviceUnknown, store.DeviceCodeTokenUnknown)
	if _, err := f.st.DeleteExpiredDeviceSignIns(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.conn, `SELECT count(*) FROM removed_user_tokens WHERE hash = $1`, cur.refresh); n != 1 {
		t.Fatal("housekeeping deleted a token that has not expired")
	}
	if n := count(t, f.conn, `SELECT count(*) FROM removed_user_tokens`); n != 1 {
		t.Fatalf("%d tokens after housekeeping, want 1", n)
	}
}

// TestDeviceUserRemovedDuringRefresh: the removal waits for a refresh that
// holds the device row, and keeps the token that refresh issued. Counter-
// proof: skip LockUserDevices in keepRemovedUserTokens: the new token is
// unknown.
func TestDeviceUserRemovedDuringRefresh(t *testing.T) {
	f := newCopyFixture(t)
	first := f.device()
	removed := make(chan error, 1)
	watch := connect(t, f.url)
	g, next := f.refresh(first.refresh, func(x *store.DeviceRefresh) {
		x.AfterLock = func() {
			go func() { removed <- f.st.DeleteUser(f.ctx, f.alice.ID) }()
			waitForLockWait(t, watch, removed)
		}
	})
	if g.Outcome != "" {
		t.Fatalf("refresh: %+v", g)
	}
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	f.refused("the token issued meanwhile", next.refresh, store.DeviceUserRemoved, store.DeviceCodeUserRemoved)
	f.refused("the token presented", first.refresh, store.DeviceUserRemoved, store.DeviceCodeUserRemoved)
}

// TestDeviceRevokedLongAgo: a device revoked 31 days ago whose refresh token
// lives is kept, so its app learns the reason; the list shows it only with a
// copy that is locked or to be deleted. Counter-proofs: delete revoked devices
// after 30 days again (DeleteOldDevices): unknown; list by the 30 days alone:
// the locked one is missing; list every device: the one without a copy and
// the one the app signed out are there.
func TestDeviceRevokedLongAgo(t *testing.T) {
	f := newCopyFixture(t)
	locked, requested, signedOut, noCopy := f.device(), f.device(), f.device(), f.device()
	revoke := func(id int64, reason string) {
		t.Helper()
		f.exec(`UPDATE devices SET revoked_at = now() - interval '31 days', revoke_reason = $1, revoked_by = user_id WHERE id = $2`, reason, id)
	}
	f.exec(`UPDATE devices SET created_at = now() - interval '40 days', refresh_expires_at = now() + interval '1 day'`)
	revoke(locked.id, "password_change")
	revoke(requested.id, "user")
	revoke(signedOut.id, "device")
	revoke(noCopy.id, "password_change")
	f.exec(`UPDATE devices SET offline_copy = false WHERE id = $1`, noCopy.id)
	if n, err := f.st.DeleteExpiredDeviceSignIns(f.ctx); err != nil || n != 0 {
		t.Fatalf("housekeeping: %d %v", n, err)
	}
	listed := func() []int64 {
		t.Helper()
		list, err := f.st.ListDevices(f.ctx, f.alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, d := range list {
			ids = append(ids, d.ID)
		}
		slices.Sort(ids)
		return ids
	}
	if ids := listed(); !slices.Equal(ids, []int64{locked.id, requested.id}) {
		t.Fatalf("listed %v, want %d and %d", ids, locked.id, requested.id)
	}
	f.refused("own password change", locked.refresh, store.DeviceRevoked, store.DeviceCodeCredentialsChanged)
	f.refused("revoked by the user", requested.refresh, store.DeviceRevoked, store.DeviceCodeRevoked)
	f.refused("signed out by the app", signedOut.refresh, store.DeviceRevoked, store.DeviceCodeRevoked)

	// The request for the deletion still works, and stays on the list.
	if _, err := f.st.RevokeDevice(f.ctx, f.alice.ID, locked.id, &f.alice.ID, store.DeviceRevokedByUser); err != nil {
		t.Fatal(err)
	}
	if ids := listed(); !slices.Equal(ids, []int64{locked.id, requested.id}) {
		t.Fatalf("listed after the request: %v", ids)
	}
	f.refused("after the request", locked.refresh, store.DeviceRevoked, store.DeviceCodeRevoked)

	// With the refresh token all of them go.
	f.exec(`UPDATE devices SET access_expires_at = now() - interval '1 hour', refresh_expires_at = now() - interval '1 second'`)
	if ids := listed(); ids != nil {
		t.Fatalf("listed after the expiry: %v", ids)
	}
	if n, err := f.st.DeleteExpiredDeviceSignIns(f.ctx); err != nil || n != 4 {
		t.Fatalf("housekeeping after the expiry: %d %v", n, err)
	}
}

// TestDeviceCopiesMigration: 00062 leaves the pairs issued before it on the
// strict rule, and Down and Up again work with data. Counter-proof: default
// access_unused to true: the old device has it.
func TestDeviceCopiesMigration(t *testing.T) {
	f := newCopyFixture(t)
	first := f.device()
	cur := f.renew(first.refresh)
	f.exec(`INSERT INTO removed_user_tokens (hash, expires_at) VALUES ($1, now())`, randomHash(t))
	migrateDownTo(t, f.st, "00062_device_copies")
	if n := count(t, f.conn, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'removed_user_tokens' OR column_name IN ('replaces', 'access_unused')`); n != 0 {
		t.Fatalf("%d columns left", n)
	}
	if _, err := f.st.Migrate(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.conn, `SELECT count(*) FROM devices d JOIN device_refresh_tokens t ON t.device_id = d.id
		WHERE NOT d.access_unused AND t.replaces IS NULL`); n != 2 {
		t.Fatalf("%d old tokens on the strict rule, want 2", n)
	}
	f.worked("the current pair", cur)
	f.refused("the replaced token", first.refresh, store.DeviceReused, store.DeviceCodeTokenReused)
	if _, err := f.conn.Exec(f.ctx, `INSERT INTO removed_user_tokens (hash, expires_at) VALUES ('\x00', now())`); err == nil || !strings.Contains(err.Error(), "23514") {
		t.Fatalf("a short hash: %v", err)
	}
}
