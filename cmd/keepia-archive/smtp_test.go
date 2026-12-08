package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/keepia/archive/internal/auth"
	"github.com/keepia/archive/internal/config"
	"github.com/keepia/archive/internal/crypto"
	"github.com/keepia/archive/internal/smtpd"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
	"github.com/keepia/archive/internal/web"
)

func TestSMTPAccountCommands(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	key, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, key)
	t.Setenv(config.EnvDataDir, t.TempDir())
	ctx := context.Background()
	account := func(args ...string) error { return runCmd(t, newAccountCmd(), "", args...) }

	out := captureStdout(t, func() {
		if err := account("add-smtp", "journal", "--address", "Archive@Archive.test"); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, `smtp account "journal" added`) || !strings.Contains(out, config.EnvSMTPListen) {
		t.Errorf("add-smtp output:\n%s", out)
	}
	accs, err := st.ListAccountsByName(ctx, "journal")
	if err != nil || len(accs) != 1 || accs[0].Kind != store.KindSMTP || !accs[0].Enabled {
		t.Fatalf("created: %+v, %v", accs, err)
	}
	if err := account("add-smtp", "second", "--address", "archive@archive.test"); err == nil || !strings.Contains(err.Error(), "another smtp account") {
		t.Errorf("address in use: %v", err)
	}
	if err := account("add-smtp", "journal", "--address", "x@archive.test"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("name in use: %v", err)
	}
	if err := account("add-smtp", "bad", "--address", "a+b@archive.test"); err == nil {
		t.Error("address with extension accepted")
	}

	out = captureStdout(t, func() {
		if err := account("smtp-addresses", "journal", "--add", "journal@archive.test"); err != nil {
			t.Error(err)
		}
	})
	if out != "archive@archive.test\njournal@archive.test\n" {
		t.Errorf("addresses:\n%s", out)
	}

	// Enable and disable work; server, folders and sync do not.
	if err := account("disable", "journal"); err != nil {
		t.Fatal(err)
	}
	if a, _ := st.GetAccount(ctx, accs[0].ID); a.Enabled {
		t.Error("still enabled")
	}
	if err := account("enable", "journal"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"set-folders", "journal", "--exclude", "x"}, {"folders", "journal"}} {
		if err := account(args...); err == nil || !strings.Contains(err.Error(), "smtp account") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if err := runCmd(t, newSyncCmd(), "", "--account", "journal"); err == nil || !strings.Contains(err.Error(), "smtp account") {
		t.Errorf("sync --account: %v", err)
	}

	out = captureStdout(t, func() {
		if err := account("list"); err != nil {
			t.Error(err)
		}
	})
	if !regexpMatch(`journal\s+-\s+-\s+smtp\s+archive@archive.test, journal@archive.test\s+enabled`, out) {
		t.Errorf("list:\n%s", out)
	}
	out = captureStdout(t, func() {
		if err := runCmd(t, newStatusCmd(), ""); err != nil {
			t.Error(err)
		}
	})
	if !regexpMatch(`journal\s+complete \(SMTP\)\s+-\s+true\s+1\s+0\s+-\s+never\s+-`, out) {
		t.Errorf("status:\n%s", out)
	}
}

var printedSecret = regexp.MustCompile(`(?m)^secret:\s+(mas_[a-z2-7]{52})$`)

