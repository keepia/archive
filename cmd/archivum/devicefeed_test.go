package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

func feedEpoch(t *testing.T, conn *pgx.Conn) string {
	t.Helper()
	var e string
	if err := conn.QueryRow(context.Background(), `SELECT epoch::text FROM offline_feed`).Scan(&e); err != nil {
		t.Fatal(err)
	}
	return e
}

// TestDeviceFeedReset: the command sets a new epoch of the offline feed
// each time. Counter-proof: leave ResetOfflineFeed out.
func TestDeviceFeedReset(t *testing.T) {
	s := newArchiveSetup(t)
	conn := connectDB(t, s.url)
	seen := map[string]bool{feedEpoch(t, conn): true}
	for range 2 {
		var out bytes.Buffer
		cmd := newDeviceFeedCmd()
		cmd.SetOut(&out)
		if err := runCmd(t, cmd, "", "reset"); err != nil || !strings.Contains(out.String(), "every device syncs its offline copy again") {
			t.Fatalf("reset: %v\n%s", err, out.String())
		}
		if e := feedEpoch(t, conn); seen[e] {
			t.Fatalf("the epoch %s again", e)
		} else {
			seen[e] = true
		}
	}
}

// TestRestoreSetsOfflineEpoch: every way through restore-dump's
// reconciliation sets a new epoch: --reconcile-only, a dump that needs a
// later migration (it then stops), and --hold, as ./archivum uses it. A
// dump from before the change log has none to set. Counter-proofs: leave
// the call out of reconcileRestored; make it after the check of the
// migrations.
func TestRestoreSetsOfflineEpoch(t *testing.T) {
	ctx := context.Background()
	s := newArchiveSetup(t)
	secret, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, secret)
	conn := connectDB(t, s.url)
	epoch := feedEpoch(t, conn)
	renewed := func(what string, conn *pgx.Conn) {
		t.Helper()
		if e := feedEpoch(t, conn); e == epoch {
			t.Fatalf("%s: the epoch of the dump stays", what)
		} else {
			epoch = e
		}
	}
	if out, err := runRestoreDump(t, "--reconcile-only"); err != nil {
		t.Fatalf("--reconcile-only: %v\n%s", err, out)
	}
	renewed("--reconcile-only", conn)

	// The change log is there, a migration is missing.
	if _, err := conn.Exec(ctx, `DELETE FROM goose_db_version WHERE version_id = (SELECT max(version_id) FROM goose_db_version)`); err != nil {
		t.Fatal(err)
	}
	if out, err := runRestoreDump(t, "--reconcile-only"); err != nil || !strings.Contains(out, "older than this version") {
		t.Fatalf("a dump that needs a migration: %v\n%s", err, out)
	}
	renewed("a dump that needs a migration", conn)

	st, conn := switchDatabase(t)
	in, out, done := startHold(t)
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	epoch = feedEpoch(t, conn)
	if _, err := io.WriteString(in, holdRestored+"\n"); err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(out)
	if err := <-done; err != nil {
		t.Fatalf("--hold: %v\n%s", err, rest)
	}
	renewed("--hold", conn)

	storetest.DownAbove(t, st, 59)
	if out, err := runRestoreDump(t, "--reconcile-only"); err != nil || !strings.Contains(out, "older than this version") {
		t.Fatalf("a dump from before the change log: %v\n%s", err, out)
	}
}

// TestStartChecksOfflineIdentity: serve sets a new epoch when the database
// is another one than the feed was written in, before it is ready, and
// logs the reason; the next start and the worker do not. Counter-proof:
// leave offlineIdentity out of prepareInstance.
func TestStartChecksOfflineIdentity(t *testing.T) {
	ctx := context.Background()
	_, url := storetest.NewWithURL(t)
	newInstanceEnv(t, url)
	conn := connectDB(t, url)
	start := func(role string, want bool) {
		t.Helper()
		before := feedEpoch(t, conn)
		logs, err := prepare(t, ctx, role)
		if err != nil {
			t.Fatalf("%s: %v\n%s", role, err, logs)
		}
		if got := feedEpoch(t, conn) != before; got != want || strings.Contains(logs, `reason="`+store.EpochOtherDatabase+`"`) != want {
			t.Fatalf("%s: new epoch %v, want %v\n%s", role, got, want, logs)
		}
	}
	start("serve", false)
	if _, err := conn.Exec(ctx, `UPDATE offline_feed SET identity = '1/1'`); err != nil {
		t.Fatal(err)
	}
	start("worker", false)
	start("serve", true)
	start("serve", false)
}
