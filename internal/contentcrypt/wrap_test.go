package contentcrypt

import (
	"bytes"
	"encoding/hex"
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

// The wrapped form is frozen: a fixed data key, Wrap, content key and nonce
// give these bytes, and these bytes unwrap to that content key, so content
// keys wrapped by an existing installation stay readable. A change of
// wrapInfo (the key derivation), wrapAADTag or the order and width of the
// ids (the associated data), the cipher or the layout changes them. Both
// expected values are hex on purpose: a search and replace of the label
// text does not reach them.
func TestWrapKeyKnownAnswer(t *testing.T) {
	dk := make([]byte, KeySize)
	for i := range dk {
		dk[i] = byte(i)
	}
	ck := testContentKey(0x11)
	var nonce [nonceSize]byte
	for i := range nonce {
		nonce[i] = 0xa0 + byte(i)
	}
	w := Wrap{ArchiveID: testArchiveID, ContentKeyID: 1, DataKeyID: 0xdeadbeef}

	ad, err := w.aad()
	if err != nil {
		t.Fatal(err)
	}
	// wrapAADTag ‖ archive id ‖ content key id (2 bytes) ‖ data key id (4 bytes).
	if got := hex.EncodeToString(ad); got != frozenWrapAAD {
		t.Fatalf("associated data changed:\n got %s\nwant %s", got, frozenWrapAAD)
	}

	wrapped, err := wrapKeyNonce(dk, w, ck, nonce)
	if err != nil {
		t.Fatal(err)
	}
	// The nonce, then the sealed key and tag.
	if got, want := hex.EncodeToString(wrapped), hex.EncodeToString(nonce[:])+frozenWrapBody; got != want {
		t.Fatalf("wrapped content key changed:\n got %s\nwant %s", got, want)
	}

	stored, err := hex.DecodeString(hex.EncodeToString(nonce[:]) + frozenWrapBody)
	if err != nil {
		t.Fatal(err)
	}
	got, err := UnwrapKey(dk, w, stored)
	if err != nil || !bytes.Equal(got, ck) {
		t.Fatalf("the frozen wrapped key does not unwrap: %v", err)
	}
}

// frozenWrapAAD is the associated data of TestWrapKeyKnownAnswer: the bytes
// of "keepia-archive content key wrap v1\x00", the archive id, 0001 and
// deadbeef.
const frozenWrapAAD = "" +
	"6b65657069612d6172636869766520636f6e74656e74206b65792077726170207631" + "00" +
	"0123456789abcdef0123456789abcdef" + "0001" + "deadbeef"

// frozenWrapBody is the sealed content key and tag of TestWrapKeyKnownAnswer.
const frozenWrapBody = "4df618d9e383ba77753da62c4ba687b5e8b4f9f6316ba4b896307683a920044c889cec2946d930be7d4825ea52631c41"