// TestSMTPSecretCommand: account smtp-secret lists, creates with --grace
// and revokes, and writes the audit entries; user lock and account move
// say which secrets keep working (#395).
func TestSMTPSecretCommand(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvDataDir, t.TempDir())
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, "alice", "h", true)
	if err != nil {
		t.Fatal(err)
	}
	// carol stays an admin who can log in while alice and bob are locked.
	for _, name := range []string{"bob", "carol"} {
		if _, err := st.CreateUser(ctx, name, "h", true); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		t.Helper()
		var err error
		out := captureStdout(t, func() { err = runCmd(t, newAccountCmd(), "", args...) })
		return out, err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}

	out := must("add-smtp", "journal", "--address", "journal@archive.test", "--user", "alice")
	acc, err := st.GetOwnedAccount(ctx, alice.ID, "journal")
	if err != nil {
		t.Fatal(err)
	}
	username := auth.SMTPUsername(acc.ID)
	if !strings.Contains(out, "user name "+username) || !strings.Contains(out, "account smtp-secret journal --user alice --new") {
		t.Errorf("add-smtp hint:\n%s", out)
	}
	if out := must("smtp-secret", "journal", "--user", "alice"); !strings.Contains(out, "user name: "+username) || !strings.Contains(out, "no SMTP secrets") {
		t.Fatalf("empty list:\n%s", out)
	}

	n := len(auditLog(t, st))
	out = must("smtp-secret", "journal", "--user", "alice", "--new")
	m := printedSecret.FindStringSubmatch(out)
	if m == nil || !strings.Contains(out, "user name: "+username) || !strings.Contains(out, "[archive.example]:587 "+username+":"+m[1]) {
		t.Fatalf("--new:\n%s", out)
	}
	first := m[1]
	l, err := st.SMTPLogin(ctx, auth.HashSMTPSecret(first), time.Now())
	if err != nil || l.AccountID != acc.ID {
		t.Fatalf("login with the printed secret: %+v %v", l, err)
	}
	firstID := l.CredentialID

	// The default grace keeps the first; --grace 0 revokes the current.
	out = must("smtp-secret", "journal", "--user", "alice", "--new", "--grace", "2d")
	if !strings.Contains(out, fmt.Sprintf("secret %d stays usable until", firstID)) {
		t.Fatalf("--grace 2d:\n%s", out)
	}
	second := printedSecret.FindStringSubmatch(out)[1]
	out = must("smtp-secret", "journal", "--user", "alice", "--new", "--grace", "0")
	if strings.Count(out, " revoked\n") != 2 {
		t.Fatalf("--grace 0:\n%s", out)
	}
	third := printedSecret.FindStringSubmatch(out)[1]
	l3, err := st.SMTPLogin(ctx, auth.HashSMTPSecret(third), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	out = must("smtp-secret", "journal", "--user", "alice")
	for _, s := range []string{first, second, third} {
		if strings.Contains(out, s) {
			t.Fatalf("list shows a secret:\n%s", out)
		}
	}
	if strings.Count(out, "revoked") != 2 || strings.Count(out, "active") != 1 || !strings.Contains(out, "mas_…"+third[52:]) {
		t.Fatalf("list:\n%s", out)
	}

	for _, bad := range [][]string{
		{"--new", "--grace", "31d"}, {"--new", "--grace", "7"}, {"--new", "--grace", "1w"}, {"--grace", "7d"},
		{"--new", "--revoke", "1"}, {"--revoke", strconv.FormatInt(firstID, 10)},
	} {
		if _, err := run(append([]string{"smtp-secret", "journal", "--user", "alice"}, bad...)...); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if err := st.CreateAccount(ctx, &store.Account{Name: "mail", Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}, Enabled: true, OwnerID: &alice.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := run("smtp-secret", "mail", "--user", "alice"); err == nil || !strings.Contains(err.Error(), "not an smtp account") {
		t.Errorf("imap account: %v", err)
	}

	// Locking alice says the current secret keeps working.
	out = captureStdout(t, func() {
		if err := runUser(t, "", "lock", "alice"); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, `smtp account "journal" has 1 usable SMTP secret(s), which "alice" may know`) ||
		!strings.Contains(out, "account smtp-secret journal --user alice --new --grace 0") {
		t.Errorf("lock:\n%s", out)
	}
	// Moving the account says the previous owner may know it.
	out = must("move", "journal", "--user", "alice", "--to", "bob")
	if !strings.Contains(out, `which the previous owner "alice" may know`) || !strings.Contains(out, "--user bob --new --grace 0") {
		t.Errorf("move:\n%s", out)
	}

	out = must("smtp-secret", "journal", "--user", "bob", "--revoke", strconv.FormatInt(l3.CredentialID, 10))
	if !strings.Contains(out, "revoked") {
		t.Fatalf("--revoke:\n%s", out)
	}
	if _, err := st.SMTPLogin(ctx, auth.HashSMTPSecret(third), time.Now()); !errors.Is(err, store.ErrSMTPCredentialRevoked) {
		t.Errorf("after --revoke: %v", err)
	}
	// With nothing usable left, lock and move say nothing about SMTP.
	out = captureStdout(t, func() {
		if err := runUser(t, "", "lock", "bob"); err != nil {
			t.Error(err)
		}
	})
	if strings.Contains(out, "SMTP") {
		t.Errorf("lock without secrets:\n%s", out)
	}

	var creates, revokes int
	for _, e := range auditLog(t, st)[n:] {
		if strings.Contains(string(e.Details), first) || strings.Contains(string(e.Details), third) {
			t.Fatalf("a secret in the audit log: %s", e.Details)
		}
		switch e.Action {
		case "smtp_credential.create":
			creates++
			if e.Actor != store.ActorCLI || e.TargetName != "journal" || !strings.Contains(string(e.Details), `"grace_days"`) {
				t.Errorf("create entry %+v %s", e, e.Details)
			}
		case "smtp_credential.revoke":
			revokes++
			if !strings.Contains(string(e.Details), fmt.Sprintf(`"credential_id": %d`, l3.CredentialID)) {
				t.Errorf("revoke entry %s", e.Details)
			}
		}
	}
	if creates != 3 || revokes != 1 {
		t.Errorf("entries: %d creates, %d revokes", creates, revokes)
	}
}

var printedJournal = regexp.MustCompile(`(?m)^journal address: (journal-[a-z2-7]{52})@(.+)$`)

// account smtp-secret --new --journal-address creates a journal address
// (keepia/archive#21) and prints it once; journal addresses rotate apart
// from the secrets, are listed with their kind, revoked by ID and audited
// with the kind; user lock and account move count them.
func TestJournalAddressCommand(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvDataDir, t.TempDir())
	ctx := context.Background()
	var bob *store.User
	for _, name := range []string{"alice", "bob", "carol"} {
		u, err := st.CreateUser(ctx, name, "h", true)
		if err != nil {
			t.Fatal(err)
		}
		if name == "bob" {
			bob = u
		}
	}
	run := func(args ...string) (string, error) {
		t.Helper()
		var err error
		out := captureStdout(t, func() { err = runCmd(t, newAccountCmd(), "", args...) })
		return out, err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	must("add-smtp", "journal", "--address", "journal@archive.test", "--user", "alice")
	n := len(auditLog(t, st))

	if _, err := run("smtp-secret", "journal", "--user", "alice", "--journal-address"); err == nil || !strings.Contains(err.Error(), "--journal-address needs --new") {
		t.Errorf("--journal-address without --new: %v", err)
	}

	// Without the SMTP server, the address is printed with a placeholder
	// domain and a hint.
	out := must("smtp-secret", "journal", "--user", "alice", "--new", "--journal-address")
	m := printedJournal.FindStringSubmatch(out)
	if m == nil || m[2] != "<the SMTP server's host name>" || !strings.Contains(out, "It is shown only now") || !strings.Contains(out, "hint: the SMTP server is off") {
		t.Fatalf("--new --journal-address:\n%s", out)
	}
	first := m[1]
	j, err := st.SMTPJournalAddress(ctx, auth.HashJournalLocalPart(first), time.Now())
	if err != nil {
		t.Fatalf("the printed journal address: %v", err)
	}
	firstID := j.CredentialID
	if printedSecret.MatchString(out) || strings.Contains(out, "SASL") {
		t.Errorf("a journal address printed as a login:\n%s", out)
	}
	if _, err := st.SMTPLogin(ctx, auth.HashSMTPSecret(first), time.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("login with the journal address: %v", err)
	}

	// A login secret does not supersede the journal address; a second
	// journal address with --grace 0 revokes the first.
	out = must("smtp-secret", "journal", "--user", "alice", "--new")
	if strings.Contains(out, "revoked") || strings.Contains(out, "stays usable") {
		t.Fatalf("the login secret superseded something:\n%s", out)
	}
	out = must("smtp-secret", "journal", "--user", "alice", "--new", "--journal-address", "--grace", "0")
	if !strings.Contains(out, fmt.Sprintf("journal address %d revoked\n", firstID)) {
		t.Fatalf("second journal address:\n%s", out)
	}
	second := printedJournal.FindStringSubmatch(out)[1]
	if _, err := st.SMTPJournalAddress(ctx, auth.HashJournalLocalPart(first), time.Now()); !errors.Is(err, store.ErrSMTPCredentialRevoked) {
		t.Errorf("first after the rotation: %v", err)
	}

	// The list names the kind and the last characters, never the address.
	out = must("smtp-secret", "journal", "--user", "alice")
	if !strings.Contains(out, "KIND") || strings.Count(out, "journal-…") != 2 || strings.Count(out, "mas_…") != 1 ||
		!strings.Contains(out, "journal-…"+second[56:]) {
		t.Fatalf("list:\n%s", out)
	}
	for _, a := range []string{first, second} {
		if strings.Contains(out, a[8:]) {
			t.Fatalf("list shows a journal address:\n%s", out)
		}
	}

	// Locking alice and moving the account name the usable journal
	// address and how to rotate it.
	out = captureStdout(t, func() {
		if err := runUser(t, "", "lock", "alice"); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, `smtp account "journal" has 1 usable journal address(es), which "alice" may know`) ||
		!strings.Contains(out, "account smtp-secret journal --user alice --new --journal-address --grace 0") ||
		!strings.Contains(out, `has 1 usable SMTP secret(s)`) {
		t.Errorf("lock:\n%s", out)
	}
	out = must("move", "journal", "--user", "alice", "--to", "bob")
	if !strings.Contains(out, `1 usable journal address(es), which the previous owner "alice" may know`) ||
		!strings.Contains(out, "--user bob --new --journal-address --grace 0") {
		t.Errorf("move:\n%s", out)
	}

	acc, err := st.GetOwnedAccount(ctx, bob.ID, "journal")
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.SMTPCredentials(ctx, acc.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var secondID int64
	for _, c := range list {
		if c.Kind == store.SMTPKindJournal && c.Hint == second[56:] {
			secondID = c.ID
		}
	}
	out = must("smtp-secret", "journal", "--user", "bob", "--revoke", strconv.FormatInt(secondID, 10))
	if want := fmt.Sprintf("journal address %d (journal-…%s) of \"journal\" revoked", secondID, second[56:]); !strings.Contains(out, want) {
		t.Fatalf("--revoke:\n%s\nwant %s", out, want)
	}
	if _, err := st.SMTPJournalAddress(ctx, auth.HashJournalLocalPart(second), time.Now()); !errors.Is(err, store.ErrSMTPCredentialRevoked) {
		t.Errorf("after --revoke: %v", err)
	}

	// Audit: the kind on each entry, never an address.
	var creates, revokes []string
	for _, e := range auditLog(t, st)[n:] {
		d := string(e.Details)
		if strings.Contains(d, first[8:]) || strings.Contains(d, second[8:]) {
			t.Fatalf("a journal address in the audit log: %s", d)
		}
		switch e.Action {
		case "smtp_credential.create":
			creates = append(creates, d)
		case "smtp_credential.revoke":
			revokes = append(revokes, d)
		}
	}
	if len(creates) != 3 || !strings.Contains(creates[0], `"kind": "journal"`) || !strings.Contains(creates[1], `"kind": "login"`) ||
		!strings.Contains(creates[2], `"kind": "journal"`) {
		t.Errorf("create entries: %q", creates)
	}
	if len(revokes) != 1 || !strings.Contains(revokes[0], `"kind": "journal"`) {
		t.Errorf("revoke entries: %q", revokes)
	}

	// With the SMTP server on but KEEPIA_ARCHIVE_SMTP_HOSTNAME unset, the
	// address carries the placeholder, never the machine's own name, and a
	// hint says which name goes after the @ (#85).
	t.Setenv(config.EnvSMTPListen, "127.0.0.1:0")
	t.Setenv(config.EnvSMTPAuth, config.SMTPAuthOff)
	t.Setenv(config.EnvSMTPAllowedNetworks, "127.0.0.1")
	out = must("smtp-secret", "journal", "--user", "bob", "--new", "--journal-address")
	m = printedJournal.FindStringSubmatch(out)
	if m == nil || m[2] != "<the SMTP server's host name>" || !strings.Contains(out, "hint: "+config.EnvSMTPHostname+" is not set") {
		t.Fatalf("--new --journal-address without a host name:\n%s", out)
	}
	t.Setenv(config.EnvSMTPHostname, "archive.test")
	out = must("smtp-secret", "journal", "--user", "bob", "--new", "--journal-address")
	m = printedJournal.FindStringSubmatch(out)
	if m == nil || m[2] != "archive.test" || strings.Contains(out, config.EnvSMTPHostname+" is not set") {
		t.Fatalf("--new --journal-address with a host name:\n%s", out)
	}
}

// TestSetWebSMTP checks that the web server gets the SMTP host name only
// when KEEPIA_ARCHIVE_SMTP_HOSTNAME is set: otherwise the config holds the
// machine's own name, a container's name in Docker (#85).
func TestSetWebSMTP(t *testing.T) {
	var opts web.Options
	setWebSMTP(&opts, nil)
	if opts.SMTPListen != "" || opts.SMTPAuth || opts.SMTPHostname != "" || opts.SMTPMicrosoft {
		t.Errorf("nil: %+v", opts)
	}
	for _, set := range []bool{false, true} {
		var opts web.Options
		setWebSMTP(&opts, &config.SMTP{Listen: ":25", Auth: true, Microsoft: true, Hostname: "container-id", HostnameSet: set})
		want := ""
		if set {
			want = "container-id"
		}
		if opts.SMTPHostname != want || opts.SMTPListen != ":25" || !opts.SMTPAuth || !opts.SMTPMicrosoft {
			t.Errorf("HostnameSet %v: listen %q, auth %v, host name %q (want %q), microsoft %v",
				set, opts.SMTPListen, opts.SMTPAuth, opts.SMTPHostname, want, opts.SMTPMicrosoft)
		}
	}
}

// The hint after a new journal address says why it does not receive yet.
func TestJournalAddressHint(t *testing.T) {
	for _, c := range []struct {
		smtp *config.SMTP
		want string
	}{
		{nil, "the SMTP server is off: set " + config.EnvSMTPListen},
		{&config.SMTP{Auth: false}, config.EnvSMTPAuth + " is off: journal addresses work only with required"},
		{&config.SMTP{Auth: true}, "Exchange Online cannot deliver to it yet: set " + config.EnvSMTPMicrosoftNetworks + "=builtin"},
		{&config.SMTP{Auth: true, Microsoft: true}, ""},
	} {
		if got := journalAddressHint(c.smtp); !strings.HasPrefix(got, c.want) || c.want == "" && got != "" {
			t.Errorf("%+v: %q, want %q…", c.smtp, got, c.want)
		}
	}
}

// The server takes the built-in ranges for "builtin" and the listed ones
// otherwise.
func TestMicrosoftNetworks(t *testing.T) {
	if got, want := fmt.Sprint(microsoftNetworks(&config.SMTP{Microsoft: true})), fmt.Sprint(smtpd.BuiltinMicrosoftNetworks()); got != want || got == "[]" {
		t.Errorf("builtin: %s, want %s", got, want)
	}
	list := []netip.Prefix{netip.MustParsePrefix("23.103.191.0/24")}
	if got := microsoftNetworks(&config.SMTP{Microsoft: true, MicrosoftNetworks: list}); fmt.Sprint(got) != "[23.103.191.0/24]" {
		t.Errorf("list: %v", got)
	}
}
