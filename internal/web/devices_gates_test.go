package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
)

// Device sign-in (#184, part 2a): the gates of the code exchange, the
// refresh and the token at use, and the limits of plan section 5 (plan
// section 12: "Lock / reset / removal", "Auditors", "mustChangePassword
// and 2FA setup", "Limits", "Audit").

// TestDeviceExchangeGates: a confirmed code is refused at the exchange
// when its user is locked, an auditor, must change the password, lacks the
// required 2FA or already has the most devices; each refusal makes no
// device and uses the code up. Counter-proofs: deleting the LockedAt,
// IsAuditor, MustChangePassword or 2FA case of ExchangeDeviceCode, or its
// MaxDevices check, fails the matching subtest (the exchange answers 200).
func TestDeviceExchangeGates(t *testing.T) {
	t.Run("locked", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		code := f.confirmDevice(nil)
		f.exec(`UPDATE users SET locked_at = now() WHERE name = 'alice'`)
		if out := f.oauthError(codeForm(code), "invalid_grant"); out["error_description"] != "this user is locked" {
			t.Fatalf("locked exchange: %v", out)
		}
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'auth.login_failed' AND user_id IS NOT NULL
			AND details->>'method' = 'device_code' AND details->>'reason' = 'locked'`); n != 1 {
			t.Fatalf("locked entries: %d", n)
		}
		noDevices(t, f)
		// The lock suspends, but the code is used up: no device after the
		// unlock either.
		f.exec(`UPDATE users SET locked_at = NULL WHERE name = 'alice'`)
		f.oauthError(codeForm(code), "invalid_grant")
		noDevices(t, f)
	})
	t.Run("auditor", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		code := f.confirmDevice(nil)
		// A code stored for an auditor (plan section 12, "Auditors"): the
		// store refuses auditors at the confirm and the role cannot
		// change, so the row is moved to one past the store.
		f.exec(`UPDATE device_authorizations SET user_id = $1`, f.auditorUser())
		if out := f.oauthError(codeForm(code), "invalid_grant"); out["error_description"] != errNotForAuditors {
			t.Fatalf("auditor exchange: %v", out)
		}
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'auditor.denied' AND details->>'route' = $1`, "POST "+deviceTokenPath); n != 1 {
			t.Fatalf("auditor.denied entries: %d", n)
		}
		noDevices(t, f)
	})
	t.Run("must change password", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		code := f.confirmDevice(nil)
		f.exec(`UPDATE users SET must_change_password = true WHERE name = 'alice'`)
		resp, out := f.formRequest(deviceTokenPath, codeForm(code), nil)
		if resp.StatusCode != 403 || out["passwordChangeRequired"] != true {
			t.Fatalf("exchange, must change: %d %v", resp.StatusCode, out)
		}
		noDevices(t, f)
	})
	t.Run("2FA not set up", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		code := f.confirmDevice(nil)
		f.server.require2FA = true
		resp, out := f.formRequest(deviceTokenPath, codeForm(code), nil)
		if resp.StatusCode != 403 || out["twoFactorSetupRequired"] != true {
			t.Fatalf("exchange, 2FA required: %d %v", resp.StatusCode, out)
		}
		noDevices(t, f)
	})
	t.Run("21st device", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		code := f.confirmDevice(nil)
		// The confirm passed with room; then the user reached the limit.
		insertDevices(f, store.MaxDevices-1)
		last := f.confirmDevice(nil)
		insertDevices(f, 1)
		if out := f.oauthError(codeForm(code), "invalid_grant"); out["error_description"] != "device limit reached" {
			t.Fatalf("exchange at the limit: %v", out)
		}
		if n := f.count(`SELECT count(*) FROM devices`); n != int64(store.MaxDevices) {
			t.Fatalf("%d devices, want %d", n, store.MaxDevices)
		}
		// Positive control: one device fewer, and the next code works.
		f.exec(`DELETE FROM devices WHERE id = (SELECT max(id) FROM devices)`)
		f.grant(codeForm(last))
	})
}

// noDevices fails the test if a device exists.
func noDevices(t *testing.T, f *authFixture) {
	t.Helper()
	if n := f.count(`SELECT count(*) FROM devices`); n != 0 {
		t.Fatalf("%d devices, want none", n)
	}
}

