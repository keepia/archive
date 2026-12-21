package auth

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"
)

func TestDeviceTokens(t *testing.T) {
	access, ah, refresh, rh, err := NewDeviceTokens()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(access, "mda_") || len(access) != 56 || !ValidDeviceAccessFormat(access) || ValidDeviceRefreshFormat(access) {
		t.Fatalf("access token %q", access)
	}
	if !strings.HasPrefix(refresh, "mdr_") || len(refresh) != 56 || !ValidDeviceRefreshFormat(refresh) || ValidDeviceAccessFormat(refresh) {
		t.Fatalf("refresh token %q", refresh)
	}
	if !bytes.Equal(ah, HashToken(access)) || !bytes.Equal(rh, HashToken(refresh)) || bytes.Equal(ah, rh) {
		t.Fatal("hashes")
	}
	sum := sha256.Sum256([]byte(access))
	if !bytes.Equal(ah, sum[:]) || !bytes.Equal(HashToken(access), HashAPIKey(access)) {
		t.Fatal("the hash is not the SHA-256 of the token")
	}
	for _, bad := range []string{"", "mda_", access[:55], access + "a", strings.ToUpper(access), "ma_" + access[4:], "mda_" + strings.Repeat("1", 52)} {
		if ValidDeviceAccessFormat(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	_, ah2, _, _, _ := NewDeviceTokens()
	if bytes.Equal(ah, ah2) {
		t.Fatal("two tokens are equal")
	}
}

func TestDeviceCode(t *testing.T) {
	code, hash, err := NewDeviceCode()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 43 || !ValidDeviceCodeFormat(code) || !bytes.Equal(hash, HashToken(code)) {
		t.Fatalf("code %q", code)
	}
	for _, bad := range []string{"", code[:42], code + "A", strings.Repeat("=", 43), strings.Repeat("a", 42) + "+"} {
		if ValidDeviceCodeFormat(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

// TestPKCE checks the example of RFC 7636, appendix B, and the verifier
// and challenge alphabets and lengths.
func TestPKCE(t *testing.T) {
	if got := PKCEChallenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("challenge %q", got)
	}
	for v, want := range map[string]bool{
		strings.Repeat("a", 42):            false,
		strings.Repeat("a", 43):            true,
		strings.Repeat("a", 128):           true,
		strings.Repeat("a", 129):           false,
		strings.Repeat("a", 42) + "~":      true,
		strings.Repeat("a", 42) + "._-":    true,
		strings.Repeat("a", 42) + "+":      false,
		strings.Repeat("a", 42) + "/":      false,
		strings.Repeat("a", 42) + " ":      false,
		strings.Repeat("a", 42) + "\u00e4": false,
	} {
		if ValidPKCEVerifier(v) != want {
			t.Errorf("verifier %q: want %v", v, want)
		}
	}
	for c, want := range map[string]bool{
		"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM":  true,
		"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-c":   false,
		"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cMM": false,
		"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw+cM":  false,
		"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw=cM":  false,
	} {
		if ValidPKCEChallenge(c) != want {
			t.Errorf("challenge %q: want %v", c, want)
		}
	}
}

// TestDeviceMatchingCode pins the derivation that api.md documents for
// clients: a fixed challenge gives a fixed code, computed here the same
// way by hand.
func TestDeviceMatchingCode(t *testing.T) {
	c := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	sum := sha256.Sum256([]byte("archivum-device-match:" + c))
	n := (uint32(sum[0])<<24 | uint32(sum[1])<<16 | uint32(sum[2])<<8 | uint32(sum[3])) % 100000000
	digits := []byte("00000000")
	for i := 7; i >= 0; i-- {
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	want := string(digits[:4]) + " " + string(digits[4:])
	// The example in docs/reference/api.md.
	if want != "3702 4347" {
		t.Fatalf("by hand: %q", want)
	}
	if got := DeviceMatchingCode(c); got != want || len(got) != 9 || got[4] != ' ' {
		t.Fatalf("code %q, want %q", got, want)
	}
	if DeviceMatchingCode(c) == DeviceMatchingCode(c[:42]+"N") {
		t.Fatal("two challenges give the same code")
	}
}
