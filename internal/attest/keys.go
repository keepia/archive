package attest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// File names in the attestation directory (<data dir>/attest).
const (
	DefaultKeyFile  = "signing.key"
	PublicKeyFile   = "signing.pub"
	RetiredKeysFile = "retired-keys.pem"
	ChainFile       = "attestations.jsonl"
	LeavesDir       = "leaves"
)

// ErrEd25519Only is returned for a text signed with Ed25519 only whose
// Ed25519 key belongs to a hybrid key set: such a key never vouches alone.
var ErrEd25519Only = errors.New("signed with Ed25519 only, but its key belongs to a hybrid key set; " +
	"an Ed25519-only signature is not accepted for it")

// KeySet is one signing key set: an Ed25519 key and, for a hybrid set,
// its ML-DSA-65 partner (PQ nil: Ed25519-only).
type KeySet struct {
	Ed ed25519.PublicKey
	PQ *mldsa.PublicKey
}

// Hybrid reports whether the set has an ML-DSA-65 key.
func (s KeySet) Hybrid() bool { return s.PQ != nil }

// Equal reports whether both sets hold the same keys.
func (s KeySet) Equal(o KeySet) bool {
	if !s.Ed.Equal(o.Ed) || s.Hybrid() != o.Hybrid() {
		return false
	}
	return !s.Hybrid() || s.PQ.Equal(o.PQ)
}

// EdKey is EncodeKey of the Ed25519 key.
func (s KeySet) EdKey() string { return EncodeKey(s.Ed) }

// PQKey is EncodePQKey of the ML-DSA-65 key, "" for an Ed25519-only set.
func (s KeySet) PQKey() string {
	if s.PQ == nil {
		return ""
	}
	return EncodePQKey(s.PQ)
}

// Keys are the trusted key sets, by EncodeKey of the Ed25519 key. The value
// is EncodePQKey of the set's ML-DSA-65 key, "" for an Ed25519-only set.
type Keys map[string]string

// Add adds a key set. The same set twice is fine; an Ed25519 key in two
// different sets, or an ML-DSA-65 key with two Ed25519 keys, is a conflict:
// a rotation always creates a fresh Ed25519 key, so a conflict is never
// legitimate.
func (k Keys) Add(s KeySet) error {
	ed, pq := s.EdKey(), s.PQKey()
	if have, ok := k[ed]; ok {
		if have != pq {
			return fmt.Errorf("key sets conflict: Ed25519 key %s belongs to two different key sets", ed)
		}
		return nil
	}
	if pq != "" {
		for _, have := range k {
			if have == pq {
				return fmt.Errorf("key sets conflict: ML-DSA-65 key %s… belongs to two different key sets", pq[:16])
			}
		}
	}
	k[ed] = pq
	return nil
}

// Trust checks that ed (EncodeKey) and pq (EncodePQKey, "" for a text
// signed with Ed25519 only) are a trusted key set.
func (k Keys) Trust(ed, pq string) error {
	partner, ok := k[ed]
	switch {
	case !ok:
		return ErrUntrustedKey
	case pq == "" && partner != "":
		return ErrEd25519Only
	case pq != partner:
		return fmt.Errorf("%w (the ML-DSA-65 key is not the one trusted with its Ed25519 key)", ErrUntrustedKey)
	}
	return nil
}

// Hybrid reports whether any set has an ML-DSA-65 key.
func (k Keys) Hybrid() bool {
	for _, pq := range k {
		if pq != "" {
			return true
		}
	}
	return false
}

// KeysOf is the key set the entry names, for a check that has no trusted
// key: the entry then only checks against itself.
func KeysOf(e *Entry) Keys { return Keys{e.Key: e.PQKey} }

// EncodeKey is how a public key appears in an attestation: base64 of the
// raw 32 bytes.
func EncodeKey(pub ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(pub) }

// DecodeKey reverses EncodeKey.
func DecodeKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("malformed public key")
	}
	return ed25519.PublicKey(b), nil
}

// EncodePQKey is how an ML-DSA-65 public key appears in an attestation:
// base64 of its 1952-byte encoding.
func EncodePQKey(pub *mldsa.PublicKey) string { return base64.StdEncoding.EncodeToString(pub.Bytes()) }

// DecodePQKey reverses EncodePQKey.
func DecodePQKey(s string) (*mldsa.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != mldsa.MLDSA65PublicKeySize {
		return nil, errors.New("malformed ML-DSA-65 public key")
	}
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), b)
	if err != nil {
		return nil, errors.New("malformed ML-DSA-65 public key")
	}
	return pub, nil
}

// Signer holds the private keys that sign: Ed25519 and, for a hybrid set,
// ML-DSA-65 (PQ nil: texts are signed with Ed25519 only, format v1).
type Signer struct {
	Ed ed25519.PrivateKey
	PQ *mldsa.PrivateKey
}

// Set is the signer's public key set.
func (s *Signer) Set() KeySet {
	set := KeySet{Ed: s.Ed.Public().(ed25519.PublicKey)}
	if s.PQ != nil {
		set.PQ = s.PQ.PublicKey()
	}
	return set
}

