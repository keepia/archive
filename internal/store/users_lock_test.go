package store_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Group changes (pklnx/archivum#208) and API key revokes (#209) in the
// users lock order (lockOwnerAndActor, #199). Same harness as
// devices_lock_test.go: T1 pauses at a statement, T2 runs until it waits
// for a lock, then T1 goes on. PostgreSQL picks the deadlock victim, so a
// case checks both sides.

// groupUsers are the plain user X (the lowest id) and the admins A and B
// (A < B), and a second group G.
type groupUsers struct {
	x, a, b *store.User
	g       *store.Group
}

func (f *lockFixture) groupUsers() groupUsers {
	f.t.Helper()
	var u groupUsers
	u.x, u.a, u.b = f.user("xaver", false), f.user("anna", true), f.user("bert", true)
	if u.x.ID >= u.a.ID || u.a.ID >= u.b.ID {
		f.t.Fatalf("ids x %d a %d b %d, want x < a < b", u.x.ID, u.a.ID, u.b.ID)
	}
	g, err := f.st.CreateGroup(f.ctx, "G")
	if err != nil {
		f.t.Fatal(err)
	}
	u.g = g
	return u
}

// move is SetUserGroup(u, g) by by.
func (f *lockFixture) move(u, by *store.User, g int64) func() error {
	e := f.entry("user.group_change", by, u)
	return func() error {
		_, err := f.traced.SetUserGroup(store.WithAudit(f.ctx, e), u.ID, g)
		return err
	}
}

// remove is DeleteUser(u) by by.
func (f *lockFixture) remove(u, by *store.User) func() error {
	e := f.entry("user.remove", by, u)
	return func() error { return f.traced.DeleteUser(store.WithAudit(f.ctx, e), u.ID) }
}

// apiKey creates an active key of u and returns its id.
func (f *lockFixture) apiKey(u *store.User) int64 {
	f.t.Helper()
	k, err := f.st.CreateAPIKey(f.ctx, u.ID, storetest.CredentialVersion(f.t, f.st, u.ID), store.NewAPIKey{Hash: randomHash(f.t), Hint: "abcd", Name: "k", Scopes: []string{"read"}})
	if err != nil {
		f.t.Fatal(err)
	}
	return k.ID
}

// revokeKey is RevokeAPIKey(id) by by: owner set for the own-key path,
// nil for the admin path.
func (f *lockFixture) revokeKey(id int64, owner *int64, by, target *store.User) func() error {
	e := f.entry("api_key.revoke", by, target)
	return func() error {
		_, err := f.traced.RevokeAPIKey(store.WithAudit(f.ctx, e), id, owner, &by.ID)
		return err
	}
}

// passwordReset is SetUserPassword(u) by by, revoking u's API keys.
func (f *lockFixture) passwordReset(u, by *store.User) func() error {
	e := f.entry("user.password_set", by, u)
	return func() error {
		return f.traced.SetUserPassword(store.WithAudit(f.ctx, e), u.ID, "h2", store.PasswordReset{RevokeAPIKeys: true, By: &by.ID})
	}
}

// notFound checks that err is ErrNotFound, naming a deadlock as such.
func notFound(t *testing.T, what string, err error) {
	t.Helper()
	var pg *pgconn.PgError
	switch {
	case errors.As(err, &pg) && pg.Code == "40P01":
		t.Errorf("%s: deadlock (40P01): %v", what, err)
	case !errors.Is(err, store.ErrNotFound):
		t.Errorf("%s: %v, want ErrNotFound", what, err)
	}
}

// wantGroup checks u's group.
func (f *lockFixture) wantGroup(u *store.User, g int64) {
	f.t.Helper()
	if n := count(f.t, f.conn, `SELECT count(*) FROM users WHERE id = $1 AND group_id = $2`, u.ID, g); n != 1 {
		f.t.Errorf("%s is not in group %d", u.Name, g)
	}
}

// wantLocked checks that u is locked.
func (f *lockFixture) wantLocked(u *store.User) {
	f.t.Helper()
	if n := count(f.t, f.conn, `SELECT count(*) FROM users WHERE id = $1 AND locked_at IS NOT NULL`, u.ID); n != 1 {
		f.t.Errorf("%s is not locked", u.Name)
	}
}

// wantGone checks that u is removed.
func (f *lockFixture) wantGone(u *store.User) {
	f.t.Helper()
	if n := count(f.t, f.conn, `SELECT count(*) FROM users WHERE id = $1`, u.ID); n != 0 {
		f.t.Errorf("%s is still there", u.Name)
	}
}

// wantKeyRevokedBy checks that key id is revoked by by.
func (f *lockFixture) wantKeyRevokedBy(id int64, by *store.User) {
	f.t.Helper()
	if n := count(f.t, f.conn, `SELECT count(*) FROM api_keys WHERE id = $1 AND revoked_at IS NOT NULL AND revoked_by = $2`, id, by.ID); n != 1 {
		f.t.Errorf("key %d is not revoked by %s", id, by.Name)
	}
}

// TestGroupChangeLock (G1–G4): SetUserGroup locks the moved user and the
// acting admin in the users lock order. Before #208 it took them in plain
// id order: with the plain user X below admin A it held X and asked for
// A, while keepAnAdmin (another admin locking or removing X) held the
// admins and waited for X: 40P01 in G1, G2 and G3.
// Counter-proofs: the old id-order lockActor: G1, G2, G3 fail; the actor
// always first: G4 fails; lockUser alone (no actor lock): G2, G3 fail.
func TestGroupChangeLock(t *testing.T) {
	t.Run("G1 move X by A against lock X by B", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.groupUsers()
		err1, err2 := f.run(afterFirstUserLock(u.x.ID, u.a.ID), f.move(u.x, u.a, u.g.ID), f.lockUser(u.x, u.b).call)
		noError(t, "T1", err1)
		noError(t, "T2", err2)
		f.wantGroup(u.x, u.g.ID)
		f.wantLocked(u.x)
	})
	t.Run("G2 remove X by B against move X by A", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.groupUsers()
		err1, err2 := f.run(at("LockUser", 0, u.x.ID), f.remove(u.x, u.b), f.move(u.x, u.a, u.g.ID))
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
		f.wantGone(u.x)
		f.wantAudit(auditLine("user.remove", u.x, map[string]any{"api_keys_removed": 0, "devices_removed": 0, "shares_removed": 0}))
	})
	t.Run("G3 move an auditor with a grant against lock of the auditor", func(t *testing.T) {
		af := newAuditorFixture(t)
		grant := af.grant(store.NewGrant{})
		f := newLockFixtureOn(t, af.st, af.url)
		// The mover: an admin with a higher id than the auditor, so that
		// plain id order takes the auditor first.
		zed, err := af.st.CreateUserInGroup(af.ctx, store.NewUser{Name: "zed", PasswordHash: "h", Admin: true, GroupID: af.a.ID})
		if err != nil {
			t.Fatal(err)
		}
		if zed.ID <= af.auda.ID {
			t.Fatalf("ids auda %d zed %d, want auda < zed", af.auda.ID, zed.ID)
		}
		err1, err2 := f.run(afterFirstUserLock(af.auda.ID, zed.ID), f.move(af.auda, zed, af.b.ID), f.lockUser(af.auda, af.root).call)
		noError(t, "T1", err1)
		noError(t, "T2", err2)
		f.wantGroup(af.auda, af.b.ID)
		f.wantLocked(af.auda)
		if n := count(t, f.conn, `SELECT count(*) FROM auditor_grants WHERE id = $1 AND revoked_by = $2`, grant, zed.ID); n != 1 {
			t.Errorf("grant %d is not revoked by zed", grant)
		}
	})
	t.Run("G4 move A by B against lock X by A", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.groupUsers()
		err1, err2 := f.run(afterFirstUserLock(u.a.ID, u.b.ID), f.move(u.a, u.b, u.g.ID), f.lockUser(u.x, u.a).call)
		noError(t, "T1", err1)
		noError(t, "T2", err2)
		f.wantGroup(u.a, u.g.ID)
		f.wantLocked(u.x)
	})
}

