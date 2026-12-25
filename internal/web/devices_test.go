package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/testwait"
)

// Device sign-in (#184, part 2a).

const (
	deviceVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	testRedirect   = "http://127.0.0.1:5000/callback"
	deviceState    = "st-1"
)

// deviceRequest is a valid sign-in request for deviceVerifier.
func deviceRequest() map[string]any {
	return map[string]any{
		"client_id": store.DeviceClientMac, "redirect_uri": testRedirect,
		"code_challenge": auth.PKCEChallenge(deviceVerifier), "code_challenge_method": "S256",
		"scope": "sync read", "state": deviceState, "device_name": "  Office Mac  ",
	}
}

// newDeviceFixture is a key fixture with alice logged in.
func newDeviceFixture(t *testing.T) (*authFixture, *syncWriter) {
	t.Helper()
	f, logs := newKeyFixture(t)
	f.addUser("alice", keyPassword, false)
	if resp := f.login("alice", keyPassword); resp.StatusCode != 200 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	return f, logs
}

// confirmDevice confirms a sign-in with the password and returns the code
// from the redirect.
func (f *authFixture) confirmDevice(change func(map[string]any)) string {
	f.t.Helper()
	body := deviceRequest()
	body["currentPassword"] = keyPassword
	if change != nil {
		change(body)
	}
	out := f.expect("POST", "/api/device/authorize", body, 200)
	u, err := url.Parse(out["redirect"].(string))
	if err != nil {
		f.t.Fatal(err)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["code"]) != 1 || len(q["state"]) != 1 {
		f.t.Fatalf("redirect %v: %v", out["redirect"], err)
	}
	return q.Get("code")
}

// formRequest posts form to path like a native app: no cookie, no Origin.
func (f *authFixture) formRequest(path string, form url.Values, header map[string]string) (*http.Response, map[string]any) {
	f.t.Helper()
	req, _ := http.NewRequest("POST", f.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func codeForm(code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {testRedirect},
		"client_id": {store.DeviceClientMac}, "code_verifier": {deviceVerifier}}
}

func refreshForm(token string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}, "client_id": {store.DeviceClientMac}}
}

// tokens is a successful answer of the token endpoint.
type tokens struct {
	access, refresh string
	id              int64
}

func (f *authFixture) grant(form url.Values) tokens {
	f.t.Helper()
	resp, out := f.formRequest(deviceTokenPath, form, nil)
	if resp.StatusCode != 200 {
		f.t.Fatalf("token endpoint: %d %v", resp.StatusCode, out)
	}
	id, _ := out["device_id"].(float64)
	return tokens{access: out["access_token"].(string), refresh: out["refresh_token"].(string), id: int64(id)}
}

// newDevice signs in a device of the logged-in user.
func (f *authFixture) newDevice() tokens {
	f.t.Helper()
	return f.grant(codeForm(f.confirmDevice(nil)))
}

// oauthError expects a 400 with the OAuth error code.
func (f *authFixture) oauthError(form url.Values, want string) map[string]any {
	f.t.Helper()
	resp, out := f.formRequest(deviceTokenPath, form, nil)
	if resp.StatusCode != 400 || out["error"] != want {
		f.t.Fatalf("token endpoint: %d %v, want 400 %s", resp.StatusCode, out, want)
	}
	return out
}

func (f *authFixture) count(sql string, args ...any) int64 {
	f.t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, f.dbURL)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var n int64
	if err := conn.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// TestDeviceSignIn: preview, confirm, code exchange and use, with the
