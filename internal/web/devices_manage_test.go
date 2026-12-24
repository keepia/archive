package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
)

// Device management (#184, part 2b; plan section 12, "Devices list and
// revoke").

// devicesOf decodes the devices of a list answer.
func devicesOf(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	list, ok := out["devices"].([]any)
	if !ok {
		t.Fatalf("no devices in %v", out)
	}
	res := make([]map[string]any, 0, len(list))
	for _, d := range list {
		res = append(res, d.(map[string]any))
	}
	return res
}

func deviceIDs(t *testing.T, out map[string]any) []int64 {
	t.Helper()
	var ids []int64
	for _, d := range devicesOf(t, out) {
		ids = append(ids, int64(d["id"].(float64)))
	}
	return ids
}

// bobDevice signs in a device of a second user, bob, through the real
// flow in bob's own browser, and returns it.
func (f *authFixture) bobDevice() tokens {
	f.t.Helper()
	f.addUser("bob", keyPassword, false)
	bob := f.as()
	bob.loginOK("bob", keyPassword)
	return bob.newDevice()
}

// TestDeviceListOwn: the profile lists exactly the own devices, newest
// first, with their state, also expired and revoked ones, never a token;
// housekeeping removes them 30 days after their end. Counter-proof: drop
// "WHERE user_id = $1" from ListUserDevices: bob's device is listed too.
func TestDeviceListOwn(t *testing.T) {
	f, _ := newDeviceFixture(t)
	first, second, third := f.newDevice(), f.newDevice(), f.newDevice()
	other := f.bobDevice()
	f.expect("DELETE", fmt.Sprintf("/api/profile/devices/%d", second.id), nil, 204)
	// The third's refresh token ran out (60 days without use).
	f.exec(`UPDATE devices SET created_at = now() - interval '61 days', access_expires_at = now() - interval '60 days',
		refresh_expires_at = now() - interval '1 day' WHERE id = $1`, third.id)
	out := f.expect("GET", "/api/profile/devices", nil, 200)
	if out["max"] != float64(store.MaxDevices) {
		t.Fatalf("max: %v", out["max"])
	}
	devs := devicesOf(t, out)
	// The third is the oldest now (its created_at moved back).
	if got := fmt.Sprint(deviceIDs(t, out)); got != fmt.Sprint([]int64{second.id, first.id, third.id}) {
		t.Fatalf("ids %s, want %d %d %d (bob's is %d)", got, second.id, first.id, third.id, other.id)
	}
	state := map[int64]string{}
	for _, d := range devs {
		state[int64(d["id"].(float64))] = d["state"].(string)
		for _, k := range []string{"id", "name", "client", "scopes", "createdAt", "lastUsedAt", "lastFeedAt", "expiresAt", "revokedAt", "state", "copyLocked", "copyDeletionRequested"} {
			if _, ok := d[k]; !ok {
				t.Errorf("device without %s: %v", k, d)
			}
		}
		if len(d) != 12 {
			t.Errorf("device with other fields: %v", d)
		}
		if d["name"] != "Office Mac" || d["client"] != store.DeviceClientMac || fmt.Sprint(d["scopes"]) != "[read sync]" {
			t.Errorf("device %v", d)
		}
	}
	if state[first.id] != "active" || state[second.id] != "revoked" || state[third.id] != "expired" {
		t.Fatalf("states %v", state)
	}
	body := fmt.Sprint(out)
	for _, secret := range []string{first.access, first.refresh, second.access, third.refresh} {
		if strings.Contains(body, secret) {
			t.Fatal("a token in the device list")
		}
	}
	// 30 days after the revocation housekeeping removes it from the list.
	f.exec(`UPDATE devices SET created_at = now() - interval '61 days', access_expires_at = now() - interval '60 days', refresh_expires_at = now() - interval '1 second',
		revoked_at = now() - interval '31 days' WHERE id = $1`, second.id)
	if _, err := f.st.DeleteExpiredDeviceSignIns(context.Background()); err != nil {
		t.Fatal(err)
	}
	out = f.expect("GET", "/api/profile/devices", nil, 200)
	if got := fmt.Sprint(deviceIDs(t, out)); got != fmt.Sprint([]int64{first.id, third.id}) {
		t.Fatalf("after housekeeping: %s", got)
	}
}

