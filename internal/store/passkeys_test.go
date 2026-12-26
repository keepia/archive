package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// fakeCred stands in for the WebAuthn library's credential record: only
// the sign count matters here.
type fakeCred struct {
	Count int `json:"count"`
}

// registerFake adds a passkey with credential ID id and sign count 0.
func registerFake(t *testing.T, st *store.Store, userID int64, name, id string) error {
	t.Helper()
	ctx := context.Background()
	token, err := st.BeginPasskeyRegistration(ctx, userID, storetest.CredentialVersion(t, st, userID), name, time.Now().Add(time.Minute),
		func(_ []byte, _ [][]byte) ([]byte, error) { return []byte(`{}`), nil })
	if err != nil {
		return err
	}
	_, err = st.FinishPasskeyRegistration(ctx, userID, token, func(_, _ []byte) ([]byte, []byte, error) {
		return []byte(id), []byte(`{"count":0}`), nil
	})
	return err
}

func TestPasskeyCeremonies(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := st.CreateUser(ctx, "bob", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := registerFake(t, st, alice.ID, "Phone", "cred-1"); err != nil {
		t.Fatal(err)
	}
	if err := registerFake(t, st, alice.ID, "Phone", "cred-2"); !errors.Is(err, store.ErrPasskeyName) {
		t.Fatalf("same name: %v", err)
	}
	if err := registerFake(t, st, bob.ID, "Phone", "cred-1"); !errors.Is(err, store.ErrPasskeyRegistered) {
		t.Fatalf("credential of another user: %v", err)
	}

	// A registration token is single use and bound to its user, also when
	// the check fails.
	token, err := st.BeginPasskeyRegistration(ctx, alice.ID, storetest.CredentialVersion(t, st, alice.ID), "Key", time.Now().Add(time.Minute),
		func(_ []byte, _ [][]byte) ([]byte, error) { return []byte(`{}`), nil })
	if err != nil {
		t.Fatal(err)
	}
	finish := func(_, _ []byte) ([]byte, []byte, error) { return []byte("cred-3"), []byte(`{}`), nil }
	if _, err := st.FinishPasskeyRegistration(ctx, bob.ID, token, finish); !errors.Is(err, store.ErrCeremonyExpired) {
		t.Fatalf("other user: %v", err)
	}
	if _, err := st.FinishPasskeyRegistration(ctx, alice.ID, token, finish); !errors.Is(err, store.ErrCeremonyExpired) {
		t.Fatalf("second use: %v", err)
	}

	// Expired ceremonies are refused and cleaned up.
	token, err = st.BeginPasskeyLogin(ctx, []byte(`{}`), time.Now().Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	verify := func(_, _, c []byte) ([]byte, error) { return c, nil }
	if _, err := st.CompletePasskeyLogin(ctx, token, []byte("cred-1"), verify, sessionHash(t), time.Now().Add(time.Hour), ""); !errors.Is(err, store.ErrCeremonyExpired) {
		t.Fatalf("expired: %v", err)
	}
	if err := st.DeleteExpiredWebAuthnCeremonies(ctx); err != nil {
		t.Fatal(err)
	}

	// A login token works once, even after a failed check.
	token, err = st.BeginPasskeyLogin(ctx, []byte(`{}`), time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	fail := func(_, _, _ []byte) ([]byte, error) { return nil, errors.New("bad signature") }
	if _, err := st.CompletePasskeyLogin(ctx, token, []byte("cred-1"), fail, sessionHash(t), time.Now().Add(time.Hour), ""); !errors.Is(err, store.ErrPasskeyInvalid) {
		t.Fatalf("bad signature: %v", err)
	}
	if _, err := st.CompletePasskeyLogin(ctx, token, []byte("cred-1"), verify, sessionHash(t), time.Now().Add(time.Hour), ""); !errors.Is(err, store.ErrCeremonyExpired) {
		t.Fatalf("second use: %v", err)
	}
}

func sessionHash(t *testing.T) []byte {
	t.Helper()
	_, hash, err := auth.NewSessionToken()
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

// Two logins with the same passkey and the same sign count: the second
// waits for the first (row locks) and is checked against the count the
// first stored. The first holds inside its check until the second waits
// for the lock; without the locks both would read the old count and
// succeed.
func TestPasskeyLoginsSerialized(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := registerFake(t, st, alice.ID, "Phone", "cred-1"); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	// A failed wait must not leave the first caller holding its
	// transaction: the store's cleanup, registered earlier, runs after.
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	var calls atomic.Int32
	verify := func(_, _, raw []byte) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		var c fakeCred
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		if c.Count >= 1 {
			return nil, errors.New("sign count did not increase")
		}
		return json.Marshal(fakeCred{Count: 1})
	}
	login := func() error {
		token, err := st.BeginPasskeyLogin(ctx, []byte(`{}`), time.Now().Add(time.Minute))
		if err != nil {
			return err
		}
		_, err = st.CompletePasskeyLogin(ctx, token, []byte("cred-1"), verify, sessionHash(t), time.Now().Add(time.Hour), "")
		return err
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- login() }()
	<-entered
	go func() { second <- login() }()
	waitForLockWait(t, conn, second)
	free()
	errs := []error{<-first, <-second}
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, store.ErrPasskeyInvalid):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || errs[0] != nil {
		t.Fatalf("logins: %v, want only the first to succeed", errs)
	}
}

// Two registrations at 9 passkeys: the user row is locked, so the second
// waits for the first and then finds the limit reached. The first holds
// inside its check until the second waits for the lock.
func TestPasskeyLimitSerialized(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	for i := range store.MaxPasskeys - 1 {
		if err := registerFake(t, st, alice.ID, fmt.Sprintf("Key %d", i), fmt.Sprintf("cred-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	tokens := make([]string, 2)
	for i := range tokens {
		tokens[i], err = st.BeginPasskeyRegistration(ctx, alice.ID, storetest.CredentialVersion(t, st, alice.ID), fmt.Sprintf("New %d", i), time.Now().Add(time.Minute),
			func(_ []byte, _ [][]byte) ([]byte, error) { return []byte(`{}`), nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	entered, release := make(chan struct{}), make(chan struct{})
	// A failed wait must not leave the first caller holding its
	// transaction: the store's cleanup, registered earlier, runs after.
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	finish := func(i int, hold bool) error {
		_, err := st.FinishPasskeyRegistration(ctx, alice.ID, tokens[i], func(_, _ []byte) ([]byte, []byte, error) {
			if hold {
				close(entered)
				<-release
			}
			return fmt.Appendf(nil, "new-%d", i), []byte(`{}`), nil
		})
		return err
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- finish(0, true) }()
	<-entered
	go func() { second <- finish(1, false) }()
	waitForLockWait(t, conn, second)
	free()
	errs := []error{<-first, <-second}
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, store.ErrPasskeyLimit):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || errs[0] != nil {
		t.Fatalf("registrations: %v, want only the first to succeed", errs)
	}
}

func TestPasskeyRemovalAndPasswordReset(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	keep, other := sessionHash(t), sessionHash(t)
	for _, h := range [][]byte{keep, other} {
		if err := st.CreateSession(ctx, h, alice.ID, time.Now().Add(time.Hour), ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := registerFake(t, st, alice.ID, "Phone", "cred-1"); err != nil {
		t.Fatal(err)
	}
	list, err := st.ListPasskeys(ctx, alice.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	p, err := st.RemoveOwnPasskey(ctx, alice.ID, list[0].ID, keep)
	if err != nil || p.Name != "Phone" || string(p.CredentialID) != "cred-1" {
		t.Fatalf("remove: %+v %v", p, err)
	}
	if _, err := st.GetSession(ctx, keep, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("own session ended: %v", err)
	}
	if _, err := st.GetSession(ctx, other, time.Now().Add(-time.Hour)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("other session still valid: %v", err)
	}

	// A password reset keeps or removes passkeys as asked.
	if err := registerFake(t, st, alice.ID, "Phone", "cred-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserPassword(ctx, alice.ID, "h2", store.PasswordReset{MustChange: true}); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.PasskeyCounts(ctx); n[alice.ID] != 1 {
		t.Fatalf("passkeys after reset with keep: %v", n)
	}
	if err := st.SetUserPassword(ctx, alice.ID, "h3", store.PasswordReset{MustChange: true, DropPasskeys: true}); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.PasskeyCounts(ctx); n[alice.ID] != 0 {
		t.Fatalf("passkeys after reset: %v", n)
	}
}

// TestPasskeyStepUp (#184): the step-up of a device sign-in is bound to
// the user who began it and takes only that user's passkey; without a
// passkey it does not begin. verify accepts everything here, so only the
// store's own checks refuse. Counter-proofs: drop the ceremony's user
// check (bob's ceremony is taken for alice), drop the passkey's owner
// check (bob's passkey is taken for alice).
func TestPasskeyStepUp(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := st.CreateUser(ctx, "bob", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	begin := func(userID int64) (string, error) {
		return st.BeginPasskeyStepUp(ctx, userID, time.Now().Add(time.Minute),
			func(_ []byte, _ [][]byte) ([]byte, error) { return []byte(`{}`), nil })
	}
	accept := func(_, _, _ []byte) ([]byte, error) { return []byte(`{"count":1}`), nil }
	if _, err := begin(alice.ID); !errors.Is(err, store.ErrNoPasskey) {
		t.Fatalf("without a passkey: %v", err)
	}
	for _, r := range []struct {
		id   int64
		name string
	}{{alice.ID, "cred-a"}, {bob.ID, "cred-b"}} {
		if err := registerFake(t, st, r.id, "Key", r.name); err != nil {
			t.Fatal(err)
		}
	}
	token, err := begin(bob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CompletePasskeyStepUp(ctx, alice.ID, token, []byte("cred-a"), accept); !errors.Is(err, store.ErrCeremonyExpired) {
		t.Fatalf("bob's ceremony for alice: %v", err)
	}
	token, err = begin(alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CompletePasskeyStepUp(ctx, alice.ID, token, []byte("cred-b"), accept); !errors.Is(err, store.ErrPasskeyUnknown) {
		t.Fatalf("bob's passkey for alice: %v", err)
	}
	token, err = begin(alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if name, _, err := st.CompletePasskeyStepUp(ctx, alice.ID, token, []byte("cred-a"), accept); err != nil || name != "Key" {
		t.Fatalf("her own step-up: %q %v", name, err)
	}
	// A ceremony is taken once.
	if _, _, err := st.CompletePasskeyStepUp(ctx, alice.ID, token, []byte("cred-a"), accept); !errors.Is(err, store.ErrCeremonyExpired) {
		t.Fatalf("the ceremony again: %v", err)
	}
}

// TestRegistrationFinishInFlight: a password reset holds the user's row
// when a registration begun before is finished. The finish has read the
// version and taken the ceremony and waits for the row; after the reset it
// stores nothing. The reset is paused before it deletes the ceremonies, or
// the finish would wait for the ceremony's row instead. Counter-proof: drop
// the version check of FinishPasskeyRegistration.
func TestRegistrationFinishInFlight(t *testing.T) {
	f := newLockFixture(t)
	alice := f.user("alice", false)
	token, err := f.st.BeginPasskeyRegistration(f.ctx, alice.ID, storetest.CredentialVersion(t, f.st, alice.ID), "Evil", time.Now().Add(time.Hour),
		func(_ []byte, _ [][]byte) ([]byte, error) { return []byte(`{}`), nil })
	if err != nil {
		t.Fatal(err)
	}
	reset, finish := f.run(at("SetUserPassword", 0, alice.ID), func() error {
		return f.traced.SetUserPassword(f.ctx, alice.ID, "h2", store.PasswordReset{})
	}, func() error {
		_, err := f.traced.FinishPasskeyRegistration(f.ctx, alice.ID, token, func(_, _ []byte) (id, credential []byte, err error) {
			return []byte("evil"), []byte(`{}`), nil
		})
		return err
	})
	noError(t, "the reset", reset)
	if !errors.Is(finish, store.ErrCeremonyExpired) {
		t.Errorf("finish: %v, want ErrCeremonyExpired", finish)
	}
	if n := count(t, f.conn, `SELECT count(*) FROM passkeys`); n != 0 {
		t.Errorf("%d passkeys after the reset", n)
	}
}
