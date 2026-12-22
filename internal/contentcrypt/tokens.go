package contentcrypt

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"hash"
)

// Sizes of the keyed search index (docs/development/architecture.md,
// "Content encryption"). Changing them changes the format.
const (
	// tokenBytes of the HMAC make a token: 64 bits, 13 base32 digits.
	tokenBytes = 8
	// tagBytes of the HMAC make a tag: 128 bits, 32 hex digits.
	tagBytes = 16
	// tagDomain starts the input of every tag: one function for
	// Message-ID, In-Reply-To, References and the thread ID, so equality
	// across these columns holds as it does on plaintext.
	tagDomain = "msgid"
	// addressDomain starts the input of an envelope address's tag
	// (pklnx/archivum#128), so an address tag never equals a Message-ID
	// tag.
	addressDomain = "addr"
)

// tokenEncoding is lower-case base32 without padding: a token is a
// tsvector lexeme as it is, with no character a tsquery would treat
// specially.
var tokenEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// indexKeys are the token key and the tag key of one content key.
type indexKeys struct {
	token, tag []byte
}

func deriveIndexKeys(key []byte) (indexKeys, error) {
	tok, err := hkdf.Key(sha256.New, key, nil, tokenKeyInfo, KeySize)
	if err != nil {
		return indexKeys{}, err
	}
	tag, err := hkdf.Key(sha256.New, key, nil, tagKeyInfo, KeySize)
	if err != nil {
		return indexKeys{}, err
	}
	return indexKeys{token: tok, tag: tag}, nil
}

// Indexer computes the keyed search tokens and tags under one content
// key. It is not safe for concurrent use; make one per batch.
type Indexer struct {
	id       uint16
	tok, tag hash.Hash
	sum      []byte
}

// Indexer returns the indexer of the content key id; the writers pass
// Current(), so tokens and tags are under the key a row is sealed with.
func (k *Keys) Indexer(id uint16) (*Indexer, error) {
	if k == nil || k.current == 0 {
		return nil, ErrKeysNotOpen
	}
	ik, ok := k.index[id]
	if !ok {
		return nil, fmt.Errorf("%w: content key %d", ErrUnknownKey, id)
	}
	return &Indexer{id: id, tok: hmac.New(sha256.New, ik.token), tag: hmac.New(sha256.New, ik.tag), sum: make([]byte, 0, sha256.Size)}, nil
}

// KeyID is the content key the indexer works under.
func (x *Indexer) KeyID() uint16 { return x.id }

func (x *Indexer) mac(h hash.Hash, field, value string) []byte {
	h.Reset()
	h.Write([]byte(field))
	h.Write([]byte{0})
	h.Write([]byte(value))
	x.sum = h.Sum(x.sum[:0])
	return x.sum
}

// Token is the search token of word in field:
// base32(HMAC-SHA256(token key, field ‖ 0 ‖ word)[:8]), 13 lower-case
// characters. The fields are the store's ("t" full text, "s" subject, "f"
// From, "r" To and Cc, "a" attachment names, "e" envelope recipients).
func (x *Indexer) Token(field, word string) string {
	return tokenEncoding.EncodeToString(x.mac(x.tok, field, word)[:tokenBytes])
}

// Tag is the tag of a Message-ID (also In-Reply-To, a reference or a
// thread ID): hex(HMAC-SHA256(tag key, "msgid" ‖ 0 ‖ id)[:16]).
func (x *Indexer) Tag(id string) string {
	return hex.EncodeToString(x.mac(x.tag, tagDomain, id)[:tagBytes])
}

// AddressTag is the tag of an envelope address, a whole address in lower
// case as store.EnvelopeAddressKeys yields it:
// hex(HMAC-SHA256(tag key, "addr" ‖ 0 ‖ address)[:16]). Its own domain
// keeps it apart from the tags of Tag.
func (x *Indexer) AddressTag(address string) string {
	return hex.EncodeToString(x.mac(x.tag, addressDomain, address)[:tagBytes])
}
