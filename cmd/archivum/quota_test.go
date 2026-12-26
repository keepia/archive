package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/config"
	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// group set-quota: a size or none, refused above the instance quota and
// for a bad size, audited as group.quota targeted at the group with the
// old and new value; group list shows QUOTA, USED and STATE.
func TestGroupSetQuota(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvStorageQuota, "100GiB")
	ctx := context.Background()
	group := func(args ...string) (string, error) {
		t.Helper()
		cmd := newGroupCmd()
		var b bytes.Buffer
		cmd.SetOut(&b)
		err := runCmd(t, cmd, "", args...)
		return b.String(), err
	}
	admin, err := st.CreateUser(ctx, "root", "h", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := group("add", "Meier"); err != nil {
		t.Fatal(err)
	}
	meier, err := st.GetGroupByName(ctx, "Meier")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := group("set-quota", "Meier", "101GiB"); err == nil || !strings.Contains(err.Error(), "above the instance quota") {
		t.Fatalf("above the instance quota: %v", err)
	}
	for _, bad := range []string{"0", "lots", "1.5T"} {
		if _, err := group("set-quota", "Meier", bad); err == nil || !strings.Contains(err.Error(), "invalid size") {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	if _, err := group("set-quota", "nosuch", "1G"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown group: %v", err)
	}
	out, err := group("set-quota", "meier", "50GiB")
	if err != nil || !strings.Contains(out, `group "Meier": quota 50.0 GiB (was none)`) {
		t.Fatalf("set: %q, %v", out, err)
	}
	if out, err := group("list"); err != nil || !regexpMatch(`(?m)^NAME\s+USERS\s+ACCOUNTS\s+DEDUPLICATE\s+QUOTA\s+USED\s+STATE\s+CREATED\s+ENC-DEFAULT\s+ENC-LOCK\s+NO-OFFLINE$`, out) ||
		!regexpMatch(`(?m)^Meier\s+0\s+0\s+off\s+50.0 GiB\s+-\s+ok\s`, out) || !regexpMatch(`(?m)^Default\s+1\s+0\s+off\s+-\s+-\s+ok\s`, out) {
		t.Fatalf("list: %q, %v", out, err)
	}
	if out, err := group("set-quota", "Meier", "none"); err != nil || !strings.Contains(out, "quota none (was 50.0 GiB)") {
		t.Fatalf("none: %q, %v", out, err)
	}
	if out, err := group("set-quota", "Meier", "NONE"); err != nil || !strings.Contains(out, "already has the quota none") {
		t.Fatalf("none again: %q, %v", out, err)
	}
	recs, err := st.ListAudit(ctx, store.AuditPage{Viewer: admin.ID, All: true, Actions: []string{"group.quota"},
		Since: time.Now().Add(-time.Hour), Until: time.Now().Add(time.Hour), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("%d group.quota entries, want 3", len(recs))
	}
	seen := map[string]bool{}
	for _, r := range recs {
		var d map[string]any
		if err := json.Unmarshal(r.Details, &d); err != nil {
			t.Fatal(err)
		}
		if r.GroupID == nil || *r.GroupID != meier.ID || d["group"] != "Meier" {
			t.Fatalf("entry %+v %s", r, r.Details)
		}
		from, hasFrom := d["from"]
		to, hasTo := d["to"]
		if !hasFrom || !hasTo {
			t.Fatalf("entry details %s", r.Details)
		}
		seen[fmt.Sprint(from, "->", to)] = true
	}
	want := fmt.Sprint(nil, "->", float64(50<<30))
	back := fmt.Sprint(float64(50<<30), "->", nil)
	if !seen[want] || !seen[back] || !seen[fmt.Sprint(nil, "->", nil)] {
		t.Fatalf("entries %v", seen)
	}
}

// A paused import exits with 75 and says which limit was reached and how
// much it stored; the next run is refused at the start, also with 75.
func TestImportPausedExit(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvDataDir, t.TempDir())
	t.Setenv(config.EnvLogLevel, "error")
	t.Setenv(config.EnvStorageQuota, "1")
	t.Setenv(config.EnvMinFreeDisk, "0")
	key, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, key)
	if _, err := st.CreateUser(context.Background(), "anna", "h", false); err != nil {
		t.Fatal(err)
	}
	run := func() error {
		cmd := newImportCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		return runCmd(t, cmd, "", "old", "--from", tbFixture, "--format", "mbox")
	}
	err := run()
	var ex *exitError
	if !errors.As(err, &ex) || ex.exitCode() != exitPaused ||
		!regexpMatch(`^storage quota of the instance reached \(ARCHIVUM_STORAGE_QUOTA\) after [1-9][0-9]* messages; run the same command again`, ex.msg) {
		t.Fatalf("paused import: %v", err)
	}
	err = run()
	if !errors.As(err, &ex) || ex.exitCode() != exitPaused || !strings.Contains(ex.msg, "; run it once space is freed") {
		t.Fatalf("import while paused: %v", err)
	}
}

// A sync that the gate pauses (within one message of the limit) prints
// "paused" with the limit and exits
// with 75; the next run is refused at the start, also with 75, and
// fetches nothing.
func TestSyncPausedExit(t *testing.T) {
	user := imapmemserver.NewUser("alice", "pw")
	imaptest.CreateMailboxes(t, user, "INBOX")
	for i := range 250 { // more than two batches of 100
		imaptest.Append(t, user, "INBOX", []byte(fmt.Sprintf("Subject: m%d\r\n\r\nbody %d\r\n", i, i)))
	}
	host, port := imaptest.Start(t, user)
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvIMAPAllowedNetworks, "127.0.0.0/8")
	t.Setenv(config.EnvDataDir, t.TempDir())
	t.Setenv(config.EnvLogLevel, "error")
	t.Setenv(config.EnvStorageQuota, "1")
	t.Setenv(config.EnvMinFreeDisk, "0")
	keyStr, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, keyStr)
	key, _ := crypto.ParseKey(keyStr)
	sealer, _ := crypto.NewSealer(key)
	acc := &store.Account{Name: "work", Host: host, Port: port, TLSMode: store.TLSModeNone, Username: "alice", Enabled: true}
	seal := func(id int64) ([]byte, error) { return archive.SealPassword(sealer, id, "pw") }
	if err := st.CreateAccountSealed(context.Background(), acc, seal); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = runCmd(t, newSyncCmd(), "") })
	if exitCodeOf(err) != exitPaused || !regexpMatch(`(?m)^work\s+fetched=1\s+new=1\s+paused: storage quota of the instance reached`, out) {
		t.Fatalf("paused sync: %v\n%s", err, out)
	}
	out = captureStdout(t, func() { err = runCmd(t, newSyncCmd(), "") })
	if exitCodeOf(err) != exitPaused || !regexpMatch(`(?m)^work\s+fetched=0\s+new=0\s+paused:`, out) {
		t.Fatalf("sync while paused: %v\n%s", err, out)
	}
}

