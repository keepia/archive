package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
)

// Device tokens of native clients (pklnx/archivum#184), built like API
// keys (apikey.go): a prefix and 32 random bytes in lower-case base32, 52
// characters. "mda_" is a device's access token, "mdr_" its refresh token.
// The authorization code is 32 random bytes in base64url without padding,
// 43 characters. Only the SHA-256 of each is stored (HashToken).

// Device token prefixes.
const (
	DeviceAccessPrefix  = "mda_"
	DeviceRefreshPrefix = "mdr_"
)

// newSecretBytes returns n random bytes.
func newSecretBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := rand.Read(b)
	return b, err
}

// NewDeviceTokens returns a new access token and refresh token with their
// hashes.
func NewDeviceTokens() (access string, accessHash []byte, refresh string, refreshHash []byte, err error) {
	access, accessHash, _, err = newPrefixedSecret(DeviceAccessPrefix)
	if err != nil {
		return "", nil, "", nil, err
	}
	refresh, refreshHash, _, err = newPrefixedSecret(DeviceRefreshPrefix)
	if err != nil {
		return "", nil, "", nil, err
	}
	return access, accessHash, refresh, refreshHash, nil
}

// ValidDeviceAccessFormat and ValidDeviceRefreshFormat report whether a
// token looks like a device's access or refresh token.
func ValidDeviceAccessFormat(token string) bool {
	return validPrefixedSecret(token, DeviceAccessPrefix)
}

// ValidDeviceRefreshFormat reports whether a token looks like a device's
// refresh token.
func ValidDeviceRefreshFormat(token string) bool {
	return validPrefixedSecret(token, DeviceRefreshPrefix)
}

// HashToken returns the database key of a token or code with 256 random
// bits: its SHA-256 (the function of HashAPIKey).
func HashToken(token string) []byte { return hashSecret(token) }

// DeviceCodeLength is the length of an authorization code.
const DeviceCodeLength = 43

// NewDeviceCode returns a new authorization code and its hash.
func NewDeviceCode() (code string, hash []byte, err error) {
	b, err := newSecretBytes(32)
	if err != nil {
		return "", nil, err
	}
	code = base64.RawURLEncoding.EncodeToString(b)
	return code, hashSecret(code), nil
}

// ValidDeviceCodeFormat reports whether code looks like an authorization
// code: 43 characters of base64url.
func ValidDeviceCodeFormat(code string) bool {
	return len(code) == DeviceCodeLength && base64URLOnly(code)
}

// PKCEChallenge returns the S256 code challenge of a verifier (RFC 7636
// 4.2): BASE64URL(SHA-256(verifier)) without padding.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ValidPKCEVerifier reports whether v is a code verifier of RFC 7636 4.1:
// 43 to 128 characters of [A-Za-z0-9._~-].
func ValidPKCEVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !isAlnum(c) && c != '-' && c != '.' && c != '_' && c != '~' {
			return false
		}
	}
	return true
}

// ValidPKCEChallenge reports whether c is an S256 challenge: 43 characters
// of base64url (32 bytes).
func ValidPKCEChallenge(c string) bool { return len(c) == 43 && base64URLOnly(c) }

func isAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func base64URLOnly(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; !isAlnum(c) && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// deviceMatchPrefix is hashed before the challenge for the matching code.
const deviceMatchPrefix = "archivum-device-match:"

// DeviceMatchingCode returns the 8-digit code that the confirm page and the
// client both show for a sign-in, derived from its code challenge so that
// the client computes it without the server: the first 4 bytes of
// SHA-256("archivum-device-match:" + challenge) as a big-endian uint32,
// modulo 100 000 000, zero-padded, as "1234 5678".
func DeviceMatchingCode(challenge string) string {
	sum := sha256.Sum256([]byte(deviceMatchPrefix + challenge))
	n := binary.BigEndian.Uint32(sum[:4]) % 100_000_000
	s := fmt.Sprintf("%08d", n)
	return s[:4] + " " + s[4:]
}
