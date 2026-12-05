package auth

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"
)

func TestNewSMTPSecret(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		secret, hash, hint, err := NewSMTPSecret()
		if err != nil {
			t.Fatal(err)
		}
		if len(secret) != 56 || !strings.HasPrefix(secret, "mas_") || !ValidSMTPSecretFormat(secret) {
			t.Fatalf("secret %q", secret)
		}
		if strings.Trim(secret[4:], "abcdefghijklmnopqrstuvwxyz234567") != "" {
			t.Fatalf("secret %q has other characters", secret)
		}
		if sum := sha256.Sum256([]byte(secret)); !bytes.Equal(hash, sum[:]) || !bytes.Equal(HashSMTPSecret(secret), hash) {
			t.Fatal("hash is not the SHA-256 of the secret")
		}
		if hint != secret[52:] || len(hint) != 4 {
			t.Fatalf("hint %q of %q", hint, secret)
		}
		// Neither kind of credential passes for the other.
		if ValidAPIKeyFormat(secret) {
			t.Fatalf("secret %q and API key formats overlap", secret)
		}
		if seen[secret] {
			t.Fatal("duplicate secret")
		}
		seen[secret] = true
	}
	key, _, _, _ := NewAPIKey()
	if ValidSMTPSecretFormat(key) {
		t.Fatalf("API key %q passes as SMTP secret", key)
	}
}

func TestValidSMTPSecretFormat(t *testing.T) {
	secret, _, _, _ := NewSMTPSecret()
	for _, bad := range []string{
		"", "mas_", secret[:55], secret + "a", "MAS_" + secret[4:], "mas_" + strings.ToUpper(secret[4:]),
		"mas_" + strings.Repeat("1", 52), "mas_" + strings.Repeat("a", 51) + "-", "ma_" + secret[4:], "xxx_" + secret[4:],
	} {
		if ValidSMTPSecretFormat(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSMTPUsername(t *testing.T) {
	for _, id := range []int64{1, 42, 1 << 40, 9223372036854775807} {
		name := SMTPUsername(id)
		got, ok := ParseSMTPUsername(name)
		if !ok || got != id {
			t.Errorf("round trip of %d: %q gives %d %v", id, name, got, ok)
		}
	}
	if SMTPUsername(42) != "smtp-42" {
		t.Errorf("SMTPUsername(42) = %q", SMTPUsername(42))
	}
	secret, _, _, _ := NewSMTPSecret()
	for _, bad := range []string{
		"", "smtp", "smtp-", "smtp-01x", "smtp-x", "smtp-01", "smtp-0", "smtp--1", "smtp-+1", "smtp- 1", "smtp-1 ",
		"SMTP-42", "smtp_42", " smtp-42", "smtp-42\n",
		"smtp-" + strings.Repeat("9", 20), // 20 digits
		"smtp-9223372036854775808",        // 19 digits, past int64
		secret, "smtp-" + secret,
	} {
		if id, ok := ParseSMTPUsername(bad); ok {
			t.Errorf("%q accepted as %d", bad, id)
		}
	}
}

// A journal address's local part is built like an SMTP secret with its
// own prefix; its hash ignores the case of ASCII letters, and no kind of
// credential passes for another.
func TestNewJournalAddressSecret(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		local, hash, hint, err := NewJournalAddressSecret()
		if err != nil {
			t.Fatal(err)
		}
		if len(local) != 60 || !strings.HasPrefix(local, "journal-") || !ValidJournalLocalPart(local) {
			t.Fatalf("local part %q", local)
		}
		if sum := sha256.Sum256([]byte(local)); !bytes.Equal(hash, sum[:]) || !bytes.Equal(HashJournalLocalPart(local), hash) {
			t.Fatal("hash is not the SHA-256 of the local part")
		}
		if !bytes.Equal(HashJournalLocalPart(strings.ToUpper(local)), hash) {
			t.Fatal("the hash depends on case")
		}
		if hint != local[56:] || len(hint) != 4 {
			t.Fatalf("hint %q of %q", hint, local)
		}
		if ValidSMTPSecretFormat(local) || ValidAPIKeyFormat(local) {
			t.Fatalf("local part %q passes as a secret or key", local)
		}
		if seen[local] {
			t.Fatal("duplicate local part")
		}
		seen[local] = true
	}
	secret, _, _, _ := NewSMTPSecret()
	key, _, _, _ := NewAPIKey()
	if ValidJournalLocalPart(secret) || ValidJournalLocalPart(key) {
		t.Fatal("a secret or key passes as a journal address")
	}
}

func TestValidJournalLocalPart(t *testing.T) {
	local, _, _, _ := NewJournalAddressSecret()
	rest := local[8:]
	for _, ok := range []string{local, strings.ToUpper(local), "JOURNAL-" + rest, "Journal-" + strings.ToUpper(rest[:10]) + rest[10:]} {
		if !ValidJournalLocalPart(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{
		"", "journal-", "journal", "journalx" + rest, local[:59], local + "a", "journal-" + strings.Repeat("1", 52),
		"journal-" + rest[:51] + "-", "journal_" + rest, "mas_" + rest,
		// strings.ToLower maps the Kelvin sign to "k"; it is not ASCII.
		"journal-" + rest[:51] + "K",
	} {
		if ValidJournalLocalPart(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	// The Kelvin sign does not hash like "k" either.
	if bytes.Equal(HashJournalLocalPart("journal-K"), HashJournalLocalPart("journal-k")) {
		t.Error("a non-ASCII letter is lower-cased to ASCII")
	}
}