// entries written. Counter-proof: drop the device branch of requestEntry:
// the search entry has actor session and the test fails.
func TestDeviceSignIn(t *testing.T) {
	f, _ := newDeviceFixture(t)
	out := f.expect("POST", "/api/device/authorize/preview", deviceRequest(), 200)
	if out["client"] != store.DeviceClientMac || out["clientLabel"] != "archivum for Mac" || out["deviceName"] != "Office Mac" ||
		fmt.Sprint(out["scopes"]) != "[read sync]" || out["user"] != "alice" || out["twoFactor"] != false || out["passkeys"] != false ||
		out["matchingCode"] != auth.DeviceMatchingCode(auth.PKCEChallenge(deviceVerifier)) {
		t.Fatalf("preview: %v", out)
	}
	if n := f.count(`SELECT count(*) FROM device_authorizations`); n != 0 {
		t.Fatal("the preview stored something")
	}
	code := f.confirmDevice(nil)
	resp, tok := f.formRequest(deviceTokenPath, codeForm(code), nil)
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Pragma") != "no-cache" ||
		len(resp.Cookies()) != 0 {
		t.Fatalf("exchange: %d %v %v", resp.StatusCode, resp.Header, tok)
	}
	access, _ := tok["access_token"].(string)
	refresh, _ := tok["refresh_token"].(string)
	if !auth.ValidDeviceAccessFormat(access) || !auth.ValidDeviceRefreshFormat(refresh) || tok["token_type"] != "Bearer" ||
		tok["expires_in"] != float64(900) || tok["scope"] != "read sync" {
		t.Fatalf("tokens: %v", tok)
	}
	if st := f.keyStatus(access, "GET", "/api/messages?q=invoice"); st != 200 {
		t.Fatalf("search with the device: %d", st)
	}
	if st := f.keyStatus(access, "POST", "/api/sync"); st != 202 {
		t.Fatalf("sync with the device: %d", st)
	}
	id := int64(tok["device_id"].(float64))
	for _, c := range []struct{ action, actor string }{
		{"device.authorize", "session"}, {"device.sign_in", "device"}, {"message.search", "device"},
	} {
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = $1 AND actor = $2`, c.action, c.actor); n != 1 {
			t.Errorf("%s with actor %s: %d entries", c.action, c.actor, n)
		}
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'message.search' AND device_id = $1 AND device_name = 'Office Mac'`, id); n != 1 {
		t.Error("the search entry does not name the device")
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.authorize' AND details->>'method' = 'password'
		AND details->>'device_name' = 'Office Mac' AND details->'scopes' = '["read", "sync"]'`); n != 1 {
		t.Error("device.authorize details")
	}
}

// TestDeviceRequestRules: the rules of a sign-in request, the redirect
// above all. Counter-proof: compare only the host in
// canonicalLoopbackRedirect (drop raw == canonical): the spellings with
// a query, a fragment or another path are accepted.
func TestDeviceRequestRules(t *testing.T) {
	ok := deviceAuthRequestJSON{ClientID: "archivum-mac", RedirectURI: testRedirect, CodeChallenge: auth.PKCEChallenge(deviceVerifier),
		CodeChallengeMethod: "S256", Scope: "read", State: "s", DeviceName: "Mac"}
	if _, err := parseDeviceAuthRequest(ok); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"http://[::1]:5/callback", "http://127.0.0.1:65535/callback", "http://127.0.0.1:1/callback"} {
		in := ok
		in.RedirectURI = r
		if _, err := parseDeviceAuthRequest(in); err != nil {
			t.Errorf("refused %s: %v", r, err)
		}
	}
	for _, r := range []string{
		"https://127.0.0.1:5/callback", "http://localhost:5/callback", "http://127.0.0.1/callback", "http://127.0.0.1:0/callback",
		"http://127.0.0.1:65536/callback", "http://127.0.0.1:05/callback", "http://127.0.0.1:+5/callback", "http://127.0.0.2:5/callback",
		"http://127.1:5/callback", "http://2130706433:5/callback", "http://[::ffff:127.0.0.1]:5/callback", "http://[0:0:0:0:0:0:0:1]:5/callback",
		"HTTP://127.0.0.1:5/callback", "http://u@127.0.0.1:5/callback", "http://127.0.0.1:5/callback/", "http://127.0.0.1:5/Callback",
		"http://127.0.0.1:5/%63allback", "http://127.0.0.1:5/callback?x=1", "http://127.0.0.1:5/callback?", "http://127.0.0.1:5/callback#",
		"http://127.0.0.1:5/callback#x", "archivum://callback", "http://example.com:5/callback", "http://[::1%25lo0]:5/callback",
		"http://127.0.0.1:5", "",
	} {
		in := ok
		in.RedirectURI = r
		if _, err := parseDeviceAuthRequest(in); err == nil || !strings.Contains(err.Error(), "redirect_uri") {
			t.Errorf("accepted %q: %v", r, err)
		}
	}
	for name, change := range map[string]func(*deviceAuthRequestJSON){
		"client_id":             func(in *deviceAuthRequestJSON) { in.ClientID = "curl" },
		"code_challenge_method": func(in *deviceAuthRequestJSON) { in.CodeChallengeMethod = "plain" },
		"code_challenge":        func(in *deviceAuthRequestJSON) { in.CodeChallenge = "short" },
		"scope metrics":         func(in *deviceAuthRequestJSON) { in.Scope = "read metrics" },
		"scope twice":           func(in *deviceAuthRequestJSON) { in.Scope = "read read" },
		"scope empty":           func(in *deviceAuthRequestJSON) { in.Scope = "" },
		"scope double space":    func(in *deviceAuthRequestJSON) { in.Scope = "read  sync" },
		"state empty":           func(in *deviceAuthRequestJSON) { in.State = "" },
		"state space":           func(in *deviceAuthRequestJSON) { in.State = "a b" },
		"state long":            func(in *deviceAuthRequestJSON) { in.State = strings.Repeat("a", 513) },
		"name empty":            func(in *deviceAuthRequestJSON) { in.DeviceName = "   " },
		"name long":             func(in *deviceAuthRequestJSON) { in.DeviceName = strings.Repeat("ä", 65) },
		"name bidi":             func(in *deviceAuthRequestJSON) { in.DeviceName = "Mac\u202ecod.exe" },
		"name control":          func(in *deviceAuthRequestJSON) { in.DeviceName = "Mac\nPro" },
	} {
		in := ok
		change(&in)
		if _, err := parseDeviceAuthRequest(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	in := ok
	in.Scope, in.State = "annotate sync read", strings.Repeat("~", 512)
	req, err := parseDeviceAuthRequest(in)
	if err != nil || strings.Join(req.scopes, " ") != "read sync annotate" {
		t.Fatalf("canonical scopes: %v %v", req, err)
	}
	// A hostile state comes back as one value.
	in.State = "x&code=y#z+="
	req, _ = parseDeviceAuthRequest(in)
	u, _ := url.Parse(deviceRedirect(req, "C"))
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["code"]) != 1 || q.Get("code") != "C" || q.Get("state") != "x&code=y#z+=" || u.Fragment != "" {
		t.Fatalf("redirect %v: %v %v", u, q, err)
	}
}

// TestDeviceConfirmChecks: a bad request answers 400 before the password
// is checked (no failed attempt); a wrong password 401; an auditor 403.
// Counter-proof: check the password before parseDeviceAuthRequest: the
// bad request with a wrong password answers 401.
func TestDeviceConfirmChecks(t *testing.T) {
	f, _ := newDeviceFixture(t)
	body := deviceRequest()
	body["redirect_uri"] = "http://localhost:5/callback"
	body["currentPassword"] = "wrong"
	f.expect("POST", "/api/device/authorize", body, 400)
	body = deviceRequest()
	body["currentPassword"] = "wrong"
	f.expect("POST", "/api/device/authorize", body, 401)
	f.expect("POST", "/api/device/authorize/passkey", nil, 503)
	if n := f.count(`SELECT count(*) FROM device_authorizations`); n != 0 {
		t.Fatal("stored a sign-in")
	}
	// The login limits' 429 carries no code: the page shows its wait at
	// the password, not the open sign-ins' text (#184, part 3).
	resp, out := f.do("POST", "/api/device/authorize", body)
	for i := 0; i < 10 && resp.StatusCode == 401; i++ {
		resp, out = f.do("POST", "/api/device/authorize", body)
	}
	if resp.StatusCode != 429 || out["code"] != nil {
		t.Fatalf("wrong passwords: %d %v", resp.StatusCode, out)
	}
}

// TestDeviceCodeExchange: a code works once, with the right client,
// redirect and verifier, within 60 seconds; a failed try uses it up; its
// reuse signs the device out. Counter-proof: skip the RevokeDevice of
// refusedCode in the store: the device stays active after the reuse.
func TestDeviceCodeExchange(t *testing.T) {
	f, _ := newDeviceFixture(t)
	for name, change := range map[string]func(url.Values){
		"wrong verifier": func(v url.Values) { v.Set("code_verifier", strings.Repeat("a", 43)) },
		"wrong redirect": func(v url.Values) { v.Set("redirect_uri", "http://127.0.0.1:5001/callback") },
		"wrong client":   func(v url.Values) { v.Set("client_id", store.DeviceClientWindows) },
	} {
		code := f.confirmDevice(nil)
		form := codeForm(code)
		change(form)
		f.oauthError(form, "invalid_grant")
		f.oauthError(codeForm(code), "invalid_grant")
		_ = name
	}
	f.oauthError(codeForm(strings.Repeat("A", 43)), "invalid_grant")
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'auth.login_failed' AND user_id IS NULL
		AND details->>'method' = 'device_code' AND details->>'reason' = 'invalid'`); n != 1 {
		t.Fatalf("unknown code entries: %d", n)
	}
	late := f.confirmDevice(nil)
	f.exec(`UPDATE device_authorizations SET created_at = created_at - interval '61 seconds', expires_at = expires_at - interval '61 seconds'
		WHERE used_at IS NULL`)
	f.oauthError(codeForm(late), "invalid_grant")

	code := f.confirmDevice(nil)
	tok := f.grant(codeForm(code))
	if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 200 {
		t.Fatal(st)
	}
	f.oauthError(codeForm(code), "invalid_grant")
	if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 401 {
		t.Fatalf("access token after the code's reuse: %d", st)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.code_reused' AND actor = 'device' AND device_id = $1`, tok.id); n != 1 {
		t.Fatal("no device.code_reused entry")
	}
	f.oauthError(refreshForm(tok.refresh), "invalid_grant")
}