// A cron setup without the web server: ./archivum sync reaches the instance
// quota, its gate writes the transition (no serve holds the writer lock),
// and the sync's notifier sends the storage alert at its end.
func TestSyncSendsStorageAlert(t *testing.T) {
	user := imapmemserver.NewUser("alice", "pw")
	imaptest.CreateMailboxes(t, user, "INBOX")
	for i := range 3 {
		imaptest.Append(t, user, "INBOX", []byte(fmt.Sprintf("Subject: s%d\r\n\r\nbody %d\r\n", i, i)))
	}
	host, port := imaptest.Start(t, user)
	st, url := storetest.NewWithURL(t)
	t.Setenv(config.EnvDatabaseURL, url)
	t.Setenv(config.EnvIMAPAllowedNetworks, "127.0.0.0/8")
	t.Setenv(config.EnvDataDir, t.TempDir())
	t.Setenv(config.EnvLogLevel, "error")
	t.Setenv(config.EnvStorageQuota, "1")
	t.Setenv(config.EnvMinFreeDisk, "0")
	keyStr, _ := crypto.GenerateKey()
	t.Setenv(config.EnvSecretKey, keyStr)
	key, _ := crypto.ParseKey(keyStr)
	sealer, _ := crypto.NewSealer(key)
	acc := &store.Account{Name: "work", Host: host, Port: port, TLSMode: store.TLSModeNone, Username: "alice", Enabled: true}
	seal := func(id int64) ([]byte, error) { return archive.SealPassword(sealer, id, "pw") }
	if err := st.CreateAccountSealed(context.Background(), acc, seal); err != nil {
		t.Fatal(err)
	}
	var (
		mu     sync.Mutex
		events []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		defer mu.Unlock()
		if list, ok := m["storage"].([]any); ok {
			for _, ev := range list {
				events = append(events, ev.(map[string]any))
			}
		}
	}))
	defer srv.Close()
	t.Setenv(config.EnvNotifyWebhookURL, srv.URL)

	var err error
	captureStdout(t, func() { err = runCmd(t, newSyncCmd(), "") })
	if exitCodeOf(err) != exitPaused {
		t.Fatalf("sync: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 || events[0]["level"] != "full" && events[0]["level"] != "overflow" || events[0]["scope"] != "instance" {
		t.Fatalf("storage events: %v", events)
	}
}
