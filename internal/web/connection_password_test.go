package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pklnx/archivum/internal/imapsync"
	"github.com/pklnx/archivum/internal/store"
)

// The saved IMAP password is only for the connection it was saved with: a
// session must not be able to read it by pointing the account at a server
// of its own (1.16.1).

// spyIMAP is a server that counts connections and records the lines it
// gets. It accepts every login.
type spyIMAP struct {
	port  int
	conns atomic.Int32
	lines chan string
}

func startSpyIMAP(t *testing.T) *spyIMAP {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	s := &spyIMAP{port: l.Addr().(*net.TCPAddr).Port, lines: make(chan string, 1000)}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.conns.Add(1)
			go s.serve(c)
		}
	}()
	return s
}

func (s *spyIMAP) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	_, _ = fmt.Fprint(c, "* OK [CAPABILITY IMAP4rev1] ready\r\n")
	sc := bufio.NewScanner(c)
	for sc.Scan() {
		s.lines <- sc.Text()
		tag, rest, _ := strings.Cut(sc.Text(), " ")
		switch {
		case strings.HasPrefix(rest, "CAPABILITY"):
			_, _ = fmt.Fprint(c, "* CAPABILITY IMAP4rev1\r\n")
		case strings.HasPrefix(rest, "LIST"):
			_, _ = fmt.Fprint(c, "* LIST () \"/\" INBOX\r\n")
		}
		_, _ = fmt.Fprintf(c, "%s OK done\r\n", tag)
	}
}

// sent returns the lines received so far. A login check ends before its
// request is answered, so after the answer they are complete.
func (s *spyIMAP) sent() string {
	var out []string
	for {
		select {
		case l := <-s.lines:
			out = append(out, l)
		default:
			return strings.Join(out, "\n")
		}
	}
}

// failedChanges returns the entries of failed changes.
func failedChanges(t *testing.T, st *store.Store) []store.AuditRecord {
	t.Helper()
	var out []store.AuditRecord
	for _, e := range auditLog(t, st) {
		if e.Action == "account.change_failed" {
			out = append(out, e)
		}
	}
	return out
}

// savedAccount is a fixture with the IMAP account "work" (alice, secret).
func savedAccount(t *testing.T) *manageFixture {
	t.Helper()
	f := newManageFixture(t, testUser(t))
	f.do("POST", "/api/accounts", f.newAccount("work", "alice", "secret"), http.StatusCreated)
	f.waitIdle("work")
	return f
}

func TestSavedPasswordNotSentToChangedConnection(t *testing.T) {
	f := savedAccount(t)
	spy := startSpyIMAP(t)
	before := f.account("work")
	var dials atomic.Int32
	f.server.syncer.Dial = func(ctx context.Context, cfg imapsync.Config) (*imapsync.Conn, error) {
		dials.Add(1)
		return imapsync.Dial(ctx, cfg)
	}
	for name, body := range map[string]map[string]any{
		"host":              {"host": "localhost"},
		"port":              {"port": spy.port},
		"tls":               {"tls": "starttls"},
		"username":          {"username": "mallory"},
		"all fields":        {"host": f.host, "port": spy.port, "tls": "none", "username": "alice"},
		"with other change": {"port": spy.port, "name": "renamed", "enabled": false},
	} {
		raw := f.do("PATCH", "/api/accounts/work", body, http.StatusBadRequest)
		var e apiError
		if err := json.Unmarshal(raw, &e); err != nil || e.Error != errPasswordForConnection {
			t.Errorf("%s: %s", name, raw)
		}
	}
	if n := spy.conns.Load(); n != 0 {
		t.Errorf("%d connections to the new address", n)
	}
	if n := dials.Load(); n != 0 {
		t.Errorf("%d login checks ran", n)
	}
	if after := f.account("work"); after.Host != before.Host || after.Port != before.Port || after.TLS != before.TLS || after.Username != before.Username || !after.Enabled {
		t.Errorf("the account changed: %+v", after)
	}
	if got := failedChanges(t, f.st); len(got) != 0 {
		t.Errorf("a refused request wrote %+v", got)
	}
}

// The web UI sends all four fields with every change.
func TestUnchangedConnectionKeepsPassword(t *testing.T) {
	f := savedAccount(t)
	f.do("PATCH", "/api/accounts/work", map[string]any{
		"name": "job", "host": " " + f.host + " ", "port": f.port, "tls": "none", "username": "alice",
	}, http.StatusNoContent)
	f.do("POST", "/api/accounts/job/sync", nil, http.StatusAccepted)
	if run := f.waitIdle("job").Sync.LastRun; run.Status != "ok" {
		t.Errorf("sync with the saved password: %+v", run)
	}
}

func TestChangedConnectionWithPassword(t *testing.T) {
	f := savedAccount(t)
	spy := startSpyIMAP(t)
	f.do("PATCH", "/api/accounts/work", map[string]any{"port": spy.port, "username": "bob", "password": "typed"}, http.StatusNoContent)
	if got := spy.sent(); !strings.Contains(got, "typed") || !strings.Contains(got, "bob") || strings.Contains(got, "secret") {
		t.Errorf("the new server got %q, want the typed password only", got)
	}
	if a := f.account("work"); a.Port != spy.port || a.Username != "bob" {
		t.Errorf("not saved: %+v", a)
	}
	// The saved password is the typed one, used without asking again.
	f.do("GET", "/api/accounts/work/server-folders", nil, http.StatusOK)
	if got := spy.sent(); !strings.Contains(got, "typed") {
		t.Errorf("the folder list sent %q", got)
	}
}