// TestDeviceTokenEndpointRules: the form, Origin and query rules of the
// token and revoke endpoints. Counter-proof: drop the Origin check in
// protect: the token request with Origin is answered 200.
func TestDeviceTokenEndpointRules(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok := f.newDevice()
	for _, path := range []string{deviceTokenPath, deviceRevokePath} {
		if resp, _ := f.formRequest(path, refreshForm(tok.refresh), map[string]string{"Origin": f.srv.URL}); resp.StatusCode != 403 {
			t.Errorf("%s with Origin: %d", path, resp.StatusCode)
		}
		if resp, _ := f.formRequest(path, refreshForm(tok.refresh), map[string]string{"Content-Type": "application/json"}); resp.StatusCode != 415 {
			t.Errorf("%s as JSON: %d", path, resp.StatusCode)
		}
		resp, out := f.formRequest(path+"?token="+tok.refresh, url.Values{"client_id": {store.DeviceClientMac}}, nil)
		if resp.StatusCode != 400 || out["error"] != "invalid_request" {
			t.Errorf("%s with a query: %d %v", path, resp.StatusCode, out)
		}
		resp, _ = f.keyRequest(tok.access, "POST", path, nil, nil)
		if resp.StatusCode != 403 {
			t.Errorf("%s with a bearer: %d", path, resp.StatusCode)
		}
	}
	twice := refreshForm(tok.refresh)
	twice.Add("client_id", store.DeviceClientMac)
	f.oauthError(twice, "invalid_request")
	big := refreshForm(tok.refresh)
	big.Set("pad", strings.Repeat("x", 5000))
	f.oauthError(big, "invalid_request")
	withScope := refreshForm(tok.refresh)
	withScope.Set("scope", "read")
	f.oauthError(withScope, "invalid_request")
	f.oauthError(url.Values{"client_id": {store.DeviceClientMac}}, "invalid_request")
	f.oauthError(url.Values{"grant_type": {"password"}}, "unsupported_grant_type")
	short := codeForm("x")
	short.Set("code_verifier", "short")
	f.oauthError(short, "invalid_request")
	// A bearer token on the device client's routes: 403, as on every
	// route that is not for tokens.
	req, _ := http.NewRequest("POST", f.srv.URL+deviceTokenPath, strings.NewReader(refreshForm(tok.refresh).Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+tok.access)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("bearer on the token endpoint: %d", resp.StatusCode)
	}
	// The refresh token still works: none of the refusals used it.
	f.grant(refreshForm(tok.refresh))
}

