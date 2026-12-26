package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// Device revokes and the users lock order (pklnx/archivum#199). Each test
// runs two real store calls against each other: T1 on a store whose query
// hook pauses it once (it closes held and blocks on release), T2 on the
// same store from a goroutine, started only after held. The test waits
// until T2 waits for a lock (pg_stat_activity), then releases T1. Both
// calls must end without an error (PostgreSQL picks the deadlock victim,
// so no side may fail), with the devices revoked as asked and exactly one
// audit entry per transaction with the details the store writes.

// pauseRule says where T1 pauses: at the first statement that matches, or
// (after) at the next statement T1 starts after it, whatever that is.
type pauseRule struct {
	after bool
	match func(sql string, args []any) bool
}

// stmt matches the query name with id at argument position pos.
func stmt(name string, pos int, id int64) func(string, []any) bool {
	return func(sql string, args []any) bool {
		return strings.Contains(sql, "-- name: "+name+" ") && len(args) > pos && args[pos] == any(id)
	}
}

// at pauses T1 at the statement name with id at argument pos.
func at(name string, pos int, id int64) pauseRule { return pauseRule{match: stmt(name, pos, id)} }

// afterFirstUserLock pauses T1 between its two user-row locks: at the
// statement it starts after its first user-row lock, LockUser of the owner
// (argument 0) or KeyShareUser of the actor (argument 0). Without the
// actor's lock (the code before #199) that statement is T1's first data
// statement, so T1 holds exactly one user row while T2 runs either way.
func afterFirstUserLock(owner, actor int64) pauseRule {
	lockOwner, shareActor := stmt("LockUser", 0, owner), stmt("KeyShareUser", 0, actor)
	return pauseRule{after: true, match: func(sql string, args []any) bool {
		return lockOwner(sql, args) || shareActor(sql, args)
	}}
}

type lockFixture struct {
	t      *testing.T
	ctx    context.Context
	st     *store.Store // setup, without the hook
	traced *store.Store // T1 and T2
	conn   *pgx.Conn

	mu      sync.Mutex
	rule    *pauseRule
	armed   bool
	fired   bool
	held    chan struct{}
	release chan struct{}
	once    sync.Once
	mark    int64 // the last audit entry before the run
}

func newLockFixture(t *testing.T) *lockFixture {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	return newLockFixtureOn(t, st, url)
}

// newLockFixtureOn is a lock fixture on the database of st at url, set up
// by another fixture.
func newLockFixtureOn(t *testing.T, st *store.Store, url string) *lockFixture {
	t.Helper()
	f := &lockFixture{t: t, ctx: context.Background(), st: st, conn: connect(t, url),
		held: make(chan struct{}), release: make(chan struct{})}
	traced, err := store.Open(f.ctx, url, store.WithQueryStartArgsHook(f.hook))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	t.Cleanup(f.open) // runs first: a failed test never leaves T1 paused
	f.traced = traced
	return f
}

func (f *lockFixture) open() { f.once.Do(func() { close(f.release) }) }

func (f *lockFixture) hook(sql string, args []any) {
	f.mu.Lock()
	fire := false
	if r := f.rule; r != nil && !f.fired {
		switch {
		case f.armed:
			fire = true
		case r.match(sql, args):
			f.armed = r.after
			fire = !r.after
		}
		f.fired = fire
	}
	f.mu.Unlock()
	if fire {
		close(f.held)
		<-f.release
	}
}

func (f *lockFixture) user(name string, admin bool) *store.User {
	f.t.Helper()
	u, err := f.st.CreateUser(f.ctx, name, "h", admin)
	if err != nil {
		f.t.Fatal(err)
	}
	return u
}

// device signs in an active device of u and returns its id.
func (f *lockFixture) device(u *store.User) int64 {
	f.t.Helper()
	g := exchange(f.t, f.st, confirm(f.t, f.st, u.ID, testSession(f.t, f.st, u.ID)))
	if g.Outcome != "" || g.Device == nil {
		f.t.Fatalf("device of %s: %q", u.Name, g.Outcome)
	}
	return g.Device.ID
}

