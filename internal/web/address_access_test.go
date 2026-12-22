package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/store"
)

// addrWorld is a shareWorld with the journal account o/journal of the
// owner o, which received four messages: M1 from alice@ex.com, M2 from
// bob@ex.com, M3 to alice@ex.com only in the envelope (Bcc), M4 from
// alice@ex.com received on 2026-04-01. alice and bob read, root is an
// admin, zed is of another group.
type addrWorld struct {
	*shareWorld
	journal *store.Account
}

func newAddressWorld(t *testing.T) *addrWorld {
	t.Helper()
	w := &addrWorld{shareWorld: newShareWorld(t)}
	for _, n := range []string{"o", "alice", "bob"} {
		w.user(n, false)
	}
	w.user("root", true)
	ctx := context.Background()
	o := w.users["o"]
	w.journal = &store.Account{Name: "journal", Enabled: true, OwnerID: &o.ID}
	if err := w.st.CreateSMTPAccount(ctx, w.journal, []string{"journal@archive.test"}); err != nil {
		t.Fatal(err)
	}
	w.accounts["o/journal"] = w.journal
	w.receive("M1", "alice@ex.com", []string{"x@partner.test"}, "2026-03-02T10:00:00Z")
	w.receive("M2", "bob@ex.com", []string{"x@partner.test"}, "2026-03-02T11:00:00Z")
	w.receive("M3", "x@partner.test", []string{"team@ex.com", "Alice@Ex.com"}, "2026-03-03T10:00:00Z")
	w.receive("M4", "alice@ex.com", []string{"y@partner.test"}, "2026-04-01T10:00:00Z")
	return w
}

// receive delivers a message over SMTP into o/journal.
func (w *addrWorld) receive(name, from string, rcpt []string, at string) {
	w.t.Helper()
	ctx := context.Background()
	when, err := time.Parse(time.RFC3339, at)
	if err != nil {
		w.t.Fatal(err)
	}
	raw := mail(strings.ToLower(name), "Subject "+name, when.Format(time.RFC1123Z), "body of "+name)
	meta, err := archive.PutMeta(ctx, w.st, w.blobs, strings.NewReader(raw), w.journal.ID, true)
	if err != nil {
		w.t.Fatal(err)
	}
	env := store.Envelope{MailFrom: from, RcptTo: rcpt, ReceivedAt: when, HELO: "mx.example.org"}
	if _, err := w.st.ReceiveMessage(ctx, w.journal.ID, meta, env, func() bool { return true }); err != nil {
		w.t.Fatal(err)
	}
	w.ids[name] = meta.SHA256
}

// call sends a request with a JSON body like the UI does and decodes the
// answer into out, if set.
func (w *addrWorld) call(c credential, method, path string, body any, out any) (int, string) {
	w.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, w.srv.URL+path, r)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", w.srv.URL)
	if c.cookie != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: c.cookie})
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(raw, out); err != nil {
			w.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return resp.StatusCode, string(raw)
}

// grant gives user the address through the API, as the owner o.
func (w *addrWorld) grant(user, address, from string, until *string) addressAccessJSON {
	w.t.Helper()
	var e addressAccessJSON
	body := map[string]any{"user": user, "address": address, "from": from, "until": until}
	if st, raw := w.call(w.creds["o"], "POST", "/api/accounts/journal/address-access", body, &e); st != http.StatusCreated {
		w.t.Fatalf("grant %s to %s: %d %s", address, user, st, raw)
	}
	return e
}

func (w *addrWorld) listed(c credential) []string {
	w.t.Helper()
	names, _ := w.list(c, "limit=100")
	slices.Sort(names)
	return names
}

func dayRef(s string) *string { return &s }

