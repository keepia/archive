package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestAddressAccessCommands (#128): account access lists the entries of an
// smtp account, account access-remove removes one with the reason
// operator, and user set-group prints the entries the move ended. No
// command gives access: account has no access-add. Counter-proofs: drop
// printAddressAccessEnded from set-group: the ended line is missing;
// pass "owner" as the reason: the audit entry's reason is wrong.
func TestAddressAccessCommands(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	ctx := context.Background()
	account := func(args ...string) error { return runCmd(t, newAccountCmd(), "", args...) }
	out := func(fn func() error) string {
		t.Helper()
		var err error
		s := captureStdout(t, func() { err = fn() })
		if err != nil {
			t.Fatalf("%v\n%s", err, s)
		}
		return s
	}
	for _, n := range []string{"o", "alice", "bob"} {
		if err := runUser(t, "correct horse battery\n", "add", n, "--password-stdin"); err != nil {
			t.Fatal(err)
		}
	}
	o, _ := st.GetUserByName(ctx, "o")
	alice, _ := st.GetUserByName(ctx, "alice")
	bob, _ := st.GetUserByName(ctx, "bob")
	j := &store.Account{Name: "journal", Enabled: true, OwnerID: &o.ID}
	if err := st.CreateSMTPAccount(ctx, j, []string{"journal@archive.test"}); err != nil {
		t.Fatal(err)
	}
	add := func(u *store.User, address, from, until string) store.AddressAccess {
		t.Helper()
		got, err := st.GetAccount(ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		e, err := st.AddAddressAccess(store.WithAudit(ctx, store.TargetedEntry(store.ActorSession, "account.access_add")), got.Ref(), u.ID, address, from, until)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	if s := out(func() error { return account("access", "journal", "--user", "o") }); !strings.Contains(s, `no access by address on "journal"`) {
		t.Errorf("empty list: %s", s)
	}
	ea := add(alice, "alice@ex.com", "2026-03-01", "2026-03-31")
	eb := add(bob, "bob@ex.com", "2026-03-01", "")
	s := out(func() error { return account("access", "journal", "--user", "o") })
	rows := []string{}
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		rows = append(rows, strings.Join(strings.Fields(line), " "))
	}
	if want := []string{"ID USER ADDRESS FROM UNTIL SOURCE", fmt.Sprintf("%d alice alice@ex.com 2026-03-01 2026-03-31 manual", ea.ID),
		fmt.Sprintf("%d bob bob@ex.com 2026-03-01 open manual", eb.ID)}; strings.Join(rows, "|") != strings.Join(want, "|") {
		t.Errorf("list:\n%s", s)
	}
	if err := account("access-add", "journal"); err == nil {
		t.Error("account access-add exists")
	}
	if err := account("access-remove", "0"); err == nil || !strings.Contains(err.Error(), "is not an entry ID") {
		t.Errorf("access-remove 0: %v", err)
	}
	if err := account("access-remove", "999999"); err == nil || !strings.Contains(err.Error(), "no entry 999999") {
		t.Errorf("access-remove unknown: %v", err)
	}
	if s := out(func() error { return account("access-remove", fmt.Sprint(ea.ID)) }); !strings.Contains(s, `access of "alice" to alice@ex.com on "journal" removed`) {
		t.Errorf("remove: %s", s)
	}
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var actor, reason, target string
	if err := conn.QueryRow(ctx, `SELECT actor, details->>'reason', target_id FROM audit_log WHERE action = 'account.access_remove'`).Scan(&actor, &reason, &target); err != nil ||
		actor != store.ActorCLI || reason != "operator" || target != fmt.Sprint(j.ID) {
		t.Fatalf("remove entry: %s %s %s %v", actor, reason, target, err)
	}
	// Moving bob to another group ends his entry, and set-group says so.
	if err := runCmd(t, newGroupCmd(), "", "add", "Other"); err != nil {
		t.Fatal(err)
	}
	s = out(func() error { return runUser(t, "", "set-group", "bob", "Other") })
	if want := fmt.Sprintf("access by address ended: %d bob@ex.com on o/journal for bob", eb.ID); !strings.Contains(s, want) {
		t.Errorf("set-group lacks %q:\n%s", want, s)
	}
}
