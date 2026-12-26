package store_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Paths that lock a row naming a user, and then a user, in the lock order:
// accounts, users, every other row (pklnx/archivum#242). Same harness as
// grants_lock_test.go. Unless a case says otherwise, T1 is root's removal
// of the plain user P (uwe), paused once keepAnAdmin holds the admins, and
// T2 is the path under test by the admin Z (zed). T1, resumed, wants the
// rows that name P: a T2 that took one of them before it waits for Z's own
// row ends in 40P01.

// as is ctx with a session entry of u for action, without a target.
func (g *grantLock) as(u *store.User, action string) context.Context {
	e := storetest.Entry(store.ActorSession, action)
	e.SetUser(u.ID, u.Name)
	return store.WithAudit(g.ctx, e)
}

// smtpAccount creates Z's SMTP account.
func (g *grantLock) smtpAccount() *store.Account {
	g.t.Helper()
	a := &store.Account{Name: "zj", Enabled: true, OwnerID: &g.zed.ID}
	if err := g.st.CreateSMTPAccount(g.ctx, a, []string{"zj@archive.test"}); err != nil {
		g.t.Fatal(err)
	}
	return g.af.account(a.ID)
}

// credential creates a credential of acc by u without a grace.
func (g *grantLock) credential(acc *store.Account, u *store.User, b byte) int64 {
	g.t.Helper()
	c, _, err := g.st.CreateSMTPCredential(g.ctx, acc.Ref(), store.NewSMTPCredential{Hash: hash32(b), Hint: "abcd", CreatedBy: &u.ID, Now: time.Now()})
	if err != nil {
		g.t.Fatal(err)
	}
	return c.ID
}

// replaced lets P replace their own credential of acc, which leaves
// exactly one row that names P twice. It returns both ids.
func (g *grantLock) replaced(acc *store.Account) (first, second int64) {
	g.t.Helper()
	first, second = g.credential(acc, g.uwe, 1), g.credential(acc, g.uwe, 2)
	g.want(1, "credentials that name P twice", `SELECT count(*) FROM smtp_credentials WHERE created_by = $1 AND revoked_by = $1`, g.uwe.ID)
	return first, second
}

// removedAccount is an account of owner with one message, removed.
func (g *grantLock) removedAccount(owner *store.User) *store.Account {
	g.t.Helper()
	fo := g.af.folder(owner, "p1", "INBOX")
	d := ts("2022-03-01T10:00:00Z")
	g.af.save(fo, hashOf('e'), "p", d, d)
	if _, err := g.st.DeleteOrRemoveAccount(g.ctx, g.af.account(fo.AccountID).Ref()); err != nil {
		g.t.Fatal(err)
	}
	return g.af.account(fo.AccountID)
}

// confirmPurge is Z's ConfirmPurge of acc.
func (g *grantLock) confirmPurge(acc *store.Account, expected int64) func() error {
	ctx := g.as(g.zed, "account.purge")
	return func() error {
		_, err := g.traced.ConfirmPurge(ctx, acc.Ref(), expected, &g.zed.ID)
		return err
	}
}

// createCredential is Z's CreateSMTPCredential for acc.
func (g *grantLock) createCredential(acc *store.Account, now time.Time, grace time.Duration) func() error {
	e := storetest.Entry(store.ActorSession, "smtp_credential.create")
	e.SetUser(g.zed.ID, g.zed.Name)
	e.SetTarget(store.TargetAccount, strconv.FormatInt(acc.ID, 10), acc.Name)
	return func() error {
		_, _, err := g.traced.CreateSMTPCredential(store.WithAudit(g.ctx, e), acc.Ref(),
			store.NewSMTPCredential{Hash: hash32(9), Hint: "efgh", CreatedBy: &g.zed.ID, Now: now, Grace: grace})
		return err
	}
}

func beginFlow(st *store.Store, state string, u *store.User) error {
	return st.BeginOAuthFlow(context.Background(), store.OAuthFlow{ID: flowID(state), UserID: u.ID, Provider: "google", VerifierEnc: []byte{1}})
}

// expiredFlow leaves one expired flow of P.
func (g *grantLock) expiredFlow() {
	g.t.Helper()
	if err := beginFlow(g.st, "old", g.uwe); err != nil {
		g.t.Fatal(err)
	}
	if _, err := g.conn.Exec(g.ctx, `UPDATE oauth_flows SET created_at = now() - interval '20 minutes', expires_at = now() - interval '10 minutes'`); err != nil {
		g.t.Fatal(err)
	}
}

