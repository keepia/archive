package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/pklnx/archivum/internal/blobcrypt"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/store"
)

// TestAccountEncrypt (#22, part 3a): `account encrypt NAME on` creates the
// content key with the keyring of encryption at rest, switches the account
// to enabling and queues the job; status shows the run; `off` without
// --yes prints what becomes plaintext and changes nothing; `off --yes`
// switches; a switch the same way says so and changes nothing. Each switch
// is one audit entry account.encryption with the operator, the account and
// the states (Done-when 4). Counter-proof: let off ignore --yes (the
// preview branch for every off): the account stays enabling, and the test
// fails at "off --yes".
func TestAccountEncrypt(t *testing.T) {
	s := newArchiveSetup(t)
	ctx := context.Background()
	t.Setenv(config.EnvOperator, "alex")
	kek := enableForTest(t, s.st, store.BlobOn)
	t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(kek))
	anna := s.accs["anna"]
	state := func() string {
		st, err := s.st.AccountContentState(ctx, anna.ID)
		if err != nil {
			t.Fatal(err)
		}
		return st.State
	}
	run := func(args ...string) string {
		t.Helper()
		var b strings.Builder
		root := newAccountCmd()
		root.SetOut(&b)
		if err := runCmd(t, root, "", append([]string{"encrypt", "mail", "--user", "anna"}, args...)...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return b.String()
	}

	out := run("on")
	if !strings.Contains(out, "content key created") || !strings.Contains(out, "content encryption enabling (was off)") || state() != store.ContentEnabling {
		t.Fatalf("on: %q, state %s", out, state())
	}
	var serr error
	status := captureStdout(t, func() { serr = runCmd(t, newStatusCmd(), "") })
	if serr != nil || !strings.Contains(status, `content encryption of account "mail" of "anna": encrypting, 0 of 0 messages converted`) {
		t.Fatalf("status: %q %v", status, serr)
	}
	if out := run("on"); !strings.Contains(out, "already enabling") {
		t.Fatalf("on again: %q", out)
	}
	if out := run("off"); !strings.Contains(out, "Nothing was changed") || state() != store.ContentEnabling {
		t.Fatalf("off: %q, state %s", out, state())
	}
	if out := run("off", "--yes"); !strings.Contains(out, "content encryption disabling (was enabling)") || state() != store.ContentDisabling {
		t.Fatalf("off --yes: %q, state %s", out, state())
	}
	c, err := pgx.Connect(ctx, s.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	rows, err := c.Query(ctx, `SELECT format('%s %s %s %s>%s', action, details->>'operator', target_name, details->>'from', details->>'to')
		FROM audit_log WHERE action = 'account.encryption' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"account.encryption alex mail off>enabling", "account.encryption alex mail enabling>disabling"}
	if !slices.Equal(got, want) {
		t.Fatalf("audit: %q, want %q", got, want)
	}
}

// logDefaults is PostgreSQL's default logging as current_setting gives
// it, changed by set.
func logDefaults(set func(*store.PostgresLogging)) store.PostgresLogging {
	l := store.PostgresLogging{Statement: "none", MinDuration: "-1", MinDurationSample: "-1", StatementSampleRate: "1",
		TransactionSampleRate: "0", ParameterMaxLength: "-1", ParameterMaxLengthOnError: "0"}
	if set != nil {
		set(&l)
	}
	return l
}

// TestPostgresLogsParameters: the status warning is shown when PostgreSQL
// logs statements (log_statement other than none, a
// log_min_duration_statement, a log_min_duration_sample at a sample rate
// above 0, or a log_transaction_sample_rate above 0) with their
// parameters, or parameters of failing statements. Counter-proofs: drop
// the on-error setting from LogsParameters: the case "on error only"
// fails; drop the two sample settings: the cases "sampled slow
// statements" and "sampled transactions" fail.
func TestPostgresLogsParameters(t *testing.T) {
	for _, c := range []struct {
		name string
		l    store.PostgresLogging
		want bool
	}{
		{"defaults of PostgreSQL", logDefaults(nil), false},
		{"all statements", logDefaults(func(l *store.PostgresLogging) { l.Statement = "all" }), true},
		{"slow statements", logDefaults(func(l *store.PostgresLogging) { l.MinDuration = "250ms" }), true},
		{"slow statements without parameters", logDefaults(func(l *store.PostgresLogging) { l.MinDuration = "250ms"; l.ParameterMaxLength = "0" }), false},
		{"on error only", logDefaults(func(l *store.PostgresLogging) { l.ParameterMaxLength = "0"; l.ParameterMaxLengthOnError = "-1" }), true},
		{"sampled slow statements", logDefaults(func(l *store.PostgresLogging) { l.MinDurationSample = "0" }), true},
		{"sampled slow statements at rate 0", logDefaults(func(l *store.PostgresLogging) { l.MinDurationSample = "0"; l.StatementSampleRate = "0" }), false},
		{"sampled transactions", logDefaults(func(l *store.PostgresLogging) { l.TransactionSampleRate = "0.01" }), true},
		{"sampled transactions without parameters", logDefaults(func(l *store.PostgresLogging) {
			l.TransactionSampleRate = "0.01"
			l.ParameterMaxLength = "0"
		}), false},
	} {
		if got := c.l.LogsParameters(); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestComposeLogsNoParameters: the compose file starts PostgreSQL with
// the logging of statement parameters off, also for failing statements
// (#22, part 3a). Counter-proof: remove log_parameter_max_length_on_error
// from the postgres command: the test fails.
func TestComposeLogsNoParameters(t *testing.T) {
	compose, err := os.ReadFile("../../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Services map[string]struct {
			Command []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(compose, &file); err != nil {
		t.Fatal(err)
	}
	cmd := strings.Join(file.Services["postgres"].Command, " ")
	for _, want := range []string{"-c log_parameter_max_length=0", "-c log_parameter_max_length_on_error=0"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("postgres command %q lacks %q", cmd, want)
		}
	}
}

// TestAccountEncryptNeedsAtRestOn (#22, part 3a, review 2 finding 1):
// `account encrypt NAME on` refuses unless encryption at rest is on, also
// when the keyring file still opens with the archive key (after
// `encryption disable`) and during a conversion in either direction; it
// creates no content key and leaves the account off. Counter-proof: drop
// the atRestOn check from store.SwitchContentEncryption: every case
// switches the account to enabling, and "off after disable" prints
// "content key created".
func TestAccountEncryptNeedsAtRestOn(t *testing.T) {
	for _, c := range []struct{ name, state, want string }{
		{"never enabled", "", "encryption at rest, which is off (./archivum encryption enable)"},
		{"off after disable", "disabled", "encryption at rest, which is off (./archivum encryption enable)"},
		{"encrypting", store.BlobEncrypting, "it is still encrypting"},
		{"decrypting", store.BlobDecrypting, "it is decrypting"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newArchiveSetup(t)
			ctx := context.Background()
			t.Setenv(config.EnvOperator, "alex")
			switch c.state {
			case "":
			case "disabled":
				// What `encryption disable` leaves: state off, the keyring
				// file stays and opens with the archive key.
				t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(enableForTest(t, s.st, store.BlobOn)))
				if err := s.st.ClearBlobEncryption(ctx); err != nil {
					t.Fatal(err)
				}
			default:
				t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(enableForTest(t, s.st, c.state)))
			}
			var b strings.Builder
			root := newAccountCmd()
			root.SetOut(&b)
			err := runCmd(t, root, "", "encrypt", "mail", "--user", "anna", "on")
			var notOn *store.AtRestNotOnError
			if !errors.As(err, &notOn) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("on: %v, out %q; want an *AtRestNotOnError with %q", err, b.String(), c.want)
			}
			st, err := s.st.AccountContentState(ctx, s.accs["anna"].ID)
			if err != nil || st.State != store.ContentOff {
				t.Fatalf("state %q %v, want off", st.State, err)
			}
			conn, err := pgx.Connect(ctx, s.url)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(ctx) }()
			var keys int
			if err := conn.QueryRow(ctx, `SELECT count(*) FROM content_keys`).Scan(&keys); err != nil || keys != 0 {
				t.Fatalf("content keys: %d %v, want none", keys, err)
			}
		})
	}
}

// TestContentRunLine (#22, part 3a, Done-when 3; review 1 finding 1,
// review 2 finding 4): the status line of an open switch says why it
// waits, for each reason, with the count in the singular for one message.
// Counter-proofs: drop the ContentWaitFile case of contentRunLine: the
// cases "file" and "one file" fail; print the skipped files of the
// separation always: the case "separation" fails; drop the reseal case
// (#110): the case "reseal" says encrypting.
func TestContentRunLine(t *testing.T) {
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
	base := store.ContentRun{AccountName: "info", OwnerName: "anna", Direction: "on", StartedAt: started, Total: 30000, Done: 1200}
	at := ", started " + started.Format(time.DateTime)
	head := `content encryption of account "info" of "anna": encrypting, 1,200 of 30,000 messages converted`
	with := func(set func(*store.ContentRun)) store.ContentRun {
		r := base
		set(&r)
		return r
	}
	for _, c := range []struct {
		name string
		r    store.ContentRun
		want string
	}{
		{"working", base, head + at},
		{"without owner, decrypting, moves", with(func(r *store.ContentRun) { r.OwnerName, r.Direction, r.Moves = "", "off", 40 }),
			`content encryption of account "info": decrypting, 1,200 of 30,000 messages converted, 40 moved from older stores` + at},
		{"file", with(func(r *store.ContentRun) { r.Waiting, r.WaitingRows = store.ContentWaitFile, 3 }),
			head + at + "; waiting: 3 messages have a missing or damaged file, run verify"},
		{"one file", with(func(r *store.ContentRun) { r.Waiting, r.WaitingRows = store.ContentWaitFile, 1 }),
			head + at + "; waiting: 1 message has a missing or damaged file, run verify"},
		{"separation", with(func(r *store.ContentRun) { r.Waiting, r.WaitingRows = store.ContentWaitSeparation, 1500 }),
			head + at + "; waiting for the separation from the group's store (1,500 messages)"},
		{"separation with skipped files", with(func(r *store.ContentRun) {
			r.Waiting, r.WaitingRows, r.SeparationSkip = store.ContentWaitSeparation, 2, 1
		}),
			head + at + "; waiting for the separation from the group's store (2 messages): 1 message has a missing or damaged file, run verify"},
		{"split", with(func(r *store.ContentRun) { r.Waiting, r.WaitingRows = store.ContentWaitSplit, 1 }),
			head + at + "; waiting for the storage split (1 message shared with other accounts)"},
		{"deferred", with(func(r *store.ContentRun) { r.Waiting, r.WaitingRows = store.ContentWaitDeferred, 7 }),
			head + at + "; waiting for a deletion run or a message job (7 messages)"},
		{"reseal", with(func(r *store.ContentRun) { r.Direction = store.ContentRunReseal }),
			`content encryption of account "info" of "anna": resealing under the new content key, 1,200 of 30,000 messages converted` + at},
	} {
		if got := contentRunLine(c.r); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

// TestContentLoggingWarning (#22, part 3a; review 1 finding 4, review 2
// findings 4 and 9): against a database whose PostgreSQL logs statements
// with their parameters, `account encrypt NAME on` and status print the
// warning; a sampled log (log_min_duration_sample) warns too, and stops
// at a sample rate of 0. Counter-proofs: never print the warning in
// status: the status checks fail; drop it from `account encrypt NAME on`:
// the check of its output fails.
func TestContentLoggingWarning(t *testing.T) {
	s := newArchiveSetup(t)
	ctx := context.Background()
	t.Setenv(config.EnvOperator, "alex")
	t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(enableForTest(t, s.st, store.BlobOn)))
	c, err := pgx.Connect(ctx, s.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	// For the next connections of the test's database (each command opens
	// its own).
	set := func(setting string) {
		t.Helper()
		if _, err := c.Exec(ctx, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET `+setting+`', current_database()); END $$`); err != nil {
			t.Fatal(err)
		}
	}
	status := func() string {
		t.Helper()
		var serr error
		out := captureStdout(t, func() { serr = runCmd(t, newStatusCmd(), "") })
		if serr != nil {
			t.Fatal(serr)
		}
		return out
	}
	const warning = "warning: PostgreSQL writes statements with their parameters to its log"
	set("log_min_duration_statement = 0")
	var b strings.Builder
	root := newAccountCmd()
	root.SetOut(&b)
	if err := runCmd(t, root, "", "encrypt", "mail", "--user", "anna", "on"); err != nil || !strings.Contains(b.String(), warning+" (log_statement=none, log_min_duration_statement=0,") {
		t.Fatalf("on: %v, out %q", err, b.String())
	}
	if out := status(); !strings.Contains(out, warning) {
		t.Fatalf("status with log_min_duration_statement = 0: %q", out)
	}
	set("log_min_duration_statement = -1")
	if out := status(); strings.Contains(out, "warning: PostgreSQL") {
		t.Fatalf("status with the defaults: %q", out)
	}
	set("log_min_duration_sample = 0")
	if out := status(); !strings.Contains(out, "log_min_duration_sample=0, log_statement_sample_rate=1,") {
		t.Fatalf("status with log_min_duration_sample = 0: %q", out)
	}
	set("log_statement_sample_rate = 0")
	if out := status(); strings.Contains(out, "warning: PostgreSQL") {
		t.Fatalf("status with log_statement_sample_rate = 0: %q", out)
	}
}

