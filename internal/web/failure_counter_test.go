package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"testing"
)

// from sends a request with f's session from the client address addr, which
// a trusted proxy reports, and returns the status.
func (f *authFixture) from(addr, method, path string, body any) int {
	f.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequest(method, f.srv.URL+path, bytes.NewReader(b))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", f.srv.URL)
	req.Header.Set("X-Forwarded-For", addr)
	resp, err := f.client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// checkedGuesses sends wrong guesses from several client addresses, too few
// from each for the address's own limit, and calls reset (nil for none)
// after every fourth one. It returns how many the server checked before it
// answered 429. The clock does not move.
func checkedGuesses(t *testing.T, guess, reset func(addr string) int) int {
	t.Helper()
	n := 0
	for a := range 5 {
		addr := fmt.Sprintf("2001:db8:0:%x::1", a+1)
		for range 19 {
			if n > 0 && n%4 == 0 && reset != nil && reset(addr) == http.StatusTooManyRequests {
				return n
			}
			switch st := guess(addr); st {
			case http.StatusUnauthorized:
				n++
			case http.StatusTooManyRequests:
				return n
			default:
				t.Fatalf("guess: %d", st)
			}
		}
	}
	return n
}

// TestFailureCounterKept: with 2FA on, the right password alone or a right
// code alone does not reset the counter of the user's failures, so the
// number of guesses at the other half is the same with and without.
// Counter-proofs: Succeed in place of Release in handleChangeOwnPassword or
// handleRegenerateRecoveryCodes.
func TestFailureCounterKept(t *testing.T) {
	setup := func(t *testing.T) (*authFixture, []string) {
		f := newAuthFixtureOpts(t, Options{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}})
		_, codes := f.enableTOTP(f.addUser("alice", oldPassword, false))
		f.loginOK("alice", oldPassword)
		return f, codes
	}
	code := func(f *authFixture) func(string) int {
		return func(addr string) int {
			return f.from(addr, "POST", "/api/profile/2fa/recovery-codes", map[string]string{"code": "000000"})
		}
	}
	t.Run("codes, with password changes", func(t *testing.T) {
		f, _ := setup(t)
		want := checkedGuesses(t, code(f), nil)
		f, _ = setup(t)
		if n := checkedGuesses(t, code(f), func(addr string) int {
			return f.from(addr, "PUT", "/api/profile/password", map[string]string{"current": oldPassword, "new": "short"})
		}); n != want {
			t.Errorf("refused changes: %d codes checked, %d without them", n, want)
		}
		f, _ = setup(t)
		current, next := oldPassword, newPassword
		if n := checkedGuesses(t, code(f), func(addr string) int {
			st := f.from(addr, "PUT", "/api/profile/password", map[string]string{"current": current, "new": next})
			if st == http.StatusNoContent {
				current, next = next, current
			}
			return st
		}); n != want {
			t.Errorf("real changes: %d codes checked, %d without them", n, want)
		}
	})
	t.Run("passwords, with new recovery codes", func(t *testing.T) {
		password := func(f *authFixture) func(string) int {
			return func(addr string) int {
				return f.from(addr, "PUT", "/api/profile/password", map[string]string{"current": "wrong wrong wrong", "new": newPassword})
			}
		}
		f, _ := setup(t)
		want := checkedGuesses(t, password(f), nil)
		f, codes := setup(t)
		if n := checkedGuesses(t, password(f), func(string) int {
			resp, out := f.do("POST", "/api/profile/2fa/recovery-codes", map[string]string{"code": codes[0]})
			if resp.StatusCode == http.StatusOK {
				codes = []string{out["recoveryCodes"].([]any)[0].(string)}
			}
			return resp.StatusCode
		}); n != want {
			t.Errorf("%d passwords checked, %d without new codes", n, want)
		}
	})
}