// TestDeviceRefresh: a refresh rotates both tokens; the old access token
// stops; the old refresh token again signs the device out. Counter-proof:
// drop the rotated_at check in RefreshDevice: the reuse rotates again.
func TestDeviceRefresh(t *testing.T) {
	f, _ := newDeviceFixture(t)
	old := f.newDevice()
	next := f.grant(refreshForm(old.refresh))
	if next.id != old.id || next.access == old.access || next.refresh == old.refresh {
		t.Fatalf("refresh: %+v %+v", old, next)
	}
	if st := f.keyStatus(old.access, "GET", "/api/status"); st != 401 {
		t.Fatalf("old access token: %d", st)
	}
	if st := f.keyStatus(next.access, "GET", "/api/status"); st != 200 {
		t.Fatalf("new access token: %d", st)
	}
	f.oauthError(refreshForm(old.refresh), "invalid_grant")
	if st := f.keyStatus(next.access, "GET", "/api/status"); st != 401 {
		t.Fatalf("new access token after the reuse: %d", st)
	}
	f.oauthError(refreshForm(next.refresh), "invalid_grant")
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.refresh_reused' AND actor = 'device' AND device_id = $1`, old.id); n != 1 {
		t.Fatal("no device.refresh_reused entry")
	}
	if n := f.count(`SELECT count(*) FROM devices WHERE id = $1 AND revoke_reason = 'refresh_reuse'`, old.id); n != 1 {
		t.Fatal("not revoked for the reuse")
	}
}

// TestDeviceRefreshParallel: two refreshes with the same token, the first
// held after its device row lock: the second waits and is a repetition of
// it (#283), so the device stays signed in with one valid pair, whichever
// answer the app keeps last (never a 500). Counter-proof: take the FOR
// UPDATE out of LockDevice: the second refresh never waits for the lock.
func TestDeviceRefreshParallel(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok := f.newDevice()
	locked, release := make(chan struct{}), releaser(t)
	var once sync.Once
	f.server.afterDeviceLock = func() {
		once.Do(func() {
			close(locked)
			<-release.c
		})
	}
	refresh := func() chan map[string]any {
		c := make(chan map[string]any, 1)
		go func() {
			resp, out := f.formRequest(deviceTokenPath, refreshForm(tok.refresh), nil)
			out["status"] = resp.StatusCode
			c <- out
		}()
		return c
	}
	one := refresh()
	recv(t, locked, "the first refresh holds the device row")
	two := refresh()
	waitForLockWaitWeb(t, f)
	release.open()
	a, b := recv(t, one, "the first refresh"), recv(t, two, "the second refresh")
	if a["status"] != 200 || b["status"] != 200 {
		t.Fatalf("refreshes: %v and %v, want 200 twice", a, b)
	}
	if st := f.keyStatus(a["access_token"].(string), "GET", "/api/status"); st != 401 {
		t.Fatalf("the first refresh's access token: %d", st)
	}
	if st := f.keyStatus(b["access_token"].(string), "GET", "/api/status"); st != 200 {
		t.Fatalf("the second refresh's access token: %d", st)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.refresh_repeated' AND device_id = $1`, tok.id); n != 1 {
		t.Fatal("the second refresh was not a repetition")
	}
}

