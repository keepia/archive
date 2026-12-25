package web

import (
	"context"
	"net/http"
	"testing"

	"github.com/pklnx/archivum/internal/store"
)

// encryptionFixture: a member "olga" (password only) with the IMAP
// account "mail" on a store of her own, shared with the member "sven"; an
// admin "adam" with 2FA; a member "kim" in the deduplicating group "Dedup"
// with "kims" on the group's store. Content key 1 is live and encryption
// at rest is recorded on.
type encryptionFixture struct {
	*authFixture
	olga, sven, adam, kim *store.User
	mail, kims            *store.Account
	dedup                 *store.Group
}

func newEncryptionFixture(t *testing.T) *encryptionFixture {
	t.Helper()
	return newEncryptionFixtureOn(t, newAuthFixture(t))
}

func newEncryptionFixtureOn(t *testing.T, f *authFixture) *encryptionFixture {
	t.Helper()
	x := &encryptionFixture{authFixture: f}
	ctx := context.Background()
	x.olga = f.addUser("olga", keyPassword, false)
	x.sven = f.addUser("sven", keyPassword, false)
	x.adam = f.addUser("adam", keyPassword, true)
	var err error
	if x.dedup, err = f.st.CreateGroupWith(ctx, "Dedup", true); err != nil {
		t.Fatal(err)
	}
	h, err := cheapHasher.Hash(ctx, keyPassword)
	if err != nil {
		t.Fatal(err)
	}
	if x.kim, err = f.st.CreateUserInGroup(ctx, store.NewUser{Name: "kim", PasswordHash: h, GroupID: x.dedup.ID}); err != nil {
		t.Fatal(err)
	}
	x.mail = f.imapAccount("mail", x.olga)
	x.kims = f.imapAccount("kims", x.kim)
	if _, err := f.st.ShareAccount(ctx, x.mail.Ref(), x.sven.ID); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (1, 1, $1)`, make([]byte, 60))
	f.exec(`INSERT INTO blob_encryption (state, generation, keyring, keyring_id, keyring_generation, current_key)
		VALUES ('on', 1, '\x00', repeat('0', 32), 1, 1)`)
	return x
}

// state reads an account's content encryption.
func (x *encryptionFixture) state(a *store.Account) string {
	x.t.Helper()
	st, err := x.st.AccountContentState(context.Background(), a.ID)
	if err != nil {
		x.t.Fatal(err)
	}
	return st.State
}

// browser logs name in with a cookie jar of its own.
func (x *encryptionFixture) browser(name string) *authFixture {
	x.t.Helper()
	b := x.as()
	b.loginOK(name, keyPassword)
	return b
}

// TestAccountEncryptionSwitchTwoFactor (#22, part 3b; plan section 13): an
// owner with 2FA (adam, on his own account) switches off only with his
// password and a code: without a code and with a wrong code it answers
// 401 with the second factor's error and the account stays on; with the
// code it switches off. Counter-proof: let the off branch check only the
// password (checkOwnLogin with the TwoFactorEnabled branch skipped): the
// switch without a code answers 200 instead of 401.
func TestAccountEncryptionSwitchTwoFactor(t *testing.T) {
	x := newEncryptionFixture(t)
	adams := x.imapAccount("adams", x.adam)
	adam := x.browser("adam")
	path := "/api/accounts/adams/encryption"
	adam.expect("PUT", path, map[string]any{"on": true}, 200)
	x.exec(`UPDATE accounts SET content_encryption = 'on' WHERE id = $1`, adams.ID)
	x.exec(`UPDATE content_crypt_runs SET finished_at = now(), outcome = 'done' WHERE account_id = $1 AND finished_at IS NULL`, adams.ID)
	if out := adam.expect("PUT", path, map[string]any{"on": false, "currentPassword": keyPassword}, 401); out["error"] != errInvalidSecondFactor {
		t.Fatalf("no code: %v", out)
	}
	if out := adam.expect("PUT", path, map[string]any{"on": false, "currentPassword": keyPassword, "code": "000000"}, 401); out["error"] != errInvalidSecondFactor {
		t.Fatalf("wrong code: %v", out)
	}
	if got := x.state(adams); got != store.ContentOn {
		t.Fatalf("after the refusals: %s", got)
	}
	code := x.code(x.adminSecrets["adam"])
	if out := adam.expect("PUT", path, map[string]any{"on": false, "currentPassword": keyPassword, "code": code}, 200); out["encryption"] != store.ContentDisabling {
		t.Fatalf("with the code: %v", out)
	}
}

// TestAccountEncryptionSwitch (#22, part 3b): the owner switches her
// account on and, with her password, off; GET /api/accounts shows the
// state, the run and the lock; each switch is audited as
// account.encryption. Refusals, in the order of the checks: a user it is
// shared with and an admin cannot switch off (403
// encryption_owner_only), a locked group refuses the owner (409
// encryption_locked), both before the password is checked, so a wrong
// password there costs no login attempt; then a wrong password is 401. An
// owner on a group store cannot switch on (403 encryption_needs_admin),
// an admin can (?owner=). A user the account is neither owned by nor
// shared with does not find it (404). Counter-proofs: check the step-up
// before the owner (move checkOwnLogin first in the off branch): sven's
// wrong password answers 401, at "sven off"; drop the ContentSwitchLock
// pre-check: the locked switch answers 401 for the wrong password, at
// "locked, wrong password".
func TestAccountEncryptionSwitch(t *testing.T) {
	x := newEncryptionFixture(t)
	olga := x.browser("olga")
	path := "/api/accounts/mail/encryption"

	out := olga.expect("PUT", path, map[string]any{"on": true}, 200)
	if out["encryption"] != store.ContentEnabling || out["changed"] != true {
		t.Fatalf("on: %v", out)
	}
	if e := olga.lastEntry("account.encryption"); e.UserName != "olga" || details(t, e)["to"] != store.ContentEnabling {
		t.Fatalf("audit on: %+v %v", e, details(t, e))
	}
	got := olga.expect("GET", "/api/accounts", nil, 200)
	acc := got["accounts"].([]any)[0].(map[string]any)
	prog, _ := acc["encryptionProgress"].(map[string]any)
	if acc["encryption"] != store.ContentEnabling || acc["ownStore"] != true || acc["encryptionLocked"] != false ||
		prog == nil || prog["direction"] != "on" {
		t.Fatalf("GET: %v", acc)
	}
	if out := olga.expect("PUT", path, map[string]any{"on": true}, 200); out["changed"] != false {
		t.Fatalf("on again: %v", out)
	}

	// Not the owner: shared with sven, any admin.
	sven := x.browser("sven")
	for i := 0; i < 8; i++ {
		out := sven.expect("PUT", path+"?owner=olga", map[string]any{"on": false, "currentPassword": "wrong wrong wrong"}, 403)
		if out["code"] != errEncryptionOwnerOnly {
			t.Fatalf("sven off: %v", out)
		}
	}
	if out := sven.expect("PUT", path+"?owner=olga", map[string]any{"on": true}, 403); out["code"] != errEncryptionOwnerOnly {
		t.Fatalf("sven on: %v", out)
	}
	adam := x.browser("adam")
	if out := adam.expect("PUT", path+"?owner=olga", map[string]any{"on": false, "currentPassword": keyPassword}, 403); out["code"] != errEncryptionOwnerOnly {
		t.Fatalf("adam off: %v", out)
	}
	kim := x.browser("kim")
	kim.expect("PUT", path+"?owner=olga", map[string]any{"on": false}, 404)
	kim.expect("PUT", path, map[string]any{"on": false}, 404)

	// The group lock.
	def, err := x.st.GetGroupByName(context.Background(), "Default")
	if err != nil {
		t.Fatal(err)
	}
	x.exec(`UPDATE customer_groups SET encryption_locked = true WHERE id = $1`, def.ID)
	for i := 0; i < 8; i++ {
		out := olga.expect("PUT", path, map[string]any{"on": false, "currentPassword": "wrong wrong wrong"}, 409)
		if out["code"] != errEncryptionLocked {
			t.Fatalf("locked, wrong password: %v", out)
		}
	}
	got = olga.expect("GET", "/api/accounts", nil, 200)
	if acc := got["accounts"].([]any)[0].(map[string]any); acc["encryptionLocked"] != true {
		t.Fatalf("GET locked: %v", acc)
	}
	x.exec(`UPDATE customer_groups SET encryption_locked = false WHERE id = $1`, def.ID)

	// The step-up: no password, a wrong one, then the right one. The 16
	// refusals above spent no attempt, or the limiter would hold her now.
	olga.expect("PUT", path, map[string]any{"on": false}, 401)
	olga.expect("PUT", path, map[string]any{"on": false, "currentPassword": "wrong wrong wrong"}, 401)
	if x.state(x.mail) != store.ContentEnabling {
		t.Fatalf("state after the refusals: %s", x.state(x.mail))
	}
	if out := olga.expect("PUT", path, map[string]any{"on": false, "currentPassword": keyPassword}, 200); out["encryption"] != store.ContentDisabling {
		t.Fatalf("off: %v", out)
	}
	if e := olga.lastEntry("account.encryption"); details(t, e)["to"] != store.ContentDisabling {
		t.Fatalf("audit off: %v", details(t, e))
	}

	// An owner on her group's store switches on only through an admin.
	if out := kim.expect("PUT", "/api/accounts/kims/encryption", map[string]any{"on": true}, 403); out["code"] != errEncryptionNeedsAdmin {
		t.Fatalf("kim on: %v", out)
	}
	if x.state(x.kims) != store.ContentOff {
		t.Fatal("kim's refused switch changed the state")
	}
	out = adam.expect("PUT", "/api/accounts/kims/encryption?owner=kim", map[string]any{"on": true}, 200)
	if out["encryption"] != store.ContentEnabling || out["separation"] != true {
		t.Fatalf("adam on for kim: %v", out)
	}
	if e := adam.lastEntry("account.encryption"); e.UserName != "adam" {
		t.Fatalf("audit by adam: %+v", e)
	}

	// A bad body.
	olga.expect("PUT", path, map[string]any{}, 400)
	olga.expect("PUT", path, map[string]any{"on": "ja"}, 400)
}

// TestSharedAccountEncryption (pklnx/archivum#111): a user an account is
// shared with sees its content encryption in GET /api/accounts ("shared"),
// so the search area can tell that search works differently there: "off"
// before the owner switches it on, "enabling" after. Counter-proof: drop
// the fill of Encryption (`Encryption: a.ContentEncryption`) in
// handleAccounts: the empty value falls back to "off", so the test fails
// at "after".
func TestSharedAccountEncryption(t *testing.T) {
	x := newEncryptionFixture(t)
	olga, sven := x.browser("olga"), x.browser("sven")
	shared := func() map[string]any {
		t.Helper()
		list := sven.expect("GET", "/api/accounts", nil, 200)["shared"].([]any)
		if len(list) != 1 {
			t.Fatalf("shared: %v", list)
		}
		return list[0].(map[string]any)
	}
	if acc := shared(); acc["encryption"] != store.ContentOff {
		t.Fatalf("before: %v", acc)
	}
	olga.expect("PUT", "/api/accounts/mail/encryption", map[string]any{"on": true}, 200)
	if acc := shared(); acc["encryption"] != store.ContentEnabling || acc["key"] != "olga/mail" {
		t.Fatalf("after: %v", acc)
	}
}

// TestAccountEncryptionAtRestOff: switching on with encryption at rest
// off is 409 encryption_at_rest_off and changes nothing. Counter-proof:
// drop the AtRestNotOnError case of failEncryption: the answer is 500, at
// "at rest off".
func TestAccountEncryptionAtRestOff(t *testing.T) {
	x := newEncryptionFixture(t)
	x.exec(`DELETE FROM blob_encryption`)
	olga := x.browser("olga")
	if out := olga.expect("PUT", "/api/accounts/mail/encryption", map[string]any{"on": true}, 409); out["code"] != errEncryptionAtRestOff {
		t.Fatalf("at rest off: %v", out)
	}
	if x.state(x.mail) != store.ContentOff {
		t.Fatal("state changed")
	}
}

// TestGroupEncryptionAPI (#22, part 3b): an admin sets a group's
// encryption default, its lock and "no offline copies" (pklnx/archivum#247)
// with PATCH /api/groups/{id} (204, one
// group.encryption entry per change, none for an unchanged value), GET
// /api/groups shows them; a member is refused (403), a bad value or two
// fields are 400, the default with encryption at rest off is 409
// encryption_at_rest_off. Counter-proof: drop the encryption fields from
// groupOut: GET shows them false, at "GET"; map "noOfflineCopies" to the
// lock in decodeGroupChange: at "audit".
func TestGroupEncryptionAPI(t *testing.T) {
	x := newEncryptionFixture(t)
	adam := x.browser("adam")
	path := "/api/groups/" + jsonID(x.dedup.ID)
	n := len(auditLog(t, x.st))
	adam.expect("PATCH", path, map[string]any{"encryptionDefault": true}, 204)
	adam.expect("PATCH", path, map[string]any{"encryptionLocked": true}, 204)
	adam.expect("PATCH", path, map[string]any{"noOfflineCopies": true}, 204)
	adam.expect("PATCH", path, map[string]any{"noOfflineCopies": true}, 204)
	got := newEntries(t, x.st, n)
	if len(got) != 3 {
		t.Fatalf("audit: %+v", got)
	}
	for i, want := range []string{"default", "lock", "no_offline_copies"} {
		d := details(t, got[i])
		if got[i].Action != "group.encryption" || d["setting"] != want || d["from"] != false || d["to"] != true || d["group"] != "Dedup" {
			t.Fatalf("entry %d: %+v %v", i, got[i], d)
		}
	}
	out := adam.expect("GET", "/api/groups", nil, 200)
	found := false
	for _, g := range out["groups"].([]any) {
		g := g.(map[string]any)
		if g["name"] == "Dedup" {
			found = g["encryptionDefault"] == true && g["encryptionLocked"] == true && g["noOfflineCopies"] == true
		} else if g["noOfflineCopies"] != false {
			t.Fatalf("another group: %v", g)
		}
	}
	if !found {
		t.Fatalf("GET: %v", out)
	}
	for _, bad := range []map[string]any{{"encryptionDefault": "ja"}, {"encryptionLocked": nil}, {"noOfflineCopies": nil}, {"noOfflineCopies": 1}, {"encryptionLocked": true, "noOfflineCopies": true}, {"encryptionDefault": true, "encryptionLocked": true}} {
		adam.expect("PATCH", path, bad, http.StatusBadRequest)
	}
	olga := x.browser("olga")
	olga.expect("PATCH", path, map[string]any{"encryptionLocked": false}, 403)
	olga.expect("PATCH", path, map[string]any{"noOfflineCopies": false}, 403)
	adam.expect("PATCH", "/api/groups/999999", map[string]any{"noOfflineCopies": true}, 404)
	adam.expect("PATCH", path, map[string]any{"encryptionDefault": false}, 204)
	x.exec(`DELETE FROM blob_encryption`)
	if out := adam.expect("PATCH", path, map[string]any{"encryptionDefault": true}, 409); out["code"] != errEncryptionAtRestOff {
		t.Fatalf("default with at rest off: %v", out)
	}
}
