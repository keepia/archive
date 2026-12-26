package main

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// beyond is a time outside the years 1 to 9999 in every time zone, with the
// day and the second printed for it.
type beyond struct {
	text        string
	day, second string
}

func (b beyond) at(t *testing.T) *time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, b.text)
	if err != nil {
		t.Fatal(err)
	}
	return &at
}

var bothEnds = map[string]beyond{
	"early": {"0000-01-01T00:00:00+14:00", "0001-01-01", "0001-01-01T00:00:00"},
	"late":  {"9999-12-31T23:59:59-12:00", "9999-12-31", "9999-12-31T23:59:59"},
}

// Counter-proof, per place: the time formatted without timerange.In.
func TestPrintedTimesWithinRange(t *testing.T) {
	for name, b := range bothEnds {
		t.Run(name, func(t *testing.T) {
			at := b.at(t)
			for what, c := range map[string][2]string{
				"hold from":   {holdScope(&store.LegalHold{PeriodStart: at}), "from " + b.day},
				"hold before": {holdScope(&store.LegalHold{PeriodEnd: at}), "before " + b.day},
				"sent":        {dateOrDash(at), b.day},
			} {
				if c[0] != c[1] {
					t.Errorf("%s: %q, want %q", what, c[0], c[1])
				}
			}
			var out bytes.Buffer
			printFill(&out, &store.Fill{Cutoff: at}, fillInfo{})
			if !strings.Contains(out.String(), ", cut-off "+b.second+"Z, started ") {
				t.Errorf("fill: %s", &out)
			}
			out.Reset()
			if err := writeCandidatesCSV(&out, []store.DeletionCandidate{{SentAt: at, RetainUntil: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), ",2026-01-01T00:00:00Z,"+b.second+"Z,") {
				t.Errorf("csv: %s", &out)
			}
		})
	}
}

// The list of auditor grants. Counter-proof, per column: the time formatted
// without timerange.In.
func TestAuditorListTimesWithinRange(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	ctx := context.Background()
	anna, err := st.CreateUser(ctx, "anna", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	aud, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "aud", PasswordHash: "h", Auditor: true})
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Name: "mail", OwnerID: &anna.ID, Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}, Enabled: true}
	if err := st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	late := bothEnds["late"]
	start := late.at(t)
	if _, err := st.CreateGrant(ctx, storetest.CredentialVersion(t, st, anna.ID), store.NewGrant{
		OwnerID: anna.ID, AuditorID: aud.ID, Label: "later", Accounts: []store.GrantAccount{{AccountID: acc.ID}},
		StartsAt: start, EndsAt: start.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { err = runCmd(t, newAuditorCmd(), "", "list") })
	if err != nil || !regexpMatch(`(?m)\slater\s+`+late.day+`\s+`+late.day+`\s+scheduled$`, out) {
		t.Errorf("%v\n%s", err, out)
	}
}

// The start of a fill: its cut-off and the first received message.
// Counter-proof, per time: formatted without timerange.In.
func TestFillStartTimesWithinRange(t *testing.T) {
	for name, b := range bothEnds {
		t.Run(name, func(t *testing.T) {
			st, url := storetest.NewWithURL(t)
			t.Setenv(config.EnvDatabaseURL, url)
			t.Setenv(config.EnvIMAPAllowedNetworks, "127.0.0.0/8")
			key, _ := crypto.GenerateKey()
			t.Setenv(config.EnvSecretKey, key)
			t.Setenv(config.EnvDataDir, t.TempDir())
			t.Setenv(config.EnvLogLevel, "error")
			ctx := context.Background()
			anna, err := st.CreateUser(ctx, "anna", "h", false)
			if err != nil {
				t.Fatal(err)
			}
			acc := &store.Account{Name: "journal", Enabled: true, OwnerID: &anna.ID}
			if err := st.CreateSMTPAccount(ctx, acc, []string{"archive@archive.test"}); err != nil {
				t.Fatal(err)
			}
			meta := store.MessageMeta{SHA256: strings.Repeat("a", 64), Size: 1, StoredPath: "x", Subject: "first"}
			env := store.Envelope{MailFrom: "a@example.com", RcptTo: []string{"b@example.com"}, ReceivedAt: *b.at(t), HELO: "mx"}
			if _, err := st.ReceiveMessage(ctx, acc.ID, meta, env, func() bool { return true }); err != nil {
				t.Fatal(err)
			}
			u := imapmemserver.NewUser("alice@example.com", "secret")
			imaptest.CreateMailboxes(t, u, "INBOX")
			host, port := imaptest.Start(t, u)
			var log bytes.Buffer
			cmd := newAccountCmd()
			cmd.SetErr(&log)
			captureStdout(t, func() {
				err = runCmd(t, cmd, "secret\n", "fill", "journal", "--before", b.text, "--host", host, "--port", strconv.Itoa(port),
					"--tls", "none", "--username", "alice@example.com", "--password-stdin")
			})
			if err != nil {
				t.Fatalf("%v\n%s", err, &log)
			}
			const zone = `(Z|[+-]\d\d:\d\d)`
			if !regexpMatch(`(?m)^first message received over SMTP: `+b.second+zone+`, "first"$`, log.String()) {
				t.Errorf("first received:\n%s", &log)
			}
			if !regexpMatch(`(?m)^cut-off: `+b.second+`Z \(`+b.second+zone+`\); messages from `+b.second+`Z on are left to journaling$`, log.String()) {
				t.Errorf("cut-off:\n%s", &log)
			}
		})
	}
}