// waitForLockWaitWeb returns once a statement of f's database waits for a
// lock.
func waitForLockWaitWeb(t *testing.T, f *authFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Limit(t))
	defer cancel()
	conn, err := pgx.Connect(ctx, f.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	for {
		var n int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatalf("waiting for a lock wait: %v", err)
		}
		if n > 0 {
			return
		}
	}
}

// TestDeviceTokenGates: what a device token may not do. Counter-proof:
// skip the "not available with" branch of authenticateToken: the
// session-only routes answer with the scope error.
func TestDeviceTokenGates(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok := f.newDevice()
	resp, out := f.keyRequest(tok.refresh, "GET", "/api/status", nil, nil)
	if resp.StatusCode != 401 || out["error"] != "a refresh token is not an access token" ||
		!strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("refresh token as a bearer: %d %v", resp.StatusCode, out)
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/profile/api-keys"}, {"POST", "/api/device/authorize/preview"}, {"GET", "/api/audit"}, {"GET", "/api/session"},
		{"PUT", "/api/profile/password"}, {"GET", "/api/does-not-exist"},
	} {
		resp, out := f.keyRequest(tok.access, c.method, c.path, nil, nil)
		if resp.StatusCode != 403 || out["error"] != "not available with a device token" {
			t.Errorf("%s %s: %d %v", c.method, c.path, resp.StatusCode, out)
		}
	}
	resp, out = f.keyRequest(tok.access, "GET", "/api/metrics", nil, nil)
	if resp.StatusCode != 403 || out["scope"] != "metrics" {
		t.Fatalf("metrics: %d %v", resp.StatusCode, out)
	}
	readOnly := f.grant(codeForm(f.confirmDevice(func(b map[string]any) { b["scope"] = "read" })))
	resp, out = f.keyRequest(readOnly.access, "POST", "/api/sync", nil, nil)
	if resp.StatusCode != 403 || out["error"] != "this device lacks the sync scope" {
		t.Fatalf("sync without the scope: %d %v", resp.StatusCode, out)
	}

	// A lock suspends: 401 and refresh refused, nothing revoked, and the
	// same tokens work after the unlock.
	f.exec(`UPDATE users SET locked_at = now() WHERE name = 'alice'`)
	if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 401 {
		t.Fatalf("locked: %d", st)
	}
	f.oauthError(refreshForm(tok.refresh), "invalid_grant")
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'auth.login_failed' AND details->>'reason' = 'locked'
		AND details->>'method' IN ('device_token', 'refresh_token') AND (details->>'device_id')::bigint = $1 AND device_id IS NULL`, tok.id); n != 2 {
		t.Fatalf("locked entries: %d", n)
	}
	f.exec(`UPDATE users SET locked_at = NULL WHERE name = 'alice'`)
	if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 200 {
		t.Fatalf("unlocked: %d", st)
	}
	f.exec(`UPDATE users SET must_change_password = true WHERE name = 'alice'`)
	if resp, out := f.keyRequest(tok.access, "GET", "/api/status", nil, nil); resp.StatusCode != 403 || out["passwordChangeRequired"] != true {
		t.Fatalf("must change: %d %v", resp.StatusCode, out)
	}
	resp, out = f.formRequest(deviceTokenPath, refreshForm(tok.refresh), nil)
	if resp.StatusCode != 403 || out["passwordChangeRequired"] != true {
		t.Fatalf("refresh, must change: %d %v", resp.StatusCode, out)
	}
	f.exec(`UPDATE users SET must_change_password = false WHERE name = 'alice'`)

	// An expired access token: 401, no entry, not counted.
	before := f.count(`SELECT count(*) FROM audit_log`)
	f.exec(`UPDATE devices SET created_at = created_at - interval '16 minutes', access_expires_at = access_expires_at - interval '16 minutes' WHERE id = $1`, tok.id)
	if resp, out := f.keyRequest(tok.access, "GET", "/api/status", nil, nil); resp.StatusCode != 401 || out["error"] != "the device token has expired" {
		t.Fatalf("expired: %d %v", resp.StatusCode, out)
	}
	if after := f.count(`SELECT count(*) FROM audit_log`); after != before {
		t.Fatalf("the expired token wrote %d entries", after-before)
	}
	f.grant(refreshForm(tok.refresh))
}

// TestDeviceAdminSessionOnlyRoutes: an admin's device reaches no route
// outside read and sync (the device app's own routes included: a bearer
// there is refused too). Counter-proof as TestDeviceTokenGates.
func TestDeviceAdminSessionOnlyRoutes(t *testing.T) {
	f, _ := newKeyFixture(t)
	f.addUser("root", keyPassword, true)
	if resp := f.login("root", keyPassword); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	tok := f.grant(codeForm(f.confirmDevice(func(b map[string]any) { b["code"] = f.code(f.adminSecrets["root"]) })))
	for _, rt := range f.server.routes() {
		if rt.ui || rt.catchAll || rt.access == accessPublic || requiredScope(rt.access) == store.ScopeRead || requiredScope(rt.access) == store.ScopeSync {
			continue
		}
		method, path, _ := strings.Cut(rt.pattern, " ")
		path = strings.NewReplacer("{name}", "alice", "{id}", "1", "{sha}", strings.Repeat("a", 64)).Replace(path)
		if resp, _ := f.keyRequest(tok.access, method, path, nil, nil); resp.StatusCode != 403 {
			t.Errorf("%s: %d, want 403", rt.pattern, resp.StatusCode)
		}
	}
}

// TestDeviceHooksSignOut: an own password change and an admin's reset
// that keeps the API keys sign the devices out and cancel a confirmed
// sign-in (delta note N1: the refusal's reason is not asserted).
// Counter-proof: drop revokeUserDevices from ChangeOwnPassword: the
// device still answers 200.
func TestDeviceHooksSignOut(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok := f.newDevice()
	open := f.confirmDevice(nil)
	f.expect("PUT", "/api/profile/password", map[string]string{"current": keyPassword, "new": "another long password"}, 204)
	if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 401 {
		t.Fatalf("access after the password change: %d", st)
	}
	f.oauthError(refreshForm(tok.refresh), "invalid_grant")
	f.oauthError(codeForm(open), "invalid_grant")
	if n := f.count(`SELECT count(*) FROM devices`); n != 1 {
		t.Fatalf("%d devices", n)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'profile.password_change'
		AND details->>'devices_revoked' = '1' AND details->>$1 = '1'`, store.DetailDeviceSignInsCancelled); n != 1 {
		t.Fatal("profile.password_change without the counts")
	}

	g, _ := newDeviceFixture(t)
	g.addUser("root", keyPassword, true)
	tok = g.newDevice()
	if resp := g.login("root", keyPassword); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	g.expect("POST", "/api/users/alice/password", map[string]any{"revokeApiKeys": false}, 200)
	if st := g.keyStatus(tok.access, "GET", "/api/status"); st != 401 {
		t.Fatalf("access after the reset: %d", st)
	}
	if n := g.count(`SELECT count(*) FROM devices WHERE revoke_reason = 'password_reset' AND revoked_by IS NOT NULL`); n != 1 {
		t.Fatal("not revoked by the admin's reset")
	}
}

