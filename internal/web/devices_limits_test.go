package web

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// Follow-ups of the review of #191 (part 2a): the refusals of the token
// endpoint that count against the per-address limit, and code reuse while
// the user is locked.

// TestDeviceRefusalsCounted (review of #191, delta 1 note 2): every
// outcome of the token endpoint that refuses the code or refresh token
// itself takes a place in the per-address limit for invalid credentials,
// and the outcomes whose credential is good take none. Each case fills
// the limit up to one place, sends the refused request, then a probe: a
// counted refusal leaves no place (429), an uncounted one leaves the last
// (400). Counter-proof: add any of DeviceLocked, DeviceCodeExpired,
// DeviceCancelled, DeviceInvalid, DeviceUnknown, DeviceAuditor,
// DeviceRevoked or DeviceReused to the uncounted list of
// countsAsBadCredential: its case answers 400 to the probe; remove any of
// the four uncounted outcomes from that list: its case answers 429.
func TestDeviceRefusalsCounted(t *testing.T) {
	addr := auth.LimitKey(netip.MustParseAddr("127.0.0.1"))
	unknownCode := codeForm(strings.Repeat("A", 43))
	for _, c := range []struct {
		name    string
		counted bool
		// setup prepares the state and returns the refused request; it
		// must not spend a place in the limit itself.
		setup func(f *authFixture) url.Values
		// send sends the refused request when it is not a plain one.
		send func(f *authFixture, form url.Values) int
		// rate: the refusal itself is the device's refresh rate (429).
		rate bool
	}{
		{name: "unknown code", counted: true, setup: func(*authFixture) url.Values { return unknownCode }},
		{name: "unknown refresh token", counted: true, setup: func(*authFixture) url.Values {
			return refreshForm("mdr_" + strings.Repeat("a", 52))
		}},
		{name: "wrong verifier", counted: true, setup: func(f *authFixture) url.Values {
			form := codeForm(f.confirmDevice(nil))
			form.Set("code_verifier", strings.Repeat("a", 43))
			return form
		}},
		{name: "expired code", counted: true, setup: func(f *authFixture) url.Values {
			code := f.confirmDevice(nil)
			f.exec(`UPDATE device_authorizations SET created_at = created_at - interval '61 seconds', expires_at = expires_at - interval '61 seconds'`)
			return codeForm(code)
		}},
		{name: "expired refresh token", counted: true, setup: func(f *authFixture) url.Values {
			tok := f.newDevice()
			f.exec(`UPDATE device_refresh_tokens SET created_at = now() - interval '61 days', expires_at = now() - interval '1 second'`)
			return refreshForm(tok.refresh)
		}},
		{name: "cancelled", counted: true, setup: func(f *authFixture) url.Values {
			return codeForm(f.confirmDevice(nil))
		}, send: func(f *authFixture, form url.Values) int { return f.cancelledExchange(form) }},
		{name: "locked", counted: true, setup: func(f *authFixture) url.Values {
			code := f.confirmDevice(nil)
			f.exec(`UPDATE users SET locked_at = now() WHERE name = 'alice'`)
			return codeForm(code)
		}},
		{name: "locked refresh", counted: true, setup: func(f *authFixture) url.Values {
			tok := f.newDevice()
			f.exec(`UPDATE users SET locked_at = now() WHERE name = 'alice'`)
			return refreshForm(tok.refresh)
		}},
		{name: "auditor", counted: true, setup: func(f *authFixture) url.Values {
			code := f.confirmDevice(nil)
			f.exec(`UPDATE device_authorizations SET user_id = $1`, f.auditorUser())
			return codeForm(code)
		}},
		{name: "revoked", counted: true, setup: func(f *authFixture) url.Values {
			tok := f.newDevice()
			f.expect("DELETE", fmt.Sprintf("/api/profile/devices/%d", tok.id), nil, 204)
			return refreshForm(tok.refresh)
		}},
		{name: "reused refresh token", counted: true, setup: func(f *authFixture) url.Values {
			tok := f.newDevice()
			f.keyStatus(f.grant(refreshForm(tok.refresh)).access, "GET", "/api/status")
			return refreshForm(tok.refresh)
		}},
		{name: "removed user", counted: true, setup: func(f *authFixture) url.Values {
			tok := f.newDevice()
			u, err := f.st.GetUserByName(context.Background(), "alice")
			if err != nil {
				f.t.Fatal(err)
			}
			if err := f.st.DeleteUser(context.Background(), u.ID); err != nil {
				f.t.Fatal(err)
			}
			return refreshForm(tok.refresh)
		}},
		{name: "reused code", counted: true, setup: func(f *authFixture) url.Values {
			code := f.confirmDevice(nil)
			f.grant(codeForm(code))
			return codeForm(code)
		}},
		{name: "password change", setup: func(f *authFixture) url.Values {
			tok := f.newDevice()
			f.exec(`UPDATE users SET must_change_password = true WHERE name = 'alice'`)
			return refreshForm(tok.refresh)
		}},
		{name: "2FA setup", setup: func(f *authFixture) url.Values {
			code := f.confirmDevice(nil)
			f.server.require2FA = true
			return codeForm(code)
		}},
		{name: "device limit", setup: func(f *authFixture) url.Values {
			code := f.confirmDevice(nil)
			insertDevices(f, store.MaxDevices)
			return codeForm(code)
		}},
		{name: "refresh rate", rate: true, setup: func(f *authFixture) url.Values {
			tok := f.newDevice()
			for range deviceRefreshLimit {
				if ok, _ := f.server.deviceRefreshRate.Allow(fmt.Sprintf("d%d", tok.id)); !ok {
					f.t.Fatal("refresh rate full early")
				}
			}
			return refreshForm(tok.refresh)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, _ := newDeviceFixture(t)
			form := c.setup(f)
			for range badAPIKeyLimit - 1 {
				ka, _, err := f.server.badKeyRate.Begin(context.Background(), addr)
				if err != nil || ka == nil {
					t.Fatalf("limit full early: %v", err)
				}
				ka.Fail()
			}
			var st int
			if c.send != nil {
				st = c.send(f, form)
			} else {
				resp, out := f.formRequest(deviceTokenPath, form, nil)
				st = resp.StatusCode
				if st == 429 && !c.rate {
					t.Fatalf("the refused request was limited: %v", out)
				}
			}
			if c.rate != (st == 429) || (st != 400 && st != 403 && st != 429) {
				t.Fatalf("refused request: %d", st)
			}
			resp, _ := f.formRequest(deviceTokenPath, unknownCode, nil)
			want := 400
			if c.counted {
				want = 429
			}
			if resp.StatusCode != want {
				t.Fatalf("probe after the refusal: %d, want %d (counted: %v)", resp.StatusCode, want, c.counted)
			}
		})
	}
}