// entry is a session entry of actor about target.
func (f *lockFixture) entry(action string, actor, target *store.User) *store.AuditEntry {
	e := storetest.Entry(store.ActorSession, action)
	e.SetUser(actor.ID, actor.Name)
	e.SetTarget(store.TargetUser, strconv.FormatInt(target.ID, 10), target.Name)
	return e
}

// lockOp is one side of a test: the call, the device it must leave
// revoked (0 for none) and its audit entry ("" for none).
type lockOp struct {
	call   func() error
	device int64
	by     *store.User
	reason string
	audit  string
}

func auditLine(action string, target *store.User, details map[string]any) string {
	b, err := json.Marshal(details)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%s %d %s", action, target.ID, b)
}

// revoke is RevokeDevice of owner's device by by.
func (f *lockFixture) revoke(owner, by *store.User, device int64) lockOp {
	reason := store.DeviceRevokedByAdmin
	if owner.ID == by.ID {
		reason = store.DeviceRevokedByUser
	}
	e := f.entry("device.revoke", by, owner)
	return lockOp{
		call: func() error {
			_, err := f.traced.RevokeDevice(store.WithAudit(f.ctx, e), owner.ID, device, &by.ID, reason)
			return err
		},
		device: device, by: by, reason: reason,
		audit: auditLine("device.revoke", owner, map[string]any{"device_id": device, "device_name": "Mac", "reason": reason}),
	}
}

// revokeAll is an admin's RevokeUserDevices of owner, whose one device is
// device, with the entry the web handler writes.
func (f *lockFixture) revokeAll(owner, by *store.User, device int64) lockOp {
	e := f.entry("device.revoke", by, owner)
	e.Detail("reason", store.DeviceRevokedByAdmin)
	return lockOp{
		call: func() error {
			_, err := f.traced.RevokeUserDevices(store.WithAudit(f.ctx, e), owner.ID, &by.ID, store.DeviceRevokedByAdmin)
			return err
		},
		device: device, by: by, reason: store.DeviceRevokedByAdmin,
		audit: auditLine("device.revoke", owner, map[string]any{"reason": "admin", "devices_revoked": 1}),
	}
}

// lockUser is SetUserLocked(u, true) by by.
func (f *lockFixture) lockUser(u, by *store.User) lockOp {
	e := f.entry("user.change", by, u)
	return lockOp{
		call:  func() error { return f.traced.SetUserLocked(store.WithAudit(f.ctx, e), u.ID, true) },
		audit: auditLine("user.change", u, map[string]any{}),
	}
}

func (f *lockFixture) lastAudit() int64 {
	return count(f.t, f.conn, `SELECT coalesce(max(id), 0) FROM audit_log`)
}

// run pauses T1 by rule, starts T2 once T1 is paused, waits until a
// statement waits for a lock, releases T1 and returns both results.
func (f *lockFixture) run(rule pauseRule, t1, t2 func() error) (err1, err2 error) {
	f.t.Helper()
	f.mark = f.lastAudit()
	f.mu.Lock()
	f.rule = &rule
	f.mu.Unlock()
	done1, done2 := make(chan error, 1), make(chan error, 1)
	go func() { done1 <- t1() }()
	select {
	case <-f.held:
	case err := <-done1:
		f.t.Fatalf("T1 ended before its pause point: %v", err)
	case <-time.After(testwait.Limit(f.t)):
		f.t.Fatal("waiting for T1's pause point")
	}
	go func() { done2 <- t2() }()
	waitForLockWait(f.t, f.conn, done2)
	f.open()
	return recvErr(f.t, done1, "T1"), recvErr(f.t, done2, "T2")
}

func recvErr(t *testing.T, c <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(testwait.Limit(t)):
		t.Fatalf("waiting for %s", what)
		return nil
	}
}

