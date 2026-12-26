package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// User rows of the grant, share, account move and hold paths in the users
// lock order (pklnx/archivum#222). T1 is root removing the plain user P: it
// holds every unlocked admin FOR UPDATE (keepAnAdmin) and pauses before it
// locks P. T2 is the path under test with the admin Z (a higher id than P)
// and P. Locked by plain id, T2 holds P FOR SHARE and waits for Z, and T1,
// resumed, waits for P: 40P01. In the users lock order T2 waits for Z first
// and holds nothing, T1 removes P and T2 then finds P gone (ErrNotFound; a
// revoked grant for ExtendGrant).

type grantLock struct {
	*lockFixture
	af   *auditorFixture
	zed  *store.User // admin, owns z1, higher id than every plain user
	z1   int64
	uwe  *store.User // the plain user P (no accounts)
	root *store.User
}

func newGrantLock(t *testing.T) *grantLock {
	t.Helper()
	af := newAuditorFixture(t)
	g := &grantLock{lockFixture: newLockFixtureOn(t, af.st, af.url), af: af, uwe: af.uwe, root: af.root}
	var err error
	g.zed, err = af.st.CreateUserInGroup(af.ctx, store.NewUser{Name: "zed", PasswordHash: "h", Admin: true, GroupID: af.a.ID})
	if err != nil {
		t.Fatal(err)
	}
	if g.zed.ID <= af.uwe.ID || g.zed.ID <= af.auda.ID {
		t.Fatalf("ids uwe %d auda %d zed %d, want zed highest", af.uwe.ID, af.auda.ID, g.zed.ID)
	}
	g.z1 = af.folder(g.zed, "z1", "INBOX").AccountID
	return g
}

// removeAt is root's DeleteUser(p), paused once keepAnAdmin holds the admins.
func (g *grantLock) removeAt(p *store.User) (pauseRule, func() error) {
	return at("LockUser", 0, p.ID), g.remove(p, g.root)
}

func (g *grantLock) ref() store.AccountRef { return g.af.account(g.z1).Ref() }

