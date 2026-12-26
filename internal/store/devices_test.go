package store_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

func randomHash(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

const testChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"

// testSession stores a session of userID and returns its hash.
func testSession(t *testing.T, st *store.Store, userID int64) []byte {
	t.Helper()
	h := randomHash(t)
	if err := st.CreateSession(context.Background(), h, userID, time.Now().Add(time.Hour), "test"); err != nil {
		t.Fatal(err)
	}
	return h
}

// confirm stores a confirmed sign-in of userID with session and returns
// its code hash.
func confirm(t *testing.T, st *store.Store, userID int64, session []byte) []byte {
	t.Helper()
	code := randomHash(t)
	err := st.CreateDeviceAuthorization(context.Background(), userID, storetest.CredentialVersion(t, st, userID), store.NewDeviceAuthorization{
		CodeHash: code, Client: store.DeviceClientMac, Name: "Mac", Scopes: []string{"read", "sync"},
		RedirectURI: "http://127.0.0.1:5000/callback", CodeChallenge: testChallenge,
		SessionHash: session, IdleCutoff: time.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// exchange exchanges code with the right client, redirect and verifier.
func exchange(t *testing.T, st *store.Store, code []byte) *store.DeviceGrant {
	t.Helper()
	e := storetest.Entry(store.ActorSession, "device.sign_in")
	g, err := st.ExchangeDeviceCode(store.WithAudit(context.Background(), e), store.DeviceCodeExchange{
		CodeHash: code, Client: store.DeviceClientMac, RedirectURI: "http://127.0.0.1:5000/callback",
		Challenge: testChallenge, AccessHash: randomHash(t), RefreshHash: randomHash(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func count(t *testing.T, conn *pgx.Conn, q string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := conn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// TestDeviceMigration: 00056's checks hold, the audit checks are NOT VALID
// and stay so after Down, Down refuses while the log has a device's entry
// and works without one, and Up again restores the schema. Counter-proof:
// remove the DO block from Down: "down with a device entry" fails.
func TestDeviceMigration(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(what, q string, args ...any) {
		t.Helper()
		_, err := conn.Exec(ctx, q, args...)
		if state, _ := store.SQLState(err); state != "23514" {
			t.Errorf("%s: %v", what, err)
		}
	}
	accepted := func(what, q string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, q, args...); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	insertDevice := `INSERT INTO devices (user_id, client, name, scopes, access_hash, access_expires_at, refresh_expires_at)
		VALUES ($1, $2, $3, $4::text[], $5, now() + interval '15 minutes', now() + interval '60 days')`
	accepted("a device", insertDevice, alice.ID, "archivum-mac", "Mac", "{read,sync,annotate}", randomHash(t))
	refused("unknown client", insertDevice, alice.ID, "curl", "Mac", "{read}", randomHash(t))
	refused("metrics scope", insertDevice, alice.ID, "archivum-mac", "Mac", "{read,metrics}", randomHash(t))
	refused("no scope", insertDevice, alice.ID, "archivum-mac", "Mac", "{}", randomHash(t))
	refused("empty name", insertDevice, alice.ID, "archivum-mac", "", "{read}", randomHash(t))
	refused("long name", insertDevice, alice.ID, "archivum-mac", strings.Repeat("x", 65), "{read}", randomHash(t))
	refused("short hash", insertDevice, alice.ID, "archivum-mac", "Mac", "{read}", make([]byte, 31))
	refused("revoked without reason", `UPDATE devices SET revoked_at = now()`)
	refused("unknown reason", `UPDATE devices SET revoked_at = now(), revoke_reason = 'x'`)
	accepted("2fa_disable", `UPDATE devices SET revoked_at = now(), revoke_reason = '2fa_disable'`)

	var deviceID int64
	if err := conn.QueryRow(ctx, `SELECT id FROM devices`).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	insertToken := `INSERT INTO device_refresh_tokens (hash, device_id, expires_at) VALUES ($1, $2, now() + interval '60 days')`
	accepted("a refresh token", insertToken, randomHash(t), deviceID)
	if _, err := conn.Exec(ctx, insertToken, randomHash(t), deviceID); err == nil {
		t.Error("two current refresh tokens of one device")
	}
	accepted("rotate", `UPDATE device_refresh_tokens SET rotated_at = now()`)
	accepted("a new current one", insertToken, randomHash(t), deviceID)

	insertAuth := `INSERT INTO device_authorizations (code_hash, user_id, client, name, scopes, redirect_uri, code_challenge, expires_at)
		VALUES ($1, $2, 'archivum-mac', 'Mac', '{read}', $3, $4, now() + $5::interval)`
	accepted("an authorization", insertAuth, randomHash(t), alice.ID, "http://127.0.0.1:5/callback", testChallenge, "60 seconds")
	refused("too long", insertAuth, randomHash(t), alice.ID, "http://127.0.0.1:5/callback", testChallenge, "3 minutes")
	refused("bad challenge", insertAuth, randomHash(t), alice.ID, "http://127.0.0.1:5/callback", testChallenge[:42]+"+", "60 seconds")
	refused("long redirect", insertAuth, randomHash(t), alice.ID, "http://127.0.0.1:5/"+strings.Repeat("c", 60), testChallenge, "60 seconds")

	insertCeremony := `INSERT INTO webauthn_ceremonies (id, kind, user_id, name, data, expires_at) VALUES ($1, $2, $3, $4, '{}', now() + interval '5 minutes')`
	accepted("a stepup ceremony", insertCeremony, randomHash(t), "stepup", alice.ID, nil)
	refused("stepup without user", insertCeremony, randomHash(t), "stepup", nil, nil)
	refused("stepup with name", insertCeremony, randomHash(t), "stepup", alice.ID, "x")
	refused("unknown kind", insertCeremony, randomHash(t), "other", alice.ID, nil)

	insertAudit := `INSERT INTO audit_log (actor, user_id, device_id, device_name, action, details) VALUES ($1, $2, $3, $4, 'device.sign_in', '{}')`
	refused("device without id", insertAudit, "device", alice.ID, nil, "Mac")
	refused("session with device id", insertAudit, "session", alice.ID, deviceID, nil)
	refused("session with device name", insertAudit, "session", alice.ID, nil, "Mac")
	refused("unknown actor", insertAudit, "robot", alice.ID, nil, nil)
	notValid := func(when string) {
		t.Helper()
		if n := count(t, conn, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'audit_log'::regclass
			AND conname IN ('audit_log_actor_check', 'audit_log_device_check', 'audit_log_device_name_check') AND NOT convalidated`); n != 3 {
			t.Fatalf("%s: %d NOT VALID audit checks, want 3", when, n)
		}
	}
	notValid("after Up")

	// Down refuses while the log has a device's entry; the refused Down
	// changes nothing.
	accepted("a device entry", insertAudit, "device", alice.ID, deviceID, "Mac")
	storetest.DownAbove(t, st, 56)
	if m, err := st.MigrateDown(ctx); err == nil || !strings.Contains(err.Error(), "entries of devices") {
		t.Fatalf("down with a device entry: %s %v", m, err)
	}
	if n := count(t, conn, `SELECT count(*) FROM devices`); n != 1 {
		t.Fatalf("the refused down dropped devices: %d", n)
	}

	// On a log without device entries Down works and restores the old
	// checks, the actor check NOT VALID.
	st2, url2 := storetest.NewWithURL(t)
	conn2 := connect(t, url2)
	bob, err := st2.CreateUser(ctx, "bob", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn2.Exec(ctx, insertCeremony, randomHash(t), "stepup", bob.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := conn2.Exec(ctx, insertDevice, bob.ID, "archivum-mac", "Mac", "{read}", randomHash(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn2.Exec(ctx, `INSERT INTO audit_log (actor, user_id, action, details) VALUES ('session', $1, 'auth.login', '{}')`, bob.ID); err != nil {
		t.Fatal(err)
	}
	migrateDownTo(t, st2, "00056_device_tokens")
	if n := count(t, conn2, `SELECT count(*) FROM pg_class WHERE relname IN ('devices', 'device_refresh_tokens', 'device_authorizations')`); n != 0 {
		t.Fatalf("%d device tables left", n)
	}
	if n := count(t, conn2, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'audit_log' AND column_name LIKE 'device_%'`); n != 0 {
		t.Fatalf("%d device columns left", n)
	}
	if n := count(t, conn2, `SELECT count(*) FROM webauthn_ceremonies`); n != 0 {
		t.Fatalf("stepup ceremonies left: %d", n)
	}
	if n := count(t, conn2, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'audit_log'::regclass
		AND conname = 'audit_log_actor_check' AND NOT convalidated`); n != 1 {
		t.Fatal("the restored actor check is validated (a scan of the log)")
	}
	if _, err := conn2.Exec(ctx, `INSERT INTO audit_log (actor, user_id, action, details) VALUES ('device', $1, 'auth.login', '{}')`, bob.ID); err == nil {
		t.Fatal("the old actor check accepted device")
	}
	if _, err := conn2.Exec(ctx, insertCeremony, randomHash(t), "stepup", bob.ID, nil); err == nil {
		t.Fatal("the old kind check accepted stepup")
	}
	if _, err := st2.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	notValidOn := count(t, conn2, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'audit_log'::regclass
		AND conname IN ('audit_log_actor_check', 'audit_log_device_check', 'audit_log_device_name_check') AND NOT convalidated`)
	if notValidOn != 3 {
		t.Fatalf("after Up again: %d NOT VALID audit checks", notValidOn)
	}
}

// TestDeviceCascade: removing a user removes their devices, refresh tokens
// and sign-ins, and user.remove counts the active devices. Counter-proof:
// drop ON DELETE CASCADE from devices.user_id: DeleteUser fails.
func TestDeviceCascade(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	sess := testSession(t, st, alice.ID)
	if g := exchange(t, st, confirm(t, st, alice.ID, sess)); g.Outcome != "" {
		t.Fatalf("exchange: %+v", g)
	}
	confirm(t, st, alice.ID, sess)
	e := storetest.Entry(store.ActorCLI, "user.remove")
	if err := st.DeleteUser(store.WithAudit(ctx, e), alice.ID); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"devices", "device_refresh_tokens", "device_authorizations"} {
		if n := count(t, conn, "SELECT count(*) FROM "+table); n != 0 {
			t.Errorf("%s: %d rows left", table, n)
		}
	}
	if n := count(t, conn, `SELECT count(*) FROM audit_log WHERE action = 'user.remove' AND details->>'devices_removed' = '1'`); n != 1 {
		t.Fatal("user.remove without devices_removed: 1")
	}
}

// TestRevokeUserDevicesHelper: the helper revokes the active devices with
// its reason and by, deletes the unexchanged sign-ins (unused and used up
// alike), keeps the exchanged one, leaves other users alone and writes its
// counts. Counter-proof: delete only used_at IS NULL rows in
// DeleteUnexchangedDeviceAuthorizations: "used up" stays and the count is 1.
func TestRevokeUserDevicesHelper(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, _ := st.CreateUser(ctx, "alice", "h", false)
	bob, _ := st.CreateUser(ctx, "bob", "h", false)
	admin, _ := st.CreateUser(ctx, "admin", "h", true)
	sa, sb := testSession(t, st, alice.ID), testSession(t, st, bob.ID)
	exchanged := confirm(t, st, alice.ID, sa)
	g := exchange(t, st, exchanged)
	if g.Outcome != "" {
		t.Fatal(g.Outcome)
	}
	open := confirm(t, st, alice.ID, sa)
	usedUp := confirm(t, st, alice.ID, sa)
	if _, err := conn.Exec(ctx, `UPDATE device_authorizations SET used_at = now() WHERE code_hash = $1`, usedUp); err != nil {
		t.Fatal(err)
	}
	exchange(t, st, confirm(t, st, bob.ID, sb))
	bobOpen := confirm(t, st, bob.ID, sb)

	e := storetest.Entry(store.ActorSession, "user.passkeys_removed")
	e.SetUser(admin.ID, "admin")
	n, err := st.RevokeUserDevices(store.WithAudit(ctx, e), alice.ID, &admin.ID, store.DeviceRevokedByAdmin)
	if err != nil || n != 1 {
		t.Fatalf("revoked %d %v", n, err)
	}
	if e.Details["devices_revoked"] != int64(1) || e.Details[store.DetailDeviceSignInsCancelled] != int64(2) {
		t.Fatalf("details %v", e.Details)
	}
	var reason string
	var by *int64
	if err := conn.QueryRow(ctx, `SELECT revoke_reason, revoked_by FROM devices WHERE id = $1`, g.Device.ID).Scan(&reason, &by); err != nil {
		t.Fatal(err)
	}
	if reason != "admin" || by == nil || *by != admin.ID {
		t.Fatalf("reason %q by %v", reason, by)
	}
	for _, c := range []struct {
		what string
		hash []byte
		want int64
	}{{"exchanged", exchanged, 1}, {"open", open, 0}, {"used up", usedUp, 0}, {"bob's", bobOpen, 1}} {
		if got := count(t, conn, `SELECT count(*) FROM device_authorizations WHERE code_hash = $1`, c.hash); got != c.want {
			t.Errorf("%s: %d rows", c.what, got)
		}
	}
	if n := count(t, conn, `SELECT count(*) FROM devices WHERE user_id = $1 AND revoked_at IS NULL`, bob.ID); n != 1 {
		t.Fatal("bob's device was revoked")
	}
	// The exchanged code is still recognized: its reuse names the device,
	// which the hook revoked already, so it is refused as revoked
	// (device.code_reused is written only by a reuse that revokes).
	if r := exchange(t, st, exchanged); r.Outcome != store.DeviceRevoked || r.Device == nil || r.Device.ID != g.Device.ID {
		t.Fatalf("reuse after the hook: %q %+v", r.Outcome, r.Device)
	}
	// Nothing to cancel: no detail of cancelled sign-ins.
	e2 := storetest.Entry(store.ActorSession, "user.passkeys_removed")
	if _, err := st.RevokeUserDevices(store.WithAudit(ctx, e2), alice.ID, nil, store.DeviceRevokedByAdmin); err != nil {
		t.Fatal(err)
	}
	if _, ok := e2.Details[store.DetailDeviceSignInsCancelled]; ok || e2.Details["devices_revoked"] != int64(0) {
		t.Fatalf("details %v", e2.Details)
	}
}

// TestCreateDeviceAuthorizationRefusals: an auditor, a session that ended
// or went idle, the device limit and the open sign-in limit. Counter-proof:
// drop the idle cutoff from SessionOfUserExists: "idle session" stores a
// code.
func TestCreateDeviceAuthorizationRefusals(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, _ := st.CreateUser(ctx, "alice", "h", false)
	sess := testSession(t, st, alice.ID)
	create := func(session []byte, cutoff time.Time) error {
		return st.CreateDeviceAuthorization(ctx, alice.ID, storetest.CredentialVersion(t, st, alice.ID), store.NewDeviceAuthorization{
			CodeHash: randomHash(t), Client: store.DeviceClientMac, Name: "Mac", Scopes: []string{"read"},
			RedirectURI: "http://127.0.0.1:5000/callback", CodeChallenge: testChallenge,
			SessionHash: session, IdleCutoff: cutoff,
		})
	}
	if err := create(randomHash(t), time.Now().Add(-time.Hour)); !errors.Is(err, store.ErrSessionGone) {
		t.Fatalf("unknown session: %v", err)
	}
	if err := create(sess, time.Now().Add(time.Minute)); !errors.Is(err, store.ErrSessionGone) {
		t.Fatalf("idle session: %v", err)
	}
	for i := range store.MaxOpenDeviceSignIns {
		if err := create(sess, time.Now().Add(-time.Hour)); err != nil {
			t.Fatalf("sign-in %d: %v", i, err)
		}
	}
	if err := create(sess, time.Now().Add(-time.Hour)); !errors.Is(err, store.ErrDeviceSignInsOpen) {
		t.Fatalf("one more open sign-in: %v", err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM device_authorizations`); err != nil {
		t.Fatal(err)
	}
	for range store.MaxDevices {
		if _, err := conn.Exec(ctx, `INSERT INTO devices (user_id, client, name, scopes, access_hash, access_expires_at, refresh_expires_at)
			VALUES ($1, 'archivum-mac', 'Mac', '{read}', $2, now() + interval '1 minute', now() + interval '1 day')`, alice.ID, randomHash(t)); err != nil {
			t.Fatal(err)
		}
	}
	if err := create(sess, time.Now().Add(-time.Hour)); !errors.Is(err, store.ErrDeviceLimit) {
		t.Fatalf("device limit: %v", err)
	}
	aud, err := st.CreateUserInGroup(ctx, store.NewUser{Name: "aud", PasswordHash: "h", GroupID: alice.GroupID, Auditor: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDeviceAuthorization(ctx, aud.ID, storetest.CredentialVersion(t, st, aud.ID), store.NewDeviceAuthorization{
		CodeHash: randomHash(t), Client: store.DeviceClientMac, Name: "Mac", Scopes: []string{"read"},
		RedirectURI: "http://127.0.0.1:5000/callback", CodeChallenge: testChallenge,
		SessionHash: testSession(t, st, aud.ID), IdleCutoff: time.Now().Add(-time.Hour),
	}); !errors.Is(err, store.ErrAuditorDevice) {
		t.Fatalf("auditor: %v", err)
	}
}

// TestDeviceGrantEvent: grantEvent copies the device columns of a pending
// entry with actor device, so the extra entry passes audit_log_device_check.
// Counter-proof: drop the DeviceID/DeviceName copy in grantEvent: the
// write fails with ErrAuditUnavailable.
func TestDeviceGrantEvent(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	owner, err := st.CreateUser(ctx, "owner", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	e := store.TargetedEntry(store.ActorDevice, "auditor.revoke")
	id := int64(4711)
	e.SetUser(owner.ID, owner.Name)
	e.DeviceID, e.DeviceName = &id, "Mac"
	if err := st.GrantEventForTest(store.WithAudit(ctx, e), 1, owner.ID, owner.GroupID); err != nil {
		t.Fatal(err)
	}
	if n := count(t, conn, `SELECT count(*) FROM audit_log WHERE actor = 'device' AND device_id = 4711 AND device_name = 'Mac'`); n != 2 {
		t.Fatalf("device entries: %d, want 2", n)
	}
}

// TestDeviceTokenHashesOnly: the database never holds a token or code in
// plain text, only their hashes.
func TestDeviceTokenHashesOnly(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, _ := st.CreateUser(ctx, "alice", "h", false)
	code, codeHash, _ := auth.NewDeviceCode()
	access, ah, refresh, rh, _ := auth.NewDeviceTokens()
	if err := st.CreateDeviceAuthorization(ctx, alice.ID, storetest.CredentialVersion(t, st, alice.ID), store.NewDeviceAuthorization{
		CodeHash: codeHash, Client: store.DeviceClientMac, Name: "Mac", Scopes: []string{"read"},
		RedirectURI: "http://127.0.0.1:5000/callback", CodeChallenge: testChallenge,
		SessionHash: testSession(t, st, alice.ID), IdleCutoff: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	g, err := st.ExchangeDeviceCode(store.WithAudit(ctx, storetest.Entry(store.ActorSession, "device.sign_in")), store.DeviceCodeExchange{
		CodeHash: codeHash, Client: store.DeviceClientMac, RedirectURI: "http://127.0.0.1:5000/callback",
		Challenge: testChallenge, AccessHash: ah, RefreshHash: rh,
	})
	if err != nil || g.Outcome != "" {
		t.Fatalf("%+v %v", g, err)
	}
	var dump string
	if err := conn.QueryRow(ctx, `SELECT concat_ws('|',
		(SELECT string_agg(d::text, '|') FROM devices d),
		(SELECT string_agg(r::text, '|') FROM device_refresh_tokens r),
		(SELECT string_agg(a::text, '|') FROM device_authorizations a),
		(SELECT string_agg(l::text, '|') FROM audit_log l))`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{code, access, refresh, access[4:], refresh[4:]} {
		if strings.Contains(dump, secret) {
			t.Fatalf("plain token in the database: %q", secret[:6])
		}
	}
	if !bytes.Contains([]byte(dump), []byte(`\x`)) {
		t.Fatal("no hashes in the dump")
	}
}

// TestDeviceHooks: each change that must sign a user's devices out does,
// with its reason and revoker, cancels the confirmed sign-ins not yet
// exchanged, counts both on its own entry, and leaves another user's
// device alone. Counter-proof: drop the revokeUserDevices call of any one
// hook: that hook's case fails with "device not revoked".
func TestDeviceHooks(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, reason string
		byAdmin      bool
		run          func(st *store.Store, ctx context.Context, u *store.User, admin *store.User, keep []byte) error
	}{
		{"password reset", "password_reset", true, func(st *store.Store, ctx context.Context, u, admin *store.User, _ []byte) error {
			return st.SetUserPassword(ctx, u.ID, "h2", store.PasswordReset{By: &admin.ID})
		}},
		{"password reset by the CLI", "password_reset", false, func(st *store.Store, ctx context.Context, u, _ *store.User, _ []byte) error {
			return st.SetUserPassword(ctx, u.ID, "h2", store.PasswordReset{})
		}},
		{"own password", "password_change", false, func(st *store.Store, ctx context.Context, u, _ *store.User, keep []byte) error {
			return st.ChangeOwnPassword(ctx, u.ID, storetest.CredentialVersion(t, st, u.ID), "h2", keep)
		}},
		{"own passkey", "passkey_removed", false, func(st *store.Store, ctx context.Context, u, _ *store.User, keep []byte) error {
			pk, err := st.ListPasskeys(context.Background(), u.ID)
			if err != nil {
				return err
			}
			_, err = st.RemoveOwnPasskey(ctx, u.ID, pk[0].ID, keep)
			return err
		}},
		{"passkeys by an admin", "passkey_removed", true, func(st *store.Store, ctx context.Context, u, _ *store.User, _ []byte) error {
			_, err := st.RemovePasskeys(ctx, u.ID)
			return err
		}},
		{"2fa reset", "2fa_reset", true, func(st *store.Store, ctx context.Context, u, _ *store.User, _ []byte) error {
			return st.ResetTwoFactor(ctx, u.ID)
		}},
		{"own 2fa", "2fa_disable", false, func(st *store.Store, ctx context.Context, u, _ *store.User, keep []byte) error {
			cur, err := st.GetUserByID(context.Background(), u.ID)
			if err != nil {
				return err
			}
			return st.DisableOwnTwoFactor(ctx, u.ID, cur.TwoFactorVersion, keep)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, url := storetest.NewWithURL(t)
			conn := connect(t, url)
			admin, _ := st.CreateUser(ctx, "admin", "h", true)
			alice, _ := st.CreateUser(ctx, "alice", "h", false)
			bob, _ := st.CreateUser(ctx, "bob", "h", false)
			if err := registerFake(t, st, alice.ID, "key", "cred-a"); err != nil {
				t.Fatal(err)
			}
			keep := testSession(t, st, alice.ID)
			g := exchange(t, st, confirm(t, st, alice.ID, keep))
			open := confirm(t, st, alice.ID, keep)
			gb := exchange(t, st, confirm(t, st, bob.ID, testSession(t, st, bob.ID)))
			if g.Outcome != "" || gb.Outcome != "" {
				t.Fatal(g.Outcome, gb.Outcome)
			}
			e := storetest.Entry(store.ActorSession, "user.change")
			if c.byAdmin {
				e.SetUser(admin.ID, admin.Name)
			} else {
				e.SetUser(alice.ID, alice.Name)
			}
			if err := c.run(st, store.WithAudit(ctx, e), alice, admin, keep); err != nil {
				t.Fatal(err)
			}
			var reason *string
			var by *int64
			if err := conn.QueryRow(ctx, `SELECT revoke_reason, revoked_by FROM devices WHERE id = $1`, g.Device.ID).Scan(&reason, &by); err != nil {
				t.Fatal(err)
			}
			if reason == nil {
				t.Fatal("device not revoked")
			}
			if *reason != c.reason {
				t.Fatalf("reason %q, want %q", *reason, c.reason)
			}
			wantBy := alice.ID
			if c.byAdmin {
				wantBy = admin.ID
			}
			if c.name == "password reset by the CLI" {
				if by != nil {
					t.Fatalf("revoked by %d, want nobody", *by)
				}
			} else if by == nil || *by != wantBy {
				t.Fatalf("revoked by %v, want %d", by, wantBy)
			}
			if n := count(t, conn, `SELECT count(*) FROM device_authorizations WHERE code_hash = $1`, open); n != 0 {
				t.Fatal("the open sign-in survived")
			}
			if e.Details["devices_revoked"] != int64(1) || e.Details[store.DetailDeviceSignInsCancelled] != int64(1) {
				t.Fatalf("details %v", e.Details)
			}
			if n := count(t, conn, `SELECT count(*) FROM devices WHERE id = $1 AND revoked_at IS NULL`, gb.Device.ID); n != 1 {
				t.Fatal("bob's device was revoked")
			}
		})
	}
}

// TestDeviceHookBeforeExchange (delta note N1): a hook that holds the
// user's row while the app exchanges its code. The hook is held after its
// lockUser (a test transaction locks the device row it updates), the
// exchange waits for the user's row, then the hook commits: the exchange
// creates no device and the hook counts the cancelled sign-in. The reason
// on the refusal is not asserted (a race with the first lookup may give
// another refusal). Counter-proof: skip DeleteUnexchangedDeviceAuthorizations
// in revokeUserDevices: the exchange creates a second device.
func TestDeviceHookBeforeExchange(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn, holder := connect(t, url), connect(t, url)
	ctx := context.Background()
	alice, _ := st.CreateUser(ctx, "alice", "h", false)
	sess := testSession(t, st, alice.ID)
	g := exchange(t, st, confirm(t, st, alice.ID, sess))
	open := confirm(t, st, alice.ID, sess)

	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM devices WHERE id = $1 FOR UPDATE`, g.Device.ID); err != nil {
		t.Fatal(err)
	}
	e := storetest.Entry(store.ActorCLI, "user.password_reset")
	hookDone := make(chan error, 1)
	go func() {
		hookDone <- st.SetUserPassword(store.WithAudit(ctx, e), alice.ID, "h2", store.PasswordReset{})
	}()
	waitForLockWaits(t, conn, hookDone, 1)
	type result struct {
		g   *store.DeviceGrant
		err error
	}
	exDone, exErr := make(chan result, 1), make(chan error, 1)
	go func() {
		x, err := st.ExchangeDeviceCode(store.WithAudit(ctx, storetest.Entry(store.ActorSession, "device.sign_in")), store.DeviceCodeExchange{
			CodeHash: open, Client: store.DeviceClientMac, RedirectURI: "http://127.0.0.1:5000/callback",
			Challenge: testChallenge, AccessHash: randomHash(t), RefreshHash: randomHash(t),
		})
		exDone <- result{x, err}
		exErr <- err
	}()
	waitForLockWaits(t, conn, exErr, 2)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-hookDone; err != nil {
		t.Fatal(err)
	}
	r := <-exDone
	if r.err != nil || r.g.Outcome == "" || r.g.Device != nil {
		t.Fatalf("exchange: %+v %v", r.g, r.err)
	}
	if n := count(t, conn, `SELECT count(*) FROM devices`); n != 1 {
		t.Fatalf("%d devices", n)
	}
	if n := count(t, conn, `SELECT count(*) FROM device_authorizations WHERE code_hash = $1`, open); n != 0 {
		t.Fatal("the sign-in survived")
	}
	if e.Details[store.DetailDeviceSignInsCancelled] != int64(1) || e.Details["devices_revoked"] != int64(1) {
		t.Fatalf("details %v", e.Details)
	}
}

// TestDeviceExchangeBeforeHook: the exchange holds the user's row (its
// BeforeCreate hook starts a password reset and waits until it waits for
// the row); the reset then revokes the device the exchange just created.
// Counter-proof: take the user lock out of ExchangeDeviceCode: the reset
// does not wait and the new device stays active.
func TestDeviceExchangeBeforeHook(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, _ := st.CreateUser(ctx, "alice", "h", false)
	code := confirm(t, st, alice.ID, testSession(t, st, alice.ID))
	e := storetest.Entry(store.ActorCLI, "user.password_reset")
	hookDone := make(chan error, 1)
	g, err := st.ExchangeDeviceCode(store.WithAudit(ctx, storetest.Entry(store.ActorSession, "device.sign_in")), store.DeviceCodeExchange{
		CodeHash: code, Client: store.DeviceClientMac, RedirectURI: "http://127.0.0.1:5000/callback",
		Challenge: testChallenge, AccessHash: randomHash(t), RefreshHash: randomHash(t),
		BeforeCreate: func() {
			go func() {
				hookDone <- st.SetUserPassword(store.WithAudit(ctx, e), alice.ID, "h2", store.PasswordReset{})
			}()
			waitForLockWait(t, conn, hookDone)
		},
	})
	if err != nil || g.Outcome != "" {
		t.Fatalf("%+v %v", g, err)
	}
	if err := <-hookDone; err != nil {
		t.Fatal(err)
	}
	if n := count(t, conn, `SELECT count(*) FROM devices WHERE id = $1 AND revoke_reason = 'password_reset'`, g.Device.ID); n != 1 {
		t.Fatal("the new device stays active")
	}
	if e.Details["devices_revoked"] != int64(1) {
		t.Fatalf("details %v", e.Details)
	}
}

// TestDeviceExchangeAndRefresh: the outcomes of the store's code exchange
// and refresh, with the database clock moved by backdating rows.
// Counter-proofs: compare the challenge with != removed (always equal):
// "wrong verifier" issues tokens; drop the rotated_at check in
// RefreshDevice: "old token again" rotates instead of revoking.
func TestDeviceExchangeAndRefresh(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, _ := st.CreateUser(ctx, "alice", "h", false)
	sess := testSession(t, st, alice.ID)
	try := func(code []byte, change func(*store.DeviceCodeExchange)) *store.DeviceGrant {
		t.Helper()
		x := store.DeviceCodeExchange{
			CodeHash: code, Client: store.DeviceClientMac, RedirectURI: "http://127.0.0.1:5000/callback",
			Challenge: testChallenge, AccessHash: randomHash(t), RefreshHash: randomHash(t),
		}
		if change != nil {
			change(&x)
		}
		g, err := st.ExchangeDeviceCode(store.WithAudit(ctx, storetest.Entry(store.ActorSession, "device.sign_in")), x)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	for name, change := range map[string]func(*store.DeviceCodeExchange){
		"wrong verifier": func(x *store.DeviceCodeExchange) { x.Challenge = testChallenge[:42] + "N" },
		"wrong redirect": func(x *store.DeviceCodeExchange) { x.RedirectURI = "http://127.0.0.1:5001/callback" },
		"wrong client":   func(x *store.DeviceCodeExchange) { x.Client = store.DeviceClientWindows },
	} {
		code := confirm(t, st, alice.ID, sess)
		if g := try(code, change); g.Outcome != store.DeviceInvalid || g.Device != nil {
			t.Errorf("%s: %+v", name, g)
		}
		// The code is used up by the failed attempt.
		if g := try(code, nil); g.Outcome != store.DeviceInvalid {
			t.Errorf("%s, then right: %+v", name, g)
		}
	}
	if g := try(randomHash(t), nil); g.Outcome != store.DeviceUnknown {
		t.Errorf("unknown code: %+v", g)
	}
	late := confirm(t, st, alice.ID, sess)
	if _, err := conn.Exec(ctx, `UPDATE device_authorizations SET created_at = created_at - interval '61 seconds', expires_at = expires_at - interval '61 seconds' WHERE code_hash = $1`, late); err != nil {
		t.Fatal(err)
	}
	if g := try(late, nil); g.Outcome != store.DeviceCodeExpired {
		t.Errorf("expired code: %+v", g)
	}

	refresh := randomHash(t)
	code := confirm(t, st, alice.ID, sess)
	g := try(code, func(x *store.DeviceCodeExchange) { x.RefreshHash = refresh })
	if g.Outcome != "" {
		t.Fatal(g.Outcome)
	}
	if again := try(code, nil); again.Outcome != store.DeviceReused {
		t.Fatalf("code again: %+v", again)
	}
	if n := count(t, conn, `SELECT count(*) FROM devices WHERE id = $1 AND revoke_reason = 'code_reuse'`, g.Device.ID); n != 1 {
		t.Fatal("the code's reuse did not revoke the device")
	}

	do := func(hash []byte) (*store.DeviceGrant, []byte) {
		t.Helper()
		next := randomHash(t)
		r, err := st.RefreshDevice(store.WithAudit(ctx, storetest.Entry(store.ActorSession, "device.refresh_reused")), store.DeviceRefresh{
			RefreshHash: hash, Client: store.DeviceClientMac, NewAccessHash: randomHash(t), NewRefreshHash: next,
			Allow: func(int64) (bool, time.Duration) { return true, 0 },
		})
		if err != nil {
			t.Fatal(err)
		}
		return r, next
	}
	if r, _ := do(refresh); r.Outcome != store.DeviceRevoked {
		t.Fatalf("refresh of a revoked device: %+v", r)
	}
	code = confirm(t, st, alice.ID, sess)
	first := randomHash(t)
	g = try(code, func(x *store.DeviceCodeExchange) { x.RefreshHash = first })
	second, cur := do(first)
	if second.Outcome != "" {
		t.Fatalf("first refresh: %+v", second)
	}
	// The new pair is used, so the old token is no lost answer (#283).
	if r, _ := do(cur); r.Outcome != "" {
		t.Fatalf("second refresh: %+v", r)
	}
	if r, _ := do(first); r.Outcome != store.DeviceReused {
		t.Fatalf("old token again: %+v", r)
	}
	if n := count(t, conn, `SELECT count(*) FROM devices WHERE id = $1 AND revoke_reason = 'refresh_reuse'`, g.Device.ID); n != 1 {
		t.Fatal("the reuse did not revoke the device")
	}
	if n := count(t, conn, `SELECT count(*) FROM audit_log WHERE action = 'device.refresh_reused' AND actor = 'device' AND device_id = $1`, g.Device.ID); n != 1 {
		t.Fatal("no device.refresh_reused entry")
	}

	code = confirm(t, st, alice.ID, sess)
	tok := randomHash(t)
	try(code, func(x *store.DeviceCodeExchange) { x.RefreshHash = tok })
	if _, err := conn.Exec(ctx, `UPDATE device_refresh_tokens SET created_at = created_at - interval '61 days', expires_at = expires_at - interval '61 days' WHERE hash = $1`, tok); err != nil {
		t.Fatal(err)
	}
	if r, _ := do(tok); r.Outcome != store.DeviceCodeExpired {
		t.Fatalf("expired refresh token: %+v", r)
	}
	if r, _ := do(randomHash(t)); r.Outcome != store.DeviceUnknown {
		t.Fatalf("unknown refresh token: %+v", r)
	}
}

// TestDeleteExpiredDeviceSignIns: housekeeping deletes sign-ins and
// refresh tokens past their expiry, devices expired more than 30 days ago
// and devices revoked more than 30 days ago whose refresh token expired too
// (their refresh rows by cascade); everything younger stays. The database clock decides, so rows are backdated. Counter-proof:
// delete devices revoked more than 3 days ago: the device revoked 29 days
// ago is gone.
func TestDeleteExpiredDeviceSignIns(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	alice, err := st.CreateUser(ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	sess := testSession(t, st, alice.ID)
	devices := make([]int64, 4)
	for i := range devices {
		g := exchange(t, st, confirm(t, st, alice.ID, sess))
		if g.Outcome != "" {
			t.Fatalf("exchange: %+v", g)
		}
		devices[i] = g.Device.ID
	}
	open := confirm(t, st, alice.ID, sess)
	late := confirm(t, st, alice.ID, sess)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// devices[0] revoked 31 days ago and expired, [1] revoked 29 days ago
	// and expired, [2] expired 31
	// days ago, [3] active with one refresh token past its expiry.
	exec(`UPDATE devices SET revoked_at = now() - interval '31 days', revoke_reason = 'device' WHERE id = $1`, devices[0])
	exec(`UPDATE devices SET revoked_at = now() - interval '29 days', revoke_reason = 'device' WHERE id = $1`, devices[1])
	exec(`UPDATE devices SET created_at = now() - interval '61 days', access_expires_at = now() - interval '60 days',
		refresh_expires_at = now() - interval '1 day' WHERE id = ANY($1)`, []int64{devices[0], devices[1]})
	exec(`UPDATE devices SET created_at = now() - interval '100 days', access_expires_at = now() - interval '91 days',
		refresh_expires_at = now() - interval '31 days' WHERE id = $1`, devices[2])
	exec(`UPDATE device_refresh_tokens SET created_at = now() - interval '61 days', expires_at = now() - interval '1 second' WHERE device_id = $1`, devices[3])
	exec(`UPDATE device_authorizations SET created_at = now() - interval '61 seconds', expires_at = now() - interval '1 second' WHERE code_hash = $1`, late)

	n, err := st.DeleteExpiredDeviceSignIns(ctx)
	if err != nil || n != 2 {
		t.Fatalf("deleted %d devices: %v", n, err)
	}
	for _, c := range []struct {
		q    string
		args []any
		want int64
	}{
		{`SELECT count(*) FROM devices WHERE id = ANY($1)`, []any{[]int64{devices[0], devices[2]}}, 0},
		{`SELECT count(*) FROM devices WHERE id = ANY($1)`, []any{[]int64{devices[1], devices[3]}}, 2},
		{`SELECT count(*) FROM device_refresh_tokens WHERE device_id = ANY($1)`, []any{[]int64{devices[0], devices[2], devices[3]}}, 0},
		{`SELECT count(*) FROM device_refresh_tokens WHERE device_id = $1`, []any{devices[1]}, 1},
		{`SELECT count(*) FROM device_authorizations WHERE code_hash = $1`, []any{late}, 0},
		{`SELECT count(*) FROM device_authorizations WHERE code_hash = $1`, []any{open}, 1},
	} {
		if got := count(t, conn, c.q, c.args...); got != c.want {
			t.Errorf("%s %v: %d, want %d", c.q, c.args, got, c.want)
		}
	}
}