// noError fails on err, naming a deadlock (40P01) as such.
func noError(t *testing.T, what string, err error) {
	t.Helper()
	var pg *pgconn.PgError
	switch {
	case err == nil:
	case errors.As(err, &pg) && pg.Code == "40P01":
		t.Errorf("%s: deadlock (40P01): %v", what, err)
	default:
		t.Errorf("%s: %v", what, err)
	}
}

// wantRevoked checks that op's device is revoked by op.by with op.reason.
func (f *lockFixture) wantRevoked(name string, op lockOp) {
	f.t.Helper()
	if op.device == 0 {
		return
	}
	var by *int64
	var reason *string
	if err := f.conn.QueryRow(f.ctx, `SELECT revoked_by, revoke_reason FROM devices WHERE id = $1`, op.device).Scan(&by, &reason); err != nil {
		f.t.Fatalf("%s: device %d: %v", name, op.device, err)
	}
	if by == nil || *by != op.by.ID || reason == nil || *reason != op.reason {
		f.t.Errorf("%s: device %d revoked by %v reason %v, want %d %q", name, op.device, by, reason, op.by.ID, op.reason)
	}
}

// wantAudit checks the entries written since the run against want, in any
// order: exactly one per transaction that writes one.
func (f *lockFixture) wantAudit(want ...string) {
	f.t.Helper()
	rows, err := f.conn.Query(f.ctx, `SELECT action, target_id, details FROM audit_log WHERE id > $1`, f.mark)
	if err != nil {
		f.t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
		var action string
		var target *string
		var raw []byte
		if err := r.Scan(&action, &target, &raw); err != nil {
			return "", err
		}
		var d map[string]any
		if err := json.Unmarshal(raw, &d); err != nil {
			return "", err
		}
		b, err := json.Marshal(d)
		tid := "-"
		if target != nil {
			tid = *target
		}
		return fmt.Sprintf("%s %s %s", action, tid, b), err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	want = slices.DeleteFunc(slices.Clone(want), func(s string) bool { return s == "" })
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		f.t.Errorf("audit entries\n got %q\nwant %q", got, want)
	}
}

// both runs t1 against t2 and checks that both complete with their
// devices revoked and their entries written.
func (f *lockFixture) both(rule pauseRule, t1, t2 lockOp) {
	f.t.Helper()
	err1, err2 := f.run(rule, t1.call, t2.call)
	noError(f.t, "T1", err1)
	noError(f.t, "T2", err2)
	f.wantRevoked("T1", t1)
	f.wantRevoked("T2", t2)
	f.wantAudit(t1.audit, t2.audit)
}

// lockUsers are the plain user X (the lowest id) and the admins A and B
// (A < B), each with one active device.
type lockUsers struct {
	x, a, b    *store.User
	dx, da, db int64
}

func (f *lockFixture) users() lockUsers {
	f.t.Helper()
	var u lockUsers
	u.x, u.a, u.b = f.user("xaver", false), f.user("anna", true), f.user("bert", true)
	if u.x.ID >= u.a.ID || u.a.ID >= u.b.ID {
		f.t.Fatalf("ids x %d a %d b %d, want x < a < b", u.x.ID, u.a.ID, u.b.ID)
	}
	u.dx, u.da, u.db = f.device(u.x), f.device(u.a), f.device(u.b)
	return u
}