// TestDeviceRevokeOwn: a user revokes an own device without a password;
// its tokens stop at once; another user's device, an unknown and a revoked
// one answer 404 and change nothing; the request needs the session's
// Origin like every change. Counter-proof: drop "d.user_id = @owner" from
// RevokeOwnedDevice: bob's device is revoked and the test fails.
func TestDeviceRevokeOwn(t *testing.T) {
	f, _ := newDeviceFixture(t)
	mine := f.newDevice()
	other := f.bobDevice()

	f.expect("DELETE", fmt.Sprintf("/api/profile/devices/%d", other.id), nil, 404)
	if st := f.keyStatus(other.access, "GET", "/api/status"); st != 200 {
		t.Fatalf("bob's device after alice's try: %d", st)
	}
	for _, p := range []string{"/api/profile/devices/0", "/api/profile/devices/x", "/api/profile/devices/99999"} {
		f.expect("DELETE", p, nil, 404)
	}
	// Without Origin the change is refused before anything happens.
	req, _ := http.NewRequest("DELETE", f.srv.URL+fmt.Sprintf("/api/profile/devices/%d", mine.id), http.NoBody)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("DELETE without Origin: %d", resp.StatusCode)
	}
	if st := f.keyStatus(mine.access, "GET", "/api/status"); st != 200 {
		t.Fatalf("device after the refused DELETE: %d", st)
	}

	f.expect("DELETE", fmt.Sprintf("/api/profile/devices/%d", mine.id), nil, 204)
	if st := f.keyStatus(mine.access, "GET", "/api/status"); st != 401 {
		t.Fatalf("access token after the revoke: %d", st)
	}
	f.oauthError(refreshForm(mine.refresh), "invalid_grant")
	f.expect("DELETE", fmt.Sprintf("/api/profile/devices/%d", mine.id), nil, 404)
	if n := f.count(`SELECT count(*) FROM devices d JOIN users u ON u.id = d.user_id
		WHERE d.id = $1 AND d.revoke_reason = 'user' AND d.revoked_by = u.id`, mine.id); n != 1 {
		t.Fatal("not revoked by the user with reason user")
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.revoke' AND actor = 'session' AND device_id IS NULL
		AND user_name = 'alice' AND target_type = 'user' AND target_name = 'alice'
		AND details->>'reason' = 'user' AND (details->>'device_id')::bigint = $1 AND details->>'device_name' = 'Office Mac'`, mine.id); n != 1 {
		t.Fatalf("device.revoke entries: %d", n)
	}
	if n := f.count(`SELECT count(*) FROM devices WHERE id = $1 AND revoked_at IS NULL`, other.id); n != 1 {
		t.Fatal("bob's device was revoked")
	}
}

// adminFixture adds the admin root, logged in in a browser of its own.
func (f *authFixture) adminFixture() *authFixture {
	f.t.Helper()
	f.addUser("root", keyPassword, true)
	admin := f.as()
	admin.loginOK("root", keyPassword)
	return admin
}

// TestDeviceAdminListAndRevoke: an admin lists another user's devices and
// revokes one of them; a member gets 403 before any lookup (also for an
// unknown name), an admin 403 for the own user and 404 for an unknown
// one; a device of another user than the one named answers 404.
// Counter-proofs: skip pathUser in handleListUserDevices (list the
// session user's devices): the admin's list of alice is empty; drop
// "d.user_id = @owner" from RevokeOwnedDevice: bob's device is revoked
// through alice's path.
func TestDeviceAdminListAndRevoke(t *testing.T) {
	f, _ := newDeviceFixture(t)
	mine := f.newDevice()
	other := f.bobDevice()
	admin := f.adminFixture()

	out := admin.expect("GET", "/api/users/alice/devices", nil, 200)
	if _, ok := out["max"]; ok {
		t.Errorf("max in the admin's list: %v", out)
	}
	if got := fmt.Sprint(deviceIDs(t, out)); got != fmt.Sprint([]int64{mine.id}) {
		t.Fatalf("alice's devices: %s", got)
	}
	admin.expect("GET", "/api/users/nobody/devices", nil, 404)
	admin.expect("GET", "/api/users/root/devices", nil, 403)
	// alice is a member: 403 for any name, before the lookup.
	for _, p := range []string{"/api/users/bob/devices", "/api/users/nobody/devices"} {
		f.expect("GET", p, nil, 403)
	}
	f.expect("DELETE", fmt.Sprintf("/api/users/bob/devices/%d", other.id), nil, 403)
	f.expect("DELETE", "/api/users/bob/devices", nil, 403)
	if st := f.keyStatus(other.access, "GET", "/api/status"); st != 200 {
		t.Fatalf("bob's device after the member's tries: %d", st)
	}

	admin.expect("DELETE", fmt.Sprintf("/api/users/alice/devices/%d", other.id), nil, 404)
	if st := f.keyStatus(other.access, "GET", "/api/status"); st != 200 {
		t.Fatalf("bob's device after a revoke under alice's name: %d", st)
	}
	admin.expect("DELETE", fmt.Sprintf("/api/users/alice/devices/%d", mine.id), nil, 204)
	if st := f.keyStatus(mine.access, "GET", "/api/status"); st != 401 {
		t.Fatalf("alice's device after the admin's revoke: %d", st)
	}
	admin.expect("DELETE", fmt.Sprintf("/api/users/alice/devices/%d", mine.id), nil, 404)
	if n := f.count(`SELECT count(*) FROM devices d JOIN users a ON a.id = d.revoked_by
		WHERE d.id = $1 AND d.revoke_reason = 'admin' AND a.name = 'root'`, mine.id); n != 1 {
		t.Fatal("not revoked by root with reason admin")
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.revoke' AND user_name = 'root' AND target_name = 'alice'
		AND details->>'reason' = 'admin' AND (details->>'device_id')::bigint = $1`, mine.id); n != 1 {
		t.Fatalf("device.revoke entries: %d", n)
	}
	out = admin.expect("GET", "/api/users/alice/devices", nil, 200)
	if d := devicesOf(t, out); len(d) != 1 || d[0]["state"] != "revoked" || d[0]["revokedAt"] == nil {
		t.Fatalf("after the revoke: %v", d)
	}
}

