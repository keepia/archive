// Package attest holds the formats of the tamper-evidence chain: the signed
// text of an attestation, its leaves file, the attestation file and the
// key files. It has no database: the store keeps the chain, this package
// says how it is written and checked.
//
// An attestation covers the messages archived since the previous one, by
// their sequence number in the messages table, and the deletions recorded
// since then. Its leaves file lists them; the SHA-256 of that file, the
// counts, the previous attestation's hash and the public key make up the
// text that is hashed and signed with Ed25519 (format 1) or with Ed25519
// and ML-DSA-65 (format 2, a hybrid key set).
package attest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ZeroHash is the previous hash of the first attestation.
var ZeroHash = strings.Repeat("0", 64)

// ErrUntrustedKey is returned for an attestation signed with a key that is
// neither signing.pub nor one of the retired keys.
var ErrUntrustedKey = errors.New("signed with a key that is not trusted")

// Formats of an attestation. Format 1 is signed with Ed25519 only; format
// 2 with Ed25519 and ML-DSA-65 (AlgHybrid) over the same text.
const (
	FormatV1 = 1
	FormatV2 = 2
	// AlgHybrid is the algorithm name of format 2.
	AlgHybrid = "ed25519+ml-dsa-65"
	// attestContext is the ML-DSA context of an attestation; a statement
	// has its own, so a signature of one kind never passes as the other.
	attestContext = "keepia-archive attestation v2"
)

// Entry is one attestation.
type Entry struct {
	// Format is FormatV1 or FormatV2. Format 2 adds Alg, PQKey and PQSig.
	Format int
	Alg    string // AlgHybrid in format 2, "" in format 1
	Seq    int64
	Time   time.Time // UTC, whole seconds
	// The messages with MessagesAfter < seq <= MessagesUpto, and how many
	// there were.
	MessagesAfter, MessagesUpto, MessagesCount int64
	// The deletions with DeletionsAfter < id <= DeletionsUpto.
	DeletionsAfter, DeletionsUpto, DeletionsCount int64
	// Total is the number of messages in the same snapshot.
	Total  int64
	Leaves string // SHA-256 of the leaves file, hex
	Prev   string // Hash of the previous attestation, or ZeroHash
	Key    string // base64 of the raw Ed25519 public key
	PQKey  string // base64 of the ML-DSA-65 public key (format 2)
	Hash   string // SHA-256 of Text, hex
	Sig    string // base64 of the Ed25519 signature of Text
	PQSig  string // base64 of the ML-DSA-65 signature of Text (format 2)
}

// V2 reports whether the entry is in format 2 (Ed25519 and ML-DSA-65).
func (e *Entry) V2() bool { return e.Format == FormatV2 }

// Text is what Hash and Sig (and in format 2 PQSig) are over. It is built
// from the fields, never taken from a stored form, so a change to any
// field breaks them. Format 2 names the algorithm and both public keys.
func (e *Entry) Text() []byte {
	var b bytes.Buffer
	if e.V2() {
		b.WriteString("mail-archive attestation v2\n")
		fmt.Fprintf(&b, "alg %s\n", e.Alg)
	} else {
		b.WriteString("mail-archive attestation v1\n")
	}
	fmt.Fprintf(&b, "seq %d\n", e.Seq)
	fmt.Fprintf(&b, "time %s\n", e.Time.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "messages %d %d %d\n", e.MessagesAfter, e.MessagesUpto, e.MessagesCount)
	fmt.Fprintf(&b, "deletions %d %d %d\n", e.DeletionsAfter, e.DeletionsUpto, e.DeletionsCount)
	fmt.Fprintf(&b, "total %d\n", e.Total)
	fmt.Fprintf(&b, "leaves %s\n", e.Leaves)
	fmt.Fprintf(&b, "prev %s\n", e.Prev)
	fmt.Fprintf(&b, "key %s\n", e.Key)
	if e.V2() {
		fmt.Fprintf(&b, "pq-key %s\n", e.PQKey)
	}
	return b.Bytes()
}