// auditorUser creates the auditor "auda" with 2FA set up, as auditors
// need, and returns its id. The store gives auditors no device and no
// sign-in, so a test moves such rows to it by SQL.
func (f *authFixture) auditorUser() int64 {
	f.t.Helper()
	u, err := f.st.CreateUserInGroup(context.Background(), store.NewUser{Name: "auda", PasswordHash: "unused", Auditor: true})
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE users SET two_factor_enabled = true, two_factor_secret = '\x01' WHERE id = $1`, u.ID)
	return u.ID
}

// insertDevices adds n active devices for alice past the store.
func insertDevices(f *authFixture, n int) {
	f.t.Helper()
	f.exec(`INSERT INTO devices (user_id, client, name, scopes, access_hash, access_expires_at, refresh_expires_at)
		SELECT u.id, 'archivum-mac', 'Mac', '{read}', sha256((g || '-' || clock_timestamp())::bytea), now() + interval '1 minute', now() + interval '1 day'
		FROM users u, generate_series(1, $1::int) g WHERE u.name = 'alice'`, n)
}

// TestDeviceExchangeUserRemoved (delta note N3): the user is removed
// after the exchange looked up the code and while it waits for the user
// row: invalid_grant, not 500, recorded with reason cancelled, and
// nothing is left. The test holds the
// user row in its own transaction, waits until the exchange blocks on it,
// then removes the user and commits. Counter-proof: return the error from
// the ErrNotFound branch after lockUser in ExchangeDeviceCode and drop the
// ErrNotFound mapping in deviceCodeGrant: the exchange answers 404 "not
// found" instead of invalid_grant.
func TestDeviceExchangeUserRemoved(t *testing.T) {
	f, _ := newDeviceFixture(t)
	code := f.confirmDevice(nil)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, f.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE name = 'alice' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		status int
		out    map[string]any
	}
	done := make(chan result, 1)
	go func() {
		resp, out := f.formRequest(deviceTokenPath, codeForm(code), nil)
		done <- result{resp.StatusCode, out}
	}()
	waitForLockWaitWeb(t, f)
	if _, err := tx.Exec(ctx, `DELETE FROM users WHERE name = 'alice'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := recv(t, done, "the exchange")
	if r.status != 400 || r.out["error"] != "invalid_grant" {
		t.Fatalf("exchange of a removed user: %d %v", r.status, r.out)
	}
	if n := f.count(`SELECT (SELECT count(*) FROM devices) + (SELECT count(*) FROM device_authorizations)`); n != 0 {
		t.Fatalf("%d rows left", n)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'auth.login_failed' AND details->>'method' = 'device_code'
		AND details->>'reason' = 'cancelled'`); n != 1 {
		t.Fatalf("cancelled entries: %d", n)
	}
}

// TestDeviceExchangeConcurrentReuse (Revision 1, "Code reuse"): two
// exchanges of one code, the first held after its user lock: the first
// gets the device, the second waits and is a reuse that signs it out.
// Counter-proof: skip the RevokeDevice of refusedCode: the first
// exchange's device stays active after the second.
func TestDeviceExchangeConcurrentReuse(t *testing.T) {
	f, _ := newDeviceFixture(t)
	code := f.confirmDevice(nil)
	held, release := make(chan struct{}), releaser(t)
	first := true
	f.server.beforeDeviceCreate = func() {
		if first {
			first = false
			close(held)
			<-release.c
		}
	}
	type result struct {
		status int
		out    map[string]any
	}
	a, b := make(chan result, 1), make(chan result, 1)
	go func() {
		resp, out := f.formRequest(deviceTokenPath, codeForm(code), nil)
		a <- result{resp.StatusCode, out}
	}()
	recv(t, held, "the first exchange holds the user row")
	go func() {
		resp, out := f.formRequest(deviceTokenPath, codeForm(code), nil)
		b <- result{resp.StatusCode, out}
	}()
	waitForLockWaitWeb(t, f)
	release.open()
	ra := recv(t, a, "the first exchange")
	if ra.status != 200 {
		t.Fatalf("first exchange: %d %v", ra.status, ra.out)
	}
	rb := recv(t, b, "the second exchange")
	if rb.status != 400 || rb.out["error"] != "invalid_grant" {
		t.Fatalf("second exchange: %d %v", rb.status, rb.out)
	}
	id := int64(ra.out["device_id"].(float64))
	if n := f.count(`SELECT count(*) FROM devices WHERE id = $1 AND revoke_reason = 'code_reuse'`, id); n != 1 {
		t.Fatal("the first exchange's device was not revoked")
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.code_reused' AND device_id = $1`, id); n != 1 {
		t.Fatal("no device.code_reused entry")
	}
}

