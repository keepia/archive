package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/testwait"
)

const (
	oldPassword = "correct horse battery"
	newPassword = "another long password"
)

// credentialWorld is alice with a passkey, and with 2FA when secret is set,
// logged in as victim. The fixture itself has no session.
type credentialWorld struct {
	*authFixture
	alice  *store.User
	victim *authFixture
	secret string
	key    int64 // her passkey
}

func newCredentialWorld(t *testing.T, twoFactor bool) *credentialWorld {
	t.Helper()
	w := &credentialWorld{authFixture: newPasskeyFixture(t)}
	w.alice = w.addUser("alice", oldPassword, false)
	w.victim = w.as()
	w.victim.loginOK("alice", oldPassword)
	w.victim.addPasskey(newSoftKey(t), "Laptop", oldPassword, "")
	w.key = w.count(`SELECT max(id) FROM passkeys`)
	if twoFactor {
		w.secret, _ = w.enableTOTP(w.alice)
	}
	return w
}

func (w *credentialWorld) hash(password string) string {
	w.t.Helper()
	h, err := cheapHasher.Hash(context.Background(), password)
	if err != nil {
		w.t.Fatal(err)
	}
	return h
}

func (w *credentialWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *credentialWorld) user() *store.User {
	w.t.Helper()
	u, err := w.st.GetUserByID(context.Background(), w.alice.ID)
	w.must(err)
	return u
}

// duringVerify runs fn in the next password check, after the handler read
// the user and before it checks the password.
func (w *credentialWorld) duringVerify(fn func()) {
	w.server.beforeVerify = func() {
		w.server.beforeVerify = nil
		fn()
	}
}

// adminReset sets password as the admin's reset in the web UI does.
func (w *credentialWorld) adminReset(password string) {
	w.t.Helper()
	w.must(w.st.SetUserPassword(context.Background(), w.alice.ID, w.hash(password), store.PasswordReset{MustChange: true, DropPasskeys: true, RevokeAPIKeys: true}))
}

// credentialEvents are the changes of alice's credentials that end what
// they began and did not finish.
var credentialEvents = map[string]func(w *credentialWorld){
	"own password change": func(w *credentialWorld) {
		w.victim.expect("PUT", "/api/profile/password", map[string]string{"current": oldPassword, "new": newPassword}, 204)
	},
	"password set on the CLI": func(w *credentialWorld) {
		w.must(w.st.SetUserPassword(context.Background(), w.alice.ID, w.hash(newPassword), store.PasswordReset{}))
	},
	"password reset by an admin": func(w *credentialWorld) { w.adminReset(newPassword) },
	"lock": func(w *credentialWorld) {
		w.must(w.st.SetUserLocked(context.Background(), w.alice.ID, true))
	},
	"lock and unlock": func(w *credentialWorld) {
		w.must(w.st.SetUserLocked(context.Background(), w.alice.ID, true))
		w.unlock()
	},
	"passkeys removed by an admin": func(w *credentialWorld) {
		_, err := w.st.RemovePasskeys(context.Background(), w.alice.ID)
		w.must(err)
	},
	"own passkey removed": func(w *credentialWorld) {
		w.victim.expect("DELETE", fmt.Sprintf("/api/profile/passkeys/%d", w.key), nil, 200)
	},
}

// unlock undoes the lock event, so that only what it ended stays refused.
func (w *credentialWorld) unlock() {
	w.t.Helper()
	w.must(w.st.SetUserLocked(context.Background(), w.alice.ID, false))
}