// want checks a count.
func (g *grantLock) want(n int64, what, sql string, args ...any) {
	g.t.Helper()
	if got := count(g.t, g.conn, sql, args...); got != n {
		g.t.Errorf("%s: %d, want %d", what, got, n)
	}
}

// removal is the entry of root's removal of P.
func (g *grantLock) removal() string {
	return auditLine("user.remove", g.uwe, map[string]any{"api_keys_removed": 0, "devices_removed": 0, "shares_removed": 0})
}

// accountLine is auditLine for an entry about an account.
func accountLine(action string, account int64, details map[string]any) string {
	return auditLine(action, &store.User{ID: account}, details)
}

// bothSucceed runs t2 against the removal of P; both must succeed.
func (g *grantLock) bothSucceed(t2 func() error) {
	g.t.Helper()
	rule, t1 := g.removeAt(g.uwe)
	err1, err2 := g.run(rule, t1, t2)
	noError(g.t, "T1", err1)
	noError(g.t, "T2", err2)
	g.wantGone(g.uwe)
}

// TestConfirmPurgeLockOrder (A1, A2): the owner and the creator before the
// purge, whose foreign keys would lock them one after the other.
func TestConfirmPurgeLockOrder(t *testing.T) {
	purged := func(g *grantLock, acc *store.Account, owner *store.User) string {
		id := count(t, g.conn, `SELECT id FROM account_purges WHERE account_id = $1`, acc.ID)
		return accountLine("account.purge", acc.ID, map[string]any{"purge_id": id, "owner": owner.Name, "kind": "imap",
			"locations": 1, "messages": 1, "deleted": 1, "kept": 0})
	}
	t.Run("A1 the owner is being removed", func(t *testing.T) {
		g := newGrantLock(t)
		acc := g.removedAccount(g.uwe)
		rule, t1 := g.removeAt(g.uwe)
		err1, err2 := g.run(rule, t1, g.confirmPurge(acc, 1))
		if !errors.Is(err1, store.ErrOwnsAccounts) {
			t.Errorf("T1: %v, want ErrOwnsAccounts", err1)
		}
		noError(t, "T2", err2)
		g.want(1, "purges by Z", `SELECT count(*) FROM account_purges WHERE account_id = $1 AND owner_id = $2 AND created_by = $3`, acc.ID, g.uwe.ID, g.zed.ID)
		g.wantAudit(purged(g, acc, g.uwe))
	})
	t.Run("A2 the owner is an admin before the creator", func(t *testing.T) {
		// T1 is the purge: with only Z locked, it would hold Z and ask for
		// root, while the removal of P (T2) holds root and waits for Z.
		g := newGrantLock(t)
		acc := g.removedAccount(g.root)
		err1, err2 := g.run(at("InsertAccountPurge", 0, acc.ID), g.confirmPurge(acc, 1), g.remove(g.uwe, g.root))
		noError(t, "T1", err1)
		noError(t, "T2", err2)
		g.wantGone(g.uwe)
		g.want(1, "purges by Z", `SELECT count(*) FROM account_purges WHERE account_id = $1 AND owner_id = $2 AND created_by = $3`, acc.ID, g.root.ID, g.zed.ID)
		g.wantAudit(purged(g, acc, g.root), g.removal())
	})
}

// TestReleaseLegalHoldLockOrder (A3): the releasing user before the hold.
func TestReleaseLegalHoldLockOrder(t *testing.T) {
	g := newGrantLock(t)
	id, err := g.st.AddLegalHold(g.ctx, store.NewLegalHold{Name: "h", OwnerID: &g.af.alice.ID, CreatedBy: &g.uwe.ID})
	if err != nil {
		t.Fatal(err)
	}
	e := g.entry("hold.release", g.zed, g.af.alice)
	g.bothSucceed(func() error {
		return g.traced.ReleaseLegalHold(store.WithAudit(g.ctx, e), id, &g.zed.ID, "over")
	})
	g.want(1, "holds released by Z", `SELECT count(*) FROM legal_holds WHERE id = $1 AND created_by IS NULL AND released_by = $2 AND released_at IS NOT NULL`, id, g.zed.ID)
	g.wantAudit(g.removal(), auditLine("hold.release", g.af.alice, map[string]any{"hold_id": id, "name": "h", "note": "over"}))
}

