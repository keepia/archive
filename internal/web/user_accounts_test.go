package web

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// GET /api/users/{name}/accounts (keepia/archive#118): the accounts a user
// owns with their content encryption, for an admin's view of the user's
// page. The fixture is newEncryptionFixture: olga owns "mail" (her own
// store), shared with sven; kim owns "kims" on the Dedup group's store;
// adam is the admin.

// getRaw sends GET path with the fixture's session and the headers h, and
// returns the answer and its body.
func (f *authFixture) getRaw(path string, h map[string]string) (*http.Response, string) {
	f.t.Helper()
	req, _ := http.NewRequest("GET", f.srv.URL+path, nil)
	for k, v := range h {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

// TestUserAccountsList: an admin lists exactly the accounts the named user
// owns, by name, removed ones too, with the encryption state and own-store
// flag; accounts shared with the user are not listed; an empty list is
// [], not null; the name is normalised. Counter-proofs: (a) build the
// list from ViewerScope instead of ListOwnedAccounts: sven's list holds
// "mail"; (b) list the caller's (adam's) accounts: olga's list is empty;
// (c) drop the encryption fill: the account that is on reads off; (d)
// return a nil slice: sven's answer is {"accounts":null}; (e) drop
// NormalizeUserName: OLGA answers 404.
func TestUserAccountsList(t *testing.T) {
	x := newEncryptionFixture(t)
	adam := x.browser("adam")
	path := func(name string) string { return "/api/users/" + name + "/accounts" }

	resp, body := adam.getRaw(path("olga"), nil)
	if want := `{"accounts":[{"name":"mail","removed":false,"encryption":"off","ownStore":true}]}`; resp.StatusCode != 200 || strings.TrimSpace(body) != want {
		t.Fatalf("olga: %d %s, want %s", resp.StatusCode, body, want)
	}

	x.exec(`UPDATE accounts SET content_encryption = 'on' WHERE id = $1`, x.mail.ID)
	old := x.imapAccount("old", x.olga)
	x.exec(`UPDATE accounts SET removed_at = now() WHERE id = $1`, old.ID)
	olga := `{"accounts":[{"name":"mail","removed":false,"encryption":"on","ownStore":true},{"name":"old","removed":true,"encryption":"off","ownStore":true}]}`
	if _, body := adam.getRaw(path("olga"), nil); strings.TrimSpace(body) != olga {
		t.Fatalf("olga after the switch and the removal: %s, want %s", body, olga)
	}
	if _, body := adam.getRaw(path("OLGA"), nil); strings.TrimSpace(body) != olga {
		t.Fatalf("OLGA: %s, want %s", body, olga)
	}
	if _, body := adam.getRaw(path("kim"), nil); strings.TrimSpace(body) != `{"accounts":[{"name":"kims","removed":false,"encryption":"off","ownStore":false}]}` {
		t.Fatalf("kim: %s", body)
	}
	// "mail" is shared with sven, but sven owns no account.
	if _, body := adam.getRaw(path("sven"), nil); strings.TrimSpace(body) != `{"accounts":[]}` {
		t.Fatalf("sven: %s", body)
	}
}

// TestUserAccountsPermissions: only an admin's session lists a user's
// accounts. A member is refused before the user is looked up (the same
// 403 for an existing and an unknown name) and writes no audit entry;
// without a session it is 401; an unknown user is 404 for an admin; an
// admin's API key is refused. Counter-proofs: remove the requireAdminFor
// call: olga gets 200; register the route with accessRead: adam's read
// key gets 200.
func TestUserAccountsPermissions(t *testing.T) {
	x := newEncryptionFixture(t)
	olga := x.browser("olga")
	n := len(auditLog(t, x.st))
	for _, name := range []string{"sven", "olga", "nobody"} {
		if out := olga.expect("GET", "/api/users/"+name+"/accounts", nil, 403); out["error"] != "only admins can list a user's accounts" {
			t.Errorf("olga for %s: %v", name, out)
		}
	}
	if got := newEntries(t, x.st, n); len(got) != 0 {
		t.Errorf("refused reads wrote audit entries: %+v", got)
	}
	x.as().expect("GET", "/api/users/olga/accounts", nil, 401)

	adam := x.browser("adam")
	if out := adam.expect("GET", "/api/users/nobody/accounts", nil, 404); out["error"] != "user not found" {
		t.Errorf("unknown user: %v", out)
	}
	key := adam.createKey("cron", []string{"read"}, x.code(x.adminSecrets["adam"]))
	if resp, out := adam.keyRequest(key, "GET", "/api/users/olga/accounts", nil, nil); resp.StatusCode != 403 || out["error"] != "not available with an API key" {
		t.Fatalf("admin's key: %d %v", resp.StatusCode, out)
	}
}

// TestUserAccountsFields: an account in the answer has exactly the
// allowlisted fields, by reflection and in the encoded answer: no kind,
// host, login, password or settings. Counter-proof: add a field to
// userAccountJSON (Kind): both checks fail.
func TestUserAccountsFields(t *testing.T) {
	want := []string{"encryption", "name", "ownStore", "removed"}
	var got []string
	for f := range reflect.TypeFor[userAccountJSON]().Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		got = append(got, name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("userAccountJSON fields %v, want %v", got, want)
	}
	x := newEncryptionFixture(t)
	var out struct {
		Accounts []map[string]any `json:"accounts"`
	}
	resp, body := x.browser("adam").getRaw("/api/users/olga/accounts", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || len(out.Accounts) != 1 {
		t.Fatalf("%v %s", err, body)
	}
	keys := slices.Sorted(func(yield func(string) bool) {
		for k := range out.Accounts[0] {
			if !yield(k) {
				return
			}
		}
	})
	if !slices.Equal(keys, want) {
		t.Errorf("keys %v, want %v", keys, want)
	}
}

// TestUserAccountsServing: raw requests against the real route table
// (serving-layer.md). With the admin's session cookie, as a mail frame's
// link or image would send it, a navigation (document, iframe) and an
// image request are refused by the Fetch Metadata guard before the
// handler, without an audit entry; the app's fetch and a request without
// Fetch Metadata get JSON with no-store, CORP and nosniff; a foreign Host
// is refused by the host guard; POST and DELETE find no route. Counter-
// proofs: add the path to the navigation allowlist of
// fetchMetadataAllowed: the navigation cases answer 200; encode with
// json.NewEncoder instead of writeJSON: the Cache-Control and CORP checks
// fail.
func TestUserAccountsServing(t *testing.T) {
	x := newEncryptionFixture(t)
	adam := x.browser("adam")
	const path = "/api/users/olga/accounts"
	nav := func(dest string) map[string]string {
		return map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": dest, "Sec-Fetch-User": "?1"}
	}
	n := len(auditLog(t, x.st))
	for _, h := range []map[string]string{nav("document"), nav("iframe"), {"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "image"}} {
		if resp, body := adam.getRaw(path, h); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%v: %d %s", h, resp.StatusCode, body)
		}
	}
	if got := newEntries(t, x.st, n); len(got) != 0 {
		t.Errorf("refused requests wrote audit entries: %+v", got)
	}
	for _, h := range []map[string]string{{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"}, nil} {
		resp, body := adam.getRaw(path, h)
		if resp.StatusCode != 200 || !strings.Contains(body, `"mail"`) {
			t.Errorf("%v: %d %s", h, resp.StatusCode, body)
			continue
		}
		for k, v := range map[string]string{
			"Content-Type":                 "application/json; charset=utf-8",
			"Cache-Control":                "no-store",
			"Cross-Origin-Resource-Policy": "same-origin",
			"X-Content-Type-Options":       "nosniff",
		} {
			if got := resp.Header.Get(k); got != v {
				t.Errorf("%v: %s %q, want %q", h, k, got, v)
			}
		}
	}
	if resp, body := adam.getRaw(path, map[string]string{"Host": "evil.example"}); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "host not allowed") {
		t.Errorf("Host evil.example: %d %s", resp.StatusCode, body)
	}
	for _, m := range []string{"POST", "DELETE"} {
		if resp, out := adam.do(m, path, nil); resp.StatusCode != 404 || out["error"] != "not found" {
			t.Errorf("%s: %d %v", m, resp.StatusCode, out)
		}
	}
}