// TestPendingChallengeEnds: a login that waits for its 2FA code when the
// credentials change cannot be finished. Counter-proofs:
// drop endPendingLogins from the change of the failing case, or the
// challenges from deletePendingLogins.
func TestPendingChallengeEnds(t *testing.T) {
	for name, event := range credentialEvents {
		t.Run(name, func(t *testing.T) {
			w := newCredentialWorld(t, true)
			thief := w.as()
			challenge := thief.passwordStep("alice", oldPassword)
			event(w)
			w.unlock()
			if n := w.count(`SELECT count(*) FROM two_factor_challenges`); n != 0 {
				t.Errorf("%d challenges left", n)
			}
			thief.secondStep(challenge, w.code(w.secret), 401)
			thief.expect("GET", "/api/status", nil, 401)
		})
	}
}

// TestChallengeStoredAfterChange: the password was checked before the
// change and the challenge stored after it. Counter-proof: without the
// version bump of SetUserPassword the second step logs in.
func TestChallengeStoredAfterChange(t *testing.T) {
	w := newCredentialWorld(t, true)
	w.duringVerify(func() { credentialEvents["password set on the CLI"](w) })
	thief := w.as()
	thief.secondStep(thief.passwordStep("alice", oldPassword), w.code(w.secret), 401)
}

// TestLoginInFlight: no session arises from a password that was checked
// before the change, and the locked login is named as such. Counter-proofs:
// drop the version check or the lock check of StartSession; for "lock and
// unlock", drop endPendingLogins from SetUserLocked.
func TestLoginInFlight(t *testing.T) {
	for name, event := range credentialEvents {
		t.Run(name, func(t *testing.T) {
			w := newCredentialWorld(t, false)
			w.duringVerify(func() { event(w) })
			sessions := w.count(`SELECT count(*) FROM sessions`)
			thief := w.as()
			resp, out := thief.do("POST", "/api/session", map[string]string{"username": "alice", "password": oldPassword})
			status, text := 401, "the login has expired; log in again"
			if name == "lock" {
				status, text = 403, "this user is locked"
				if e := w.lastEntry("auth.login_failed"); details(t, e)["reason"] != reasonLocked {
					t.Errorf("entry: %s", e.Details)
				}
			}
			if resp.StatusCode != status || out["error"] != text {
				t.Errorf("login: %d %v, want %d %q", resp.StatusCode, out, status, text)
			}
			w.unlock()
			thief.expect("GET", "/api/status", nil, 401)
			if n := w.count(`SELECT count(*) FROM sessions`); n > sessions {
				t.Errorf("%d sessions, %d before", n, sessions)
			}
		})
	}
	t.Run("2fa turned on", func(t *testing.T) {
		w := newCredentialWorld(t, false)
		w.duringVerify(func() { w.enableTOTP(w.alice) })
		thief := w.as()
		thief.expect("POST", "/api/session", map[string]string{"username": "alice", "password": oldPassword}, 401)
		thief.expect("GET", "/api/status", nil, 401)
	})
}

// TestOwnChangeKeepsAdminReset: a user's own change that was checked before
// an admin's reset does not replace it. Counter-proof: drop the version
// check of ChangeOwnPassword.
func TestOwnChangeKeepsAdminReset(t *testing.T) {
	w := newCredentialWorld(t, false)
	w.duringVerify(func() { w.adminReset("generated-by-admin") })
	out := w.victim.expect("PUT", "/api/profile/password", map[string]string{"current": oldPassword, "new": "the thief's password"}, 409)
	wantChanged(t, out)
	u := w.user()
	if ok, _, err := cheapHasher.Verify(context.Background(), u.PasswordHash, "generated-by-admin"); err != nil || !ok || !u.MustChangePassword {
		t.Errorf("the reset did not stay: %v %v, must change %v", ok, err, u.MustChangePassword)
	}
}