// TestDeviceExchangeAndPasswordChange (B1, order a): the exchange holds
// the user row; a password change waits for it and then signs out the new
// device. Counter-proof: take the user lock out of ExchangeDeviceCode
// (lock on another connection): the password change fails.
func TestDeviceExchangeAndPasswordChange(t *testing.T) {
	f, _ := newDeviceFixture(t)
	code := f.confirmDevice(nil)
	held, release := make(chan struct{}), releaser(t)
	f.server.beforeDeviceCreate = func() {
		close(held)
		<-release.c
	}
	type result struct {
		resp *http.Response
		out  map[string]any
	}
	exchanged := make(chan result, 1)
	go func() {
		resp, out := f.formRequest(deviceTokenPath, codeForm(code), nil)
		exchanged <- result{resp, out}
	}()
	recv(t, held, "the exchange holds the user row")
	changed := make(chan int, 1)
	go func() {
		resp, _ := f.do("PUT", "/api/profile/password", map[string]string{"current": keyPassword, "new": "another long password"})
		changed <- resp.StatusCode
	}()
	waitForLockWaitWeb(t, f)
	release.open()
	r := recv(t, exchanged, "the exchange")
	if r.resp.StatusCode != 200 {
		t.Fatalf("exchange: %d %v", r.resp.StatusCode, r.out)
	}
	if st := recv(t, changed, "the password change"); st != 204 {
		t.Fatalf("password change: %d", st)
	}
	if n := f.count(`SELECT count(*) FROM devices WHERE revoke_reason = 'password_change'`); n != 1 {
		t.Fatal("the new device stays active")
	}
}