// GenerateSigner creates a hybrid signer: a new Ed25519 and a new
// ML-DSA-65 key.
func GenerateSigner() (*Signer, error) {
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	pq, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return nil, err
	}
	return &Signer{Ed: ed, PQ: pq}, nil
}

// MarshalSigner encodes the keys as PKCS#8 PEM blocks, Ed25519 first, then
// ML-DSA-65 (stored as its 32-byte seed).
func MarshalSigner(s *Signer) ([]byte, error) {
	var out []byte
	for _, k := range []any{s.Ed, s.PQ} {
		if pq, ok := k.(*mldsa.PrivateKey); ok && pq == nil {
			continue
		}
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return nil, err
		}
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})...)
	}
	return out, nil
}

// ParseSigner decodes a key file: a PKCS#8 PEM Ed25519 key, optionally
// followed by a PKCS#8 PEM ML-DSA-65 key. Text outside the PEM blocks is
// ignored.
func ParseSigner(data []byte) (*Signer, error) {
	var s Signer
	for n := 1; ; n++ {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "PRIVATE KEY" {
			return nil, fmt.Errorf("block %d: unexpected PEM block %q", n, block.Type)
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("block %d: %w", n, err)
		}
		switch key := k.(type) {
		case ed25519.PrivateKey:
			if n != 1 {
				return nil, fmt.Errorf("block %d: a second Ed25519 key", n)
			}
			s.Ed = key
		case *mldsa.PrivateKey:
			switch {
			case key.PublicKey().Parameters() != mldsa.MLDSA65():
				return nil, fmt.Errorf("block %d: not an Ed25519 or ML-DSA-65 key", n)
			case n == 1:
				return nil, fmt.Errorf("block %d: ML-DSA-65 key without an Ed25519 key before it", n)
			case n != 2:
				return nil, fmt.Errorf("block %d: a second ML-DSA-65 key", n)
			}
			s.PQ = key
		default:
			return nil, fmt.Errorf("block %d: not an Ed25519 or ML-DSA-65 key", n)
		}
	}
	if s.Ed == nil {
		return nil, errors.New("not a PEM private key")
	}
	return &s, nil
}

// MarshalKeySet encodes a key set as SPKI PEM blocks: the Ed25519 key,
// then its ML-DSA-65 partner, if any.
func MarshalKeySet(s KeySet) ([]byte, error) {
	keys := []any{s.Ed}
	if s.PQ != nil {
		keys = append(keys, s.PQ)
	}
	var out []byte
	for _, k := range keys {
		der, err := x509.MarshalPKIXPublicKey(k)
		if err != nil {
			return nil, err
		}
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})...)
	}
	return out, nil
}

// ParsePublicKeys decodes the key sets of a key file: SPKI PEM blocks,
// where a set is an Ed25519 block, optionally followed directly by its
// ML-DSA-65 partner. A damaged block, another block and anything after the
// last block are errors; text between blocks is ignored.
func ParsePublicKeys(data []byte) ([]KeySet, error) {
	var sets []KeySet
	// pem.Decode skips a damaged block like any other text, so count the
	// lines that start and end one.
	marks := bytes.Count(data, []byte("-----BEGIN ")) + bytes.Count(data, []byte("-----END "))
	for n := 1; ; n++ {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		marks -= 2
		if block.Type != "PUBLIC KEY" {
			return nil, fmt.Errorf("unexpected PEM block %q", block.Type)
		}
		k, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("block %d: %w", n, err)
		}
		switch pub := k.(type) {
		case ed25519.PublicKey:
			sets = append(sets, KeySet{Ed: pub})
		case *mldsa.PublicKey:
			// x509 returns ML-DSA-44 and -87 keys as the same type.
			switch {
			case pub.Parameters() != mldsa.MLDSA65():
				return nil, fmt.Errorf("block %d: not an Ed25519 or ML-DSA-65 public key", n)
			case len(sets) == 0 || sets[len(sets)-1].PQ != nil:
				return nil, fmt.Errorf("block %d: ML-DSA-65 key without an Ed25519 key right before it", n)
			}
			sets[len(sets)-1].PQ = pub
		default:
			return nil, fmt.Errorf("block %d: not an Ed25519 or ML-DSA-65 public key", n)
		}
	}
	if marks != 0 {
		return nil, errors.New("a damaged PEM block")
	}
	if len(bytes.TrimSpace(data)) > 0 {
		return nil, errors.New("data that is not a PEM public key")
	}
	return sets, nil
}