// TestRehashKeepsNewPassword: a login that renews the hash of the old
// password does not write it over the new one. Counter-proof: drop
// "AND password_hash" from RehashUserPassword.
func TestRehashKeepsNewPassword(t *testing.T) {
	ctx := context.Background()
	f := newAuthFixture(t)
	h, err := auth.NewHasher(auth.Params{Memory: 128, Time: 1, Threads: 1}).Hash(ctx, oldPassword)
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.st.CreateUser(ctx, "alice", h, false)
	if err != nil {
		t.Fatal(err)
	}
	w := &credentialWorld{authFixture: f, alice: u}
	w.duringVerify(func() { credentialEvents["password set on the CLI"](w) })
	f.do("POST", "/api/session", map[string]string{"username": "alice", "password": oldPassword})
	hash := w.user().PasswordHash
	if ok, _, _ := cheapHasher.Verify(ctx, hash, oldPassword); ok {
		t.Error("the old password is the user's password again")
	}
	if ok, _, _ := cheapHasher.Verify(ctx, hash, newPassword); !ok {
		t.Error("the new password does not work")
	}
}

// wantChanged checks the answer for credentials changed meanwhile.
func wantChanged(t *testing.T, out map[string]any) {
	t.Helper()
	if out["code"] != "credentials_changed" || out["error"] != "your password, 2FA or passkeys were changed meanwhile; try again" {
		t.Errorf("answer: %v", out)
	}
}

// changedInFlight sends a request that confirms with alice's password while
// the CLI sets a new one; it must answer 409.
func (w *credentialWorld) changedInFlight(method, path string, body any) {
	w.t.Helper()
	// The session of the request survives, so that only the version refuses.
	w.duringVerify(func() { credentialEvents["own password change"](w) })
	wantChanged(w.t, w.victim.expect(method, path, body, 409))
}

// TestAPIKeyInFlight: no API key arises from a password checked before the
// change. Counter-proof: drop the version check of CreateAPIKey.
func TestAPIKeyInFlight(t *testing.T) {
	w := newCredentialWorld(t, false)
	w.changedInFlight("POST", "/api/profile/api-keys", map[string]any{"name": "k", "scopes": []string{"read"}, "currentPassword": oldPassword})
	if n := w.count(`SELECT count(*) FROM api_keys`); n != 0 {
		t.Errorf("%d API keys", n)
	}
}

// TestPasskeyBeginInFlight: no passkey registration begins with a password
// checked before the change. Counter-proof: drop the version check of
// BeginPasskeyRegistration.
func TestPasskeyBeginInFlight(t *testing.T) {
	w := newCredentialWorld(t, false)
	w.changedInFlight("POST", "/api/profile/passkeys/begin", map[string]string{"name": "Evil", "currentPassword": oldPassword})
	if n := w.count(`SELECT count(*) FROM webauthn_ceremonies WHERE kind = 'register'`); n != 0 {
		t.Errorf("%d registrations", n)
	}
}

// TestDisableTwoFactorInFlight: 2FA is not turned off with a password
// checked before the change. Counter-proof: drop the version check of
// DisableOwnTwoFactor.
func TestDisableTwoFactorInFlight(t *testing.T) {
	w := newCredentialWorld(t, true)
	code := w.code(w.secret)
	w.duringVerify(func() { credentialEvents["own password change"](w) })
	w.victim.expect("DELETE", "/api/profile/2fa", map[string]string{"currentPassword": oldPassword, "code": code}, 409)
	if !w.user().TwoFactorEnabled {
		t.Error("2FA is off")
	}
}

