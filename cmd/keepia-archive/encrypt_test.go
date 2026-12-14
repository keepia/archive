package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"go.yaml.in/yaml/v3"

	"github.com/keepia/archive/internal/blobcrypt"
	"github.com/keepia/archive/internal/config"
	"github.com/keepia/archive/internal/store"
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
	t.Setenv(config.EnvOperator, "patrick")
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
	want := []string{"account.encryption patrick mail off>enabling", "account.encryption patrick mail enabling>disabling"}
	if !slices.Equal(got, want) {
		t.Fatalf("audit: %q, want %q", got, want)
	}
}

// TestPostgresLogsParameters: the status warning is shown when PostgreSQL
// logs statements (log_statement other than none, or a
// log_min_duration_statement) with their parameters, or parameters of
// failing statements. Counter-proof: drop the on-error setting from
// LogsParameters: the case "on error only" fails.
func TestPostgresLogsParameters(t *testing.T) {
	for _, c := range []struct {
		name string
		l    store.PostgresLogging
		want bool
	}{
		{"defaults of PostgreSQL", store.PostgresLogging{Statement: "none", MinDuration: "-1", ParameterMaxLength: "-1", ParameterMaxLengthOnError: "0"}, false},
		{"all statements", store.PostgresLogging{Statement: "all", MinDuration: "-1", ParameterMaxLength: "-1", ParameterMaxLengthOnError: "0"}, true},
		{"slow statements", store.PostgresLogging{Statement: "none", MinDuration: "250ms", ParameterMaxLength: "-1", ParameterMaxLengthOnError: "0"}, true},
		{"slow statements without parameters", store.PostgresLogging{Statement: "none", MinDuration: "250ms", ParameterMaxLength: "0", ParameterMaxLengthOnError: "0"}, false},
		{"on error only", store.PostgresLogging{Statement: "none", MinDuration: "-1", ParameterMaxLength: "0", ParameterMaxLengthOnError: "-1"}, true},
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
		{"never enabled", "", "encryption at rest, which is off (./ka encryption enable)"},
		{"off after disable", "disabled", "encryption at rest, which is off (./ka encryption enable)"},
		{"encrypting", store.BlobEncrypting, "it is still encrypting"},
		{"decrypting", store.BlobDecrypting, "it is decrypting"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newArchiveSetup(t)
			ctx := context.Background()
			t.Setenv(config.EnvOperator, "patrick")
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