// loadKeyFile reads a key file. Like OpenSSH, it refuses a file that the
// group or others can read.
func loadKeyFile(path string) (*Signer, error) {
	f, err := os.Open(path) //nolint:gosec // path from configuration
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be read by others (mode %04o); run: chmod 600 %s", path, fi.Mode().Perm(), path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	s, err := ParseSigner(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// LoadKeySet reads a file with exactly one key set, such as signing.pub.
func LoadKeySet(path string) (KeySet, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path from configuration
	if err != nil {
		return KeySet{}, err
	}
	sets, err := ParsePublicKeys(data)
	if err == nil && len(sets) != 1 {
		err = fmt.Errorf("want one key set, found %d", len(sets))
	}
	if err != nil {
		return KeySet{}, fmt.Errorf("%s: %w", path, err)
	}
	return sets[0], nil
}

// LoadTrusted returns the key sets of signing.pub and retired-keys.pem in
// dir. Missing files are no error; the set is then smaller, possibly
// empty. Conflicting sets are.
func LoadTrusted(dir string) (Keys, error) {
	keys := Keys{}
	pubPath := filepath.Join(dir, PublicKeyFile)
	pub, err := LoadKeySet(pubPath)
	switch {
	case err == nil:
		if err := keys.Add(pub); err != nil {
			return nil, fmt.Errorf("%s: %w", pubPath, err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	retiredPath := filepath.Join(dir, RetiredKeysFile)
	data, err := os.ReadFile(retiredPath) //nolint:gosec // fixed name in the data directory
	switch {
	case err == nil:
		retired, err := ParsePublicKeys(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", retiredPath, err)
		}
		for _, s := range retired {
			if err := keys.Add(s); err != nil {
				return nil, fmt.Errorf("%s: %w", retiredPath, err)
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	return keys, nil
}

// LoadSigner reads the signing keys and checks that signing.pub in dir is
// their key set, both halves, so that what they sign is trusted. A missing
// key file returns an error that wraps fs.ErrNotExist.
func LoadSigner(keyFile, dir string) (*Signer, error) {
	s, err := loadKeyFile(keyFile)
	if err != nil {
		return nil, err
	}
	pubPath := filepath.Join(dir, PublicKeyFile)
	pub, err := LoadKeySet(pubPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s is missing; it is written by attest keygen together with the key", pubPath)
	}
	if err != nil {
		return nil, err
	}
	if !pub.Equal(s.Set()) {
		return nil, fmt.Errorf("%s does not match %s; run attest keygen --rotate", pubPath, keyFile)
	}
	return s, nil
}

// Keygen creates a key file with a hybrid key set (Ed25519 and ML-DSA-65)
// and signing.pub in dir. It refuses if either exists.
func Keygen(keyFile, dir string) (KeySet, error) {
	pubPath := filepath.Join(dir, PublicKeyFile)
	for _, p := range []string{keyFile, pubPath} {
		if _, err := os.Lstat(p); err == nil {
			return KeySet{}, fmt.Errorf("%s exists; use attest keygen --rotate to replace the key", p)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return KeySet{}, err
		}
	}
	s, err := GenerateSigner()
	if err != nil {
		return KeySet{}, err
	}
	if err := writeKeys(keyFile, dir, s, false); err != nil {
		return KeySet{}, err
	}
	return s.Set(), nil
}

// Rotate replaces the key set with a new hybrid one: the current set
// (signing.pub, or the key file's if signing.pub is missing), Ed25519-only
// or hybrid, is appended to retired-keys.pem, which keeps older
// attestations trusted, and new keys and signing.pub replace the old ones.
// The retired set's blocks are appended in one write, so a crash cannot
// leave its Ed25519 key without its partner.
func Rotate(keyFile, dir string) (set, retired KeySet, err error) {
	pubPath := filepath.Join(dir, PublicKeyFile)
	retired, err = LoadKeySet(pubPath)
	if errors.Is(err, fs.ErrNotExist) {
		var s *Signer
		if s, err = loadKeyFile(keyFile); err == nil {
			retired = s.Set()
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return KeySet{}, KeySet{}, errors.New("no key to rotate; run attest keygen")
	}
	if err != nil {
		return KeySet{}, KeySet{}, err
	}
	if err := ensureDir(dir); err != nil {
		return KeySet{}, KeySet{}, err
	}
	pemData, err := MarshalKeySet(retired)
	if err != nil {
		return KeySet{}, KeySet{}, err
	}
	if err := appendSync(filepath.Join(dir, RetiredKeysFile), pemData); err != nil {
		return KeySet{}, KeySet{}, err
	}
	s, err := GenerateSigner()
	if err != nil {
		return KeySet{}, KeySet{}, err
	}
	if err := writeKeys(keyFile, dir, s, true); err != nil {
		return KeySet{}, KeySet{}, err
	}
	return s.Set(), retired, nil
}

// writeKeys writes the key file and signing.pub, new files with O_EXCL or,
// with replace, through a temp file and rename.
func writeKeys(keyFile, dir string, s *Signer, replace bool) error {
	if err := ensureDir(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
		return err
	}
	keyPEM, err := MarshalSigner(s)
	if err != nil {
		return err
	}
	pubPEM, err := MarshalKeySet(s.Set())
	if err != nil {
		return err
	}
	write := createSync
	if replace {
		write = replaceSync
	}
	if err := write(keyFile, keyPEM); err != nil {
		return err
	}
	return write(filepath.Join(dir, PublicKeyFile), pubPEM)
}
