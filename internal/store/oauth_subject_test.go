package store_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// TestOAuthRemoveSameSubjectConcurrent (pklnx/archivum#81): two removals of
// accounts that sign in to the same provider account, at the same time,
// run one after the other at the subject lock, so exactly one of them,
// the later, finds the grant unused and revokes it. Without the lock both
// could read before either commits, and both would keep the grant.
func TestOAuthRemoveSameSubjectConcurrent(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	conn := connect(t, url)
	const subject = "subject-shared"
	a := oauthAccount(t, st, "a", "google", subject, nil, true)
	b := oauthAccount(t, st, "b", "google", subject, nil, true)

	// The test holds the subject lock, so both removals queue at it.
	tx, err := st.BeginForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.LockOAuthSubjectInTxForTest(ctx, tx, "google", subject); err != nil {
		t.Fatal(err)
	}

	type result struct {
		grant *store.OAuthGrant
		err   error
	}
	results := make([]result, 2)
	each := make(chan int, 2)
	for i, acc := range []*store.Account{a, b} {
		go func() {
			res, grant, ok, err := st.RemoveAccountLockedGrant(ctx, acc.Ref())
			if err == nil && (!ok || res != store.AccountDeleted) {
				err = fmt.Errorf("remove %s: %v %v", acc.Name, res, ok)
			}
			results[i] = result{grant, err}
			each <- i
		}()
	}
	// done delivers the first error, or nil once both are back.
	done := make(chan error, 1)
	go func() {
		for range 2 {
			if err := results[<-each].err; err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	waitForRow(t, conn, done, "two removals waiting for the subject lock", `SELECT (count(*) >= 2)::int FROM pg_locks l
		WHERE l.locktype = 'advisory' AND NOT l.granted AND l.classid = $1 AND l.objsubid = 2
		  AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
		store.OAuthSubjectLockClassForTest)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	wctx, cancel := context.WithTimeout(ctx, testwait.Limit(t))
	defer cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-wctx.Done():
		t.Fatal("the removals did not finish")
	}
	inUse := 0
	for i, r := range results {
		if r.grant == nil {
			t.Fatalf("removal %d returned no grant", i)
		}
		if r.grant.InUse {
			inUse++
		}
	}
	if inUse != 1 {
		t.Fatalf("grants in use: %d of 2, want exactly 1 (the later removal revokes)", inUse)
	}
	for _, acc := range []*store.Account{a, b} {
		var n int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM accounts WHERE id = $1`, acc.ID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("account %s left: %d %v", acc.Name, n, err)
		}
	}
}