func TestGrantAndShareLockOrder(t *testing.T) {
	t.Run("L1 create grant of admin Z to auditor P", func(t *testing.T) {
		g := newGrantLock(t)
		rule, t1 := g.removeAt(g.af.auda)
		err1, err2 := g.run(rule, t1, func() error {
			_, err := g.traced.CreateGrant(g.ctx, storetest.CredentialVersion(t, g.st, g.zed.ID), store.NewGrant{OwnerID: g.zed.ID, AuditorID: g.af.auda.ID, Label: "L",
				EndsAt: time.Now().AddDate(0, 0, 10), Accounts: []store.GrantAccount{{AccountID: g.z1}}})
			return err
		})
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
		g.wantGone(g.af.auda)
	})
	t.Run("L2 extend grant of admin Z to auditor P", func(t *testing.T) {
		g := newGrantLock(t)
		id, err := g.st.CreateGrant(g.ctx, storetest.CredentialVersion(t, g.st, g.zed.ID), store.NewGrant{OwnerID: g.zed.ID, AuditorID: g.af.auda.ID, Label: "L",
			EndsAt: time.Now().AddDate(0, 0, 10), Accounts: []store.GrantAccount{{AccountID: g.z1}}})
		if err != nil {
			t.Fatal(err)
		}
		rule, t1 := g.removeAt(g.af.auda)
		err1, err2 := g.run(rule, t1, func() error {
			return g.traced.ExtendGrant(g.ctx, id, g.zed.ID, storetest.CredentialVersion(t, g.st, g.zed.ID), time.Now().AddDate(0, 0, 20))
		})
		noError(t, "T1", err1)
		if !errors.Is(err2, store.ErrGrantRevoked) {
			noError(t, "T2", err2)
			t.Errorf("T2: %v, want ErrGrantRevoked", err2)
		}
	})
	t.Run("L3 move account of admin Z to P", func(t *testing.T) {
		g := newGrantLock(t)
		rule, t1 := g.removeAt(g.uwe)
		err1, err2 := g.run(rule, t1, func() error {
			return g.traced.SetAccountOwner(g.ctx, g.ref(), g.uwe.ID, false)
		})
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
	})
	t.Run("L4 move account of P by admin root: the actor with the owners", func(t *testing.T) {
		g := newGrantLock(t)
		// uwe is the new owner and also the one removed; alice (lower id,
		// plain) owns the account. The actor root sorts before both.
		ref := g.af.account(g.af.infoID).Ref()
		e := g.entry("account.move", g.root, g.af.alice)
		rule, t1 := g.removeAt(g.uwe)
		err1, err2 := g.run(rule, t1, func() error {
			return g.traced.SetAccountOwner(store.WithAudit(g.ctx, e), ref, g.uwe.ID, false)
		})
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
	})
	t.Run("L5 share account of admin Z with P", func(t *testing.T) {
		g := newGrantLock(t)
		rule, t1 := g.removeAt(g.uwe)
		err1, err2 := g.run(rule, t1, func() error {
			_, err := g.traced.ShareAccount(g.ctx, g.ref(), g.uwe.ID)
			return err
		})
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
	})
	t.Run("L6 hold on P and the account of admin Z, created by admin root", func(t *testing.T) {
		g := newGrantLock(t)
		rule, t1 := g.removeAt(g.uwe)
		err1, err2 := g.run(rule, t1, func() error {
			grp, acc, owner := g.af.a.ID, g.z1, g.uwe.ID
			_, err := g.traced.AddLegalHold(g.ctx, store.NewLegalHold{Name: "h", OwnerID: &owner, AccountID: &acc, GroupID: &grp, CreatedBy: &g.root.ID})
			return err
		})
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
	})
	t.Run("L7 hold on P created by admin root: the creator with the named user", func(t *testing.T) {
		// created_by takes root's row after P's: root sorts first.
		g := newGrantLock(t)
		rule, t1 := g.removeAt(g.uwe)
		err1, err2 := g.run(rule, t1, func() error {
			grp, owner := g.af.a.ID, g.uwe.ID
			_, err := g.traced.AddLegalHold(g.ctx, store.NewLegalHold{Name: "h", OwnerID: &owner, GroupID: &grp, CreatedBy: &g.root.ID})
			return err
		})
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
	})
	t.Run("L8 hold on P without group, created by admin root", func(t *testing.T) {
		g := newGrantLock(t)
		rule, t1 := g.removeAt(g.uwe)
		err1, err2 := g.run(rule, t1, func() error {
			owner := g.uwe.ID
			_, err := g.traced.AddLegalHold(g.ctx, store.NewLegalHold{Name: "h", OwnerID: &owner, CreatedBy: &g.root.ID})
			return err
		})
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
	})
	t.Run("L9 address access of admin Z's smtp account for P", func(t *testing.T) {
		g := newGrantLock(t)
		a := &store.Account{Name: "zj", Enabled: true, OwnerID: &g.zed.ID}
		if err := g.st.CreateSMTPAccount(g.ctx, a, []string{"zj@archive.test"}); err != nil {
			t.Fatal(err)
		}
		acc, err := g.st.GetAccount(g.ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		rule, t1 := g.removeAt(g.uwe)
		err1, err2 := g.run(rule, t1, func() error {
			_, err := g.traced.AddAddressAccess(g.ctx, acc.Ref(), g.uwe.ID, "x@example.com", "2024-01-01", "")
			return err
		})
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
	})
	t.Run("L10 address access for P to plain alice's smtp account, by admin root: the actor with the users", func(t *testing.T) {
		// created_by takes root's row: root sorts before alice and P.
		g := newGrantLock(t)
		a := &store.Account{Name: "aj", Enabled: true, OwnerID: &g.af.alice.ID}
		if err := g.st.CreateSMTPAccount(g.ctx, a, []string{"aj@archive.test"}); err != nil {
			t.Fatal(err)
		}
		acc, err := g.st.GetAccount(g.ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		e := g.entry("account.access_add", g.root, g.af.alice)
		rule, t1 := g.removeAt(g.uwe)
		err1, err2 := g.run(rule, t1, func() error {
			_, err := g.traced.AddAddressAccess(store.WithAudit(g.ctx, e), acc.Ref(), g.uwe.ID, "x@example.com", "2024-01-01", "")
			return err
		})
		noError(t, "T1", err1)
		notFound(t, "T2", err2)
	})
}