// TestDeviceLockMutual (cases 1a–3b): two admins act on each other's
// devices at once, single revokes and revoke-alls in every mix. T1 pauses
// between its two user-row locks; T2 then waits for the first row of the
// users lock order, holding nothing, and both complete. Before #199 each
// locked the owner FOR UPDATE and took the actor's KEY SHARE through the
// revoked_by foreign key afterwards: one side ended in 40P01.
// Counter-proofs: lockOwnerAndActor without the actor's lock (old order)
// and with the actor always first: every case ends in 40P01.
func TestDeviceLockMutual(t *testing.T) {
	for _, c := range []struct {
		name   string
		t1, t2 func(f *lockFixture, u lockUsers) lockOp
		rule   func(u lockUsers) pauseRule
	}{
		{"1a revoke B by A against revoke A by B",
			func(f *lockFixture, u lockUsers) lockOp { return f.revoke(u.b, u.a, u.db) },
			func(f *lockFixture, u lockUsers) lockOp { return f.revoke(u.a, u.b, u.da) },
			func(u lockUsers) pauseRule { return afterFirstUserLock(u.b.ID, u.a.ID) }},
		{"1b revoke A by B against revoke B by A",
			func(f *lockFixture, u lockUsers) lockOp { return f.revoke(u.a, u.b, u.da) },
			func(f *lockFixture, u lockUsers) lockOp { return f.revoke(u.b, u.a, u.db) },
			func(u lockUsers) pauseRule { return afterFirstUserLock(u.a.ID, u.b.ID) }},
		{"2 revoke-all B by A against revoke-all A by B",
			func(f *lockFixture, u lockUsers) lockOp { return f.revokeAll(u.b, u.a, u.db) },
			func(f *lockFixture, u lockUsers) lockOp { return f.revokeAll(u.a, u.b, u.da) },
			func(u lockUsers) pauseRule { return afterFirstUserLock(u.b.ID, u.a.ID) }},
		{"3a revoke B by A against revoke-all A by B",
			func(f *lockFixture, u lockUsers) lockOp { return f.revoke(u.b, u.a, u.db) },
			func(f *lockFixture, u lockUsers) lockOp { return f.revokeAll(u.a, u.b, u.da) },
			func(u lockUsers) pauseRule { return afterFirstUserLock(u.b.ID, u.a.ID) }},
		{"3b revoke-all B by A against revoke A by B",
			func(f *lockFixture, u lockUsers) lockOp { return f.revokeAll(u.b, u.a, u.db) },
			func(f *lockFixture, u lockUsers) lockOp { return f.revoke(u.a, u.b, u.da) },
			func(u lockUsers) pauseRule { return afterFirstUserLock(u.b.ID, u.a.ID) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLockFixture(t)
			u := f.users()
			f.both(c.rule(u), c.t1(f, u), c.t2(f, u))
		})
	}
}