// TestDeviceAdminRevokeAll (delta note N2): "revoke all" signs out every
// device of the user and cancels a sign-in confirmed in the browser but
// not yet exchanged, so the app's exchange afterwards fails and makes no
// device; other users' devices stay. Positive control: a sign-in confirmed
// after the revoke-all completes. Counter-proof: skip
// DeleteUnexchangedDeviceAuthorizations in revokeUserDevices: the pending
// code is exchanged (200) and the test fails.
func TestDeviceAdminRevokeAll(t *testing.T) {
	f, _ := newDeviceFixture(t)
	a, b := f.newDevice(), f.newDevice()
	pending := f.confirmDevice(nil)
	other := f.bobDevice()
	admin := f.adminFixture()

	out := admin.expect("DELETE", "/api/users/alice/devices", nil, 200)
	if out["revoked"] != float64(2) {
		t.Fatalf("revoke all: %v", out)
	}
	for _, tok := range []tokens{a, b} {
		if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 401 {
			t.Fatalf("device %d after revoke all: %d", tok.id, st)
		}
	}
	f.oauthError(codeForm(pending), "invalid_grant")
	if n := f.count(`SELECT count(*) FROM devices d JOIN users u ON u.id = d.user_id WHERE u.name = 'alice' AND d.revoked_at IS NULL`); n != 0 {
		t.Fatalf("%d active devices of alice after revoke all and the exchange", n)
	}
	if n := f.count(`SELECT count(*) FROM devices WHERE revoke_reason = 'admin'`); n != 2 {
		t.Fatalf("%d devices revoked with reason admin", n)
	}
	if st := f.keyStatus(other.access, "GET", "/api/status"); st != 200 {
		t.Fatalf("bob's device after alice's revoke all: %d", st)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.revoke' AND user_name = 'root' AND target_name = 'alice'
		AND details->>'reason' = 'admin' AND (details->>'devices_revoked')::int = 2
		AND (details->>$1)::int = 1`, store.DetailDeviceSignInsCancelled); n != 1 {
		t.Fatalf("revoke-all entries: %d", n)
	}
	// Positive control: the revoke-all ended what was there, not alice's
	// right to sign in again.
	f.grant(codeForm(f.confirmDevice(nil)))
	// Nothing left to revoke: 0, and the entry still says so.
	f.exec(`UPDATE devices SET revoked_at = now(), revoke_reason = 'user' WHERE revoked_at IS NULL AND user_id = (SELECT id FROM users WHERE name = 'alice')`)
	if out := admin.expect("DELETE", "/api/users/alice/devices", nil, 200); out["revoked"] != float64(0) {
		t.Fatalf("second revoke all: %v", out)
	}
}

// TestDeviceRevokeOwnLockOrder (review of #195, B1): an own revoke takes
// the owner's row before the device row, as every hook that signs the
// user's devices out. The test runs the two statements of
// revokeUserDevices on a connection of its own (the user row FOR UPDATE,
// then the devices), sends the own revoke between them and waits until it
// waits for a lock. The hook then completes, and the own revoke finds the
// device revoked (404). Counter-proof: drop the lockUser of RevokeDevice:
// the revoke locks the device row and waits for the user row through the
// foreign key of revoked_by, PostgreSQL ends the deadlock, and one side
// fails (the hook's UPDATE or a 500).
func TestDeviceRevokeOwnLockOrder(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok := f.newDevice()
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
	done := make(chan int, 1)
	go func() {
		resp, _ := f.do("DELETE", fmt.Sprintf("/api/profile/devices/%d", tok.id), nil)
		done <- resp.StatusCode
	}()
	waitForLockWaitWeb(t, f)
	if _, err := tx.Exec(ctx, `UPDATE devices SET revoked_at = now(), revoke_reason = 'password_change'
		WHERE user_id = (SELECT id FROM users WHERE name = 'alice') AND revoked_at IS NULL`); err != nil {
		t.Fatalf("the hook's update of the devices: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if st := recv(t, done, "the own revoke"); st != http.StatusNotFound {
		t.Fatalf("the own revoke answered %d, want 404 (the hook revoked first)", st)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.revoke'`); n != 0 {
		t.Fatalf("%d device.revoke entries, want none", n)
	}
}

