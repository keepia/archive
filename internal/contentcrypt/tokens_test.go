package contentcrypt

import (
	"errors"
	"testing"
)

// The token and tag format is frozen by known answers: the content key
// testContentKey(1), its id 1, computed apart from this code (HKDF and
// HMAC of another library). Counter-proof: change tokenKeyInfo, the
// 0 separator or tokenBytes in tokens.go, and the known answers differ.
func TestIndexerKnownAnswers(t *testing.T) {
	x, err := testKeys(t, 1).Indexer(1)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := x.Token("t", "rechnung"), "tq5ioknlqmyu6"; got != want {
		t.Errorf("token %q, want %q", got, want)
	}
	if got, want := x.Tag("a1@example.com"), "0325652b91acabfa8b370cbcb71bae4a"; got != want {
		t.Errorf("tag %q, want %q", got, want)
	}
	if got, want := x.AddressTag("a1@example.com"), "9085719a1151101ddc0f3da10830ec4c"; got != want {
		t.Errorf("address tag %q, want %q", got, want)
	}
}

// TestAddressTagDomain (pklnx/archivum#128): an address's tag differs
// from the Message-ID tag of the same text, from another address's and
// from the same address's under another key, and is the same on a second
// indexer. Counter-proof: give AddressTag the domain "msgid", and the
// test fails at "domain" (and the known answer above differs).
func TestAddressTagDomain(t *testing.T) {
	k := testKeys(t, 1, 2)
	one, _ := k.Indexer(1)
	two, _ := k.Indexer(2)
	again, _ := k.Indexer(1)
	a := one.AddressTag("anna@example.com")
	if len(a) != 32 {
		t.Fatalf("address tag %q", a)
	}
	if one.Tag("anna@example.com") == a {
		t.Error("domain: an address tag equals the Message-ID tag of the same text")
	}
	if one.AddressTag("bert@example.com") == a || two.AddressTag("anna@example.com") == a || again.AddressTag("anna@example.com") != a {
		t.Error("address tags do not depend on the address and the key alone")
	}
}

// Tokens depend on the field, the word and the content key; tags on the
// id and the key; the same input gives the same output, also on a second
// indexer. Counter-proof: leave the field out of the token's input
// (Indexer.mac), and the test fails at "field".
func TestIndexerSeparates(t *testing.T) {
	k := testKeys(t, 1, 2)
	one, err := k.Indexer(1)
	if err != nil {
		t.Fatal(err)
	}
	two, err := k.Indexer(2)
	if err != nil {
		t.Fatal(err)
	}
	again, err := k.Indexer(1)
	if err != nil {
		t.Fatal(err)
	}
	tok := one.Token("s", "zäqmarker")
	if len(tok) != 13 {
		t.Fatalf("token %q", tok)
	}
	if one.Token("f", "zäqmarker") == tok {
		t.Error("field: the same token in two fields")
	}
	if one.Token("s", "zäqmarkes") == tok {
		t.Error("word: two words give one token")
	}
	if two.Token("s", "zäqmarker") == tok {
		t.Error("key: two content keys give one token")
	}
	if again.Token("s", "zäqmarker") != tok {
		t.Error("the same input gives two tokens")
	}
	tag := one.Tag("m1@example.com")
	if len(tag) != 32 || one.Tag("m2@example.com") == tag || two.Tag("m1@example.com") == tag || again.Tag("m1@example.com") != tag {
		t.Errorf("tag %q", tag)
	}
	if one.KeyID() != 1 || two.KeyID() != 2 {
		t.Error("key ids")
	}
}

// Without keys, or for a key that is not open, there is no indexer; the
// zero value of Keys takes keys as NewKeys' result does (it panicked on
// Add before). Counter-proof: drop the map initialization in Keys.Add,
// and the zero value's Add panics.
func TestIndexerKeys(t *testing.T) {
	var nilKeys *Keys
	if _, err := nilKeys.Indexer(1); !errors.Is(err, ErrKeysNotOpen) {
		t.Errorf("nil keys: %v", err)
	}
	if _, err := testKeys(t, 1).Indexer(2); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("unknown key: %v", err)
	}
	var zero Keys
	if err := zero.Add(3, testContentKey(3)); err != nil {
		t.Fatal(err)
	}
	if zero.Current() != 3 {
		t.Fatalf("current %d", zero.Current())
	}
	row, err := MessageBinding("sealed_body", 1, shaA)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := zero.Seal(row, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zero.Open(row, sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := zero.Indexer(3); err != nil {
		t.Fatal(err)
	}
}