// TestGrantInFlight: an auditor grant is neither created nor extended with
// a password checked before the change. Counter-proof: drop the version
// check of lockGrantUsers.
func TestGrantInFlight(t *testing.T) {
	for _, extend := range []bool{false, true} {
		t.Run(map[bool]string{false: "create", true: "extend"}[extend], func(t *testing.T) {
			w := newCredentialWorld(t, false)
			auditor := w.addAuditor("auda", oldPassword)
			acc := &store.Account{Name: "info", OwnerID: &w.alice.ID, Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}, Enabled: true}
			w.must(w.st.CreateAccount(context.Background(), acc))
			end := func(days int) string { return time.Now().AddDate(0, 0, days).UTC().Format(time.RFC3339) }
			grant := map[string]any{"auditor": auditor.Name, "label": "Prüfung", "accounts": []map[string]any{{"name": "info"}}, "endsAt": end(10), "currentPassword": oldPassword}
			if !extend {
				w.changedInFlight("POST", "/api/auditor-grants", grant)
				if n := w.count(`SELECT count(*) FROM auditor_grants`); n != 0 {
					t.Errorf("%d grants", n)
				}
				return
			}
			id := w.victim.expect("POST", "/api/auditor-grants", grant, 201)["id"]
			w.changedInFlight("PATCH", fmt.Sprintf("/api/auditor-grants/%v", id), map[string]any{"endsAt": end(30), "currentPassword": oldPassword})
			if n := w.count(`SELECT count(*) FROM auditor_grants WHERE ends_at > now() + interval '20 days'`); n != 0 {
				t.Error("the grant was extended")
			}
		})
	}
}

// TestDeviceConfirmCredentialsChanged: the step-up of a device sign-in
// passed, then the confirming session itself changes the password or
// removes the passkey, and so survives: the confirm stores nothing.
// Counter-proof: drop the version check of CreateDeviceAuthorization.
func TestDeviceConfirmCredentialsChanged(t *testing.T) {
	for _, method := range []string{"passkey", "password"} {
		for _, change := range []string{"own password change", "own passkey removed"} {
			t.Run(method+"/"+change, func(t *testing.T) {
				w := &credentialWorld{authFixture: newPasskeyFixture(t)}
				w.alice = w.addUser("alice", oldPassword, false)
				w.victim = w.authFixture
				w.loginOK("alice", oldPassword)
				k := newSoftKey(t)
				w.addPasskey(k, "Laptop", oldPassword, "")
				w.key = w.count(`SELECT max(id) FROM passkeys`)
				body := deviceRequest()
				if method == "passkey" {
					out := w.expect("POST", "/api/device/authorize/passkey", nil, 200)
					body["passkey"] = map[string]any{"token": out["token"], "credential": k.get(out["publicKey"].(map[string]any))}
				} else {
					body["currentPassword"] = oldPassword
				}
				w.server.beforeDeviceAuthorizationStore = func() {
					w.server.beforeDeviceAuthorizationStore = nil
					credentialEvents[change](w)
				}
				resp, out := w.do("POST", "/api/device/authorize", body)
				if n := w.count(`SELECT count(*) FROM device_authorizations`); n != 0 {
					t.Errorf("confirm answered %d; open sign-ins: %d", resp.StatusCode, n)
				}
				if resp.StatusCode != http.StatusConflict {
					t.Fatalf("confirm: %d %v", resp.StatusCode, out)
				}
				wantChanged(t, out)
			})
		}
	}
}

// TestBegunRegistrationEnds: a passkey registration begun before the change
// cannot be finished after it, also not by a session the change keeps.
// Counter-proof: drop the ceremonies from deletePendingLogins.
func TestBegunRegistrationEnds(t *testing.T) {
	events := map[string]func(w *credentialWorld){
		"2fa turned on": func(w *credentialWorld) { w.enableTOTP(w.alice) },
		"2fa reset": func(w *credentialWorld) {
			w.must(w.st.ResetTwoFactor(context.Background(), w.alice.ID))
		},
	}
	for name, event := range credentialEvents {
		events[name] = event
	}
	for name, event := range events {
		t.Run(name, func(t *testing.T) {
			w := newCredentialWorld(t, false)
			token, pk := w.victim.beginRegistration("Evil", oldPassword, "")
			event(w)
			w.unlock()
			if n := w.count(`SELECT count(*) FROM webauthn_ceremonies WHERE kind = 'register'`); n != 0 {
				t.Errorf("%d registrations still open", n)
			}
			if resp, _ := w.victim.do("POST", "/api/profile/passkeys/finish", map[string]any{"token": token, "credential": newSoftKey(t).create(pk)}); resp.StatusCode == http.StatusCreated {
				t.Error("the registration was finished")
			}
		})
	}
}