// TestDeviceRefreshGates: a refresh is refused for an auditor's device,
// while required 2FA is not set up, and with another client_id; none of
// these revokes the device or uses up the token, which refreshes once
// the cause is gone. Counter-proofs: deleting the IsAuditor case, the 2FA
// case or the client comparison of RefreshDevice fails the matching
// subtest (the refresh answers 200).
func TestDeviceRefreshGates(t *testing.T) {
	t.Run("auditor", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		aliceID := f.count(`SELECT user_id FROM devices WHERE id = $1`, tok.id)
		f.exec(`UPDATE devices SET user_id = $1 WHERE id = $2`, f.auditorUser(), tok.id)
		if out := f.oauthError(refreshForm(tok.refresh), "invalid_grant"); out["error_description"] != errNotForAuditors {
			t.Fatalf("auditor refresh: %v", out)
		}
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'auditor.denied' AND details->>'route' = $1`, "POST "+deviceTokenPath); n != 1 {
			t.Fatalf("auditor.denied entries: %d", n)
		}
		f.exec(`UPDATE devices SET user_id = $1 WHERE id = $2`, aliceID, tok.id)
		f.grant(refreshForm(tok.refresh))
	})
	t.Run("2FA not set up", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		f.server.require2FA = true
		resp, out := f.formRequest(deviceTokenPath, refreshForm(tok.refresh), nil)
		if resp.StatusCode != 403 || out["twoFactorSetupRequired"] != true {
			t.Fatalf("refresh, 2FA required: %d %v", resp.StatusCode, out)
		}
		f.server.require2FA = false
		f.grant(refreshForm(tok.refresh))
	})
	t.Run("other client", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		form := refreshForm(tok.refresh)
		form.Set("client_id", store.DeviceClientWindows)
		f.oauthError(form, "invalid_grant")
		if n := f.count(`SELECT count(*) FROM devices WHERE revoked_at IS NOT NULL`); n != 0 {
			t.Fatal("another client's refresh revoked the device")
		}
		f.grant(refreshForm(tok.refresh))
	})
}

// TestDeviceRefreshLimit: the 11th refresh of a device in a minute
// answers 429 with Retry-After, and does not rotate: the token refreshes
// again after the window. Counter-proof: skip x.Allow in RefreshDevice:
// the 11th refresh answers 200.
func TestDeviceRefreshLimit(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok := f.newDevice()
	for range deviceRefreshLimit {
		tok = f.grant(refreshForm(tok.refresh))
	}
	resp, out := f.formRequest(deviceTokenPath, refreshForm(tok.refresh), nil)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("11th refresh: %d %v", resp.StatusCode, out)
	}
	if n := f.count(`SELECT count(*) FROM device_refresh_tokens WHERE hash = sha256($1::text::bytea) AND rotated_at IS NULL`, tok.refresh); n != 1 {
		t.Fatal("the refused refresh rotated the token")
	}
	f.clock.Advance(deviceRefreshWindow)
	f.grant(refreshForm(tok.refresh))
}

// TestDeviceTokenUseGates: an auditor's device is refused at use with
// auditor.denied, and a device whose owner lacks the required 2FA gets 403
// with the flag; neither is revoked, and the token works again once the
// cause is gone. The auditor's device is alice's, moved to an auditor by
// SQL (plan section 12, "Auditors"). Counter-proofs: drop "AND NOT
// u.is_auditor" from GetDeviceLogin and the IsAuditor check of
// authenticateToken: the auditor's device answers 200; drop the 2FA
// check of authenticateToken: the device answers 200 with 2FA required.
func TestDeviceTokenUseGates(t *testing.T) {
	t.Run("auditor", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		aliceID := f.count(`SELECT user_id FROM devices WHERE id = $1`, tok.id)
		f.exec(`UPDATE devices SET user_id = $1 WHERE id = $2`, f.auditorUser(), tok.id)
		resp, out := f.keyRequest(tok.access, "GET", "/api/status", nil, nil)
		if resp.StatusCode != 403 || out["error"] != errNotForAuditors {
			t.Fatalf("auditor's device: %d %v", resp.StatusCode, out)
		}
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'auditor.denied' AND details->>'route' = 'GET /api/status'`); n != 1 {
			t.Fatalf("auditor.denied entries: %d", n)
		}
		f.exec(`UPDATE devices SET user_id = $1 WHERE id = $2`, aliceID, tok.id)
		if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 200 {
			t.Fatalf("back with alice: %d", st)
		}
	})
	t.Run("2FA not set up", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		f.server.require2FA = true
		resp, out := f.keyRequest(tok.access, "GET", "/api/status", nil, nil)
		if resp.StatusCode != 403 || out["twoFactorSetupRequired"] != true {
			t.Fatalf("2FA required: %d %v", resp.StatusCode, out)
		}
		f.server.require2FA = false
		if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 200 {
			t.Fatalf("after the requirement is cleared: %d", st)
		}
	})
}

