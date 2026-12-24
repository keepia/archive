// Package contentcrypt seals the content of message rows, attachment texts
// and envelopes in PostgreSQL for accounts with content encryption
// (pklnx/archivum#22): the sealed value format with its bindings, and the
// instance content key, wrapped under a data key of encryption at rest. It
// uses only the Go standard library. The format is specified in
// docs/development/architecture.md, "Content encryption"; the known-answer
// test in seal_test.go freezes it.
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
	"slices"
)

// Format constants. Changing any of them changes the format.
const (
	// Version1 is the format of sealed values, and the crypt_version of a
	// sealed row. 0 is plaintext.
	Version1 = 1
	// KeySize is the length of a content key and of every key derived
	// from it (AES-256).
	KeySize = 32
	// SaltSize is the length of the random salt of a sealed value.
	SaltSize = 16
	// TagSize is the length of the AES-GCM tag.
	TagSize = 16
	// HeaderSize is version (1) ‖ content key id (2) ‖ salt (16).
	HeaderSize = 1 + 2 + SaltSize
	// Overhead is what a sealed value adds to its plaintext.
	Overhead = HeaderSize + TagSize

	// valueInfo is the HKDF info prefix of a value key; the binding
	// follows.
	valueInfo = "keepia-archive content v1"
	// sealKeyInfo derives the seal key from a content key.
	sealKeyInfo = "keepia-archive content seal key v1"
	// tokenKeyInfo and tagKeyInfo derive the token key and the tag key
	// of search from a content key (tokens.go).
	tokenKeyInfo = "keepia-archive content token key v1"
	tagKeyInfo   = "keepia-archive content tag key v1"
	// bindingTag starts every binding.
	bindingTag = "keepia-archive content binding v1\x00"
)

// The tables whose columns hold sealed values.
const (
	TableMessages        = "messages"
	TableAttachmentTexts = "attachment_texts"
	TableEnvelopes       = "envelopes"
	TableAnnotations     = "message_annotations"
)

// Errors. Every refusal wraps one of them, so callers can tell them apart
// with errors.Is. None of them ever contains key material or plaintext.
var (
	// ErrKeysNotOpen: a sealed value was met, or one is to be written,
	// without the content keys.
	ErrKeysNotOpen = errors.New("content keys are not open")
	// ErrUnknownKey: the value names a content key that is not open.
	ErrUnknownKey = errors.New("sealed with a content key that is not open")
	// ErrUnreadable: the value is malformed, of another format version,
	// or fails authentication (modified, or moved from another row,
	// column, store, hash, part or location).
	ErrUnreadable = errors.New("sealed value does not open")
)

// Binding is what a sealed value belongs to: its table and column and
// either its row (store, SHA-256 and, for attachment texts, the part) or,
// for envelopes, its location, or, for a user's own tags and note, the user
// and the SHA-256. It is the associated data of the value and part of its
// key derivation, so a value copied anywhere else does not open. Build one
// with MessageBinding, AttachmentBinding, EnvelopeBinding or
// AnnotationBinding.
type Binding struct {
	table, column string
	store         int64
	sha           [sha256.Size]byte
	part          int32 // attachment texts only
	location      int64 // envelopes only
	user          int64 // own tags and notes only
}

// MessageBinding binds a value to column of the message row (store,
// sha256). sha256 is the row's hash in lower-case hex.
func MessageBinding(column string, store int64, sha string) (Binding, error) {
	return rowBinding(TableMessages, column, store, sha, 0)
}

// AttachmentBinding binds a value to column of the attachment text
// (store, sha256, part).
func AttachmentBinding(column string, store int64, sha string, part int) (Binding, error) {
	if part < 0 || part > 1<<31-1 {
		return Binding{}, fmt.Errorf("attachment part %d out of range", part)
	}
	return rowBinding(TableAttachmentTexts, column, store, sha, int32(part)) //nolint:gosec // checked above
}

// EnvelopeBinding binds a value to column of the envelope of the location
// id. A location can move to another store (the separation of #35), so
// the binding leaves the store out.
func EnvelopeBinding(column string, location int64) (Binding, error) {
	if err := checkColumn(column); err != nil {
		return Binding{}, err
	}
	if location <= 0 {
		return Binding{}, fmt.Errorf("location id %d out of range", location)
	}
	return Binding{table: TableEnvelopes, column: column, location: location}, nil
}

