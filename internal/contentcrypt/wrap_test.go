package contentcrypt

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

const testArchiveID = "0123456789abcdef0123456789abcdef"

// A wrapped content key opens with its data key and its Wrap only:
// another data key, another archive, content key id or data key id, or a
// flipped byte fail with ErrWrapped, naming the content key's id and never
// a key. Counter-proof: leave the content key id out of the associated
// data (Wrap.aad), and the key wrapped as 1 opens as 2: the test fails at
// "content key id".
func TestWrapKey(t *testing.T) {
	dk := bytes.Repeat([]byte{0x5a}, KeySize)
	ck, err := NewContentKey()
	if err != nil {
		t.Fatal(err)
	}
	w := Wrap{ArchiveID: testArchiveID, ContentKeyID: 1, DataKeyID: 0xdeadbeef}
	wrapped, err := WrapKey(dk, w, ck)
	if err != nil {
		t.Fatal(err)
	}
	if len(wrapped) != WrappedSize || bytes.Contains(wrapped, ck) {
		t.Fatalf("wrapped form of %d bytes", len(wrapped))
	}
	got, err := UnwrapKey(dk, w, wrapped)
	if err != nil || !bytes.Equal(got, ck) {
		t.Fatalf("unwrap: %v", err)
	}
	otherArchive := w
	otherArchive.ArchiveID = strings.Repeat("f", 32)
	otherCK, otherDK := w, w
	otherCK.ContentKeyID = 2
	otherDK.DataKeyID = 1
	for what, try := range map[string]func() error{
		"data key":       func() error { _, err := UnwrapKey(bytes.Repeat([]byte{1}, KeySize), w, wrapped); return err },
		"archive":        func() error { _, err := UnwrapKey(dk, otherArchive, wrapped); return err },
		"content key id": func() error { _, err := UnwrapKey(dk, otherCK, wrapped); return err },
		"data key id":    func() error { _, err := UnwrapKey(dk, otherDK, wrapped); return err },
		"length":         func() error { _, err := UnwrapKey(dk, w, wrapped[1:]); return err },
	} {
		err := try()
		if !errors.Is(err, ErrWrapped) {
			t.Errorf("%s: %v", what, err)
			continue
		}
		if strings.Contains(err.Error(), string(ck)) {
			t.Errorf("%s: the error holds the key", what)
		}
	}
	for i := range wrapped {
		m := bytes.Clone(wrapped)
		m[i] ^= 0x80
		if _, err := UnwrapKey(dk, w, m); !errors.Is(err, ErrWrapped) {
			t.Fatalf("flipped byte %d: %v", i, err)
		}
	}
	if _, err := WrapKey(dk, Wrap{ArchiveID: "xyz", ContentKeyID: 1, DataKeyID: 1}, ck); err == nil {
		t.Error("a bad archive id accepted")
	}
	if _, err := WrapKey(dk, Wrap{ArchiveID: testArchiveID, DataKeyID: 1}, ck); err == nil {
		t.Error("content key id 0 accepted")
	}
	if _, err := WrapKey(dk[:16], w, ck); err == nil {
		t.Error("a short data key accepted")
	}
}