// TestDeviceRequestLimit: the 601st request of one device in a minute
// answers 429; another device of the same user is counted apart.
// Counter-proofs: skip the apiKeyRate check of authenticateToken: the
// 601st request answers 200; give every device the rate key "d": the other
// device answers 429.
func TestDeviceRequestLimit(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok, other := f.newDevice(), f.newDevice()
	for i := range apiKeyLimit {
		if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 200 {
			t.Fatalf("request %d: %d", i+1, st)
		}
	}
	resp, _ := f.keyRequest(tok.access, "GET", "/api/status", nil, nil)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("601st request: %d", resp.StatusCode)
	}
	if st := f.keyStatus(other.access, "GET", "/api/status"); st != 200 {
		t.Fatalf("the other device: %d", st)
	}
}

// TestDeviceBadCredentialLimit: 30 invalid device credentials per address
// and minute, counted together for access tokens, codes and refresh
// tokens; the 31st answers 429 on every device path. Counter-proofs: drop
// ka.Fail() from deviceCodeGrant: the "codes" subtest fails; from
// deviceRefreshGrant: "refresh tokens" fails; set counts: false for an
// unknown token in auditRefusedDevice: "access tokens" fails.
func TestDeviceBadCredentialLimit(t *testing.T) {
	badAccess := "mda_" + strings.Repeat("a", 52)
	badRefresh := "mdr_" + strings.Repeat("a", 52)
	badCode := strings.Repeat("A", 43)
	limited := func(t *testing.T, f *authFixture) {
		t.Helper()
		if st := f.keyStatus(badAccess, "GET", "/api/status"); st != 429 {
			t.Errorf("access token after the limit: %d", st)
		}
		for name, form := range map[string]url.Values{"code": codeForm(badCode), "refresh": refreshForm(badRefresh)} {
			if resp, out := f.formRequest(deviceTokenPath, form, nil); resp.StatusCode != 429 {
				t.Errorf("%s after the limit: %d %v", name, resp.StatusCode, out)
			}
		}
	}
	t.Run("access tokens", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		for i := range badAPIKeyLimit {
			if st := f.keyStatus(badAccess, "GET", "/api/status"); st != 401 {
				t.Fatalf("invalid token %d: %d", i+1, st)
			}
		}
		limited(t, f)
	})
	t.Run("codes", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		for range badAPIKeyLimit {
			f.oauthError(codeForm(badCode), "invalid_grant")
		}
		limited(t, f)
	})
	t.Run("refresh tokens", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		for range badAPIKeyLimit {
			f.oauthError(refreshForm(badRefresh), "invalid_grant")
		}
		limited(t, f)
	})
}