// TestOwnChangeKeepsSession: the user's own password change ends their
// other sessions but keeps the one that made it, the passkeys and the API
// keys. Counter-proof: end the passkeys or the kept session as well.
func TestOwnChangeKeepsSession(t *testing.T) {
	f := newPasskeyFixture(t)
	f.addUser("alice", keyPassword, false)
	f.loginOK("alice", keyPassword)
	other := f.as()
	other.loginOK("alice", keyPassword)
	k := newSoftKey(t)
	f.addPasskey(k, "Laptop", keyPassword, "")
	key := f.createKey("backup", []string{"read"}, "")
	f.expect("PUT", "/api/profile/password", map[string]string{"current": keyPassword, "new": newPassword}, 204)
	f.expect("GET", "/api/status", nil, 200)
	other.expect("GET", "/api/status", nil, 401)
	f.as().passkeyLogin(k, 200)
	if st := f.keyStatus(key, "GET", "/api/accounts"); st != 200 {
		t.Errorf("the API key: %d", st)
	}
}

// held sends the headers of a request, runs event once the handler asks for
// the body (the session is checked by then) and only then sends the body.
func (f *authFixture) held(method, path string, body any, event func()) (int, map[string]any) {
	f.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	asked := make(chan struct{})
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { close(asked) }})
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	req, err := http.NewRequestWithContext(ctx, method, f.srv.URL+path, pr)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", f.srv.URL)
	req.Header.Set("Expect", "100-continue")
	tr := &http.Transport{ExpectContinueTimeout: testwait.Limit(f.t)}
	defer tr.CloseIdleConnections()
	type answer struct {
		status int
		body   map[string]any
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		resp, err := (&http.Client{Jar: f.client.Jar, Transport: tr}).Do(req)
		if err != nil {
			done <- answer{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		a := answer{status: resp.StatusCode}
		if raw, err := io.ReadAll(resp.Body); err != nil {
			a.err = err
		} else if len(raw) > 0 {
			a.err = json.Unmarshal(raw, &a.body)
		}
		done <- a
	}()
	select {
	case <-asked:
	case a := <-done:
		f.t.Fatalf("%s %s: answered before the body: %+v", method, path, a)
	}
	event()
	if _, err := pw.Write(b); err != nil {
		f.t.Fatal(err)
	}
	_ = pw.Close()
	a := <-done
	if a.err != nil {
		f.t.Fatal(a.err)
	}
	return a.status, a.body
}

// TestHeldConfirmation: a confirmation whose session was checked before the
// change, and whose body, with the right password, comes after it, stores
// nothing. The password alone does not refuse it: these changes leave it as
// it is. Counter-proof, per route: pass the version of the user read with
// the password's hash (or with the code) instead of the session's.
func TestHeldConfirmation(t *testing.T) {
	end := func(days int) string { return time.Now().AddDate(0, 0, days).UTC().Format(time.RFC3339) }
	routes := map[string]struct {
		twoFactor    bool
		method, path string
		body         map[string]any
		// state is a number that changes when the request takes effect.
		state string
	}{
		"api key": {method: "POST", path: "/api/profile/api-keys",
			body:  map[string]any{"name": "k", "scopes": []string{"read"}, "currentPassword": oldPassword},
			state: `SELECT count(*) FROM api_keys`},
		"passkey registration": {method: "POST", path: "/api/profile/passkeys/begin",
			body:  map[string]any{"name": "Evil", "currentPassword": oldPassword},
			state: `SELECT count(*) FROM webauthn_ceremonies WHERE kind = 'register'`},
		"own password": {method: "PUT", path: "/api/profile/password",
			body:  map[string]any{"current": oldPassword, "new": "the thief's password"},
			state: `SELECT hashtext(password_hash)::bigint FROM users WHERE name = 'alice'`},
		"2fa off": {twoFactor: true, method: "DELETE", path: "/api/profile/2fa",
			body:  map[string]any{"currentPassword": oldPassword},
			state: `SELECT two_factor_enabled::int::bigint FROM users WHERE name = 'alice'`},
		"recovery codes": {twoFactor: true, method: "POST", path: "/api/profile/2fa/recovery-codes",
			body:  map[string]any{},
			state: `SELECT hashtext(string_agg(code_hash::text, ',' ORDER BY code_hash))::bigint FROM two_factor_recovery_codes`},
		"auditor grant": {method: "POST", path: "/api/auditor-grants",
			body:  map[string]any{"auditor": "auda", "label": "Evil", "accounts": []map[string]any{{"name": "info"}}, "endsAt": end(10), "currentPassword": oldPassword},
			state: `SELECT count(*) FROM auditor_grants`},
		"auditor grant extended": {method: "PATCH", path: "/api/auditor-grants/%d",
			body:  map[string]any{"endsAt": end(30), "currentPassword": oldPassword},
			state: `SELECT max(extract(epoch FROM ends_at))::bigint FROM auditor_grants`},
	}
	for name, c := range routes {
		for _, event := range []string{"lock", "lock and unlock", "own passkey removed", "passkeys removed by an admin"} {
			t.Run(name+"/"+event, func(t *testing.T) {
				w := newCredentialWorld(t, c.twoFactor)
				thief := w.as()
				if c.twoFactor {
					thief.secondStep(thief.passwordStep("alice", oldPassword), w.code(w.secret), 200)
					c.body["code"] = w.code(w.secret)
				} else {
					thief.loginOK("alice", oldPassword)
				}
				path := c.path
				if name == "auditor grant" || name == "auditor grant extended" {
					auditor := w.addAuditor("auda", oldPassword)
					w.must(w.st.CreateAccount(context.Background(), &store.Account{Name: "info", OwnerID: &w.alice.ID, Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}, Enabled: true}))
					if name == "auditor grant extended" {
						path = fmt.Sprintf(path, w.ownerGrant("alice", auditor, time.Now().AddDate(0, 0, 10)))
					}
				}
				before := w.count(c.state)
				status, out := thief.held(c.method, path, c.body, func() { credentialEvents[event](w) })
				w.unlock()
				if w.count(c.state) != before {
					t.Errorf("the request took effect: %d %v", status, out)
				}
				want := http.StatusConflict
				if c.twoFactor && event == "lock" {
					want = http.StatusUnauthorized // no code of a locked user is right
				}
				if status != want {
					t.Errorf("answer: %d %v, want %d", status, out, want)
				}
				if !c.twoFactor {
					wantChanged(t, out)
				}
			})
		}
	}
}

// TestDeviceSignInEndsWithLock: a sign-in confirmed before a lock and not
// yet exchanged makes no device after the unlock, while a device signed in
// before works again. Counter-proof: drop
// DeleteUnexchangedDeviceAuthorizations from SetUserLocked.
func TestDeviceSignInEndsWithLock(t *testing.T) {
	f, _ := newDeviceFixture(t)
	device := f.newDevice()
	pending := f.confirmDevice(nil)
	alice, err := f.st.GetUserByName(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	for _, locked := range []bool{true, false} {
		if err := f.st.SetUserLocked(context.Background(), alice.ID, locked); err != nil {
			t.Fatal(err)
		}
	}
	f.oauthError(codeForm(pending), "invalid_grant")
	if n := f.count(`SELECT count(*) FROM devices`); n != 1 {
		t.Errorf("%d devices, want the one from before", n)
	}
	if st := f.keyStatus(device.access, "GET", "/api/status"); st != 200 {
		t.Errorf("the device from before: %d", st)
	}
}
