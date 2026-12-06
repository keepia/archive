package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/keepia/archive/internal/auth"
	"github.com/keepia/archive/internal/config"
	"github.com/keepia/archive/internal/crypto"
	"github.com/keepia/archive/internal/jreport/jreporttest"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// captureStderr runs fn with os.Stderr redirected: the command's log.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() {
		var b bytes.Buffer
		_, _ = b.ReadFrom(r)
		done <- b.String()
	}()
	fn()
	os.Stderr = old
	_ = w.Close()
	return <-done
}

// import --exchange-reports (keepia/archive#64): the flag's exclusions and
// the account checks; a run stores the report for the account's journal
// address and skips and lists the one for another account's and the
// message without a report, exits 1, and audits data.import with
// exchange_reports. No journal address appears in stdout, stderr (the
// log, at debug level) or the audit entry; the hint does. A disabled
// account and a full instance are refused with nothing recorded.
//
// Counter-proofs: without the Enabled check the disabled account's run is
// recorded in the audit log; printing the address instead of the hint in
// the skip line makes the leak check fail; without exchange_reports in
// the audit detail the detail check fails.
func TestImportExchangeReportsCommand(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvDataDir, t.TempDir())
	t.Setenv(config.EnvLogLevel, "debug")
	key, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, key)
	ctx := context.Background()
	anna, err := st.CreateUser(ctx, "anna", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	smtpAccount := func(name string) *store.Account {
		t.Helper()
		acc := &store.Account{Name: name, Enabled: true, OwnerID: &anna.ID}
		if err := st.CreateSMTPAccount(ctx, acc, []string{name + "@archive.test"}); err != nil {
			t.Fatal(err)
		}
		return acc
	}
	journalAddress := func(acc *store.Account) (string, string) {
		t.Helper()
		local, hash, hint, err := auth.NewJournalAddressSecret()
		if err != nil {
			t.Fatal(err)
		}
		cur, err := st.GetAccount(ctx, acc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.CreateSMTPCredential(ctx, cur.Ref(), store.NewSMTPCredential{Kind: store.SMTPKindJournal, Hash: hash, Hint: hint}); err != nil {
			t.Fatal(err)
		}
		return local, hint
	}
	alice, bob := smtpAccount("alice"), smtpAccount("bob")
	own, _ := journalAddress(alice)
	other, otherHint := journalAddress(bob)
	if err := st.CreateAccount(ctx, &store.Account{Kind: store.KindImport, Name: "piler", OwnerID: &anna.ID}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAccount(ctx, &store.Account{Name: "server", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", OwnerID: &anna.ID}); err != nil {
		t.Fatal(err)
	}

	original := func(subject string) string {
		return "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: " + subject + "\r\nMessage-ID: <" + subject +
			"@example.com>\r\n\r\nbody\r\n"
	}
	report := func(to, subject string) []byte {
		return jreporttest.BuildTo(to+"@archive.test", "Sender: alice@example.com\r\nTo: bob@example.com\r\nCc: "+to+"@archive.test\r\n",
			original(subject), "", true)
	}
	dir := t.TempDir()
	for name, m := range map[string][]byte{
		"own.eml":   jreporttest.Bounce([]string{own + "@archive.test"}, report(own, "own")),
		"other.eml": jreporttest.Bounce([]string{other + "@archive.test"}, report(other, "other")),
		"plain.eml": []byte(original("plain")),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), m, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := newImportCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		var err error
		log := captureStderr(t, func() { err = runCmd(t, cmd, "", args...) })
		return out.String() + log, err
	}
	conn := connectDB(t, url)
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := conn.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	audits := func() int { return count("SELECT count(*) FROM audit_log WHERE action = 'data.import'") }

	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"alice", "--journal"}, "--exchange-reports and --journal exclude each other"},
		{[]string{"alice", "--folder", "x"}, "--folder is not allowed with --exchange-reports"},
		{[]string{"alice", "--label", "x"}, "--label is not allowed with --exchange-reports"},
		{[]string{"piler"}, `"piler" is an import account; --exchange-reports imports only into an smtp account`},
		{[]string{"server"}, `"server" is an IMAP account; --exchange-reports`},
		{[]string{"missing"}, `no smtp account "missing"; --exchange-reports`},
	} {
		args := append(c.args, "--exchange-reports", "--from", dir, "--format", "eml")
		if _, err := run(args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.args, err, c.want)
		}
	}

	out, err := run("alice", "--exchange-reports", "--from", dir, "--format", "eml", "--dry-run")
	if err != nil || !strings.Contains(out, "3 message(s) in 1 folder(s); nothing was stored") || audits() != 0 {
		t.Fatalf("dry run: %v\n%s", err, out)
	}

	out, err = run("alice", "--exchange-reports", "--from", dir, "--format", "eml")
	var ex *exitError
	if !errors.As(err, &ex) || ex.exitCode() != 1 || !regexpMatch(`FOLDER\s+READ\s+STORED\s+MERGED\s+SKIPPED`, out) ||
		!strings.Contains(out, "partial: read 3, stored 1, merged 0 (already there), skipped 2") ||
		!strings.Contains(out, "skipped .: other.eml: another journal address: …"+otherHint+"\n") ||
		!strings.Contains(out, "skipped .: plain.eml: not an Exchange Online journal report\n") {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if n := count(`SELECT count(*) FROM envelopes v JOIN message_locations l ON l.id = v.location_id JOIN folders f ON f.id = l.folder_id
		WHERE f.account_id = $1 AND f.name = 'JOURNAL' AND v.rcpt_to = ARRAY['bob@example.com']`, alice.ID); n != 1 {
		t.Errorf("%d envelopes in alice's JOURNAL", n)
	}
	if n := count("SELECT count(*) FROM message_locations l JOIN folders f ON f.id = l.folder_id WHERE f.account_id = $1", bob.ID); n != 0 {
		t.Errorf("bob gained %d locations", n)
	}
	var details []byte
	if err := conn.QueryRow(ctx, "SELECT details FROM audit_log WHERE action = 'data.import' AND target_id = $1",
		strconv.FormatInt(alice.ID, 10)).Scan(&details); err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	if err := json.Unmarshal(details, &d); err != nil {
		t.Fatal(err)
	}
	if d["format"] != "eml" || d["source"] != dir || d["folders"] != float64(1) || d["into"] != "JOURNAL" || d["exchange_reports"] != true {
		t.Errorf("audit details %s", details)
	}
	for _, l := range []string{own, other} {
		if strings.Contains(strings.ToLower(out), l) || strings.Contains(string(details), l) {
			t.Errorf("a journal address leaked:\n%s\n%s", out, details)
		}
	}

	// Again: the stored one merges, nothing new.
	out, err = run("alice", "--exchange-reports", "--from", dir, "--format", "eml")
	if !errors.As(err, &ex) || ex.exitCode() != 1 || !strings.Contains(out, "partial: read 3, stored 0, merged 1 (already there), skipped 2") {
		t.Fatalf("again: %v\n%s", err, out)
	}

	// A disabled account is refused, nothing recorded.
	before := audits()
	if _, err := conn.Exec(ctx, "UPDATE accounts SET enabled = FALSE WHERE id = $1", alice.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := run("alice", "--exchange-reports", "--from", dir, "--format", "eml"); err == nil ||
		!strings.Contains(err.Error(), `the smtp account "alice" is disabled`) || audits() != before {
		t.Errorf("disabled: %v, %d audit entries", err, audits()-before)
	}
	if _, err := conn.Exec(ctx, "UPDATE accounts SET enabled = TRUE WHERE id = $1", alice.ID); err != nil {
		t.Fatal(err)
	}
	// A removed account is refused.
	gone := smtpAccount("gone")
	if _, err := conn.Exec(ctx, "UPDATE accounts SET removed_at = now() WHERE id = $1", gone.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := run("gone", "--exchange-reports", "--from", dir, "--format", "eml"); err == nil ||
		!strings.Contains(err.Error(), `the smtp account "gone" was removed`) || audits() != before {
		t.Errorf("removed: %v", err)
	}
	// At the storage limit: refused at the start with 75, nothing recorded.
	t.Setenv(config.EnvStorageQuota, "1")
	t.Setenv(config.EnvMinFreeDisk, "0")
	_, err = run("alice", "--exchange-reports", "--from", dir, "--format", "eml")
	if !errors.As(err, &ex) || ex.exitCode() != exitPaused || !strings.Contains(ex.msg, "; run it once space is freed") || audits() != before {
		t.Errorf("storage: %v, %d audit entries", err, audits()-before)
	}
}