// TestAddressReadRouteMatrix: a reader with an entry for alice@ex.com in
// March sees M1 and M3 (sender, and Bcc recipient in other case) through
// every read route with a session and with a read key; M2 and M4 answer
// 404 like a message that does not exist; bob, without an entry, sees
// nothing. The removal takes effect on the next request, and the read is
// in the owner's Log with address true. Counter-proofs: drop the address
// arm of ListMessages' scope (search.sql): alice lists nothing; make
// viaLocations ignore ByAddress: the entry lacks address true; cache the
// scope in the session (skip ViewerScope on the second request): M1 stays
// visible after the removal.
func TestAddressReadRouteMatrix(t *testing.T) {
	w := newAddressWorld(t)
	e := w.grant("alice", "alice@ex.com", "2026-03-01", dayRef("2026-03-31"))
	for _, c := range []credential{w.creds["alice"], w.creds["alice-key"]} {
		if got := w.listed(c); fmt.Sprint(got) != "[M1 M3]" {
			t.Fatalf("%s lists %v, want [M1 M3]", c.name, got)
		}
		for _, n := range []string{"M1", "M3"} {
			for _, p := range []string{"", "/raw", "/conversation"} {
				if st, raw := w.call(c, "GET", "/api/messages/"+w.ids[n]+p, nil, nil); st != http.StatusOK {
					t.Fatalf("%s GET %s%s: %d %s", c.name, n, p, st, raw)
				}
			}
		}
		for _, n := range []string{"M2", "M4"} {
			for _, p := range []string{"", "/raw", "/conversation"} {
				if st, _ := w.call(c, "GET", "/api/messages/"+w.ids[n]+p, nil, nil); st != http.StatusNotFound {
					t.Fatalf("%s GET %s%s: %d, want 404", c.name, n, p, st)
				}
			}
		}
	}
	if got := w.listed(w.creds["bob"]); len(got) != 0 {
		t.Fatalf("bob lists %v", got)
	}
	// The owner's Log: alice's read of M1 through the address.
	n := len(auditLog(t, w.st))
	if st, _ := w.call(w.creds["alice"], "GET", "/api/messages/"+w.ids["M1"], nil, nil); st != http.StatusOK {
		t.Fatal(st)
	}
	r := w.lastEntry(n, "read of M1")
	d := details(t, r)
	via, _ := d[store.DetailViaAccounts].([]any)
	if len(via) != 1 || via[0].(map[string]any)["address"] != true || fmt.Sprint(viaOwners(t, r)) != fmt.Sprint([]int64{w.users["o"].ID}) {
		t.Fatalf("read entry: %+v", d)
	}
	// Removed: the next request sees nothing.
	if st, raw := w.call(w.creds["o"], "DELETE", fmt.Sprintf("/api/address-access/%d", e.ID), nil, nil); st != http.StatusNoContent {
		t.Fatalf("remove: %d %s", st, raw)
	}
	if got := w.listed(w.creds["alice-key"]); len(got) != 0 {
		t.Fatalf("after the removal alice lists %v", got)
	}
	if st, _ := w.call(w.creds["alice"], "GET", "/api/messages/"+w.ids["M1"], nil, nil); st != http.StatusNotFound {
		t.Fatalf("after the removal M1: %d", st)
	}
}

// TestAddressEnvelopeHidden: the reader never gets an envelope or another
// recipient from it, and in GET /api/accounts the account is in shared
// with byAddress, the reader's own entries and only the JOURNAL folder;
// the owner's account lists the entry. Counter-proofs: put address
// accounts into envelopeIDs: the reader's location has an envelope; drop
// the ByAddress branch in handleAccounts: byAddress is missing.
func TestAddressEnvelopeHidden(t *testing.T) {
	w := newAddressWorld(t)
	// A fill-like folder of the account: not shown to the reader.
	w.put("o/journal", "alice@ex.com/INBOX", "F1", mail("f1", "Filled", "Mon, 2 Mar 2026 09:00:00 +0000", "filled", "From: alice@ex.com"))
	w.grant("alice", "alice@ex.com", "2026-03-01", nil)
	var d struct {
		Locations []map[string]any `json:"locations"`
	}
	w.fetchJSON(w.creds["alice"], "/api/messages/"+w.ids["M3"], &d)
	if len(d.Locations) != 1 || d.Locations[0]["envelope"] != nil || d.Locations[0]["owner"] != "o" {
		t.Fatalf("locations: %+v", d.Locations)
	}
	_, raw := w.call(w.creds["alice"], "GET", "/api/messages/"+w.ids["M3"], nil, nil)
	if strings.Contains(raw, "team@ex.com") || strings.Contains(raw, "mx.example.org") {
		t.Fatalf("the answer names the envelope: %s", raw)
	}
	var acc struct {
		Shared []sharedAccountJSON `json:"shared"`
	}
	w.fetchJSON(w.creds["alice"], "/api/accounts", &acc)
	if len(acc.Shared) != 1 {
		t.Fatalf("shared: %+v", acc.Shared)
	}
	s := acc.Shared[0]
	if !s.ByAddress || len(s.Addresses) != 1 || s.Addresses[0].Address != "alice@ex.com" || s.Addresses[0].From != "2026-03-01" ||
		s.Addresses[0].Until != nil || len(s.Folders) != 1 || s.Folders[0].Name != "JOURNAL" {
		t.Fatalf("shared account: %+v", s)
	}
	var own struct {
		Accounts []accountJSON `json:"accounts"`
	}
	w.fetchJSON(w.creds["o"], "/api/accounts", &own)
	if len(own.Accounts) != 1 || len(own.Accounts[0].AddressAccess) != 1 || own.Accounts[0].AddressAccess[0].User != "alice" {
		t.Fatalf("owner's account: %+v", own.Accounts)
	}
}