// TestDeviceAuditActorFilter: actor=device in GET /api/audit returns the
// device's entries and nothing else. Counter-proof: drop
// store.ActorDevice from the actor switch of handleAudit: the request
// answers 400.
func TestDeviceAuditActorFilter(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok := f.newDevice()
	f.keyStatus(tok.access, "GET", "/api/status")
	f.addUser("root", keyPassword, true)
	admin := f.as()
	admin.loginOK("root", keyPassword)
	entries := auditEntries(t, admin.expect("GET", "/api/audit?actor=device", nil, 200))
	actions := map[string]bool{}
	for _, e := range entries {
		if e["actor"] != store.ActorDevice {
			t.Errorf("entry with actor %v: %v", e["actor"], e)
		}
		actions[e["action"].(string)] = true
	}
	if !actions["device.sign_in"] {
		t.Fatalf("no device.sign_in among %v", actions)
	}
	if total := f.count(`SELECT count(*) FROM audit_log WHERE actor = 'device'`); int64(len(entries)) != total {
		t.Fatalf("%d entries, want %d", len(entries), total)
	}
}

// TestDeviceRevokeLimit (review B, B1): the revoke endpoint takes no
// login, so a token that revokes nothing counts in the per-address limit
// for invalid credentials, and writes nothing: no entry and no row in the
// append-only audit_user_agents, also with a new User-Agent each time.
// The 31st answers 429. Counter-proofs: release instead of count a token
// that revokes nothing in handleDeviceRevoke: the 31st answers 200;
// resolve the user agent before the transaction in inTx and drop the
// lookup before the transaction in RevokeDeviceByToken: audit_user_agents
// grows.
func TestDeviceRevokeLimit(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok := f.newDevice()
	agents, entries := f.count(`SELECT count(*) FROM audit_user_agents`), f.count(`SELECT count(*) FROM audit_log`)
	for i := range badAPIKeyLimit {
		var token, client string
		switch i % 3 {
		case 0:
			token, client = "mda_"+strings.Repeat("a", 51)+string(rune('a'+i%26)), store.DeviceClientMac
		case 1:
			token, client = "mdr_"+strings.Repeat("b", 51)+string(rune('a'+i%26)), store.DeviceClientMac
		default:
			token, client = tok.refresh, store.DeviceClientWindows
		}
		resp, _ := f.formRequest(deviceRevokePath, url.Values{"token": {token}, "client_id": {client}},
			map[string]string{"User-Agent": "agent/" + strings.Repeat("x", i)})
		if resp.StatusCode != 200 {
			t.Fatalf("revoke %d: %d", i+1, resp.StatusCode)
		}
	}
	resp, _ := f.formRequest(deviceRevokePath, url.Values{"token": {tok.refresh}, "client_id": {store.DeviceClientMac}}, nil)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("31st revoke: %d", resp.StatusCode)
	}
	if n := f.count(`SELECT count(*) FROM audit_user_agents`); n != agents {
		t.Fatalf("audit_user_agents grew by %d", n-agents)
	}
	if n := f.count(`SELECT count(*) FROM audit_log`); n != entries {
		t.Fatalf("audit_log grew by %d", n-entries)
	}
	if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 429 {
		t.Fatalf("the device after the limit: %d, want 429 (the address is limited)", st)
	}
}