func TestFailedConnectionChangeAudited(t *testing.T) {
	f := savedAccount(t)
	fail := refusedLogin
	f.server.syncer.Dial = func(_ context.Context, cfg imapsync.Config) (*imapsync.Conn, error) { return nil, fail(cfg) }
	patch := func(body map[string]any, want int) []store.AuditRecord {
		t.Helper()
		n := len(failedChanges(t, f.st))
		f.do("PATCH", "/api/accounts/work", body, want)
		return failedChanges(t, f.st)[n:]
	}
	check := func(got []store.AuditRecord, fields []any, reason string) {
		t.Helper()
		if len(got) != 1 {
			t.Fatalf("%d entries: %+v", len(got), got)
		}
		e, d := got[0], details(t, got[0])
		if e.UserName != "tester" || e.TargetType != store.TargetAccount || e.TargetName != "work" {
			t.Errorf("entry %+v", e)
		}
		if fmt.Sprint(d["fields"]) != fmt.Sprint(fields) || d["reason"] != reason || len(d) != 2 {
			t.Errorf("details %s, want fields %v and reason %s", e.Details, fields, reason)
		}
	}
	check(patch(map[string]any{"host": "imap.evil.example", "username": "mallory", "password": "typed"}, http.StatusUnprocessableEntity),
		[]any{"host", "username", "password"}, "imap_login")
	check(patch(map[string]any{"password": "typed"}, http.StatusUnprocessableEntity), []any{"password"}, "imap_login")
	fail = refused
	check(patch(map[string]any{"port": 1143, "tls": "starttls", "password": "typed"}, http.StatusUnprocessableEntity),
		[]any{"port", "tls", "password"}, "imap_connect")

	// Nothing for a rename while the server is down, or for a 400.
	if got := patch(map[string]any{"name": "job", "host": f.host, "port": f.port, "tls": "none", "username": "alice"}, http.StatusUnprocessableEntity); len(got) != 0 {
		t.Errorf("a rename wrote %+v", got)
	}
	if got := patch(map[string]any{"port": 1143}, http.StatusBadRequest); len(got) != 0 {
		t.Errorf("a refused request wrote %+v", got)
	}

	// Nothing for a check a limit refused: it never connected.
	for ok := true; ok; {
		ok, _ = f.server.checks.users.Allow(fmt.Sprintf("u%d", mustUserID(t, f, "tester")))
	}
	if got := patch(map[string]any{"port": 1143, "password": "typed"}, http.StatusTooManyRequests); len(got) != 0 {
		t.Errorf("a refused check wrote %+v", got)
	}
}

func mustUserID(t *testing.T, f *manageFixture, name string) int64 {
	t.Helper()
	u, err := f.st.GetUserByName(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

// A client that hangs up during the check does not suppress the entry.
func TestFailedConnectionChangeAuditedAfterHangUp(t *testing.T) {
	f := savedAccount(t)
	dialing, ended := make(chan struct{}), make(chan struct{})
	f.server.syncer.Dial = func(ctx context.Context, cfg imapsync.Config) (*imapsync.Conn, error) {
		close(dialing)
		<-ctx.Done()
		return nil, refusedLogin(cfg)
	}
	h := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		if r.Method == http.MethodPatch {
			close(ended)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, _ := json.Marshal(map[string]any{"port": 1143, "password": "typed"})
	req, _ := http.NewRequestWithContext(ctx, "PATCH", f.srv.URL+"/api/accounts/work", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", f.srv.URL)
	sent := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		sent <- err
	}()
	recv(t, dialing, "the check to connect")
	cancel()
	if err := recv(t, sent, "the client to hang up"); err == nil {
		t.Fatal("the request was answered")
	}
	recv(t, ended, "the request to end")
	if got := failedChanges(t, f.st); len(got) != 1 || details(t, got[0])["reason"] != "imap_login" {
		t.Errorf("entries %+v", got)
	}
}

// The new owner of a moved account keeps its saved password, and cannot
// send it elsewhere.
func TestMovedAccountKeepsPassword(t *testing.T) {
	f := savedAccount(t)
	spy := startSpyIMAP(t)
	bob, token := sessionFor(t, f.st, "bob")
	accs, err := f.st.ListAccountsByName(context.Background(), "work")
	if err != nil || len(accs) != 1 {
		t.Fatalf("%d accounts, %v", len(accs), err)
	}
	if err := f.st.SetAccountOwner(context.Background(), accs[0].Ref(), bob.ID, false); err != nil {
		t.Fatal(err)
	}
	f.cookie = token
	first := f.account("work").Sync.LastRun.StartedAt
	f.do("POST", "/api/accounts/work/sync", nil, http.StatusAccepted)
	var run *lastRunJSON
	f.until("the new owner's sync", func() bool {
		run = f.account("work").Sync.LastRun
		return run != nil && run.FinishedAt != nil && run.StartedAt.After(first)
	}, func() any { return run })
	if run.Status != "ok" {
		t.Errorf("sync after the move: %+v", run)
	}
	f.do("PATCH", "/api/accounts/work", map[string]any{"port": spy.port}, http.StatusBadRequest)
	if n := spy.conns.Load(); n != 0 {
		t.Errorf("%d connections to the new owner's server", n)
	}
}