// TestDeviceLockHooks (cases 4a–4c): an admin's hook that signs B's
// devices out (password reset with API keys, 2FA reset, passkey removal)
// against B acting on A's devices. Counter-proofs: old order, actor
// always first, and each hook reverted to lockUser: its case ends in
// 40P01.
func TestDeviceLockHooks(t *testing.T) {
	for _, c := range []struct {
		name string
		t1   func(f *lockFixture, u lockUsers) lockOp
		t2   func(f *lockFixture, u lockUsers) lockOp
	}{
		{"4a password reset of B by A against revoke A by B",
			func(f *lockFixture, u lockUsers) lockOp {
				if _, err := f.st.CreateAPIKey(f.ctx, u.b.ID, storetest.CredentialVersion(t, f.st, u.b.ID), store.NewAPIKey{Hash: randomHash(f.t), Hint: "abcd", Name: "k", Scopes: []string{"read"}}); err != nil {
					f.t.Fatal(err)
				}
				e := f.entry("user.password_set", u.a, u.b)
				return lockOp{
					call: func() error {
						return f.traced.SetUserPassword(store.WithAudit(f.ctx, e), u.b.ID, "h2", store.PasswordReset{RevokeAPIKeys: true, By: &u.a.ID})
					},
					device: u.db, by: u.a, reason: store.DeviceRevokedPasswordSet,
					audit: auditLine("user.password_set", u.b, map[string]any{"api_keys_revoked": 1, "devices_revoked": 1}),
				}
			},
			func(f *lockFixture, u lockUsers) lockOp { return f.revoke(u.a, u.b, u.da) }},
		{"4b 2FA reset of B by A against revoke-all A by B",
			func(f *lockFixture, u lockUsers) lockOp {
				e := f.entry("user.2fa_reset", u.a, u.b)
				return lockOp{
					call:   func() error { return f.traced.ResetTwoFactor(store.WithAudit(f.ctx, e), u.b.ID) },
					device: u.db, by: u.a, reason: store.DeviceRevoked2FAReset,
					audit: auditLine("user.2fa_reset", u.b, map[string]any{"devices_revoked": 1}),
				}
			},
			func(f *lockFixture, u lockUsers) lockOp { return f.revokeAll(u.a, u.b, u.da) }},
		{"4c passkey removal of B by A against revoke A by B",
			func(f *lockFixture, u lockUsers) lockOp {
				if err := registerFake(f.t, f.st, u.b.ID, "key", "cred-b"); err != nil {
					f.t.Fatal(err)
				}
				e := f.entry("user.passkeys_removed", u.a, u.b)
				return lockOp{
					call: func() error {
						_, err := f.traced.RemovePasskeys(store.WithAudit(f.ctx, e), u.b.ID)
						return err
					},
					device: u.db, by: u.a, reason: store.DeviceRevokedPasskey,
					audit: auditLine("user.passkeys_removed", u.b, map[string]any{"count": 1, "devices_revoked": 1}),
				}
			},
			func(f *lockFixture, u lockUsers) lockOp { return f.revoke(u.a, u.b, u.da) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLockFixture(t)
			u := f.users()
			f.both(afterFirstUserLock(u.b.ID, u.a.ID), c.t1(f, u), c.t2(f, u))
		})
	}
}

// TestDeviceLockKeepAnAdmin (cases 5a, 5b; the issue's case): admin B
// locks or removes X while admin A signs X's devices out. B's transaction
// pauses after keepAnAdmin locked the admins, before X's row; A's revoke
// then waits for A's row before it holds X's, and both complete. In 5c X
// is a locked admin (with a lower id than A): it ranks with the other
// users, behind A. Counter-proofs: old order and plain id order (X has
// the lowest id): 40P01 in 5a and 5b; the rank without "locked_at IS
// NULL" (ORDER BY is_admin DESC, id): 40P01 in 5c.
func TestDeviceLockKeepAnAdmin(t *testing.T) {
	t.Run("5a lock X by B against revoke-all X by A", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.users()
		t1, t2 := f.lockUser(u.x, u.b), f.revokeAll(u.x, u.a, u.dx)
		f.both(at("SetUserLocked", 0, u.x.ID), t1, t2)
		if n := count(t, f.conn, `SELECT count(*) FROM users WHERE id = $1 AND locked_at IS NOT NULL`, u.x.ID); n != 1 {
			t.Error("X is not locked")
		}
	})
	t.Run("5c lock the locked admin X by B against revoke-all X by A", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.users()
		if err := f.st.SetUserAdmin(f.ctx, u.x.ID, true); err != nil {
			t.Fatal(err)
		}
		if err := f.st.SetUserLocked(f.ctx, u.x.ID, true); err != nil {
			t.Fatal(err)
		}
		t1, t2 := f.lockUser(u.x, u.b), f.revokeAll(u.x, u.a, u.dx)
		f.both(at("SetUserLocked", 0, u.x.ID), t1, t2)
		if n := count(t, f.conn, `SELECT count(*) FROM users WHERE id = $1 AND is_admin AND locked_at IS NOT NULL`, u.x.ID); n != 1 {
			t.Error("X is not a locked admin")
		}
	})
	t.Run("5b remove X by B against revoke X by A", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.users()
		e := f.entry("user.remove", u.b, u.x)
		t2 := f.revoke(u.x, u.a, u.dx)
		err1, err2 := f.run(at("LockUser", 0, u.x.ID),
			func() error { return f.traced.DeleteUser(store.WithAudit(f.ctx, e), u.x.ID) }, t2.call)
		noError(t, "T1", err1)
		var pg *pgconn.PgError
		if errors.As(err2, &pg) && pg.Code == "40P01" {
			t.Errorf("T2: deadlock (40P01): %v", err2)
		} else if !errors.Is(err2, store.ErrNotFound) {
			t.Errorf("T2: %v, want ErrNotFound (the device went with X)", err2)
		}
		if n := count(t, f.conn, `SELECT count(*) FROM users WHERE id = $1`, u.x.ID); n != 0 {
			t.Error("X is still there")
		}
		f.wantAudit(auditLine("user.remove", u.x, map[string]any{"api_keys_removed": 0, "devices_removed": 1, "shares_removed": 0}))
	})
}