// TestDeviceRefusedGrantLimit (review B, B2): every refused code or
// refresh token counts in the per-address limit, also one that was valid
// once, so its refusals and their entries are bounded: after 30 the
// address gets 429 before any lookup or entry. A reused code writes
// device.code_reused once, when it revokes. A forced password change does
// not count. Counter-proofs: count only unknown credentials again (the
// old rule in deviceRefreshGrant and deviceCodeGrant): "revoked device"
// and "exchanged code" answer 400 every time (100 and 50); let
// refusedCode write device.code_reused for a revoked device: "exchanged
// code" finds 30 entries; count every outcome: "password change" answers
// 429.
func TestDeviceRefusedGrantLimit(t *testing.T) {
	statuses := func(f *authFixture, n int, form url.Values) map[int]int {
		out := map[int]int{}
		for range n {
			resp, _ := f.formRequest(deviceTokenPath, form, nil)
			out[resp.StatusCode]++
		}
		return out
	}
	t.Run("revoked device", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		if resp, _ := f.formRequest(deviceRevokePath, url.Values{"token": {tok.access}, "client_id": {store.DeviceClientMac}}, nil); resp.StatusCode != 200 {
			t.Fatalf("revoke: %d", resp.StatusCode)
		}
		before := f.count(`SELECT count(*) FROM audit_log`)
		got := statuses(f, 100, refreshForm(tok.refresh))
		if got[400] != badAPIKeyLimit || got[429] != 100-badAPIKeyLimit {
			t.Fatalf("answers %v, want %d × 400 and the rest 429", got, badAPIKeyLimit)
		}
		if n := f.count(`SELECT count(*) FROM audit_log`) - before; n > int64(badAPIKeyLimit) {
			t.Fatalf("%d entries for %d refusals", n, badAPIKeyLimit)
		}
	})
	t.Run("exchanged code", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		code := f.confirmDevice(nil)
		f.grant(codeForm(code))
		got := statuses(f, 50, codeForm(code))
		if got[400] != badAPIKeyLimit || got[429] != 50-badAPIKeyLimit {
			t.Fatalf("answers %v, want %d × 400 and the rest 429", got, badAPIKeyLimit)
		}
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.code_reused'`); n != 1 {
			t.Fatalf("%d device.code_reused entries, want 1", n)
		}
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'auth.login_failed' AND details->>'reason' = 'revoked'`); n != int64(badAPIKeyLimit-1) {
			t.Fatalf("%d entries for the repeats, want %d", n, badAPIKeyLimit-1)
		}
	})
	t.Run("password change", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		f.exec(`UPDATE users SET must_change_password = true WHERE name = 'alice'`)
		if got := statuses(f, badAPIKeyLimit+1, refreshForm(tok.refresh)); got[403] != badAPIKeyLimit+1 {
			t.Fatalf("answers %v, want all 403", got)
		}
	})
}

// TestDeviceRefreshReuseWhileLocked (review B, note 1): a replaced refresh
// token that comes again signs the device out also while its user is
// locked; the reuse is decided before the lock. Counter-proof: move the
// LockedAt case in front of the rotated_at check in RefreshDevice: the
// device stays active.
func TestDeviceRefreshReuseWhileLocked(t *testing.T) {
	f, _ := newDeviceFixture(t)
	old := f.newDevice()
	f.keyStatus(f.grant(refreshForm(old.refresh)).access, "GET", "/api/status")
	f.exec(`UPDATE users SET locked_at = now() WHERE name = 'alice'`)
	f.oauthError(refreshForm(old.refresh), "invalid_grant")
	if n := f.count(`SELECT count(*) FROM devices WHERE id = $1 AND revoke_reason = 'refresh_reuse'`, old.id); n != 1 {
		t.Fatal("the reuse did not revoke the device of a locked user")
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.refresh_reused' AND device_id = $1`, old.id); n != 1 {
		t.Fatal("no device.refresh_reused entry")
	}
}