// TestDeviceConfirmAndPasswordChange: the step-up passed, the confirm is
// held before the code is stored, the password is changed from another
// session: the confirm answers 401 and stores nothing. Counter-proof:
// skip the session check of CreateDeviceAuthorization: the confirm
// answers 200.
func TestDeviceConfirmAndPasswordChange(t *testing.T) {
	f, _ := newDeviceFixture(t)
	other := f.as()
	other.loginOK("alice", keyPassword)
	held, release := make(chan struct{}), releaser(t)
	f.server.beforeDeviceAuthorizationStore = func() {
		close(held)
		<-release.c
	}
	done := make(chan int, 1)
	go func() {
		body := deviceRequest()
		body["currentPassword"] = keyPassword
		resp, _ := f.do("POST", "/api/device/authorize", body)
		done <- resp.StatusCode
	}()
	recv(t, held, "the confirm passed its step-up")
	other.expect("PUT", "/api/profile/password", map[string]string{"current": keyPassword, "new": "another long password"}, 204)
	release.open()
	if st := recv(t, done, "the confirm"); st != 401 {
		t.Fatalf("confirm: %d", st)
	}
	if n := f.count(`SELECT count(*) FROM device_authorizations`); n != 0 {
		t.Fatal("a sign-in was stored")
	}
}

// TestDevicePasskeyStepUp: the confirm with a passkey instead of the
// password; 409 without a passkey; a step-up begun by bob is refused for
// alice, and so is another user's passkey in her own (the store's checks:
// TestPasskeyStepUp). Counter-proof: skip checkPasskeyStepUp in the
// confirm: bob's step-up is accepted for alice.
func TestDevicePasskeyStepUp(t *testing.T) {
	f := newPasskeyFixture(t)
	f.addUser("alice", keyPassword, false)
	f.addUser("bob", keyPassword, false)
	f.loginOK("alice", keyPassword)
	f.expect("POST", "/api/device/authorize/passkey", nil, 409)
	k := newSoftKey(t)
	f.addPasskey(k, "Laptop", keyPassword, "")

	stepUp := func(g *authFixture, key *softKey) map[string]any {
		out := g.expect("POST", "/api/device/authorize/passkey", nil, 200)
		return map[string]any{"token": out["token"], "credential": key.get(out["publicKey"].(map[string]any))}
	}
	if out := f.expect("POST", "/api/device/authorize/preview", deviceRequest(), 200); out["passkeys"] != true {
		t.Fatalf("preview: %v", out)
	}
	body := deviceRequest()
	body["passkey"] = stepUp(f, k)
	out := f.expect("POST", "/api/device/authorize", body, 200)
	u, _ := url.Parse(out["redirect"].(string))
	f.grant(codeForm(u.Query().Get("code")))
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.authorize' AND details->>'method' = 'passkey'`); n != 1 {
		t.Fatal("no device.authorize entry with method passkey")
	}

	// bob's step-up with bob's passkey, sent in alice's confirm.
	bob := f.as()
	bob.loginOK("bob", keyPassword)
	kb := newSoftKey(t)
	bob.addPasskey(kb, "Phone", keyPassword, "")
	body = deviceRequest()
	body["passkey"] = stepUp(bob, kb)
	f.expect("POST", "/api/device/authorize", body, 401)
	// Her own ceremony with bob's key: not her passkey.
	body = deviceRequest()
	body["passkey"] = stepUp(f, kb)
	f.expect("POST", "/api/device/authorize", body, 401)
	if n := f.count(`SELECT count(*) FROM device_authorizations WHERE used_at IS NULL`); n != 0 {
		t.Fatalf("%d sign-ins stored by refused step-ups", n)
	}
}