// TestDeviceLockOwnRevoke (case 6): X's own revoke while an admin's
// revoke-all of X holds both rows. The own revoke locks only X's row and
// waits for it; it then finds the device revoked (ErrNotFound, no entry).
// Counter-proof: skip lockUser on the self path: the own revoke locks the
// device row first and waits for X's row through the foreign key, and the
// revoke-all's device update deadlocks with it (40P01).
func TestDeviceLockOwnRevoke(t *testing.T) {
	f := newLockFixture(t)
	u := f.users()
	t1, t2 := f.revokeAll(u.x, u.a, u.dx), f.revoke(u.x, u.x, u.dx)
	err1, err2 := f.run(at("RevokeUserDevices", 2, u.x.ID), t1.call, t2.call)
	noError(t, "T1", err1)
	var pg *pgconn.PgError
	if errors.As(err2, &pg) && pg.Code == "40P01" {
		t.Errorf("T2: deadlock (40P01): %v", err2)
	} else if !errors.Is(err2, store.ErrNotFound) {
		t.Errorf("T2: %v, want ErrNotFound (revoked already)", err2)
	}
	f.wantRevoked("T1", t1)
	f.wantAudit(t1.audit)
}

// TestDeviceLockActiveAdminsOrder (case 7): LockActiveAdmins locks the
// admins in id order. O's row is updated last, so that its live tuple lies
// behind A's and B's and an unordered scan meets A first (asserted). T1,
// A's revoke of O's device, pauses after O's row; B's lock of X then waits
// at O holding nothing, and both complete. Counter-proofs: drop ORDER BY
// id from LockActiveAdmins (the scan locks A and B, then waits at O, and
// T1's KEY SHARE of A closes the cycle) and actor always first: 40P01.
func TestDeviceLockActiveAdminsOrder(t *testing.T) {
	f := newLockFixture(t)
	x, o, a, b := f.user("xaver", false), f.user("otto", true), f.user("anna", true), f.user("bert", true)
	if x.ID >= o.ID || o.ID >= a.ID || a.ID >= b.ID {
		t.Fatalf("ids x %d o %d a %d b %d, want x < o < a < b", x.ID, o.ID, a.ID, b.ID)
	}
	do := f.device(o)
	// RecordLogin's statement: the new version of O's row goes behind A's.
	if _, err := f.conn.Exec(f.ctx, `UPDATE users SET last_login_at = now() WHERE id = $1`, o.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := f.conn.Query(f.ctx, `SELECT id FROM users WHERE is_admin AND locked_at IS NULL`)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	if ia, io := slices.Index(scan, a.ID), slices.Index(scan, o.ID); ia < 0 || io < 0 || ia > io {
		t.Fatalf("precondition: the unordered scan meets %v, want A (%d) before O (%d)", scan, a.ID, o.ID)
	}
	t1, t2 := f.revoke(o, a, do), f.lockUser(x, b)
	f.both(afterFirstUserLock(o.ID, a.ID), t1, t2)
	if n := count(t, f.conn, `SELECT count(*) FROM users WHERE id = $1 AND locked_at IS NOT NULL`, x.ID); n != 1 {
		t.Error("X is not locked")
	}
}