// Sign sets the format, the keys, Hash and the signatures: format 1 with
// an Ed25519-only signer, format 2 with a hybrid one. Time is truncated to
// whole seconds in UTC first, as the text holds it.
func (e *Entry) Sign(s *Signer) error {
	e.Time = e.Time.UTC().Truncate(time.Second)
	e.Key = EncodeKey(s.Ed.Public().(ed25519.PublicKey))
	e.Format, e.Alg, e.PQKey, e.PQSig = FormatV1, "", "", ""
	if s.PQ != nil {
		e.Format, e.Alg, e.PQKey = FormatV2, AlgHybrid, EncodePQKey(s.PQ.PublicKey())
	}
	text := e.Text()
	sum := sha256.Sum256(text)
	e.Hash = hex.EncodeToString(sum[:])
	e.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(s.Ed, text))
	if s.PQ != nil {
		// Hedged (randomized) signing, as FIPS 204 recommends.
		sig, err := s.PQ.Sign(nil, text, &mldsa.Options{Context: attestContext})
		if err != nil {
			return fmt.Errorf("attestation #%d: ML-DSA-65: %w", e.Seq, err)
		}
		e.PQSig = base64.StdEncoding.EncodeToString(sig)
	}
	return nil
}

// Same reports whether two entries have the same fields, hash and
// signatures. The ML-DSA signature is hedged, so the same text signed
// twice gives two different ones: such entries are not the same.
func (e *Entry) Same(o *Entry) bool {
	return bytes.Equal(e.Text(), o.Text()) && e.Hash == o.Hash && e.Sig == o.Sig && e.PQSig == o.PQSig
}