// TestDeviceAdminRevokeAllDuringAdminLock (pklnx/archivum#199): an admin's
// revoke-all of alice while another admin's lock, removal or role change
// of alice holds the admins' rows (keepAnAdmin's statement, on a
// connection of its own) and then locks alice. The revoke-all locks its
// admin's row (KEY SHARE, the lock its revoked_by takes) before alice's,
// so it waits for the admins' rows holding nothing, and both complete.
// Counter-proof: lockOwnerAndActor without the actor's lock (the order
// before #199): the revoke-all holds alice and waits for its admin's row
// through the foreign key, PostgreSQL ends the deadlock, and one side
// fails (the raw lock of alice or a 500).
func TestDeviceAdminRevokeAllDuringAdminLock(t *testing.T) {
	f, _ := newDeviceFixture(t)
	f.newDevice()
	admin := f.adminFixture()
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
	if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE is_admin AND locked_at IS NULL ORDER BY id FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		status int
		out    map[string]any
	}
	done := make(chan result, 1)
	go func() {
		resp, out := admin.do("DELETE", "/api/users/alice/devices", nil)
		done <- result{resp.StatusCode, out}
	}()
	waitForLockWaitWeb(t, f)
	if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE name = 'alice' FOR UPDATE`); err != nil {
		t.Fatalf("the raw lock of alice: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := recv(t, done, "the revoke-all"); r.status != 200 || r.out["revoked"] != float64(1) {
		t.Fatalf("revoke-all %d %v, want 200 with revoked 1", r.status, r.out)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.revoke'`); n != 1 {
		t.Fatalf("%d device.revoke entries, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.revoke' AND details->>'devices_revoked' = '1'`); n != 1 {
		t.Fatal("the device.revoke entry does not count 1 device")
	}
}

// TestDeviceAdminRevokeAllDuringExchange (review of #195, N1): an admin's
// revoke-all waits for a code exchange that holds the user row, then
// signs out the device the exchange made. Counter-proof: drop the
// lockUser of revokeUserDevices: the revoke-all does not wait, revokes
// nothing ({"revoked": 0}) and the new device stays active.
func TestDeviceAdminRevokeAllDuringExchange(t *testing.T) {
	f, _ := newDeviceFixture(t)
	admin := f.adminFixture()
	code := f.confirmDevice(nil)
	held, release := make(chan struct{}), releaser(t)
	var once sync.Once
	f.server.beforeDeviceCreate = func() {
		once.Do(func() {
			close(held)
			<-release.c
		})
	}
	type result struct {
		status int
		out    map[string]any
	}
	ex, rev := make(chan result, 1), make(chan result, 1)
	go func() {
		resp, out := f.formRequest(deviceTokenPath, codeForm(code), nil)
		ex <- result{resp.StatusCode, out}
	}()
	recv(t, held, "the exchange holds the user row")
	go func() {
		resp, out := admin.do("DELETE", "/api/users/alice/devices", nil)
		rev <- result{resp.StatusCode, out}
	}()
	waitForLockWaitWeb(t, f)
	release.open()
	re, rr := recv(t, ex, "the exchange"), recv(t, rev, "the revoke-all")
	if re.status != 200 || rr.status != 200 || rr.out["revoked"] != float64(1) {
		t.Fatalf("exchange %d %v, revoke-all %d %v", re.status, re.out, rr.status, rr.out)
	}
	if st := f.keyStatus(re.out["access_token"].(string), "GET", "/api/status"); st != 401 {
		t.Fatalf("the new device after the revoke-all: %d", st)
	}
	f.oauthError(refreshForm(re.out["refresh_token"].(string)), "invalid_grant")
}
