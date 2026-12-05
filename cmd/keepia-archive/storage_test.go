package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"

	"github.com/keepia/archive/internal/config"
	"github.com/keepia/archive/internal/crypto"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// storageCLI is an instance after the upgrade to message stores: group
// Aus waits for its choice; ute's and uwe's import accounts write into
// its group store and share one message, "one"; ute also has "two".
type storageCLI struct {
	t   *testing.T
	st  *store.Store
	url string
	ctx context.Context
	aus *store.Group
}

func newStorageCLI(t *testing.T) *storageCLI {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvDataDir, t.TempDir())
	t.Setenv(config.EnvLogLevel, "error")
	key, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, key)
	t.Setenv(config.EnvCommand, "ka")
	c := &storageCLI{t: t, st: st, url: url, ctx: context.Background()}
	aus, err := st.CreateGroupWith(c.ctx, "Aus", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"ute", "uwe"} {
		usr, err := st.CreateUserInGroup(c.ctx, store.NewUser{Name: u, PasswordHash: "h", GroupID: aus.ID})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.CreateAccount(c.ctx, &store.Account{Kind: store.KindImport, Name: u + "-mail", OwnerID: &usr.ID}); err != nil {
			t.Fatal(err)
		}
	}
	storetest.Waiting(t, st, url)
	if c.aus, err = st.GetGroupByName(c.ctx, "Aus"); err != nil || !c.aus.Waiting() {
		t.Fatalf("Aus after the upgrade: %+v %v", c.aus, err)
	}
	dir, one := t.TempDir(), t.TempDir()
	for name, content := range map[string]string{"one.eml": "Subject: one\n\n1\n", "two.eml": "Subject: two\n\ntwo\n"} {
		for _, d := range []string{dir, one} {
			if d == one && name != "one.eml" {
				continue
			}
			if err := os.WriteFile(d+"/"+name, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, imp := range []struct{ user, from string }{{"ute", dir}, {"uwe", one}} {
		if out, err := c.run(newImportCmd(), imp.user+"-mail", "--from", imp.from, "--format", "eml", "--folder", "in", "--user", imp.user); err != nil {
			t.Fatalf("import %s: %v\n%s", imp.user, err, out)
		}
	}
	return c
}

func (c *storageCLI) run(cmd *cobra.Command, args ...string) (string, error) {
	c.t.Helper()
	var b bytes.Buffer
	cmd.SetOut(&b)
	cmd.SetErr(&b)
	err := runCmd(c.t, cmd, "", args...)
	return b.String(), err
}

func (c *storageCLI) status() string {
	c.t.Helper()
	return captureStdout(c.t, func() {
		if err := runCmd(c.t, newStatusCmd(), ""); err != nil {
			c.t.Error(err)
		}
	})
}

// state is what a choice may change: the setting, the stores, the rows
// and the store jobs.
func (c *storageCLI) state() string {
	c.t.Helper()
	g, err := c.st.GetGroup(c.ctx, c.aus.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString(dedupState(g))
	accounts, err := c.st.ListAccounts(c.ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, a := range accounts {
		s, err := c.st.AccountStoreOf(c.ctx, a.ID)
		if err != nil {
			c.t.Fatal(err)
		}
		b.WriteString(" " + a.Name + ":" + digits(s.Store))
	}
	stats, err := c.st.JobStats(c.ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, s := range stats {
		if s.Kind == store.JobStoreSeparate || s.Kind == store.JobStoreSplit {
			b.WriteString(" " + s.Kind + ":" + digits(s.Queued+s.Retrying+s.Running))
		}
	}
	return b.String()
}

// TestGroupChoiceCLI: for waiting group Aus, status names it; "off"
// without --yes prints the estimate (2 accounts; 1 copy of the 1 message
// both hold) and changes nothing; "off --yes" fixes the choice and
// queues the group's separation; a second choice is refused; status no
// longer names Aus, and the serve warning names exactly the waiting
// groups. Counter-proofs: let "off" without --yes go on to the choice
// (drop the "!yes" branch), and no estimate is printed ("estimate");
// list the waiting groups by "deduplicate_fixed_at IS NULL" (the open
// new group Neu then too), and status names Neu ("status before").
func TestGroupChoiceCLI(t *testing.T) {
	c := newStorageCLI(t)
	if _, err := c.st.CreateGroupWith(c.ctx, "Neu", false); err != nil {
		t.Fatal(err)
	}
	status := c.status()
	if !strings.Contains(status, "customer groups waiting for a deduplication choice: Aus (ka group set-deduplicate NAME on|off)\n") {
		t.Fatalf("status before:\n%s", status)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	warnWaitingGroups(c.ctx, c.st, log)
	if got := logs.String(); !strings.Contains(got, `groups=Aus command="ka group set-deduplicate NAME on|off"`) {
		t.Fatalf("serve warning: %s", got)
	}

	before := c.state()
	out, err := c.run(newGroupCmd(), "set-deduplicate", "aus", "off")
	if err != nil || !strings.Contains(out, `"off" gives each of its 2 account(s) its own message store;`) ||
		!strings.Contains(out, "the storage split then writes 1 copies (") || !strings.Contains(out, ") of 1 message(s) several of them hold.") ||
		!strings.Contains(out, "Nothing changed. To choose it (fixed for good): ka group set-deduplicate Aus off --yes") {
		t.Fatalf("estimate: %v\n%s", err, out)
	}
	if after := c.state(); after != before {
		t.Fatalf("estimate changed: %s -> %s", before, after)
	}

	out, err = c.run(newGroupCmd(), "set-deduplicate", "Aus", "off", "--yes")
	if err != nil || !strings.Contains(out, `group "Aus": deduplication off (fixed)`) {
		t.Fatalf("off --yes: %v\n%s", err, out)
	}
	if got := c.state(); !strings.HasPrefix(got, "off (fixed) ") || !strings.Contains(got, " store_separate:1") {
		t.Fatalf("after off --yes: %s", got)
	}
	if _, err := c.run(newGroupCmd(), "set-deduplicate", "Aus", "on"); err == nil || !strings.Contains(err.Error(), "the deduplication setting is fixed") {
		t.Fatalf("second choice: %v", err)
	}
	if status := c.status(); strings.Contains(status, "waiting for a deduplication choice") {
		t.Fatalf("status after:\n%s", status)
	}
	logs.Reset()
	tick := make(chan time.Time)
	ctx, cancel := context.WithCancel(c.ctx)
	done := make(chan struct{})
	go func() {
		waitingGroupsWarner(ctx, c.st, log, tick)
		close(done)
	}()
	tick <- time.Now()
	cancel()
	<-done
	if got := logs.String(); got != "" {
		t.Fatalf("warning after the choice: %s", got)
	}
}

// TestGroupChoiceOnCLI: "on" for a waiting group fixes it and changes
// nothing else: no store, no job. Counter-proof: let
// ChooseGroupDeduplicate queue the group's separation for "on" too, and
// the state changes ("on changed more").
func TestGroupChoiceOnCLI(t *testing.T) {
	c := newStorageCLI(t)
	before := c.state()
	out, err := c.run(newGroupCmd(), "set-deduplicate", "Aus", "on")
	if err != nil || !strings.Contains(out, `group "Aus": deduplication on (fixed)`) {
		t.Fatalf("on: %v\n%s", err, out)
	}
	if after := c.state(); after != strings.Replace(before, "waiting", "on (fixed)", 1) {
		t.Fatalf("on changed more: %s -> %s", before, after)
	}
}

// TestSeparateCLI: user separate gives each of ute's accounts on the group
// store its own store, queues its separation and writes the audit entry;
// a second run finds nothing to separate; account separate of an account
// that has its own store says so; status shows the open separation; and
// storage split queues the split and the open separation again after
// they failed. Counter-proofs: let GroupStoreAccountsOf return every
// account of the user, also one with its own store, and the second run
// prints "already has its own message store" instead of "nothing to
// separate" ("second run"); leave the open separations out of storage split, and
// ute's failed separation stays failed ("requeued"). storage split also
// restarts both jobs while they wait for a retry with a cursor: fresh
// payload, no attempts, due now. Counter-proof: call EnqueueJobs instead
// of RestartStoreJobs in storage split, and the waiting jobs keep their
// cursor, attempts and time ("restarted").
func TestSeparateCLI(t *testing.T) {
	c := newStorageCLI(t)
	out, err := c.run(newUserCmd(), "separate", "ute")
	if err != nil || !strings.Contains(out, `account "ute-mail" has its own message store; its messages are separated in the background (ka status)`) {
		t.Fatalf("user separate: %v\n%s", err, out)
	}
	accounts, err := c.st.ListAccountsByName(c.ctx, "ute-mail")
	if err != nil || len(accounts) != 1 {
		t.Fatal(accounts, err)
	}
	ute := accounts[0]
	s, err := c.st.AccountStoreOf(c.ctx, ute.ID)
	if err != nil || s.Group != nil {
		t.Fatalf("ute's store: %+v %v", s, err)
	}
	conn, err := pgx.Connect(c.ctx, c.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(c.ctx) }()
	var audit string
	if err := conn.QueryRow(c.ctx, `SELECT string_agg(target_name || ' ' || (details->>'phase'), ',') FROM audit_log
		WHERE action = 'account.storage_separate'`).Scan(&audit); err != nil || audit != "ute-mail start" {
		t.Fatalf("audit: %q %v", audit, err)
	}
	if out, err := c.run(newUserCmd(), "separate", "ute"); err != nil || !strings.Contains(out, `user "ute" has no account on a group's message store; nothing to separate`) {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	if out, err := c.run(newAccountCmd(), "separate", "ute-mail"); err != nil || !strings.Contains(out, `account "ute-mail" already has its own message store`) {
		t.Fatalf("account separate: %v\n%s", err, out)
	}
	if status := c.status(); !regexpMatch(`(?m)^storage separation of account "ute-mail" from group "Aus": 0 messages examined, 0 moved, 0 copied, 0 skipped, started `, status) {
		t.Fatalf("status:\n%s", status)
	}

	if _, err := conn.Exec(c.ctx, `UPDATE jobs SET state = 'failed', finished_at = now() WHERE kind IN ('store_split', 'store_separate')`); err != nil {
		t.Fatal(err)
	}
	out, err = c.run(newStorageCmd(), "split")
	if err != nil || !strings.Contains(out, "storage split queued, and 1 open separation(s); ka status shows the progress") {
		t.Fatalf("storage split: %v\n%s", err, out)
	}
	jobRows := func() []string {
		t.Helper()
		var got []string
		rows, err := conn.Query(c.ctx, `SELECT kind || ' ' || key || ' ' || state || ' ' || coalesce(payload::text, '') ||
			' attempts=' || attempts || ' due=' || (run_after <= now()) || ' error=' || (last_error IS NOT NULL) FROM jobs
			WHERE kind IN ('store_split', 'store_separate') ORDER BY kind, key`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		if rows.Err() != nil {
			t.Fatal(rows.Err())
		}
		return got
	}
	want := []string{"store_separate a" + digits(ute.ID) + " queued {\"to\": " + digits(s.Store) + "} attempts=0 due=true error=false",
		"store_split v1 queued {} attempts=0 due=true error=false"}
	if got := jobRows(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("requeued: %q, want %q", got, want)
	}

	// Both jobs wait for a retry, with a cursor: storage split starts
	// them afresh at once (RestartStoreJobs), with no cursor and no
	// attempts.
	if _, err := conn.Exec(c.ctx, `UPDATE jobs SET attempts = 2, run_after = now() + interval '1 hour', last_error = 'still shared',
		payload = CASE kind WHEN 'store_split' THEN '{"after": 7, "wait": true, "waits": 2, "started": true}'::jsonb
		ELSE payload || '{"after": "ff", "wait": true, "shared": true}'::jsonb END
		WHERE kind IN ('store_split', 'store_separate')`); err != nil {
		t.Fatal(err)
	}
	out, err = c.run(newStorageCmd(), "split")
	if err != nil || !strings.Contains(out, "storage split queued, and 1 open separation(s); ka status shows the progress") {
		t.Fatalf("storage split of waiting jobs: %v\n%s", err, out)
	}
	if got := jobRows(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("restarted: %q, want %q", got, want)
	}
}

// TestSplitLine: the status line of the storage split while it runs and
// after it, with the skipped and deferred rows; none before its first
// run. Counter-proof: compute the percentage from the copies instead of
// the rows examined, and the running line says 2 % ("running").
func TestSplitLine(t *testing.T) {
	t.Setenv(config.EnvCommand, "ka")
	start, end := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local), time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	if got := splitLine(store.SplitStatus{}); got != "" {
		t.Fatalf("before: %q", got)
	}
	sp := store.SplitStatus{StartedAt: &start, RowsTotal: 30000, RowsExamined: 12345, Copies: 812, BytesWritten: 2254857830}
	if got, want := splitLine(sp), "storage split: 41 % (12,345 of 30,000 messages examined), 812 copies, 2.1 GiB written, started 2026-12-01 10:00:00"; got != want {
		t.Fatalf("running:\n%q\nwant %q", got, want)
	}
	sp.FinishedAt, sp.RowsExamined, sp.Skipped, sp.Deferred = &end, 30000, 2, 1
	if got, want := splitLine(sp), "storage split: done 2026-12-01 12:00:00, 30,000 messages examined, 812 copies, 2.1 GiB written, "+
		"1 deferred (a deletion run or a message job holds them), 2 skipped: files missing or damaged (ka verify names them; after restoring them: ka storage split)"; got != want {
		t.Fatalf("done:\n%q\nwant %q", got, want)
	}
}