// TestAddressManageRoutes: for a reader by address every route under
// /api/accounts/{name} of the journal answers 404 (403 for the admin-only
// ones), as for a shared user (the fixture has no account management, so
// the routes that need it answer 503 before any lookup); only the owner with a session gives and
// changes; an API key and a device get 403; another user gets 404; an
// admin removes another owner's entry but cannot give or change one; an
// admin lists a user's entries. Counter-proofs: register the POST route
// with accessRead: the key's request answers 201; let handleRemove skip
// the owner check: alice's DELETE answers 204; let handleChange skip the
// owner check for admins and pass no owner to the store: root's PATCH
// answers 200.
func TestAddressManageRoutes(t *testing.T) {
	w := newAddressWorld(t)
	w.grant("alice", "alice@ex.com", "2026-03-01", nil)
	params := strings.NewReplacer("{name}", "journal", "{user}", "bob", "{id}", "1", "{fill}", "1", "{credential}", "1")
	n := 0
	for _, rt := range w.server.routes() {
		method, path, _ := strings.Cut(rt.pattern, " ")
		if !strings.HasPrefix(path, "/api/accounts/{name}") {
			continue
		}
		var body any
		if method != "GET" {
			body = map[string]any{}
		}
		// 503: the fixture runs without account management (no secret
		// key); such a route refuses before it looks up an account.
		st, raw := w.call(w.creds["alice"], method, params.Replace(path), body, nil)
		if st != http.StatusNotFound && st != http.StatusForbidden && st != http.StatusServiceUnavailable {
			t.Errorf("alice %s: %d %s", rt.pattern, st, raw)
		}
		if st != http.StatusServiceUnavailable {
			n++
		}
	}
	if n < 8 {
		t.Fatalf("only %d account routes looked the account up", n)
	}
	if got := w.listed(w.creds["alice"]); fmt.Sprint(got) != "[M1 M3 M4]" {
		t.Fatalf("after the management routes alice lists %v", got)
	}
	body := map[string]any{"user": "alice", "address": "alice@ex.com", "from": "2026-03-01"}
	ok := func(c credential, method, path string, b any, want int) {
		t.Helper()
		if st, raw := w.call(c, method, path, b, nil); st != want {
			t.Fatalf("%s %s as %s: %d %s, want %d", method, path, c.name, st, raw, want)
		}
	}
	ok(w.creds["o-key"], "POST", "/api/accounts/journal/address-access", body, http.StatusForbidden)
	ok(w.creds["bob"], "POST", "/api/accounts/journal/address-access", body, http.StatusNotFound)
	ok(w.creds["root"], "POST", "/api/accounts/journal/address-access", body, http.StatusNotFound)
	e := w.grant("alice", "alice@ex.com", "2025-01-01", dayRef("2025-12-31"))
	id := fmt.Sprintf("/api/address-access/%d", e.ID)
	period := map[string]any{"from": "2025-01-02", "until": "2025-12-30"}
	ok(w.creds["o-key"], "PATCH", id, period, http.StatusForbidden)
	ok(w.creds["bob"], "PATCH", id, period, http.StatusNotFound)
	ok(w.creds["root"], "PATCH", id, period, http.StatusNotFound)
	ok(w.creds["alice"], "PATCH", id, period, http.StatusNotFound)
	ok(w.creds["o"], "PATCH", id, period, http.StatusOK)
	ok(w.creds["o-key"], "DELETE", id, nil, http.StatusForbidden)
	ok(w.creds["bob"], "DELETE", id, nil, http.StatusNotFound)
	ok(w.creds["alice"], "DELETE", id, nil, http.StatusNotFound)
	ok(w.creds["o"], "GET", "/api/users/alice/address-access", nil, http.StatusForbidden)
	var list []userAddressAccessJSON
	if st, raw := w.call(w.creds["root"], "GET", "/api/users/alice/address-access", nil, &list); st != http.StatusOK ||
		len(list) != 2 || list[0].Account != "o/journal" || list[0].From != "2025-01-02" || list[0].Until == nil || *list[0].Until != "2025-12-30" {
		t.Fatalf("admin's list: %d %s", st, raw)
	}
	n = len(auditLog(t, w.st))
	ok(w.creds["root"], "DELETE", id, nil, http.StatusNoContent)
	r := w.lastEntry(n, "admin's removal")
	if r.Action != "account.access_remove" || details(t, r)["reason"] != "admin" || r.TargetID != fmt.Sprint(w.journal.ID) {
		t.Fatalf("removal entry: %+v %v", r, details(t, r))
	}
	ok(w.creds["root"], "DELETE", id, nil, http.StatusNotFound)
}

