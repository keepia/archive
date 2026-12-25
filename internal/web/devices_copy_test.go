package web

import (
	"context"
	"fmt"
	"net/url"
	"testing"

	"github.com/pklnx/archivum/internal/store"
)

// The offline copy of a signed-out device (#283): the code of a refused
// refresh, the user in the token answer and the request to delete the copy.

// refreshCode is the code of a refused refresh.
func (f *authFixture) refreshCode(token string) any {
	f.t.Helper()
	return f.oauthError(refreshForm(token), "invalid_grant")["code"]
}

// deviceOf returns the device id in the list at path, nil when it is not
// there.
func (f *authFixture) deviceOf(path string, id int64) map[string]any {
	f.t.Helper()
	for _, d := range devicesOf(f.t, f.expect("GET", path, nil, 200)) {
		if d["id"] == float64(id) {
			return d
		}
	}
	return nil
}

// TestDeviceRefusalCodes: a refused refresh says why, through the real acts;
// a refused code exchange and the refusals without a place in the table say
// nothing. Counter-proofs: leave Code out of deviceGrantFail: every case is
// nil; answer a code exchange with one too: "a code used again" has it.
func TestDeviceRefusalCodes(t *testing.T) {
	f, _ := newDeviceFixture(t)
	want := func(what, token string, code any) {
		t.Helper()
		if got := f.refreshCode(token); got != code {
			t.Errorf("%s: code %v, want %v", what, got, code)
		}
	}
	want("unknown", "mdr_"+fmt.Sprintf("%052d", 0), "unknown")

	reused := f.newDevice()
	next := f.grant(refreshForm(reused.refresh))
	f.keyStatus(next.access, "GET", "/api/status")
	want("reused", reused.refresh, "token_reused")
	want("the current token after it", next.refresh, "token_reused")

	late := f.newDevice()
	f.exec(`UPDATE device_refresh_tokens SET created_at = now() - interval '61 days', expires_at = now() - interval '1 second' WHERE device_id = $1`, late.id)
	want("expired", late.refresh, "expired")

	tok := f.newDevice()
	f.exec(`UPDATE users SET locked_at = now() WHERE name = 'alice'`)
	want("locked", tok.refresh, "user_locked")
	f.exec(`UPDATE users SET locked_at = NULL WHERE name = 'alice'`)
	form := refreshForm(tok.refresh)
	form.Set("client_id", store.DeviceClientWindows)
	if _, ok := f.oauthError(form, "invalid_grant")["code"]; ok {
		t.Error("another client got a code")
	}
	tok = f.grant(refreshForm(tok.refresh)) // none of the refusals used it

	code := f.confirmDevice(nil)
	f.grant(codeForm(code))
	if out := f.oauthError(codeForm(code), "invalid_grant"); out["code"] != nil {
		t.Errorf("a code used again: %v", out)
	}

	f.expect("PUT", "/api/profile/password", map[string]string{"current": keyPassword, "new": "another long password"}, 204)
	want("own password change", tok.refresh, "credentials_changed")
	admin := f.adminFixture()
	admin.expect("POST", "/api/users/alice/password", map[string]any{"revokeApiKeys": false}, 200)
	want("the admin's reset after it", tok.refresh, "credentials_reset")
	admin.expect("DELETE", "/api/users/alice", nil, 204)
	want("user removed", tok.refresh, "user_removed")
}