// TestSMTPCredentialLockOrder (A4, A5): the acting user before the
// credentials that are revoked or superseded.
func TestSMTPCredentialLockOrder(t *testing.T) {
	t.Run("A4 revoke", func(t *testing.T) {
		g := newGrantLock(t)
		acc := g.smtpAccount()
		id := g.credential(acc, g.uwe, 1)
		ctx := g.as(g.zed, "smtp_credential.revoke")
		g.bothSucceed(func() error {
			_, err := g.traced.RevokeSMTPCredential(ctx, nil, id, &g.zed.ID, time.Now())
			return err
		})
		g.want(1, "credentials revoked by Z", `SELECT count(*) FROM smtp_credentials WHERE id = $1 AND created_by IS NULL AND revoked_by = $2 AND revoked_at IS NOT NULL`, id, g.zed.ID)
		g.wantAudit(g.removal(), accountLine("smtp_credential.revoke", acc.ID, map[string]any{"credential_id": id, "kind": "login", "hint": "abcd"}))
	})
	created := func(g *grantLock, acc *store.Account, old int64) string {
		id := count(g.t, g.conn, `SELECT id FROM smtp_credentials WHERE created_by = $1`, g.zed.ID)
		return accountLine("smtp_credential.create", acc.ID, map[string]any{"kind": "login", "credential_id": id, "superseded": []int64{old}})
	}
	t.Run("A5a create without a grace", func(t *testing.T) {
		g := newGrantLock(t)
		acc := g.smtpAccount()
		id := g.credential(acc, g.uwe, 1)
		g.bothSucceed(g.createCredential(acc, time.Now(), 0))
		g.want(1, "old credentials revoked by Z", `SELECT count(*) FROM smtp_credentials WHERE id = $1 AND created_by IS NULL AND revoked_by = $2 AND revoked_at IS NOT NULL`, id, g.zed.ID)
		g.wantAudit(g.removal(), created(g, acc, id))
	})
	t.Run("A5b create with a grace", func(t *testing.T) {
		g := newGrantLock(t)
		acc := g.smtpAccount()
		id := g.credential(acc, g.uwe, 1)
		now := time.Now().Truncate(time.Microsecond) // as PostgreSQL stores it
		g.bothSucceed(g.createCredential(acc, now, time.Hour))
		g.want(1, "old credentials that expire after the grace", `SELECT count(*) FROM smtp_credentials
			WHERE id = $1 AND created_by IS NULL AND revoked_at IS NULL AND revoked_by IS NULL AND expires_at = $2`, id, now.Add(time.Hour))
		g.wantAudit(g.removal(), created(g, acc, id))
	})
}