// TestAddressAccessAPI: the answers of POST and PATCH: 400 for an invalid
// address or day, 404 for a user of no group of the owner's, 409 with the
// codes; the audit entries. Counter-proofs: drop ErrAccessOverlap from
// failAccess: the overlap answers 500; drop ErrAccessDay from it: the
// instant answers 500.
func TestAddressAccessAPI(t *testing.T) {
	w := newAddressWorld(t)
	w.users["zed"] = w.user("zed", false)
	g, err := w.st.CreateGroup(context.Background(), "Other")
	if err != nil {
		t.Fatal(err)
	}
	w.sql("UPDATE users SET group_id = $1 WHERE name = 'zed'", g.ID)
	post := func(b map[string]any, want int, code string) {
		t.Helper()
		st, raw := w.call(w.creds["o"], "POST", "/api/accounts/journal/address-access", b, nil)
		if st != want || (code != "" && !strings.Contains(raw, `"code":"`+code+`"`)) {
			t.Fatalf("POST %v: %d %s, want %d %s", b, st, raw, want, code)
		}
	}
	post(map[string]any{"user": "alice", "address": "alice", "from": "2026-03-01"}, 400, "")
	post(map[string]any{"user": "alice", "address": "a@b@c", "from": "2026-03-01"}, 400, "")
	post(map[string]any{"user": "alice", "address": "alice@ex.com", "from": "2026-03-01T00:00:00Z"}, 400, "")
	post(map[string]any{"user": "alice", "address": "alice@ex.com", "from": "2026-03-02", "until": "2026-03-01"}, 400, "")
	post(map[string]any{"user": "zed", "address": "alice@ex.com", "from": "2026-03-01"}, 404, "")
	post(map[string]any{"user": "nobody", "address": "alice@ex.com", "from": "2026-03-01"}, 404, "")
	post(map[string]any{"user": "o", "address": "alice@ex.com", "from": "2026-03-01"}, 409, errAccessOwner)
	post(map[string]any{"user": "alice", "address": "journal@archive.test", "from": "2026-03-01"}, 409, errAccessReceiving)
	n := len(auditLog(t, w.st))
	e := w.grant("alice", " Alice@EX.com ", "2026-03-01", dayRef("2026-03-31"))
	if e.Address != "alice@ex.com" || e.User != "alice" || e.Source != "manual" || e.Shared {
		t.Fatalf("entry: %+v", e)
	}
	r := w.lastEntry(n, "add")
	if d := details(t, r); r.Action != "account.access_add" || d["user"] != "alice" || d["address"] != "alice@ex.com" || d["until"] != "2026-03-31" {
		t.Fatalf("add entry: %+v %v", r, d)
	}
	post(map[string]any{"user": "alice", "address": "alice@ex.com", "from": "2026-03-31"}, 409, errAccessOverlap)
	b := w.grant("bob", "alice@ex.com", "2026-03-15", nil)
	if !b.Shared {
		t.Fatalf("bob's entry is not shared: %+v", b)
	}
	// PATCH with no change writes no entry.
	n = len(auditLog(t, w.st))
	id := fmt.Sprintf("/api/address-access/%d", e.ID)
	if st, raw := w.call(w.creds["o"], "PATCH", id, map[string]any{"from": "2026-03-01", "until": "2026-03-31"}, nil); st != 200 {
		t.Fatalf("unchanged PATCH: %d %s", st, raw)
	}
	if got := newEntries(t, w.st, n); len(got) != 0 {
		t.Fatalf("unchanged PATCH wrote %+v", got)
	}
	var ch addressAccessJSON
	if st, raw := w.call(w.creds["o"], "PATCH", id, map[string]any{"from": "2026-03-01", "until": nil}, &ch); st != 200 || ch.Until != nil {
		t.Fatalf("open end: %d %s", st, raw)
	}
	r = w.lastEntry(n, "change")
	if d := details(t, r); r.Action != "account.access_change" || d["until_old"] != "2026-03-31" || d["until"] != nil {
		t.Fatalf("change entry: %v", d)
	}
	// A removed account: only narrowing.
	w.sql("UPDATE accounts SET removed_at = now() WHERE id = $1", w.journal.ID)
	if st, raw := w.call(w.creds["o"], "PATCH", id, map[string]any{"from": "2026-02-01"}, nil); st != 409 || !strings.Contains(raw, errAccessWiden) {
		t.Fatalf("widen on a removed account: %d %s", st, raw)
	}
	if st, raw := w.call(w.creds["o"], "PATCH", id, map[string]any{"from": "2026-03-01", "until": "2026-03-10"}, nil); st != 200 {
		t.Fatalf("narrow on a removed account: %d %s", st, raw)
	}
	post(map[string]any{"user": "alice", "address": "carol@ex.com", "from": "2026-03-01"}, 409, errAccessRemoved)
}

