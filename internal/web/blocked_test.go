package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/oauth"
)

// blockedAnswer is the error of a login check of an internal server. It
// does not say which address the server has.
const blockedAnswer = "the IMAP server has an internal address; to allow it, add it to ARCHIVUM_IMAP_ALLOWED_NETWORKS"

// Every way to a login check refuses an internal server that is not
// allowed: with a code of its own and the setting, without the address
// (which the log has), and nothing is saved.
// Counter-proofs: without the check in imapsync.Dial these connect; with
// DescribeError's text the answer names the address.
func TestLoginCheckBlocked(t *testing.T) {
	f, _ := fillFixture(t)
	work := f.newAccount("work", "alice@example.com", "secret")
	work["excludedFolders"] = []string{"Spam"}
	f.do("POST", "/api/accounts", work, http.StatusCreated)
	f.waitIdle("work")
	logs := syncWriterLog(f)
	f.server.syncer.IMAP.AllowedNetworks = nil

	body := f.fillBody("secret")
	body["host"] = "localhost"
	for _, rt := range []struct {
		name, method, path string
		body               any
		status             int
	}{
		{"account folders", "GET", "/api/accounts/work/server-folders", nil, http.StatusBadGateway},
		{"add account", "POST", "/api/accounts", map[string]any{
			"name": "new", "host": "localhost", "port": f.port, "tls": "none", "username": "alice@example.com", "password": "secret",
		}, http.StatusUnprocessableEntity},
		{"change host", "PATCH", "/api/accounts/work", map[string]any{"host": "localhost", "password": "secret"}, http.StatusUnprocessableEntity},
		{"fill folders", "POST", "/api/accounts/journal/fills/folders", body, http.StatusUnprocessableEntity},
		{"fill start", "POST", "/api/accounts/journal/fills", body, http.StatusUnprocessableEntity},
	} {
		r := f.check("", rt.method, rt.path, rt.body)
		wantFailed(t, r, rt.status, "imap_blocked")
		if r.Error != blockedAnswer || strings.Contains(r.raw, "127.0.0.1") || strings.Contains(r.raw, "::1") {
			t.Errorf("%s: answer %s", rt.name, r.raw)
		}
	}
	if l := logs.String(); !strings.Contains(l, "category=blocked") || !strings.Contains(l, "an internal address (127.0.0.1); to allow it") {
		t.Errorf("the log lacks the address:\n%s", l)
	}
	if got := f.account("work").Host; got != f.host {
		t.Errorf("host changed to %q", got)
	}
	if n := len(f.accounts().Accounts); n != 2 {
		t.Errorf("%d accounts, want 2", n)
	}
	if a := f.account("journal"); a.Fill != nil {
		t.Errorf("a fill was saved: %+v", a.Fill)
	}
	failed := failedChanges(t, f.st)
	if len(failed) != 1 || auditDetails(t, failed[0])["reason"] != "imap_blocked" {
		t.Errorf("failed changes %+v", failed)
	}
}

// A blocked check sent nothing, so it does not count as a failed login of
// that mailbox: after more of them than the limit the right server still
// answers.
func TestLoginCheckBlockedNotCounted(t *testing.T) {
	f := newManageFixture(t, testUser(t))
	f.server.syncer.IMAP.AllowedNetworks = nil
	for i := range loginCheckTargetLimit + 1 {
		if r := f.addAccount("", f.host, f.port, "alice", "wrong"); r.Code != "imap_blocked" {
			t.Fatalf("check %d: %d %s", i, r.status, r.raw)
		}
	}
	f.server.syncer.IMAP.AllowedNetworks = imaptest.Loopback
	wantFailed(t, f.addAccount("", f.host, f.port, "alice", "wrong"), http.StatusUnprocessableEntity, "imap_login")
}

// The sign-in with a provider has a fixed server; it gets no exception if
// that has an internal address.
func TestOAuthCheckBlocked(t *testing.T) {
	f := newOAuthFlowFixture(t)
	f.addUser("kim", "correct horse battery", false)
	f.loginOK("kim", "correct horse battery")
	f.syncer.IMAP.AllowedNetworks = nil
	code, state := f.signIn(oauth.Google, "")
	got := f.finish(code, state, http.StatusUnprocessableEntity)
	if got["code"] != "imap_blocked" || got["error"] != blockedAnswer || strings.Contains(fmt.Sprint(got), "127.0.0.1") {
		t.Errorf("answer %v", got)
	}
	if n := len(f.x.Seen()); n != 0 {
		t.Errorf("%d logins at the server", n)
	}
	if list, err := f.st.ListAccounts(f.ctx); err != nil || len(list) != 0 {
		t.Errorf("accounts %v, %v", list, err)
	}
}
