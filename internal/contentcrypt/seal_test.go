package contentcrypt

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// testContentKey is a content key built at run time, never a literal.
func testContentKey(b byte) []byte { return bytes.Repeat([]byte{b}, KeySize) }

func testKeys(t *testing.T, ids ...uint16) *Keys {
	t.Helper()
	k := NewKeys()
	for _, id := range ids {
		if err := k.Add(id, testContentKey(byte(id))); err != nil {
			t.Fatal(err)
		}
	}
	return k
}

const (
	shaA = "aa00000000000000000000000000000000000000000000000000000000000001"
	shaB = "aa00000000000000000000000000000000000000000000000000000000000002"
)

// mustBinding returns a function that takes a binding constructor's
// results and fails the test on an error.
func mustBinding(t *testing.T) func(Binding, error) Binding {
	return func(b Binding, err error) Binding {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
}

// A sealed value opens with its binding and with nothing else: another
// table, column, store, hash, part or location, a flipped byte anywhere, a
// value moved to another row, or another key. Counter-proof: leave the
// store out of the row binding (Binding.encode), and the value moved to
// another store opens: the test fails at "store".
func TestSealBinding(t *testing.T) {
	must := mustBinding(t)
	k := testKeys(t, 1)
	plain := []byte("Subject: zäqmarkerone")
	row := must(MessageBinding("sealed_meta", 7, shaA))
	sealed, err := k.Seal(row, plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) != len(plain)+Overhead || Overhead != 35 {
		t.Fatalf("length %d for %d bytes of plaintext (overhead %d)", len(sealed), len(plain), Overhead)
	}
	if bytes.Contains(sealed, plain) || bytes.Contains(sealed, []byte("zäq")) {
		t.Fatal("the sealed value contains the plaintext")
	}
	got, err := k.Open(row, sealed)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("open: %q %v", got, err)
	}
	if id, err := KeyID(sealed); err != nil || id != 1 {
		t.Fatalf("key id %d %v", id, err)
	}

	others := map[string]Binding{
		"column":     must(MessageBinding("sealed_body", 7, shaA)),
		"store":      must(MessageBinding("sealed_meta", 8, shaA)),
		"hash":       must(MessageBinding("sealed_meta", 7, shaB)),
		"table":      must(AttachmentBinding("sealed_meta", 7, shaA, 0)),
		"envelope":   must(EnvelopeBinding("sealed_meta", 7)),
		"attachment": must(AttachmentBinding("sealed", 7, shaA, 1)),
	}
	for what, b := range others {
		if _, err := k.Open(b, sealed); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: %v", what, err)
		}
	}

	// Attachment parts and envelope locations.
	part := must(AttachmentBinding("sealed", 7, shaA, 1))
	sp, err := k.Seal(part, plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Open(must(AttachmentBinding("sealed", 7, shaA, 2)), sp); !errors.Is(err, ErrUnreadable) {
		t.Errorf("part: %v", err)
	}
	if _, err := k.Open(part, sp); err != nil {
		t.Errorf("own part: %v", err)
	}
	env := must(EnvelopeBinding("sealed", 41))
	se, err := k.Seal(env, plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Open(must(EnvelopeBinding("sealed", 42)), se); !errors.Is(err, ErrUnreadable) {
		t.Errorf("location: %v", err)
	}
	if _, err := k.Open(env, se); err != nil {
		t.Errorf("own location: %v", err)
	}

	// A user's own tags and note.
	own := must(AnnotationBinding("sealed", 5, shaA))
	so, err := k.Seal(own, plain)
	if err != nil {
		t.Fatal(err)
	}
	for what, b := range map[string]Binding{
		"another user":      must(AnnotationBinding("sealed", 6, shaA)),
		"another message":   must(AnnotationBinding("sealed", 5, shaB)),
		"the message's row": must(MessageBinding("sealed", 5, shaA)),
	} {
		if _, err := k.Open(b, so); !errors.Is(err, ErrUnreadable) {
			t.Errorf("own tags and note, %s: %v", what, err)
		}
	}
	if got, err := k.Open(own, so); err != nil || !bytes.Equal(got, plain) {
		t.Errorf("own tags and note: %q %v", got, err)
	}

	// Every flipped bit of the value fails, the header included.
	for i := range sealed {
		m := bytes.Clone(sealed)
		m[i] ^= 0x01
		if _, err := k.Open(row, m); err == nil {
			t.Fatalf("flipped byte %d opens", i)
		}
	}
	// Truncated and extended values fail.
	if _, err := k.Open(row, sealed[:len(sealed)-1]); err == nil {
		t.Error("truncated value opens")
	}
	if _, err := k.Open(row, append(bytes.Clone(sealed), 0)); err == nil {
		t.Error("extended value opens")
	}
	if _, err := k.Open(row, sealed[:Overhead-1]); !errors.Is(err, ErrUnreadable) {
		t.Errorf("too short: %v", err)
	}
	// Another key under the same id does not open it.
	other := NewKeys()
	if err := other.Add(1, testContentKey(9)); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Open(row, sealed); !errors.Is(err, ErrUnreadable) {
		t.Errorf("other key material: %v", err)
	}
}

// Values name their content key: with two keys open, a value under the
// old key still opens and new values use the newest; a value under a key
// that is not open, and any value without keys, fails and says so.
func TestSealKeys(t *testing.T) {
	must := mustBinding(t)
	old := testKeys(t, 1)
	row := must(MessageBinding("sealed_body", 3, shaA))
	under1, err := old.Seal(row, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	both := testKeys(t, 2, 1)
	if both.Current() != 2 || len(both.IDs()) != 2 {
		t.Fatalf("current %d ids %v", both.Current(), both.IDs())
	}
	if got, err := both.Open(row, under1); err != nil || string(got) != "x" {
		t.Fatalf("old key: %q %v", got, err)
	}
	under2, err := both.Seal(row, []byte("y"))
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := KeyID(under2); id != 2 {
		t.Fatalf("sealed under %d", id)
	}
	if _, err := old.Open(row, under2); !errors.Is(err, ErrUnknownKey) || !strings.Contains(err.Error(), "content key 2") {
		t.Errorf("key not open: %v", err)
	}
	var none *Keys
	if _, err := none.Open(row, under1); !errors.Is(err, ErrKeysNotOpen) {
		t.Errorf("no keys: %v", err)
	}
	if _, err := none.Seal(row, []byte("x")); !errors.Is(err, ErrKeysNotOpen) {
		t.Errorf("seal without keys: %v", err)
	}
	if _, err := NewKeys().Seal(row, []byte("x")); !errors.Is(err, ErrKeysNotOpen) {
		t.Errorf("seal with an empty set: %v", err)
	}
	if err := both.Add(1, testContentKey(1)); err == nil {
		t.Error("a key added twice")
	}
	if err := both.Add(0, testContentKey(1)); err == nil {
		t.Error("key id 0 added")
	}
}

// Bindings refuse what cannot name a row: store 0 and below, hashes that
// are not 64 lower-case hex digits, empty columns, negative parts and
// locations. Errors name the binding, never content.
func TestBindingChecks(t *testing.T) {
	must := mustBinding(t)
	for what, err := range map[string]error{
		"store 0":   func() error { _, err := MessageBinding("c", 0, shaA); return err }(),
		"short sha": func() error { _, err := MessageBinding("c", 1, shaA[1:]); return err }(),
		"upper sha": func() error { _, err := MessageBinding("c", 1, strings.ToUpper(shaA)); return err }(),
		"column":    func() error { _, err := MessageBinding("", 1, shaA); return err }(),
		"part":      func() error { _, err := AttachmentBinding("c", 1, shaA, -1); return err }(),
		"location":  func() error { _, err := EnvelopeBinding("c", 0); return err }(),
		"user":      func() error { _, err := AnnotationBinding("c", 0, shaA); return err }(),
		"own sha":   func() error { _, err := AnnotationBinding("c", 1, shaA[1:]); return err }(),
	} {
		if err == nil {
			t.Errorf("%s accepted", what)
		}
	}
	k := testKeys(t, 1)
	if _, err := k.Seal(Binding{}, []byte("x")); err == nil {
		t.Error("sealed without a binding")
	}
	b := must(AttachmentBinding("sealed", 5, shaA, 3))
	if s := b.String(); s != "attachment_texts.sealed of row (5, "+shaA+") part 3" {
		t.Errorf("String: %s", s)
	}
	if s := must(AnnotationBinding("sealed", 5, shaA)).String(); s != "message_annotations.sealed of user 5 on message "+shaA {
		t.Errorf("String: %s", s)
	}
}

// The format is frozen: a fixed content key, salt and binding give these
// bytes. A change of the layout, the key derivation, the binding encoding
// or the associated data changes them.
func TestSealKnownAnswer(t *testing.T) {
	must := mustBinding(t)
	k := testKeys(t, 1)
	var salt [SaltSize]byte
	for i := range salt {
		salt[i] = byte(i)
	}
	for body, b := range map[string]Binding{
		frozenSealBody:       must(MessageBinding("sealed_meta", 7, shaA)),
		frozenAnnotationBody: must(AnnotationBinding("sealed", 7, shaA)),
	} {
		sealed, err := k.sealSalt(b, []byte("hello"), 1, salt)
		if err != nil {
			t.Fatal(err)
		}
		got := hex.EncodeToString(sealed)
		// version 1, content key 1, the salt, then ciphertext and tag.
		if want := "010001" + hex.EncodeToString(salt[:]) + body; got != want {
			t.Errorf("sealed value of %s changed:\n got %s\nwant %s", b, got, want)
		}
		if plain, err := k.Open(b, sealed); err != nil || string(plain) != "hello" {
			t.Errorf("open: %q %v", plain, err)
		}
	}
	// The binding of own tags and notes, written out.
	want := bindingTag + "\x13message_annotations" + "\x06sealed" + "\x00\x00\x00\x00\x00\x00\x00\x07" + string(must2(hex.DecodeString(shaA))) + "\x01"
	if got := must(AnnotationBinding("sealed", 7, shaA)).encode(1); string(got) != want {
		t.Errorf("binding %q, want %q", got, want)
	}
}

func must2(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// frozenSealBody and frozenAnnotationBody are the ciphertexts and tags of
// TestSealKnownAnswer.
const (
	frozenSealBody       = "d48ff720aa06f3a0c5dacb133d0d520e3551396e2c"
	frozenAnnotationBody = "a2b9f7e19cf9fb32bccc7b31f98f7e81a2c08766f3"
)