// TestAddressGroupChange: moving the reader to another group ends the
// entry, the answer and the audit entry say so. Counter-proof: drop the
// trigger users_address_access_end: addressAccessEnded is 0 (and the
// deferred check refuses the move with 500).
func TestAddressGroupChange(t *testing.T) {
	w := newAddressWorld(t)
	w.grant("alice", "alice@ex.com", "2026-03-01", nil)
	g, err := w.st.CreateGroup(context.Background(), "Other")
	if err != nil {
		t.Fatal(err)
	}
	gid := g.ID
	n := len(auditLog(t, w.st))
	var out map[string]int
	if st, raw := w.call(w.creds["root"], "PATCH", "/api/users/alice", map[string]any{"group": gid}, &out); st != 200 || out["addressAccessEnded"] != 1 {
		t.Fatalf("move: %d %s", st, raw)
	}
	r := w.lastEntry(n, "group change")
	ended, _ := details(t, r)[store.DetailAddressAccessEnded].([]any)
	if r.Action != "user.group_change" || len(ended) != 1 || ended[0].(map[string]any)["address"] != "alice@ex.com" {
		t.Fatalf("group change entry: %+v %v", r, details(t, r))
	}
	if got := w.listed(w.creds["alice"]); len(got) != 0 {
		t.Fatalf("after the move alice lists %v", got)
	}
}