// TestGroupSetEncryption (#22, part 3b): `group set-encryption` sets the
// default (creating the first content key with the archive key), the
// lock and "no offline copies" (pklnx/archivum#247), one audit entry group.encryption each, and says when a value is
// unchanged; `group list` shows them, `account list` the account's state.
// With the lock on, `account encrypt NAME off` refuses, with and without
// --yes, naming the group and the unlock command, and changes nothing;
// unlocked it switches. Without a flag, or with a bad value, it refuses.
// Counter-proofs: drop the ContentSwitchLock pre-check from account
// encrypt: off without --yes prints its preview, at "off while locked";
// print the group list without the ENC columns: at "group list"; pass the
// lock for --no-offline-copies: at "no offline copies".
func TestGroupSetEncryption(t *testing.T) {
	s := newArchiveSetup(t)
	ctx := context.Background()
	t.Setenv(config.EnvOperator, "alex")
	kek := enableForTest(t, s.st, store.BlobOn)
	t.Setenv(config.EnvArchiveKey, blobcrypt.EncodeKEK(kek))
	cmdOut := func(root *cobra.Command, args ...string) (string, error) {
		t.Helper()
		var b strings.Builder
		root.SetOut(&b)
		err := runCmd(t, root, "", args...)
		return b.String(), err
	}
	group := func(args ...string) (string, error) { return cmdOut(newGroupCmd(), args...) }

	if _, err := group("set-encryption", "Default"); err == nil || !strings.Contains(err.Error(), "give at least one of --default on|off, --lock on|off and --no-offline-copies on|off") {
		t.Fatalf("no flag: %v", err)
	}
	if _, err := group("set-encryption", "Default", "--lock", "ja"); err == nil || !strings.Contains(err.Error(), "want on or off") {
		t.Fatalf("a bad value: %v", err)
	}
	out, err := group("set-encryption", "Default", "--default", "on", "--lock", "on")
	if err != nil || !strings.Contains(out, "content key created") || !strings.Contains(out, `group "Default": encryption default on`) ||
		!strings.Contains(out, "existing accounts keep their state") || !strings.Contains(out, `group "Default": encryption lock on`) {
		t.Fatalf("set: %q %v", out, err)
	}
	if out, err := group("set-encryption", "Default", "--lock", "on"); err != nil || !strings.Contains(out, "the encryption lock is already on") {
		t.Fatalf("unchanged: %q %v", out, err)
	}
	if _, err := group("set-encryption", "Default", "--no-offline-copies", "ja"); err == nil || !strings.Contains(err.Error(), `--no-offline-copies "ja": want on or off`) {
		t.Fatalf("a bad value for offline copies: %v", err)
	}
	for _, want := range []string{`group "Default": no offline copies on;`, "no offline copies is already on"} {
		if out, err := group("set-encryption", "Default", "--no-offline-copies", "on"); err != nil || !strings.Contains(out, want) {
			t.Fatalf("no offline copies: %q %v, want %q", out, err, want)
		}
	}
	out, err = group("list")
	if err != nil || !regexpMatch(`(?m)^NAME\s+USERS\s+ACCOUNTS\s+DEDUPLICATE\s+QUOTA\s+USED\s+STATE\s+CREATED\s+ENC-DEFAULT\s+ENC-LOCK\s+NO-OFFLINE$`, out) ||
		!regexpMatch(`(?m)^Default\s+2\s+2\s+.*\s+on\s+on\s+on$`, out) {
		t.Fatalf("group list: %q %v", out, err)
	}

	// anna's account switched on, then off while locked.
	if _, err := s.st.SwitchContentEncryption(ctx, s.accs["anna"].ID, true, nil); err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() { err = runCmd(t, newAccountCmd(), "", "list") })
	if err != nil || !regexpMatch(`(?m)^NAME\s+OWNER\s+GROUP\s+SERVER\s+LOGIN\s+STATE\s+INCLUDE\s+EXCLUDE\s+ENCRYPTION$`, out) ||
		!regexpMatch(`(?m)^mail\s+anna\s.*\senabling$`, out) || !regexpMatch(`(?m)^mail\s+bob\s.*\soff$`, out) {
		t.Fatalf("account list: %q %v", out, err)
	}
	for _, args := range [][]string{{"off"}, {"off", "--yes"}} {
		out, err := cmdOut(newAccountCmd(), append([]string{"encrypt", "mail", "--user", "anna"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), `customer group "Default" locks switching content encryption off`) ||
			!strings.Contains(err.Error(), "group set-encryption Default --lock off") || out != "" {
			t.Fatalf("off while locked %v: %q %v", args, out, err)
		}
	}
	st, err := s.st.AccountContentState(ctx, s.accs["anna"].ID)
	if err != nil || st.State != store.ContentEnabling {
		t.Fatalf("state: %s %v", st.State, err)
	}
	if out, err := group("set-encryption", "Default", "--lock", "off"); err != nil || !strings.Contains(out, "encryption lock off") {
		t.Fatalf("unlock: %q %v", out, err)
	}
	if out, err := group("set-encryption", "Default", "--no-offline-copies", "off"); err != nil || !strings.Contains(out, "no offline copies off") {
		t.Fatalf("offline copies allowed again: %q %v", out, err)
	}
	if out, err := cmdOut(newAccountCmd(), "encrypt", "mail", "--user", "anna", "off", "--yes"); err != nil || !strings.Contains(out, "content encryption disabling") {
		t.Fatalf("off unlocked: %q %v", out, err)
	}
	c, err := pgx.Connect(ctx, s.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	rows, err := c.Query(ctx, `SELECT format('%s %s %s>%s', details->>'setting', details->>'operator', details->>'from', details->>'to')
		FROM audit_log WHERE action = 'group.encryption' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"default alex false>true", "lock alex false>true", "no_offline_copies alex false>true", "lock alex true>false", "no_offline_copies alex true>false"}; !slices.Equal(got, want) {
		t.Fatalf("audit: %q, want %q", got, want)
	}
}

// TestGroupSetEncryptionNeedsAtRest: the default on with encryption at
// rest off is refused and changes nothing. Counter-proof: drop the
// atRestOn check of store.SetGroupEncryption: the command fails for the
// missing content key instead, at "default".
func TestGroupSetEncryptionNeedsAtRest(t *testing.T) {
	s := newArchiveSetup(t)
	t.Setenv(config.EnvOperator, "alex")
	root := newGroupCmd()
	var b strings.Builder
	root.SetOut(&b)
	err := runCmd(t, root, "", "set-encryption", "Default", "--default", "on")
	var notOn *store.AtRestNotOnError
	if !errors.As(err, &notOn) || !strings.Contains(err.Error(), `group "Default": the encryption default needs encryption at rest on`) {
		t.Fatalf("default: %q %v", b.String(), err)
	}
	g, err := s.st.GetGroupByName(context.Background(), "Default")
	if err != nil || g.EncryptionDefault {
		t.Fatalf("group: %+v %v", g, err)
	}
}