// TestConfirmDeletionRunLockOrder (A6): the confirming user before the run.
func TestConfirmDeletionRunLockOrder(t *testing.T) {
	g := newGrantLock(t)
	run, err := g.st.ProposeDeletion(g.ctx, &g.uwe.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := g.as(g.zed, "retention.confirm")
	g.bothSucceed(func() error { return g.traced.ConfirmDeletionRun(ctx, run.ID, &g.zed.ID) })
	g.want(1, "runs confirmed by Z", `SELECT count(*) FROM deletion_runs WHERE id = $1 AND state = 'confirmed' AND confirmed_by = $2`, run.ID, g.zed.ID)
	g.wantAudit(g.removal(), fmt.Sprintf(`retention.confirm - {"run_id":%d}`, run.ID))
}

// TestOAuthFlowLockOrder (A7): a start holds no expired flow of another
// user when it locks its own, and saving an account takes the user before
// the flow.
func TestOAuthFlowLockOrder(t *testing.T) {
	t.Run("A7a start with an expired flow of P", func(t *testing.T) {
		g := newGrantLock(t)
		g.expiredFlow()
		g.bothSucceed(func() error { return beginFlow(g.traced, "new", g.zed) })
		g.want(1, "flows", `SELECT count(*) FROM oauth_flows`)
		g.want(1, "flows of Z", `SELECT count(*) FROM oauth_flows WHERE user_id = $1`, g.zed.ID)
		g.wantAudit(g.removal())
	})
	t.Run("A7b account of P from a flow", func(t *testing.T) {
		g := newGrantLock(t)
		if err := beginFlow(g.st, "f", g.uwe); err != nil {
			t.Fatal(err)
		}
		if err := g.st.SetOAuthFlowToken(g.ctx, flowID("f"), g.uwe.ID, []byte{2}, "sub", "u@example.com"); err != nil {
			t.Fatal(err)
		}
		err1, err2 := g.run(at("DeleteUser", 0, g.uwe.ID), g.remove(g.uwe, g.root), func() error {
			a := &store.Account{Name: "o", Host: "imap.gmail.com", Port: 993, TLSMode: store.TLSModeTLS, Username: "u@example.com",
				Auth: store.AuthOAuth2, OAuthProvider: "google", OAuthSubject: "sub", OwnerID: &g.uwe.ID, Enabled: true}
			return g.traced.CreateAccountFromOAuthFlow(g.ctx, a, flowID("f"), g.uwe.ID, []byte{2},
				func(int64) ([]byte, error) { return []byte{3}, nil })
		})
		noError(t, "T1", err1)
		if !errors.Is(err2, store.ErrOAuthFlowGone) {
			t.Errorf("T2: %v, want ErrOAuthFlowGone", err2)
		}
		g.wantGone(g.uwe)
		g.want(0, "accounts from the flow", `SELECT count(*) FROM accounts WHERE name = 'o'`)
		g.wantAudit(g.removal())
	})
	t.Run("A7c an expired flow locked elsewhere", func(t *testing.T) {
		g := newGrantLock(t)
		g.expiredFlow()
		tx, err := connect(t, g.af.url).Begin(g.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(g.ctx, `SELECT 1 FROM oauth_flows FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- beginFlow(g.st, "new", g.zed) }()
		// Returns while tx still holds the flow.
		noError(t, "start", recvErr(t, done, "the start, which must not wait for the locked flow"))
		g.want(2, "flows while one is locked", `SELECT count(*) FROM oauth_flows`)
		if err := tx.Rollback(g.ctx); err != nil {
			t.Fatal(err)
		}
		if err := g.st.DeleteExpiredOAuthFlows(g.ctx); err != nil {
			t.Fatal(err)
		}
		g.want(1, "flows after the next delete", `SELECT count(*) FROM oauth_flows`)
		g.want(1, "flows of Z", `SELECT count(*) FROM oauth_flows WHERE user_id = $1`, g.zed.ID)
	})
	t.Run("A7d a refused start keeps the delete", func(t *testing.T) {
		g := newGrantLock(t)
		g.expiredFlow()
		if _, err := g.conn.Exec(g.ctx, `INSERT INTO oauth_flows (id, user_id, provider, verifier_enc, created_at, expires_at)
			SELECT sha256(n::text::bytea), $1, 'google', '\x01', now(), now() + interval '10 minutes' FROM generate_series(1, $2::int) n`,
			g.zed.ID, store.MaxOAuthFlowsPerUser); err != nil {
			t.Fatal(err)
		}
		if err := beginFlow(g.st, "new", g.zed); !errors.Is(err, store.ErrOAuthFlowsPerUser) {
			t.Fatalf("start over the limit: %v, want ErrOAuthFlowsPerUser", err)
		}
		g.want(0, "expired flows", `SELECT count(*) FROM oauth_flows WHERE user_id = $1`, g.uwe.ID)
		g.want(store.MaxOAuthFlowsPerUser, "flows of Z", `SELECT count(*) FROM oauth_flows WHERE user_id = $1`, g.zed.ID)
	})
}

// TestAuditorLoginLockOrder (A8): an auditor's password login takes the
// user before the grant, as ExtendGrant does.
func TestAuditorLoginLockOrder(t *testing.T) {
	const loggedIn = `SELECT count(*) FROM users WHERE id = $1 AND last_login_at IS NOT NULL`
	t.Run("A8a against the extension of the grant", func(t *testing.T) {
		g := newGrantLock(t)
		alice, auda := g.af.alice, g.af.auda
		id := g.af.grant(store.NewGrant{EndsAt: time.Now().AddDate(0, 0, 10)})
		extend, login := g.as(alice, "auditor.extend"), g.as(auda, "auth.login")
		aliceVersion, audaVersion := storetest.CredentialVersion(t, g.st, alice.ID), storetest.CredentialVersion(t, g.st, auda.ID)
		err1, err2 := g.run(at("LockGrant", 0, id),
			func() error {
				return g.traced.ExtendGrant(extend, id, alice.ID, aliceVersion, time.Now().AddDate(0, 0, 20))
			},
			func() error {
				return g.traced.StartSession(login, hash32(9), auda.ID, audaVersion, time.Now().Add(time.Hour), "ua")
			})
		noError(t, "T1", err1)
		noError(t, "T2", err2)
		g.want(1, "sessions bound to the grant", `SELECT count(*) FROM sessions WHERE id = $1 AND user_id = $2 AND grant_id = $3`, hash32(9), auda.ID, id)
		g.want(1, "auditor logged in", loggedIn, auda.ID)
		const entries = `SELECT count(*) FROM audit_log WHERE id > $1 AND action = $2 AND user_id = $3 AND (details->>'auditor_grant')::bigint = $4`
		g.want(1, "entries of the extension", entries, g.mark, "auditor.extend", alice.ID, id)
		g.want(1, "entries of the login", entries, g.mark, "auth.login", auda.ID, id)
		g.want(2, "entries", `SELECT count(*) FROM audit_log WHERE id > $1`, g.mark)
	})
	t.Run("A8b a refused login", func(t *testing.T) {
		g := newGrantLock(t)
		auda := g.af.auda
		mark := g.lastAudit()
		err := g.st.StartSession(g.as(auda, "auth.login"), hash32(9), auda.ID, storetest.CredentialVersion(t, g.st, auda.ID), time.Now().Add(time.Hour), "ua")
		var noGrant *store.NoGrantError
		if !errors.As(err, &noGrant) {
			t.Fatalf("login without a grant: %v, want a NoGrantError", err)
		}
		g.want(0, "auditor logged in", loggedIn, auda.ID)
		g.want(0, "sessions", `SELECT count(*) FROM sessions WHERE user_id = $1`, auda.ID)
		g.want(0, "entries", `SELECT count(*) FROM audit_log WHERE id > $1`, mark)
	})
}

// TestDeleteUserNamedTwice (A9): a row that names P twice would be updated
// by two foreign key actions, and the second makes PostgreSQL check the
// row's account again: the removal would hold Z and want an account that
// T2 holds while it waits for Z.
func TestDeleteUserNamedTwice(t *testing.T) {
	t.Run("A9a credential, against a new credential", func(t *testing.T) {
		g := newGrantLock(t)
		acc := g.smtpAccount()
		first, second := g.replaced(acc)
		g.bothSucceed(g.createCredential(acc, time.Now(), 0))
		g.want(2, "old credentials revoked, without creator", `SELECT count(*) FROM smtp_credentials
			WHERE id IN ($1, $2) AND created_by IS NULL AND revoked_at IS NOT NULL`, first, second)
		g.want(1, "first credential without revoker", `SELECT count(*) FROM smtp_credentials WHERE id = $1 AND revoked_by IS NULL`, first)
		g.want(1, "second credential revoked by Z", `SELECT count(*) FROM smtp_credentials WHERE id = $1 AND revoked_by = $2`, second, g.zed.ID)
		id := count(t, g.conn, `SELECT id FROM smtp_credentials WHERE created_by = $1`, g.zed.ID)
		g.wantAudit(g.removal(), accountLine("smtp_credential.create", acc.ID,
			map[string]any{"kind": "login", "credential_id": id, "superseded": []int64{second}}))
	})
	t.Run("A9b credential, against a purge of its account", func(t *testing.T) {
		g := newGrantLock(t)
		acc := g.smtpAccount()
		g.replaced(acc)
		if _, err := g.conn.Exec(g.ctx, `UPDATE accounts SET removed_at = now(), enabled = false WHERE id = $1`, acc.ID); err != nil {
			t.Fatal(err)
		}
		g.bothSucceed(g.confirmPurge(g.af.account(acc.ID), 0))
		g.want(1, "purges by Z", `SELECT count(*) FROM account_purges WHERE account_id = $1 AND created_by = $2`, acc.ID, g.zed.ID)
		id := count(t, g.conn, `SELECT id FROM account_purges WHERE account_id = $1`, acc.ID)
		g.wantAudit(g.removal(), accountLine("account.purge", acc.ID, map[string]any{"purge_id": id, "owner": g.zed.Name, "kind": "smtp",
			"locations": 0, "messages": 0, "deleted": 0, "kept": 0}))
	})
	t.Run("A9c hold, against a share of its account", func(t *testing.T) {
		g := newGrantLock(t)
		id, err := g.st.AddLegalHold(g.ctx, store.NewLegalHold{Name: "h", AccountID: &g.z1, CreatedBy: &g.uwe.ID})
		if err != nil {
			t.Fatal(err)
		}
		if err := g.st.ReleaseLegalHold(g.ctx, id, &g.uwe.ID, "over"); err != nil {
			t.Fatal(err)
		}
		ref := g.ref()
		e := g.entry("account.share", g.zed, g.af.alice)
		g.bothSucceed(func() error {
			_, err := g.traced.ShareAccount(store.WithAudit(g.ctx, e), ref, g.af.alice.ID)
			return err
		})
		g.want(1, "released holds without names", `SELECT count(*) FROM legal_holds WHERE id = $1 AND created_by IS NULL
			AND released_by IS NULL AND released_at IS NOT NULL AND release_note = 'over'`, id)
		g.want(1, "shares", `SELECT count(*) FROM account_shares WHERE account_id = $1 AND user_id = $2`, g.z1, g.af.alice.ID)
		g.wantAudit(g.removal(), auditLine("account.share", g.af.alice, map[string]any{}))
	})
}