// AnnotationBinding binds a value to column of the user's own entry on the
// message sha (pklnx/archivum#269). An entry belongs to a message, not to
// one of its copies, so the binding has no store.
func AnnotationBinding(column string, user int64, sha string) (Binding, error) {
	if err := checkColumn(column); err != nil {
		return Binding{}, err
	}
	if user <= 0 {
		return Binding{}, fmt.Errorf("user id %d out of range", user)
	}
	b := Binding{table: TableAnnotations, column: column, user: user}
	if err := b.setSHA(sha); err != nil {
		return Binding{}, err
	}
	return b, nil
}

func rowBinding(table, column string, store int64, sha string, part int32) (Binding, error) {
	if err := checkColumn(column); err != nil {
		return Binding{}, err
	}
	if store <= 0 {
		// Store 0 and group stores never hold sealed rows; store ids are
		// positive.
		return Binding{}, fmt.Errorf("store id %d out of range", store)
	}
	b := Binding{table: table, column: column, store: store, part: part}
	if err := b.setSHA(sha); err != nil {
		return Binding{}, err
	}
	return b, nil
}

func (b *Binding) setSHA(sha string) error {
	if len(sha) != hex.EncodedLen(sha256.Size) || !isLowerHex(sha) {
		return fmt.Errorf("binding needs a SHA-256 of 64 lower-case hex digits, got %d characters", len(sha))
	}
	_, _ = hex.Decode(b.sha[:], []byte(sha))
	return nil
}

func checkColumn(column string) error {
	if column == "" || len(column) > 63 {
		return errors.New("binding needs a column name of 1 to 63 bytes")
	}
	return nil
}