// TestDeviceUncountedRefusalsAddNoUserAgents (#194): the refusals that do
// not count as bad credentials (password change, 2FA setup, refresh rate,
// device limit at the exchange) write no entry, so they add no row to the
// append-only audit_user_agents either, also with a new User-Agent each
// time; nor does a normal refresh, whose entry is skipped. Counter-proof:
// resolve the user agent before the transaction in inTx again: every
// refusal subtest fails with "audit_user_agents grew by 5", the normal
// refresh with 1.
func TestDeviceUncountedRefusalsAddNoUserAgents(t *testing.T) {
	const probes = 5
	// unchanged sends probes requests, each with a new User-Agent, and
	// checks the answers and that neither table grew.
	unchanged := func(t *testing.T, f *authFixture, form func(i int) url.Values, check func(*http.Response, map[string]any) bool) {
		t.Helper()
		agents, entries := f.count(`SELECT count(*) FROM audit_user_agents`), f.count(`SELECT count(*) FROM audit_log`)
		for i := range probes {
			resp, out := f.formRequest(deviceTokenPath, form(i), map[string]string{"User-Agent": fmt.Sprintf("probe/%d", i)})
			if !check(resp, out) {
				t.Fatalf("request %d: %d %v", i+1, resp.StatusCode, out)
			}
		}
		if n := f.count(`SELECT count(*) FROM audit_user_agents`); n != agents {
			t.Fatalf("audit_user_agents grew by %d", n-agents)
		}
		if n := f.count(`SELECT count(*) FROM audit_log`); n != entries {
			t.Fatalf("audit_log grew by %d", n-entries)
		}
	}
	flag := func(name string) func(*http.Response, map[string]any) bool {
		return func(resp *http.Response, out map[string]any) bool {
			return resp.StatusCode == 403 && out[name] == true
		}
	}
	t.Run("refresh, password change", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		f.exec(`UPDATE users SET must_change_password = true WHERE name = 'alice'`)
		unchanged(t, f, func(int) url.Values { return refreshForm(tok.refresh) }, flag("passwordChangeRequired"))
	})
	t.Run("refresh, 2FA setup", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		f.server.require2FA = true
		unchanged(t, f, func(int) url.Values { return refreshForm(tok.refresh) }, flag("twoFactorSetupRequired"))
	})
	t.Run("refresh rate", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		for range deviceRefreshLimit {
			tok = f.grant(refreshForm(tok.refresh))
		}
		unchanged(t, f, func(int) url.Values { return refreshForm(tok.refresh) }, func(resp *http.Response, _ map[string]any) bool {
			return resp.StatusCode == 429
		})
	})
	t.Run("exchange, device limit", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		// The codes are confirmed with room; then the user reaches the
		// limit, so the confirms write their entries before the baseline.
		codes := make([]string, probes)
		for i := range codes {
			codes[i] = f.confirmDevice(nil)
		}
		insertDevices(f, store.MaxDevices)
		unchanged(t, f, func(i int) url.Values { return codeForm(codes[i]) }, func(resp *http.Response, out map[string]any) bool {
			return resp.StatusCode == 400 && out["error_description"] == "device limit reached"
		})
	})
	t.Run("normal refresh", func(t *testing.T) {
		f, _ := newDeviceFixture(t)
		tok := f.newDevice()
		agents := f.count(`SELECT count(*) FROM audit_user_agents`)
		resp, out := f.formRequest(deviceTokenPath, refreshForm(tok.refresh), map[string]string{"User-Agent": "probe/normal"})
		if resp.StatusCode != 200 {
			t.Fatalf("refresh: %d %v", resp.StatusCode, out)
		}
		if n := f.count(`SELECT count(*) FROM audit_user_agents`); n != agents {
			t.Fatalf("audit_user_agents grew by %d", n-agents)
		}
	})
}

// TestDeviceEntriesKeepUserAgent (#194): the entries the token endpoint
// does write still carry their user agent, also one never seen before:
// device.sign_in of a code exchange and device.refresh_reused of a reused
// refresh token. Counter-proof: pass nil instead of the user agent id to
// insertAudit in inTx: both entries have no user agent.
func TestDeviceEntriesKeepUserAgent(t *testing.T) {
	f, _ := newDeviceFixture(t)
	agentOf := func(action string) string {
		t.Helper()
		var ua *string
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, f.dbURL)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(ctx) }()
		if err := conn.QueryRow(ctx, `SELECT ua.user_agent FROM audit_log l LEFT JOIN audit_user_agents ua ON ua.id = l.user_agent_id
			WHERE l.action = $1 ORDER BY l.at DESC, l.id DESC LIMIT 1`, action).Scan(&ua); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if ua == nil {
			return ""
		}
		return *ua
	}
	resp, out := f.formRequest(deviceTokenPath, codeForm(f.confirmDevice(nil)), map[string]string{"User-Agent": "fresh/sign-in"})
	if resp.StatusCode != 200 {
		t.Fatalf("exchange: %d %v", resp.StatusCode, out)
	}
	if got := agentOf("device.sign_in"); got != "fresh/sign-in" {
		t.Errorf("device.sign_in user agent %q", got)
	}
	old := out["refresh_token"].(string)
	f.keyStatus(f.grant(refreshForm(old)).access, "GET", "/api/status")
	if resp, out := f.formRequest(deviceTokenPath, refreshForm(old), map[string]string{"User-Agent": "fresh/reuse"}); resp.StatusCode != 400 {
		t.Fatalf("reuse: %d %v", resp.StatusCode, out)
	}
	if got := agentOf("device.refresh_reused"); got != "fresh/reuse" {
		t.Errorf("device.refresh_reused user agent %q", got)
	}
}