// TestDeviceTokenUser: the token answer of an exchange and of a refresh
// names the user, so that the app sees after a new sign-in whether its copy
// is theirs. Counter-proof: leave User out of newDeviceTokenJSON: no user.
func TestDeviceTokenUser(t *testing.T) {
	f, _ := newDeviceFixture(t)
	u, err := f.st.GetUserByName(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprint(map[string]any{"id": float64(u.ID), "name": "alice"})
	_, out := f.formRequest(deviceTokenPath, codeForm(f.confirmDevice(nil)), nil)
	if got := fmt.Sprint(out["user"]); got != want {
		t.Errorf("exchange: user %s, want %s", got, want)
	}
	_, out = f.formRequest(deviceTokenPath, refreshForm(out["refresh_token"].(string)), nil)
	if got := fmt.Sprint(out["user"]); got != want {
		t.Errorf("refresh: user %s, want %s", got, want)
	}
}

// TestDeviceCopyDelete: after the user's own password change the copy is
// locked; the owner on the profile and an admin on the user's page can
// request its deletion, once, and the list shows that; everybody else gets
// 404 or 403 and changes nothing; the app then learns to delete.
// Counter-proofs: drop d.user_id = @owner from OverruleDeviceLock: bob's
// request succeeds; drop the call of OverruleDeviceLock from RevokeDevice:
// the owner's request answers 404; leave copyDeletionRequested out of the
// answer: the list shows nothing.
func TestDeviceCopyDelete(t *testing.T) {
	f, _ := newDeviceFixture(t)
	mine, second := f.offlineDevice(), f.offlineDevice()
	plain := f.newDevice()
	f.bobDevice()
	bob, admin := f.as(), f.adminFixture()
	bob.loginOK("bob", keyPassword)
	f.expect("PUT", "/api/profile/password", map[string]string{"current": keyPassword, "new": "another long password"}, 204)

	const own, users = "/api/profile/devices", "/api/users/alice/devices"
	shows := func(who *authFixture, path string, id int64, locked, requested bool) {
		t.Helper()
		if d := who.deviceOf(path, id); d == nil || d["state"] != "revoked" || d["copyLocked"] != locked || d["copyDeletionRequested"] != requested {
			t.Fatalf("%s: %v, want copyLocked %v, copyDeletionRequested %v", path, d, locked, requested)
		}
	}
	for _, id := range []int64{mine.id, second.id} {
		shows(f, own, id, true, false)
		shows(admin, users, id, true, false)
	}
	shows(f, own, plain.id, false, false)
	if c := f.refreshCode(mine.refresh); c != "credentials_changed" {
		t.Fatalf("before the request: %v", c)
	}

	bob.expect("DELETE", fmt.Sprintf("%s/%d", own, mine.id), nil, 404)
	bob.expect("DELETE", fmt.Sprintf("%s/%d", users, mine.id), nil, 403)
	admin.expect("DELETE", fmt.Sprintf("/api/users/bob/devices/%d", mine.id), nil, 404)
	f.expect("DELETE", fmt.Sprintf("%s/%d", own, plain.id), nil, 404)
	shows(f, own, mine.id, true, false)

	f.expect("DELETE", fmt.Sprintf("%s/%d", own, mine.id), nil, 204)
	shows(f, own, mine.id, false, true)
	shows(f, own, second.id, true, false)
	f.expect("DELETE", fmt.Sprintf("%s/%d", own, mine.id), nil, 404)
	if c := f.refreshCode(mine.refresh); c != "device_revoked" {
		t.Fatalf("after the owner's request: %v", c)
	}
	admin.expect("DELETE", fmt.Sprintf("%s/%d", users, second.id), nil, 204)
	shows(admin, users, second.id, false, true)
	if c := f.refreshCode(second.refresh); c != "device_revoked" {
		t.Fatalf("after the admin's request: %v", c)
	}
	for _, c := range []struct {
		user, reason string
		id           int64
	}{{"alice", "user", mine.id}, {"root", "admin", second.id}} {
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.copy_delete' AND actor = 'session' AND user_name = $1 AND target_name = 'alice'
			AND details->>'reason' = $2 AND (details->>'device_id')::bigint = $3 AND details->>'device_name' = 'Office Mac'`, c.user, c.reason, c.id); n != 1 {
			t.Errorf("device.copy_delete entries of %s: %d", c.user, n)
		}
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action IN ('device.copy_delete', 'device.revoke')`); n != 2 {
		t.Errorf("%d entries, want 2", n)
	}
	// As with device.revoke, users see their own request, not the admin's.
	seen := 0
	for _, e := range auditEntries(t, f.expect("GET", "/api/audit?action=devices&limit=500", nil, 200)) {
		if e["action"] == "device.copy_delete" {
			seen++
		}
	}
	if seen != 1 {
		t.Errorf("alice sees %d requests, want 1", seen)
	}
}

// TestDeviceCopyRevokeAll: "Revoke all" also orders the deletion of copies
// locked before, without counting them as signed out. Counter-proof: skip
// OverruleDeviceLocks in revokeUserDevices: the copy stays locked.
func TestDeviceCopyRevokeAll(t *testing.T) {
	f, _ := newDeviceFixture(t)
	locked := f.offlineDevice()
	f.expect("PUT", "/api/profile/password", map[string]string{"current": keyPassword, "new": "another long password"}, 204)
	admin := f.adminFixture()
	if out := admin.expect("DELETE", "/api/users/alice/devices", nil, 200); out["revoked"] != float64(0) {
		t.Fatalf("revoke all: %v", out)
	}
	if d := f.deviceOf("/api/profile/devices", locked.id); d["copyLocked"] != false || d["copyDeletionRequested"] != true {
		t.Fatalf("after revoke all: %v", d)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.revoke' AND details->>'copies_to_delete' = '1' AND details->>'devices_revoked' = '0'`); n != 1 {
		t.Fatalf("device.revoke entries with copies_to_delete: %d", n)
	}
}

// TestDeviceCopySignOut: after a new sign-in with a new device id the app
// signs the old, locked device out with its old token: its copy is no longer
// offered for deletion, and nothing claims that a deletion was requested.
// Counter-proof: skip OverruleDeviceLock in RevokeDeviceByToken: copyLocked
// stays.
func TestDeviceCopySignOut(t *testing.T) {
	f, _ := newDeviceFixture(t)
	old := f.offlineDevice()
	f.expect("PUT", "/api/profile/password", map[string]string{"current": keyPassword, "new": "another long password"}, 204)
	signOut := func() {
		t.Helper()
		if resp, _ := f.formRequest(deviceRevokePath, url.Values{"token": {old.refresh}, "client_id": {store.DeviceClientMac}}, nil); resp.StatusCode != 200 {
			t.Fatalf("sign-out: %d", resp.StatusCode)
		}
	}
	signOut()
	if d := f.deviceOf("/api/profile/devices", old.id); d == nil || d["copyLocked"] != false || d["copyDeletionRequested"] != false {
		t.Fatalf("after the sign-out: %v", d)
	}
	signOut() // again: nothing more to end
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.copy_delete' AND actor = 'device' AND device_id = $1 AND details->>'reason' = 'device'`, old.id); n != 1 {
		t.Fatalf("device.copy_delete entries: %d", n)
	}
}