// TestAddressDeviceToken: a device of the reader reads through the entry
// (accessRead) and cannot give, change or remove one (accessSession).
// Counter-proof: register DELETE /api/address-access/{id} with
// accessSync: the device's DELETE answers 404 (the owner check), not 403.
func TestAddressDeviceToken(t *testing.T) {
	f, _ := newDeviceFixture(t)
	ctx := context.Background()
	o := f.addUser("o", keyPassword, false)
	alice, err := f.st.GetUserByName(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	j := &store.Account{Name: "journal", Enabled: true, OwnerID: &o.ID}
	if err := f.st.CreateSMTPAccount(ctx, j, []string{"journal@archive.test"}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	meta := store.MessageMeta{SHA256: strings.Repeat("ab", 32), Size: 10, StoredPath: "p", SentAt: &at, Subject: "s", From: "alice@ex.com",
		IndexData: store.IndexData{ReferenceIDs: []string{}}}
	if _, err := f.st.ReceiveMessage(ctx, j.ID, meta, store.Envelope{MailFrom: "alice@ex.com", RcptTo: []string{"x@partner.test"}, ReceivedAt: at},
		func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	got, err := f.st.GetAccount(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	e, err := f.st.AddAddressAccess(store.WithAudit(ctx, store.TargetedEntry(store.ActorCLI, "account.access_add")), got.Ref(), alice.ID, "alice@ex.com", "2026-03-01", "")
	if err != nil {
		t.Fatal(err)
	}
	tok := f.newDevice()
	resp, out := f.keyRequest(tok.access, "GET", "/api/messages", nil, nil)
	if msgs, _ := out["messages"].([]any); resp.StatusCode != 200 || len(msgs) != 1 {
		t.Fatalf("device's list: %d %v", resp.StatusCode, out)
	}
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/accounts/journal/address-access"},
		{"PATCH", fmt.Sprintf("/api/address-access/%d", e.ID)},
		{"DELETE", fmt.Sprintf("/api/address-access/%d", e.ID)},
	} {
		if resp, out := f.keyRequest(tok.access, c.method, c.path, map[string]any{"from": "2026-03-01"}, nil); resp.StatusCode != 403 {
			t.Fatalf("device %s %s: %d %v", c.method, c.path, resp.StatusCode, out)
		}
	}
}

// TestAddressNewOwnerKeepsEntries: an account that moves to a new owner in
// the same group keeps the entries the previous owner gave (maintainer's
// decision, 2026-12-22), and the new owner sees, changes and removes them;
// the previous owner can no longer. Counter-proof: let SetAccountOwner
// delete the account's address_access rows (DELETE FROM address_access
// WHERE account_id = $1 in the move): the new owner's list is empty and the
// test fails at once.
func TestAddressNewOwnerKeepsEntries(t *testing.T) {
	w := newAddressWorld(t)
	w.user("o2", false)
	alice := w.grant("alice", "alice@ex.com", "2026-03-01", nil)
	bob := w.grant("bob", "bob@ex.com", "2026-03-01", dayRef("2026-03-31"))
	ctx := context.Background()
	if err := w.st.SetAccountOwner(ctx, w.current("o/journal").Ref(), w.users["o2"].ID, false); err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Accounts []struct {
			Name          string              `json:"name"`
			AddressAccess []addressAccessJSON `json:"addressAccess"`
		} `json:"accounts"`
	}
	if st, raw := w.call(w.creds["o2"], "GET", "/api/accounts", nil, &resp); st != 200 {
		t.Fatalf("o2's accounts: %d %s", st, raw)
	}
	var got []string
	for _, a := range resp.Accounts {
		if a.Name == "journal" {
			for _, e := range a.AddressAccess {
				got = append(got, fmt.Sprintf("%d %s %s", e.ID, e.User, e.Address))
			}
		}
	}
	want := []string{fmt.Sprintf("%d alice alice@ex.com", alice.ID), fmt.Sprintf("%d bob bob@ex.com", bob.ID)}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("o2 sees %v, want %v", got, want)
	}
	// The readers keep reading.
	if names := w.listed(w.creds["alice"]); len(names) == 0 {
		t.Fatal("alice reads nothing after the owner changed")
	}
	// The previous owner: neither change nor remove.
	aliceURL := fmt.Sprintf("/api/address-access/%d", alice.ID)
	if st, raw := w.call(w.creds["o"], "PATCH", aliceURL, map[string]any{"from": "2026-03-02", "until": nil}, nil); st != 404 {
		t.Fatalf("previous owner's PATCH: %d %s", st, raw)
	}
	if st, raw := w.call(w.creds["o"], "DELETE", aliceURL, nil, nil); st != 404 {
		t.Fatalf("previous owner's DELETE: %d %s", st, raw)
	}
	// The new owner changes and removes them.
	var ch addressAccessJSON
	if st, raw := w.call(w.creds["o2"], "PATCH", aliceURL, map[string]any{"from": "2026-03-02", "until": nil}, &ch); st != 200 || ch.From != "2026-03-02" {
		t.Fatalf("new owner's PATCH: %d %s", st, raw)
	}
	if st, raw := w.call(w.creds["o2"], "DELETE", fmt.Sprintf("/api/address-access/%d", bob.ID), nil, nil); st != 204 {
		t.Fatalf("new owner's DELETE: %d %s", st, raw)
	}
}