// Digest is a SHA-256 over exactly what Same compares: the text, the hash
// and both signatures, each with its length. Two entries have equal
// digests exactly when Same holds, so a check can keep 32 bytes per entry
// instead of the entry.
func (e *Entry) Digest() [32]byte {
	h := sha256.New()
	for _, part := range [][]byte{e.Text(), []byte(e.Hash), []byte(e.Sig), []byte(e.PQSig)} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		h.Write(n[:])
		h.Write(part)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// Check verifies the entry on its own: well-formed fields, the hash, the
// Ed25519 signature and in format 2 the ML-DSA-65 signature over its
// text, and that its key set is trusted (Keys.Trust).
func (e *Entry) Check(trusted Keys) error {
	if err := e.wellFormed(); err != nil {
		return err
	}
	text := e.Text()
	sum := sha256.Sum256(text)
	if hex.EncodeToString(sum[:]) != e.Hash {
		return fmt.Errorf("attestation #%d: hash does not match its fields", e.Seq)
	}
	pub, err := DecodeKey(e.Key)
	if err != nil {
		return fmt.Errorf("attestation #%d: %w", e.Seq, err)
	}
	sig, err := base64.StdEncoding.DecodeString(e.Sig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("attestation #%d: malformed Ed25519 signature", e.Seq)
	}
	if !ed25519.Verify(pub, text, sig) {
		return fmt.Errorf("attestation #%d: bad Ed25519 signature", e.Seq)
	}
	if e.V2() {
		pq, err := DecodePQKey(e.PQKey)
		if err != nil {
			return fmt.Errorf("attestation #%d: %w", e.Seq, err)
		}
		pqSig, err := base64.StdEncoding.DecodeString(e.PQSig)
		if err != nil || len(pqSig) != mldsa.MLDSA65SignatureSize {
			return fmt.Errorf("attestation #%d: malformed ML-DSA-65 signature", e.Seq)
		}
		if mldsa.Verify(pq, text, pqSig, &mldsa.Options{Context: attestContext}) != nil {
			return fmt.Errorf("attestation #%d: bad ML-DSA-65 signature", e.Seq)
		}
	}
	if err := trusted.Trust(e.Key, e.PQKey); err != nil {
		return fmt.Errorf("attestation #%d: %w", e.Seq, err)
	}
	return nil
}

func (e *Entry) wellFormed() error {
	bad := func(why string) error { return fmt.Errorf("attestation #%d: %s", e.Seq, why) }
	switch {
	case e.Format != FormatV1 && e.Format != FormatV2:
		return bad(fmt.Sprintf("format %d is not supported by this version of keepia-archive; update it", e.Format))
	case e.V2() && e.Alg != AlgHybrid:
		return bad(fmt.Sprintf("algorithm %q is not supported by this version of keepia-archive; update it", e.Alg))
	case !e.V2() && (e.Alg != "" || e.PQKey != "" || e.PQSig != ""):
		return bad("format 1 with a post-quantum key or signature")
	case e.Seq < 1:
		return bad("seq below 1")
	case !e.Time.Equal(e.Time.Truncate(time.Second)):
		return bad("time has fractions of a second")
	case e.MessagesAfter < 0 || e.MessagesUpto < e.MessagesAfter || e.MessagesCount < 0:
		return bad("bad messages range")
	case e.DeletionsAfter < 0 || e.DeletionsUpto < e.DeletionsAfter || e.DeletionsCount < 0:
		return bad("bad deletions range")
	case e.Total < 0:
		return bad("negative total")
	case !isHash(e.Leaves) || !isHash(e.Prev) || !isHash(e.Hash):
		return bad("malformed hash")
	}
	return nil
}

// CheckChain checks every entry (Check) and that they form a chain: seq
// counts from 1, each prev is the previous hash, each range starts where
// the previous one ended, and no format 1 entry follows a format 2 one
// (ChainChecker). It returns the first problem. A nil trusted is the
// self-check of ChainChecker.
func CheckChain(entries []Entry, trusted Keys) error {
	c := NewChainChecker(trusted)
	for i := range entries {
		if err := c.Check(&entries[i]); err != nil {
			return err
		}
	}
	return nil
}

// Next returns the fields of the attestation that follows prev (nil for
// the first): seq, prev hash and where the ranges start.
func Next(prev *Entry) Entry {
	if prev == nil {
		return Entry{Seq: 1, Prev: ZeroHash}
	}
	return Entry{
		Seq: prev.Seq + 1, Prev: prev.Hash,
		MessagesAfter: prev.MessagesUpto, DeletionsAfter: prev.DeletionsUpto,
	}
}

func isHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// formatInt is strconv.FormatInt in base 10.
func formatInt(n int64) string { return strconv.FormatInt(n, 10) }

// ChainReport is what ExamineChain found.
type ChainReport struct {
	// Problems are broken links, bad hashes or signatures, untrusted
	// keys, a format 1 entry after a format 2 one and, in the
	// self-check, an Ed25519 key used both ways, each naming the
	// attestation.
	Problems []string
	// KeyChanges are the attestations signed with another key than the
	// one before (a rotation).
	KeyChanges []int64
	// FirstV2 is the seq of the first format 2 entry, 0 if there is none.
	// Through prev, its signatures cover every entry before it.
	FirstV2 int64
}

// ExamineChain checks entries like CheckChain but goes on after a problem
// and reports every one. A broken entry still counts as the previous one
// for the next link, so a single changed entry is reported once for itself
// and once for the link to it.
func ExamineChain(entries []Entry, trusted Keys) ChainReport {
	c := NewChainChecker(trusted)
	var problems []string
	for i := range entries {
		problems = append(problems, c.Add(&entries[i])...)
	}
	return ChainReport{Problems: problems, KeyChanges: c.keyChanges, FirstV2: c.firstV2}
}

// ChainChecker checks a chain one entry at a time, in seq order, keeping
// only the previous entry and what it learned about the keys.
//
// With trusted key sets, each entry's set must be trusted (Keys.Trust).
// Built with nil (no trusted key at all), it trusts each entry's own keys
// but keeps the pairing it has seen: a format 2 entry pairs its Ed25519
// key with its ML-DSA-65 key, a format 1 entry marks its Ed25519 key as
// Ed25519-only, and a later entry that contradicts either is a problem.
type ChainChecker struct {
	trusted    Keys
	n          int64
	prev       Entry
	firstV2    int64
	keyChanges []int64
	// Self-check only: the first entry that used each key.
	edSeen map[string]keyUse // by Ed25519 key
	pqSeen map[string]keyUse // by ML-DSA-65 key
}

type keyUse struct {
	other string // the partner key it was used with, "" for none
	seq   int64
}

// NewChainChecker starts a chain check; trusted nil is the self-check.
func NewChainChecker(trusted Keys) *ChainChecker {
	c := &ChainChecker{trusted: trusted, prev: Entry{Hash: ZeroHash}}
	if trusted == nil {
		c.edSeen, c.pqSeen = map[string]keyUse{}, map[string]keyUse{}
	}
	return c
}

// Add checks the next entry and returns its problems.
func (c *ChainChecker) Add(e *Entry) []string {
	errs := c.add(e)
	out := make([]string, len(errs))
	for i, err := range errs {
		out[i] = err.Error()
	}
	return out
}

// Check checks the next entry like Add and returns its first problem, as
// CheckChain does.
func (c *ChainChecker) Check(e *Entry) error {
	if errs := c.add(e); len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// FirstV2 is the seq of the first format 2 entry so far, 0 if none.
func (c *ChainChecker) FirstV2() int64 { return c.firstV2 }

// KeyChanges are the entries so far signed with another Ed25519 key than
// the one before.
func (c *ChainChecker) KeyChanges() []int64 { return c.keyChanges }

func (c *ChainChecker) add(e *Entry) []error {
	var errs []error
	trusted := c.trusted
	if trusted == nil {
		trusted = KeysOf(e)
	}
	if err := e.Check(trusted); err != nil {
		errs = append(errs, err)
	}
	prev := &c.prev
	switch {
	case e.Seq != c.n+1:
		errs = append(errs, fmt.Errorf("attestation #%d: expected #%d (gap or reordering)", e.Seq, c.n+1))
	case e.Prev != prev.Hash:
		errs = append(errs, fmt.Errorf("attestation #%d: prev does not match the hash of #%d", e.Seq, prev.Seq))
	case e.MessagesAfter != prev.MessagesUpto || e.DeletionsAfter != prev.DeletionsUpto:
		errs = append(errs, fmt.Errorf("attestation #%d: range does not start where #%d ended", e.Seq, prev.Seq))
	}
	switch {
	case e.V2() && c.firstV2 == 0:
		c.firstV2 = e.Seq
	case !e.V2() && c.firstV2 != 0:
		errs = append(errs, fmt.Errorf("attestation #%d: signed with Ed25519 only after the post-quantum attestation #%d (downgrade)",
			e.Seq, c.firstV2))
	}
	if c.trusted == nil {
		errs = append(errs, c.pairing(e)...)
	}
	if c.n > 0 && e.Key != prev.Key {
		c.keyChanges = append(c.keyChanges, e.Seq)
	}
	c.n++
	c.prev = *e
	return errs
}

// pairing is the self-check's key rule: one Ed25519 key is either
// Ed25519-only or paired with one ML-DSA-65 key, across the whole chain.
func (c *ChainChecker) pairing(e *Entry) []error {
	var errs []error
	if u, ok := c.edSeen[e.Key]; !ok {
		c.edSeen[e.Key] = keyUse{other: e.PQKey, seq: e.Seq}
	} else if u.other != e.PQKey {
		switch {
		case u.other == "":
			errs = append(errs, fmt.Errorf("attestation #%d: its Ed25519 key also signed Ed25519-only attestation #%d", e.Seq, u.seq))
		case e.PQKey == "":
			errs = append(errs, fmt.Errorf("attestation #%d: %w (its Ed25519 key is paired with an ML-DSA-65 key in #%d)",
				e.Seq, ErrEd25519Only, u.seq))
		default:
			errs = append(errs, fmt.Errorf("attestation #%d: its Ed25519 key is paired with another ML-DSA-65 key in #%d", e.Seq, u.seq))
		}
	}
	if e.PQKey != "" {
		if u, ok := c.pqSeen[e.PQKey]; !ok {
			c.pqSeen[e.PQKey] = keyUse{other: e.Key, seq: e.Seq}
		} else if u.other != e.Key {
			errs = append(errs, fmt.Errorf("attestation #%d: its ML-DSA-65 key is paired with another Ed25519 key in #%d", e.Seq, u.seq))
		}
	}
	return errs
}