// TestAPIKeyRevokeLock (K1–K3): RevokeAPIKey locks the key's owner and the
// revoker in the users lock order before the key row. Before #209 its
// UPDATE locked the key row first and took the revoker's row through the
// foreign key: against a password reset that revokes the owner's keys
// (K1, K1b) or keepAnAdmin before a removal (K2), 40P01. K3 shows the
// owner lock on the admin path: before, the revoke did not wait at all.
// Counter-proofs: RevokeAPIKey reverted: K1, K1b, K2, K3 fail; locks only
// with owner set: K1b, K2, K3 fail; the actor's lock alone: K3 fails; the
// owner's lock alone: K2 fails.
func TestAPIKeyRevokeLock(t *testing.T) {
	t.Run("K1 password reset of X by A against X revoking their key", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.groupUsers()
		k := f.apiKey(u.x)
		err1, err2 := f.run(at("RevokeUserAPIKeys", 1, u.x.ID), f.passwordReset(u.x, u.a), f.revokeKey(k, &u.x.ID, u.x, u.x))
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
		f.wantKeyRevokedBy(k, u.a)
		f.wantAudit(auditLine("user.password_set", u.x, map[string]any{"api_keys_revoked": 1, "devices_revoked": 0}))
	})
	t.Run("K1b password reset of A by B against A revoking their key as admin", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.groupUsers()
		k := f.apiKey(u.a)
		err1, err2 := f.run(at("RevokeUserAPIKeys", 1, u.a.ID), f.passwordReset(u.a, u.b), f.revokeKey(k, nil, u.a, u.a))
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
		f.wantKeyRevokedBy(k, u.b)
		f.wantAudit(auditLine("user.password_set", u.a, map[string]any{"api_keys_revoked": 1, "devices_revoked": 0}))
	})
	t.Run("K2 remove X by B against A revoking X's key", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.groupUsers()
		k := f.apiKey(u.x)
		err1, err2 := f.run(at("LockUser", 0, u.x.ID), f.remove(u.x, u.b), f.revokeKey(k, nil, u.a, u.x))
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
		f.wantGone(u.x)
		f.wantAudit(auditLine("user.remove", u.x, map[string]any{"api_keys_removed": 1, "devices_removed": 0, "shares_removed": 0}))
	})
	t.Run("K3 password reset of X by B against A revoking X's key", func(t *testing.T) {
		f := newLockFixture(t)
		u := f.groupUsers()
		k := f.apiKey(u.x)
		err1, err2 := f.run(at("RevokeUserAPIKeys", 1, u.x.ID), f.passwordReset(u.x, u.b), f.revokeKey(k, nil, u.a, u.x))
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
		f.wantKeyRevokedBy(k, u.b)
		f.wantAudit(auditLine("user.password_set", u.x, map[string]any{"api_keys_revoked": 1, "devices_revoked": 0}))
	})
}
