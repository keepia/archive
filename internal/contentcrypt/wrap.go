package contentcrypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
)

// Domain separation of the content key wrap.
const (
	// wrapInfo derives the wrapping key from a data key.
	wrapInfo = "keepia-archive content key wrap v1"
	// wrapAADTag starts the associated data of a wrapped content key.
	wrapAADTag = "keepia-archive content key wrap v1\x00"
	// archiveIDSize is the length of the keyring's archive id.
	archiveIDSize = 16
	nonceSize     = 12
	// WrappedSize is the length of a wrapped content key: nonce ‖ sealed
	// key ‖ tag.
	WrappedSize = nonceSize + KeySize + TagSize
)

// ErrWrapped means a wrapped content key does not unwrap with the data key it
// names (another data key under that id, another archive, or modified).
var ErrWrapped = errors.New("the content key does not unwrap")

// NewContentKey returns a new random content key.
func NewContentKey() ([]byte, error) {
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	return k, nil
}

// Wrap is where a content key is wrapped: the keyring's archive id (32 hex
// digits), the content key's id and the data key's id. It is the
// associated data of the wrapped key.
type Wrap struct {
	ArchiveID    string
	ContentKeyID uint16
	DataKeyID    uint32
}

func (w Wrap) aad() ([]byte, error) {
	id, err := hex.DecodeString(w.ArchiveID)
	if err != nil || len(id) != archiveIDSize {
		return nil, errors.New("the archive id must be 32 hex digits")
	}
	if w.ContentKeyID == 0 || w.DataKeyID == 0 {
		return nil, errors.New("content key id and data key id must not be 0")
	}
	b := make([]byte, 0, len(wrapAADTag)+archiveIDSize+2+4)
	b = append(b, wrapAADTag...)
	b = append(b, id...)
	b = binary.BigEndian.AppendUint16(b, w.ContentKeyID)
	return binary.BigEndian.AppendUint32(b, w.DataKeyID), nil
}

func wrapAEAD(dataKey []byte) (cipher.AEAD, error) {
	if len(dataKey) != KeySize {
		return nil, fmt.Errorf("a data key must be %d bytes", KeySize)
	}
	key, err := hkdf.Key(sha256.New, dataKey, nil, wrapInfo, KeySize)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// WrapKey wraps the content key under dataKey: AES-256-GCM under
// HKDF-SHA256(data key, no salt, wrapInfo), a random nonce, and w as
// associated data. The result is nonce ‖ sealed key ‖ tag.
func WrapKey(dataKey []byte, w Wrap, contentKey []byte) ([]byte, error) {
	var nonce [nonceSize]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return wrapKeyNonce(dataKey, w, contentKey, nonce)
}

// wrapKeyNonce is WrapKey with the nonce given: WrapKey passes a random one,
// the known-answer test a fixed one.
func wrapKeyNonce(dataKey []byte, w Wrap, contentKey []byte, nonce [nonceSize]byte) ([]byte, error) {
	if len(contentKey) != KeySize {
		return nil, fmt.Errorf("a content key must be %d bytes", KeySize)
	}
	ad, err := w.aad()
	if err != nil {
		return nil, err
	}
	aead, err := wrapAEAD(dataKey)
	if err != nil {
		return nil, err
	}
	out := make([]byte, nonceSize, WrappedSize)
	copy(out, nonce[:])
	return aead.Seal(out, out[:nonceSize], contentKey, ad), nil
}

// UnwrapKey opens a content key wrapped by WrapKey. A wrong data key, a
// modified value or another Wrap fails with ErrWrapped, which names the
// content key id, never a key.
func UnwrapKey(dataKey []byte, w Wrap, wrapped []byte) ([]byte, error) {
	ad, err := w.aad()
	if err != nil {
		return nil, err
	}
	aead, err := wrapAEAD(dataKey)
	if err != nil {
		return nil, err
	}
	if len(wrapped) != WrappedSize {
		return nil, fmt.Errorf("%w: content key %d has a wrapped form of %d bytes", ErrWrapped, w.ContentKeyID, len(wrapped))
	}
	key, err := aead.Open(nil, wrapped[:nonceSize], wrapped[nonceSize:], ad)
	if err != nil {
		return nil, fmt.Errorf("%w: content key %d under data key %08x", ErrWrapped, w.ContentKeyID, w.DataKeyID)
	}
	return key, nil
}
