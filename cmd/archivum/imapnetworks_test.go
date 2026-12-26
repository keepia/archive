package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Every connection the serve and command line set up carries
// ARCHIVUM_IMAP_ALLOWED_NETWORKS: serve's syncer and filler, `sync`,
// `account add` and `account fill` through imapSettings, `account folders`
// through imapLimits.
// Counter-proof: leave the field out of either.
func TestIMAPSettingsCarryAllowedNetworks(t *testing.T) {
	t.Setenv(config.EnvDatabaseURL, "postgres://localhost/none")
	t.Setenv(config.EnvIMAPAllowedNetworks, "192.168.1.20,fd00:1234::/64")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	const want = "[192.168.1.20/32 fd00:1234::/64]"
	if got := fmt.Sprint(imapSettings(cfg).AllowedNetworks); got != want {
		t.Errorf("imapSettings: %s", got)
	}
	if got := fmt.Sprint(imapLimits(cfg).AllowedNetworks); got != want {
		t.Errorf("imapLimits: %s", got)
	}
}

// The commands refuse an internal server without the setting, name the
// setting and the address, and work with it.
func TestIMAPAllowedNetworksCLI(t *testing.T) {
	user := imapmemserver.NewUser("alice", "secret")
	imaptest.CreateMailboxes(t, user, "INBOX")
	imaptest.Append(t, user, "INBOX", []byte("Message-ID: <a@example.com>\r\nSubject: one\r\n\r\nbody\r\n"))
	host, port := imaptest.Start(t, user)
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvDataDir, t.TempDir())
	t.Setenv(config.EnvLogLevel, "error")
	key, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, key)
	server := []string{"--host", host, "--port", strconv.Itoa(port), "--tls", "none", "--username", "alice", "--password-stdin"}
	account := func(args ...string) error { return runCmd(t, newAccountCmd(), "secret\n", args...) }
	if err := account("add-smtp", "journal", "--address", "archive@archive.test"); err != nil {
		t.Fatal(err)
	}
	if err := account(append([]string{"add", "saved", "--skip-check"}, server...)...); err != nil {
		t.Fatal(err)
	}
	commands := []struct {
		name string
		run  func() error
	}{
		{"account add", func() error { return account(append([]string{"add", "new"}, server...)...) }},
		{"account folders", func() error { return account("folders", "saved") }},
		{"account fill", func() error { return account(append([]string{"fill", "journal"}, server...)...) }},
		{"sync", func() error { return runCmd(t, newSyncCmd(), "", "--account", "saved") }},
	}
	t.Setenv(config.EnvIMAPAllowedNetworks, "")
	const want = "the IMAP server has an internal address (127.0.0.1); to allow it, add it to ARCHIVUM_IMAP_ALLOWED_NETWORKS"
	for _, c := range commands {
		var err error
		out := captureStdout(t, func() { err = c.run() })
		if err == nil || !strings.Contains(err.Error()+out, want) {
			t.Errorf("%s without the setting: %v\n%s", c.name, err, out)
		}
	}
	if accs, err := st.ListAccounts(context.Background()); err != nil || len(accs) != 2 {
		t.Errorf("%d accounts, %v: want the two saved before", len(accs), err)
	}
	t.Setenv(config.EnvIMAPAllowedNetworks, "127.0.0.1")
	for _, c := range commands {
		var err error
		out := captureStdout(t, func() { err = c.run() })
		if err != nil {
			t.Errorf("%s with the setting: %v\n%s", c.name, err, out)
		}
	}
}