// TestDeviceRevokeEndpoint: the app's sign-out with each kind of token,
// and an unknown token or another client's. Counter-proof: compare the
// client in RevokeDeviceByToken with == instead of !=: nothing is revoked.
func TestDeviceRevokeEndpoint(t *testing.T) {
	f, _ := newDeviceFixture(t)
	for name, pick := range map[string]func(old, cur tokens) string{
		"refresh":         func(_, cur tokens) string { return cur.refresh },
		"access":          func(_, cur tokens) string { return cur.access },
		"rotated refresh": func(old, _ tokens) string { return old.refresh },
	} {
		old := f.newDevice()
		cur := f.grant(refreshForm(old.refresh))
		resp, _ := f.formRequest(deviceRevokePath, url.Values{"token": {pick(old, cur)}, "client_id": {store.DeviceClientMac}}, nil)
		if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d", name, resp.StatusCode)
		}
		if st := f.keyStatus(cur.access, "GET", "/api/status"); st != 401 {
			t.Errorf("%s: access after the sign-out: %d", name, st)
		}
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.revoke' AND actor = 'device' AND device_id = $1
			AND details->>'reason' = 'device' AND target_type = 'user'`, cur.id); n != 1 {
			t.Errorf("%s: device.revoke entries: %d", name, n)
		}
	}
	tok := f.newDevice()
	before := f.count(`SELECT count(*) FROM audit_log`)
	for _, form := range []url.Values{
		{"token": {"mdr_" + strings.Repeat("a", 52)}, "client_id": {store.DeviceClientMac}},
		{"token": {"garbage"}, "client_id": {store.DeviceClientMac}},
		{"token": {tok.refresh}, "client_id": {store.DeviceClientWindows}},
	} {
		if resp, _ := f.formRequest(deviceRevokePath, form, nil); resp.StatusCode != 200 {
			t.Fatalf("%v: %d", form, resp.StatusCode)
		}
	}
	if after := f.count(`SELECT count(*) FROM audit_log`); after != before {
		t.Fatal("a sign-out that revoked nothing wrote an entry")
	}
	if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 200 {
		t.Fatal("another client's sign-out revoked the device")
	}
}

// TestDeviceLimits: 5 open sign-ins per user (429 with the code the web
// UI tells apart from the login limits' 429, #184 part 3) and 20 devices
// (409 at the confirm). Counter-proof: compare with > instead of >= in
// CreateDeviceAuthorization's open check: the sixth confirm answers 200;
// answer with s.tooMany instead: the code is missing.
func TestDeviceLimits(t *testing.T) {
	f, _ := newDeviceFixture(t)
	for range store.MaxOpenDeviceSignIns {
		f.confirmDevice(nil)
	}
	body := deviceRequest()
	body["currentPassword"] = keyPassword
	resp, out := f.do("POST", "/api/device/authorize", body)
	if resp.StatusCode != 429 || out["code"] != errDeviceSignInsOpen || out["retryAfter"] != float64(60) || resp.Header.Get("Retry-After") != "60" {
		t.Fatalf("open sign-ins: %d %v, Retry-After %q", resp.StatusCode, out, resp.Header.Get("Retry-After"))
	}
	f.exec(`DELETE FROM device_authorizations`)
	f.exec(`INSERT INTO devices (user_id, client, name, scopes, access_hash, access_expires_at, refresh_expires_at)
		SELECT u.id, 'archivum-mac', 'Mac', '{read}', sha256(g::text::bytea), now() + interval '1 minute', now() + interval '1 day'
		FROM users u, generate_series(1, $1) g WHERE u.name = 'alice'`, store.MaxDevices)
	f.expect("POST", "/api/device/authorize", body, 409)
}

// TestDeviceAuditor: an auditor cannot reach the confirm routes
// (auditor.denied for each). Counter-proof: put the preview route on the auditor
// allowlist: the auditor's preview answers 200.
func TestDeviceAuditor(t *testing.T) {
	w := newAuditorWorld(t)
	for _, path := range []string{"/api/device/authorize/preview", "/api/device/authorize/passkey", "/api/device/authorize"} {
		if code, body := w.sendJSON(w.creds["auda"], "POST", path, deviceRequest()); code != 403 {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	var n int
	w.queryRow(&n, `SELECT count(*) FROM audit_log WHERE action = 'auditor.denied' AND details->>'route' LIKE 'POST /api/device/%'`)
	if n != 3 {
		t.Fatalf("auditor.denied entries: %d", n)
	}
}

// TestDeviceAuditNoSecrets: no entry of a full sign-in, refresh, repeated
// refresh, reuse and sign-out holds a token, the code, the verifier, the challenge or the
// state. Counter-proof: add e.Detail("code", code) to the confirm: the
// scan finds the code.
func TestDeviceAuditNoSecrets(t *testing.T) {
	f, _ := newDeviceFixture(t)
	code := f.confirmDevice(func(b map[string]any) { b["state"] = "unique-state-value-42" })
	tok := f.grant(codeForm(code))
	lost := f.grant(refreshForm(tok.refresh))
	next := f.grant(refreshForm(tok.refresh))
	f.keyStatus(next.access, "GET", "/api/status")
	f.oauthError(refreshForm(tok.refresh), "invalid_grant")
	f.oauthError(codeForm(code), "invalid_grant")
	f.formRequest(deviceRevokePath, url.Values{"token": {next.refresh}, "client_id": {store.DeviceClientMac}}, nil)
	f.keyStatus(tok.access, "GET", "/api/status")
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, f.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var dump string
	if err := conn.QueryRow(ctx, `SELECT string_agg(l::text, '|') FROM audit_log l`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	for name, secret := range map[string]string{
		"code": code, "access": tok.access, "refresh": tok.refresh, "next access": next.access, "next refresh": next.refresh,
		"lost access": lost.access, "lost refresh": lost.refresh,
		"verifier": deviceVerifier, "challenge": auth.PKCEChallenge(deviceVerifier), "state": "unique-state-value-42",
	} {
		if strings.Contains(dump, secret) {
			t.Errorf("the audit log holds the %s", name)
		}
	}
	if !strings.Contains(dump, "device.sign_in") {
		t.Fatal("no entries scanned")
	}
}

// gate holds test hooks until open is called; the test's cleanup opens
// it too, so that a failed test does not leave a request hanging in the
// server it closes.
type gate struct {
	c    chan struct{}
	once sync.Once
}

func (g *gate) open() { g.once.Do(func() { close(g.c) }) }

func releaser(t *testing.T) *gate {
	g := &gate{c: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

// recv receives from c within the test's wait limit.
func recv[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(testwait.Limit(t)):
		t.Fatalf("waiting for %s", what)
		var zero T
		return zero
	}
}