func isLowerHex(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// String names the binding for errors and logs: table, column and row,
// location or user, never content.
func (b Binding) String() string {
	if b.table == TableEnvelopes {
		return fmt.Sprintf("%s.%s of location %d", b.table, b.column, b.location)
	}
	if b.table == TableAnnotations {
		return fmt.Sprintf("%s.%s of user %d on message %x", b.table, b.column, b.user, b.sha)
	}
	s := fmt.Sprintf("%s.%s of row (%d, %x)", b.table, b.column, b.store, b.sha)
	if b.table == TableAttachmentTexts {
		s += fmt.Sprintf(" part %d", b.part)
	}
	return s
}

// encode is the canonical form of the binding for the format version:
// bindingTag ‖ table length (1) ‖ table ‖ column length (1) ‖ column ‖
// then for messages store (int64) ‖ SHA-256 (32); for attachment texts
// store ‖ SHA-256 ‖ part (int32); for envelopes location id (int64); for
// own tags and notes user id (int64) ‖ SHA-256; and last the
// crypt_version (1). All integers big-endian.
func (b Binding) encode(version byte) []byte {
	out := make([]byte, 0, len(bindingTag)+2+len(b.table)+len(b.column)+8+sha256.Size+4+1)
	out = append(out, bindingTag...)
	out = append(out, byte(len(b.table))) //nolint:gosec // a table name of the constants above
	out = append(out, b.table...)
	out = append(out, byte(len(b.column))) //nolint:gosec // at most 63 bytes, checked at construction
	out = append(out, b.column...)
	switch b.table {
	case TableEnvelopes:
		out = binary.BigEndian.AppendUint64(out, uint64(b.location)) //nolint:gosec // positive, checked at construction
	case TableAnnotations:
		out = binary.BigEndian.AppendUint64(out, uint64(b.user)) //nolint:gosec // positive, checked at construction
		out = append(out, b.sha[:]...)
	default:
		out = binary.BigEndian.AppendUint64(out, uint64(b.store)) //nolint:gosec // positive, checked at construction
		out = append(out, b.sha[:]...)
		if b.table == TableAttachmentTexts {
			out = binary.BigEndian.AppendUint32(out, uint32(b.part)) //nolint:gosec // non-negative, checked at construction
		}
	}
	return append(out, version)
}

// Keys are the open content keys of an instance: per content key id its
// seal key and the token and tag keys of search (tokens.go), and which one
// is current (the one new values are sealed under). The zero value holds
// none and is ready to use, as NewKeys' result is; a nil *Keys is "not
// open".
type Keys struct {
	seal    map[uint16][]byte
	index   map[uint16]indexKeys
	current uint16
}

// NewKeys returns an empty set of open content keys.
func NewKeys() *Keys { return &Keys{} }

// Add opens the content key id (key, KeySize bytes) into the set. The
// highest id added is current, as the newest key not retired is.
func (k *Keys) Add(id uint16, key []byte) error {
	if id == 0 {
		return errors.New("content key id 0")
	}
	if len(key) != KeySize {
		return fmt.Errorf("a content key must be %d bytes", KeySize)
	}
	if _, dup := k.seal[id]; dup {
		return fmt.Errorf("content key %d added twice", id)
	}
	sk, err := hkdf.Key(sha256.New, key, nil, sealKeyInfo, KeySize)
	if err != nil {
		return err
	}
	ik, err := deriveIndexKeys(key)
	if err != nil {
		return err
	}
	if k.seal == nil {
		k.seal, k.index = map[uint16][]byte{}, map[uint16]indexKeys{}
	}
	k.seal[id], k.index[id] = sk, ik
	k.current = max(k.current, id)
	return nil
}

// IDs lists the open content key ids in ascending order.
func (k *Keys) IDs() []uint16 {
	if k == nil {
		return nil
	}
	ids := make([]uint16, 0, len(k.seal))
	for id := range k.seal {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Current is the id new values are sealed under; 0 when no key is open.
func (k *Keys) Current() uint16 {
	if k == nil {
		return 0
	}
	return k.current
}

// valueAEAD derives the value key HKDF-SHA256(seal key, salt, valueInfo ‖
// binding) and returns AES-256-GCM under it.
func valueAEAD(sealKey, salt, binding []byte) (cipher.AEAD, error) {
	info := make([]byte, 0, len(valueInfo)+len(binding))
	info = append(append(info, valueInfo...), binding...)
	key, err := hkdf.Key(sha256.New, sealKey, salt, string(info), KeySize)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// zeroNonce: every value has its own key (a random salt in its
// derivation), so the nonce is never reused under a key.
var zeroNonce [12]byte

// Seal seals plaintext for binding under the current content key:
// version (1) ‖ content key id (2) ‖ salt (16) ‖ ciphertext ‖ GCM tag
// (16). The associated data is the header and the binding.
func (k *Keys) Seal(b Binding, plaintext []byte) ([]byte, error) {
	if k == nil || k.current == 0 {
		return nil, ErrKeysNotOpen
	}
	var salt [SaltSize]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return nil, err
	}
	return k.sealSalt(b, plaintext, k.current, salt)
}

func (k *Keys) sealSalt(b Binding, plaintext []byte, id uint16, salt [SaltSize]byte) ([]byte, error) {
	if b.table == "" {
		return nil, errors.New("sealing without a binding")
	}
	sk, ok := k.seal[id]
	if !ok {
		return nil, fmt.Errorf("%w: content key %d", ErrUnknownKey, id)
	}
	out := make([]byte, HeaderSize, HeaderSize+len(plaintext)+TagSize)
	out[0] = Version1
	binary.BigEndian.PutUint16(out[1:3], id)
	copy(out[3:HeaderSize], salt[:])
	bind := b.encode(Version1)
	aead, err := valueAEAD(sk, salt[:], bind)
	if err != nil {
		return nil, err
	}
	return aead.Seal(out, zeroNonce[:], plaintext, aad(out[:HeaderSize], bind)), nil //nolint:gosec // a key of its own per value (random salt in the derivation), so the zero nonce is used once per key
}

func aad(header, binding []byte) []byte {
	a := make([]byte, 0, len(header)+len(binding))
	return append(append(a, header...), binding...)
}

// KeyID is the content key id a sealed value names, without opening it.
func KeyID(sealed []byte) (uint16, error) {
	if len(sealed) < Overhead || sealed[0] != Version1 {
		return 0, fmt.Errorf("%w: malformed or of an unknown version", ErrUnreadable)
	}
	return binary.BigEndian.Uint16(sealed[1:3]), nil
}

// Open opens a value sealed for binding. A value of another binding, a
// modified value or one of an unknown version fails with ErrUnreadable; a
// value under a content key that is not open with ErrUnknownKey; without
// keys with ErrKeysNotOpen. The error names the binding and the key id,
// never content.
func (k *Keys) Open(b Binding, sealed []byte) ([]byte, error) {
	if b.table == "" {
		return nil, errors.New("opening without a binding")
	}
	if k == nil {
		return nil, fmt.Errorf("%w: %s", ErrKeysNotOpen, b)
	}
	id, err := KeyID(sealed)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", b, err)
	}
	sk, ok := k.seal[id]
	if !ok {
		return nil, fmt.Errorf("%w: content key %d (%s)", ErrUnknownKey, id, b)
	}
	bind := b.encode(sealed[0])
	aead, err := valueAEAD(sk, sealed[3:HeaderSize], bind)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, zeroNonce[:], sealed[HeaderSize:], aad(sealed[:HeaderSize], bind))
	if err != nil {
		return nil, fmt.Errorf("%w: %s under content key %d", ErrUnreadable, b, id)
	}
	return plain, nil
}