// cancelledExchange sends the code exchange of form while the test holds
// alice's row, deletes the sign-in once the exchange waits for that row
// (as a hook that signs devices out would), and returns the exchange's
// status: it is refused as cancelled.
func (f *authFixture) cancelledExchange(form url.Values) int {
	f.t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, f.dbURL)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE name = 'alice' FOR UPDATE`); err != nil {
		f.t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		resp, _ := f.formRequest(deviceTokenPath, form, nil)
		done <- resp.StatusCode
	}()
	waitForLockWaitWeb(f.t, f)
	if _, err := tx.Exec(ctx, `DELETE FROM device_authorizations WHERE device_id IS NULL`); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	st := recv(f.t, done, "the exchange")
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'auth.login_failed' AND details->>'reason' = 'cancelled'`); n != 1 {
		f.t.Fatalf("cancelled entries: %d", n)
	}
	return st
}

// TestDeviceCodeReuseWhileLocked (review of #191, delta 2 note 1; the
// twin of TestDeviceRefreshReuseWhileLocked): an exchanged code that
// comes again signs its device out also while the user is locked: the
// reuse is decided before the lock. Counter-proof: decide a locked user
// before refusedCode in ExchangeDeviceCode (return DeviceLocked right
// after lockUser): the device stays active.
func TestDeviceCodeReuseWhileLocked(t *testing.T) {
	f, _ := newDeviceFixture(t)
	code := f.confirmDevice(nil)
	tok := f.grant(codeForm(code))
	f.exec(`UPDATE users SET locked_at = now() WHERE name = 'alice'`)
	f.oauthError(codeForm(code), "invalid_grant")
	if n := f.count(`SELECT count(*) FROM devices WHERE id = $1 AND revoke_reason = 'code_reuse'`, tok.id); n != 1 {
		t.Fatal("the reuse did not revoke the device of a locked user")
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'device.code_reused' AND device_id = $1`, tok.id); n != 1 {
		t.Fatal("no device.code_reused entry")
	}
	// Revoked, not suspended: after the unlock the token stays refused.
	f.exec(`UPDATE users SET locked_at = NULL WHERE name = 'alice'`)
	if st := f.keyStatus(tok.access, "GET", "/api/status"); st != 401 {
		t.Fatalf("access token after the unlock: %d", st)
	}
}
