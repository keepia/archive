package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/config"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// group add --deduplicate and group set-deduplicate (#35, part 2): the
// setting is chosen at creation (off without the flag), changes until the
// first account enters the group and is refused afterwards; group list
// shows it, "(fixed)" once fixed and "waiting" for a group that waits for
// its choice after the upgrade, whose "off" then prints its estimate
// (TestGroupChoiceCLI). Counter-proof: let set-deduplicate ignore ErrGroupSettingFixed
// (return nil for it), and the change after the first account "succeeds":
// the test fails at "after the first account".
func TestGroupDeduplicateCLI(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	ctx := context.Background()
	group := func(args ...string) (string, error) {
		t.Helper()
		cmd := newGroupCmd()
		var b bytes.Buffer
		cmd.SetOut(&b)
		err := runCmd(t, cmd, "", args...)
		return b.String(), err
	}
	if _, err := st.CreateUser(ctx, "root", "h", true); err != nil {
		t.Fatal(err)
	}
	if out, err := group("add", "An", "--deduplicate"); err != nil || !strings.Contains(out, `group "An" created, deduplication on`) {
		t.Fatalf("add --deduplicate: %q %v", out, err)
	}
	if out, err := group("add", "Aus"); err != nil || !strings.Contains(out, `group "Aus" created, deduplication off`) {
		t.Fatalf("add: %q %v", out, err)
	}
	for _, step := range []struct{ arg, want string }{
		{"ON", `group "Aus": deduplication on`},
		{"on", `group "Aus" already has deduplication on`},
		{"off", `group "Aus": deduplication off`},
	} {
		if out, err := group("set-deduplicate", "aus", step.arg); err != nil || !strings.Contains(out, step.want) {
			t.Fatalf("set-deduplicate %s: %q %v", step.arg, out, err)
		}
	}
	if _, err := group("set-deduplicate", "Aus", "ja"); err == nil || !strings.Contains(err.Error(), "want on or off") {
		t.Fatalf("a bad setting: %v", err)
	}
	if _, err := group("set-deduplicate", "nosuch", "on"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown group: %v", err)
	}
	aus, err := st.GetGroupByName(ctx, "Aus")
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "ute", PasswordHash: "h", GroupID: aus.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAccount(ctx, &store.Account{Kind: store.KindImport, Name: "x", OwnerID: &u.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := group("set-deduplicate", "Aus", "on"); err == nil || !strings.Contains(err.Error(), "the deduplication setting is fixed") {
		t.Fatalf("after the first account: %v", err)
	}
	out, err := group("list")
	if err != nil || !regexpMatch(`(?m)^NAME\s+USERS\s+ACCOUNTS\s+DEDUPLICATE\s+QUOTA`, out) || !regexpMatch(`(?m)^An\s+0\s+0\s+on\s+-`, out) ||
		!regexpMatch(`(?m)^Aus\s+1\s+1\s+off \(fixed\)\s+-`, out) || !regexpMatch(`(?m)^Default\s+1\s+0\s+off\s+-`, out) {
		t.Fatalf("list: %q %v", out, err)
	}

	// The upgrade: Aus, with an account, waits for its choice.
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	if err := storetest.IntoLegacyStore(ctx, c); err != nil {
		t.Fatal(err)
	}
	storetest.DownStoreSplit(t, st)
	if m, err := st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00048") {
		t.Fatalf("down: %s %v", m, err)
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if out, err := group("list"); err != nil || !regexpMatch(`(?m)^Aus\s+1\s+1\s+waiting\s+-`, out) || !regexpMatch(`(?m)^An\s+0\s+0\s+off\s+-`, out) {
		t.Fatalf("list after the upgrade: %q %v", out, err)
	}
	if out, err := group("set-deduplicate", "Aus", "off"); err != nil || !strings.Contains(out, `group "Aus" waits for its deduplication choice.`) {
		t.Fatalf("the waiting group: %q %v", out, err)
	}
}
