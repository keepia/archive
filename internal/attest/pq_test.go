package attest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Tests of post-quantum attestations (pklnx/archivum#36, part 1). The test
// ids (A1, A2, ...) are those of the plan.

// edKey and pqKey are fixed keys, numbered by their seed byte.
func edKey(b byte) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{b}, ed25519.SeedSize))
}

func pqKey(t testing.TB, b byte) *mldsa.PrivateKey {
	t.Helper()
	k, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), bytes.Repeat([]byte{b}, mldsa.PrivateKeySize))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// hybrid is the signer with Ed25519 key b and ML-DSA-65 key b.
func hybrid(t testing.TB, b byte) *Signer { return &Signer{Ed: edKey(b), PQ: pqKey(t, b)} }

// trust is a trusted set of the given signers' key sets.
func trust(t testing.TB, signers ...*Signer) Keys {
	t.Helper()
	k := Keys{}
	for _, s := range signers {
		if err := k.Add(s.Set()); err != nil {
			t.Fatal(err)
		}
	}
	return k
}

// resign fixes the hash of e and signs its text with s, keeping e's own
// key fields, as someone holding s's private keys would.
func resign(t testing.TB, e *Entry, s *Signer) {
	t.Helper()
	text := e.Text()
	sum := sha256.Sum256(text)
	e.Hash = hex.EncodeToString(sum[:])
	e.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(s.Ed, text))
	if s.PQ != nil {
		sig, err := s.PQ.Sign(nil, text, &mldsa.Options{Context: attestContext})
		if err != nil {
			t.Fatal(err)
		}
		e.PQSig = base64.StdEncoding.EncodeToString(sig)
	}
}

func pemOf(t testing.TB, keys ...any) []byte {
	t.Helper()
	var out []byte
	for _, k := range keys {
		der, err := x509.MarshalPKIXPublicKey(k)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})...)
	}
	return out
}

// TestV1LineGolden (A1): a format 1 entry is written byte for byte as
// before format 2 existed.
// Counter-proof: MarshalLine writing "format":1 for v1 entries fails it.
func TestV1LineGolden(t *testing.T) {
	e := sampleEntry()
	mustSign(t, &e, testKey())
	b, err := MarshalLine(&e)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"seq":12,"time":"2026-10-11T03:00:00Z","messages_after":4711,"messages_upto":4790,"messages_count":79,` +
		`"deletions_after":0,"deletions_upto":0,"deletions_count":0,"total":4790,` +
		`"leaves":"` + hashOf("leaves") + `","prev":"` + hashOf("prev") + `",` +
		`"key":"` + EncodeKey(testKey().Public().(ed25519.PublicKey)) + `","hash":"` + e.Hash + `",` +
		`"sig":"iRFCpVOGs6Sd63xehw1uYOKH2vX2/PkM/a1Tf8KhdmdQpDEzEDrTGtTqo+LzzY/ExzeN8uUVOQ9fpTpHzPWLCg=="}` + "\n"
	if string(b) != want {
		t.Fatalf("line:\n%s\nwant:\n%s", b, want)
	}
	if e.Format != FormatV1 || e.Alg != "" || e.PQKey != "" || e.PQSig != "" {
		t.Errorf("v1 entry with format 2 fields: %+v", e)
	}
}

// TestV2RoundTrip (A2): Sign, MarshalLine, ParseLine and Check of a format
// 2 entry, and each tampering gives a named failure.
// Counter-proofs: skipping the ML-DSA verify in Check fails "ml-dsa
// signature"; leaving the pq-key line out of Text fails "pq key swapped".
func TestV2RoundTrip(t *testing.T) {
	s := hybrid(t, 1)
	trusted := trust(t, s)
	e := sampleEntry()
	mustSign(t, &e, s)
	if e.Format != FormatV2 || e.Alg != AlgHybrid || e.PQKey != s.Set().PQKey() {
		t.Fatalf("signed: format %d alg %q", e.Format, e.Alg)
	}
	text := string(e.Text())
	if !strings.HasPrefix(text, "mail-archive attestation v2\nalg ed25519+ml-dsa-65\nseq 12\n") ||
		!strings.HasSuffix(text, "\nkey "+e.Key+"\npq-key "+e.PQKey+"\n") {
		t.Fatalf("text:\n%s", text)
	}
	b, err := MarshalLine(&e)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, []byte(`{"format":2,"alg":"ed25519+ml-dsa-65","seq":12,`)) || len(b) > 10<<10 {
		t.Fatalf("line (%d bytes): %.80s", len(b), b)
	}
	got, err := ParseLine(b)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Same(&e) {
		t.Fatal("round trip differs")
	}
	if err := got.Check(trusted); err != nil {
		t.Fatal(err)
	}

	flip := func(s string) string {
		raw, _ := base64.StdEncoding.DecodeString(s)
		raw[len(raw)/2] ^= 1
		return base64.StdEncoding.EncodeToString(raw)
	}
	other := hybrid(t, 2)
	for _, c := range []struct {
		name   string
		change func(*Entry)
		want   string
	}{
		{"ed25519 signature", func(e *Entry) { e.Sig = flip(e.Sig) }, "bad Ed25519 signature"},
		{"ml-dsa signature", func(e *Entry) { e.PQSig = flip(e.PQSig) }, "bad ML-DSA-65 signature"},
		{"pq fields dropped", func(e *Entry) { e.Format, e.Alg, e.PQKey, e.PQSig = FormatV1, "", "", "" }, "hash does not match"},
		{"alg changed", func(e *Entry) { e.Alg = "ed25519+ml-dsa-87" }, "not supported"},
		{"pq key swapped", func(e *Entry) { e.PQKey = other.Set().PQKey() }, "hash does not match"},
	} {
		c2 := got
		c.change(&c2)
		if err := c2.Check(trusted); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// With the hash fixed, the swapped ML-DSA key still fails its
	// signature: the text names the key.
	c := got
	c.PQKey = other.Set().PQKey()
	sum := sha256.Sum256(c.Text())
	c.Hash = hex.EncodeToString(sum[:])
	if err := c.Check(trust(t, s, other)); err == nil || !strings.Contains(err.Error(), "bad Ed25519 signature") {
		t.Errorf("pq key swapped, hash fixed: %v", err)
	}
}

// TestParsePublicKeys (A3): key sets by PEM order.
// Counter-proofs: pairing an ML-DSA block with the first Ed25519 block of
// the file fails "[Ed1 Ed2 PQ2]"; accepting ML-DSA-87 fails "ml-dsa-87".
func TestParsePublicKeys(t *testing.T) {
	ed1, ed2 := edKey(1).Public(), edKey(2).Public()
	pq1, pq2 := pqKey(t, 1).PublicKey(), pqKey(t, 2).PublicKey()

	sets, err := ParsePublicKeys(pemOf(t, ed1))
	if err != nil || len(sets) != 1 || sets[0].Hybrid() {
		t.Errorf("[Ed]: %v %v", sets, err)
	}
	sets, err = ParsePublicKeys(pemOf(t, ed1, pq1))
	if err != nil || len(sets) != 1 || !sets[0].PQ.Equal(pq1) {
		t.Errorf("[Ed PQ]: %v", err)
	}
	sets, err = ParsePublicKeys(pemOf(t, ed1, ed2, pq2))
	if err != nil || len(sets) != 2 || sets[0].Hybrid() || !sets[0].Ed.Equal(ed1) ||
		!sets[1].Ed.Equal(ed2) || !sets[1].PQ.Equal(pq2) {
		t.Errorf("[Ed1 Ed2 PQ2]: %v", err)
	}

	set1, set2 := pemOf(t, ed1, pq1), pemOf(t, ed2, pq2)
	// Comments before and between blocks and CRLF line ends are fine.
	commented := slices.Concat([]byte("# 2024 --- 2025\nold: x\n"), set1, []byte("\n# since 2025\n\n"), set2)
	for name, data := range map[string][]byte{"comments": commented, "CRLF": bytes.ReplaceAll(commented, []byte("\n"), []byte("\r\n"))} {
		sets, err = ParsePublicKeys(data)
		if err != nil || len(sets) != 2 || !sets[0].PQ.Equal(pq1) || !sets[1].PQ.Equal(pq2) {
			t.Errorf("%s: %d sets, %v", name, len(sets), err)
		}
	}
	// damage changes the Ed25519-only set between two others: without the
	// check the file would parse as the two sets around it.
	damage := func(edit func(b []byte)) []byte {
		b := pemOf(t, ed2)
		edit(b)
		return slices.Concat(set1, b, pemOf(t, edKey(3).Public()))
	}

	pq44, _ := mldsa.GenerateKey(mldsa.MLDSA44())
	pq87, _ := mldsa.GenerateKey(mldsa.MLDSA87())
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	for _, c := range []struct {
		name string
		data []byte
		want string
	}{
		{"[PQ]", pemOf(t, pq1), "block 1: ML-DSA-65 key without an Ed25519 key right before it"},
		{"[Ed PQ PQ']", pemOf(t, ed1, pq1, pq2), "block 3: ML-DSA-65 key without an Ed25519 key right before it"},
		{"ml-dsa-44", pemOf(t, ed1, pq44.PublicKey()), "block 2: not an Ed25519 or ML-DSA-65 public key"},
		{"ml-dsa-87", pemOf(t, ed1, pq87.PublicKey()), "block 2: not an Ed25519 or ML-DSA-65 public key"},
		{"rsa", pemOf(t, &rsaKey.PublicKey), "block 1: not an Ed25519 or ML-DSA-65 public key"},
		{"ecdsa", pemOf(t, ed1, &ecKey.PublicKey), "block 2: not an Ed25519 or ML-DSA-65 public key"},
		{"trailing data", append(pemOf(t, ed1, pq1), "x"...), "data that is not a PEM public key"},
		{"other block", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1}}), `unexpected PEM block "CERTIFICATE"`},
		// Skipping a damaged block would drop a key without a word.
		{"damaged base64", damage(func(b []byte) { b[40] = '!' }), "a damaged PEM block"},
		{"damaged BEGIN line", damage(func(b []byte) { b[6] = 'x' }), "a damaged PEM block"},
		{"damaged END line", damage(func(b []byte) { b[bytes.Index(b, []byte("-----END"))] = 'x' }), "a damaged PEM block"},
		{"block cut short between two sets", slices.Concat(set1, set2[:300], []byte("\n"), pemOf(t, ed1)), "a damaged PEM block"},
		{"block cut short at the end", slices.Concat(set1, set2[:300]), "a damaged PEM block"},
	} {
		if _, err := ParsePublicKeys(c.data); err == nil || err.Error() != c.want {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// A damaged block in retired-keys.pem is an error that names the file: read
// without it, the attestations of that key would count as signed by an
// unknown one.
func TestLoadTrustedDamagedBlock(t *testing.T) {
	dir := t.TempDir()
	retired, pub := pemOf(t, edKey(1).Public(), edKey(2).Public()), pemOf(t, edKey(3).Public())
	retired[40] = '!'
	p := filepath.Join(dir, RetiredKeysFile)
	for name, data := range map[string][]byte{p: retired, filepath.Join(dir, PublicKeyFile): pub} {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if keys, err := LoadTrusted(dir); err == nil || err.Error() != p+": a damaged PEM block" {
		t.Fatalf("%d keys, %v", len(keys), err)
	}
}

// TestKeysAdd (A4): the same set twice is fine; an Ed25519 key in two sets
// or an ML-DSA-65 key under two Ed25519 keys is a conflict, also across
// signing.pub and retired-keys.pem.
// Counter-proof: Add overwriting an existing entry fails every conflict
// case.
func TestKeysAdd(t *testing.T) {
	s1, s2 := hybrid(t, 1), hybrid(t, 2)
	k := Keys{}
	for range 2 {
		if err := k.Add(s1.Set()); err != nil {
			t.Fatalf("same set twice: %v", err)
		}
	}
	if err := k.Add(KeySet{Ed: s1.Set().Ed}); err == nil || !strings.Contains(err.Error(), "Ed25519 key "+s1.Set().EdKey()+" belongs to two different key sets") {
		t.Errorf("Ed1 alone and with PQ1: %v", err)
	}
	if err := k.Add(KeySet{Ed: s1.Set().Ed, PQ: s2.Set().PQ}); err == nil || !strings.Contains(err.Error(), "belongs to two different key sets") {
		t.Errorf("Ed1 with two partners: %v", err)
	}
	if err := k.Add(KeySet{Ed: s2.Set().Ed, PQ: s1.Set().PQ}); err == nil || !strings.Contains(err.Error(), "ML-DSA-65 key "+s1.Set().PQKey()[:16]+"…") {
		t.Errorf("PQ1 under two Ed25519 keys: %v", err)
	}
	if len(k) != 1 || k[s1.Set().EdKey()] != s1.Set().PQKey() {
		t.Errorf("a conflict changed the set: %d", len(k))
	}

	// Across the two files of the attestation directory.
	for _, c := range []struct {
		name         string
		pub, retired []byte
	}{
		{"Ed1 alone in signing.pub, with PQ1 retired", pemOf(t, s1.Set().Ed), pemOf(t, s1.Set().Ed, s1.Set().PQ)},
		{"PQ1 under two Ed25519 keys", pemOf(t, s2.Set().Ed, s1.Set().PQ), pemOf(t, s1.Set().Ed, s1.Set().PQ)},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, PublicKeyFile), c.pub, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, RetiredKeysFile), c.retired, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadTrusted(dir); err == nil || !strings.Contains(err.Error(), RetiredKeysFile+": key sets conflict") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// TestV1UnderHybridKey (A5): a format 1 entry whose Ed25519 key belongs to
// a hybrid set is refused (ErrEd25519Only), whether the set is current
// (signing.pub) or retired (retired-keys.pem); under an Ed25519-only set
// it passes. The --public-key path is tested in cmd/archivum.
// Counter-proof: dropping the partner check in Keys.Trust fails both.
func TestV1UnderHybridKey(t *testing.T) {
	s := hybrid(t, 1)
	forged := sampleEntry()
	mustSign(t, &forged, &Signer{Ed: s.Ed}) // a broken Ed25519 stands in here

	current := t.TempDir()
	if err := os.WriteFile(filepath.Join(current, PublicKeyFile), pemOf(t, s.Set().Ed, s.Set().PQ), 0o600); err != nil {
		t.Fatal(err)
	}
	retired := t.TempDir()
	if err := os.WriteFile(filepath.Join(retired, PublicKeyFile), pemOf(t, edKey(9).Public()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(retired, RetiredKeysFile), pemOf(t, edKey(8).Public(), s.Set().Ed, s.Set().PQ), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"signing.pub": current, "retired-keys.pem": retired} {
		trusted, err := LoadTrusted(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := forged.Check(trusted); !errors.Is(err, ErrEd25519Only) {
			t.Errorf("%s: %v, want ErrEd25519Only", name, err)
		}
	}

	edOnly := Keys{EncodeKey(s.Ed.Public().(ed25519.PublicKey)): ""}
	if err := forged.Check(edOnly); err != nil {
		t.Errorf("under an Ed25519-only set: %v", err)
	}
}

// TestV2MustNameItsPartner (A6): a format 2 entry whose ML-DSA-65 key is
// not its Ed25519 key's trusted partner is untrusted, also when that key
// is another trusted set's, and under an Ed25519-only set.
// Counter-proof: checking the ML-DSA key against a flat set of all trusted
// ML-DSA keys fails the first case.
func TestV2MustNameItsPartner(t *testing.T) {
	s1, s2 := hybrid(t, 1), hybrid(t, 2)
	mixed := &Signer{Ed: s1.Ed, PQ: s2.PQ}
	e := sampleEntry()
	mustSign(t, &e, mixed)
	if err := e.Check(trust(t, s1, s2)); !errors.Is(err, ErrUntrustedKey) || !strings.Contains(err.Error(), "not the one trusted with its Ed25519 key") {
		t.Errorf("another set's ML-DSA key: %v", err)
	}
	if err := e.Check(Keys{s1.Set().EdKey(): ""}); !errors.Is(err, ErrUntrustedKey) {
		t.Errorf("under an Ed25519-only set: %v", err)
	}
	if err := e.Check(trust(t, mixed)); err != nil {
		t.Errorf("its own set: %v", err)
	}
}

// v2chain builds a chain whose entry i is signed by signers[i].
func v2chain(t *testing.T, signers ...*Signer) []Entry {
	t.Helper()
	var out []Entry
	var prev *Entry
	for i, s := range signers {
		e := Next(prev)
		e.MessagesUpto = e.MessagesAfter + 1
		e.MessagesCount, e.Total = 1, e.MessagesUpto
		e.Time = sampleEntry().Time.AddDate(0, 0, i)
		e.Leaves = hashOf(string(rune('a' + i)))
		mustSign(t, &e, s)
		out = append(out, e)
		prev = &out[len(out)-1]
	}
	return out
}

// TestSelfCheckPairing (A7): without any trusted key, the checker learns
// the pairing from the chain, and a chain that uses one Ed25519 key both
// ways, or with two ML-DSA keys, is a problem.
// Counter-proof: not recording Ed25519-only keys lets the first chain pass.
func TestSelfCheckPairing(t *testing.T) {
	ed1 := &Signer{Ed: edKey(1)}
	s1 := hybrid(t, 1)
	s1b := &Signer{Ed: edKey(1), PQ: pqKey(t, 2)}
	for _, c := range []struct {
		name    string
		signers []*Signer
		want    string
	}{
		{"v1(Ed1), v2(Ed1, PQ1)", []*Signer{ed1, s1}, "#2: its Ed25519 key also signed Ed25519-only attestation #1"},
		{"v2(Ed1, PQ1), v2(Ed1, PQ2)", []*Signer{s1, s1b}, "#2: its Ed25519 key is paired with another ML-DSA-65 key in #1"},
		{"v2(Ed1, PQ2), v2(Ed2, PQ2)", []*Signer{s1b, {Ed: edKey(2), PQ: pqKey(t, 2)}}, "#2: its ML-DSA-65 key is paired with another Ed25519 key in #1"},
	} {
		r := ExamineChain(v2chain(t, c.signers...), nil)
		if len(r.Problems) != 1 || !strings.Contains(r.Problems[0], c.want) {
			t.Errorf("%s: %q, want %q", c.name, r.Problems, c.want)
		}
	}
	if r := ExamineChain(v2chain(t, &Signer{Ed: edKey(0)}, s1), nil); len(r.Problems) != 0 || r.FirstV2 != 2 {
		t.Errorf("v1(Ed0), v2(Ed1, PQ1): %+v", r)
	}
	// A v1 entry after the hybrid set used the same Ed25519 key: the
	// pairing and the downgrade are both named.
	r := ExamineChain(v2chain(t, s1, ed1), nil)
	if len(r.Problems) != 2 || !strings.Contains(r.Problems[0], "downgrade") || !strings.Contains(r.Problems[1], "Ed25519 only") {
		t.Errorf("v2(Ed1, PQ1), v1(Ed1): %q", r.Problems)
	}
}

// TestMixedChain (A8): v1, v1, v2, v2 is a valid chain whose first v2
// entry signs the v1 head; changing a v1 entry breaks the link into the
// v2 entry; a v1 entry after a v2 one is a downgrade even under a trusted
// retired Ed25519-only key.
// Counter-proof: removing the downgrade check fails "downgrade".
func TestMixedChain(t *testing.T) {
	old, s := &Signer{Ed: edKey(1)}, hybrid(t, 2)
	trusted := trust(t, old, s)
	chain := v2chain(t, old, old, s, s)
	if err := CheckChain(chain, trusted); err != nil {
		t.Fatal(err)
	}
	r := ExamineChain(chain, trusted)
	if len(r.Problems) != 0 || r.FirstV2 != 3 || len(r.KeyChanges) != 1 || r.KeyChanges[0] != 3 {
		t.Fatalf("report: %+v", r)
	}
	if chain[2].Prev != chain[1].Hash || chain[2].V2() != true || chain[1].V2() {
		t.Fatal("the first v2 entry does not chain to the v1 head")
	}

	// Anchoring: a changed v1 entry, even re-signed with its key, no
	// longer matches the prev the v2 entry signed.
	bad := append([]Entry(nil), chain...)
	bad[1].Total++
	mustSign(t, &bad[1], old)
	if err := CheckChain(bad, trusted); err == nil || !strings.Contains(err.Error(), "#3: prev does not match the hash of #2") {
		t.Errorf("anchoring: %v", err)
	}

	// Downgrade under a retired Ed25519-only key that stays trusted.
	down := v2chain(t, old, s, old)
	if err := CheckChain(down, trusted); err == nil || !strings.Contains(err.Error(), "#3: signed with Ed25519 only after the post-quantum attestation #2 (downgrade)") {
		t.Errorf("CheckChain downgrade: %v", err)
	}
	if r := ExamineChain(down, trusted); len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "downgrade") {
		t.Errorf("ExamineChain downgrade: %q", r.Problems)
	}
}

// TestSameComparesPQSig (A9): the ML-DSA signature is hedged; an entry
// with a second valid signature over the same text is not Same.
// Counter-proof: dropping PQSig from Same fails it.
func TestSameComparesPQSig(t *testing.T) {
	s := hybrid(t, 1)
	e := sampleEntry()
	mustSign(t, &e, s)
	o := e
	resign(t, &o, s)
	if o.PQSig == e.PQSig {
		t.Fatal("hedged signing gave the same signature twice")
	}
	if err := o.Check(trust(t, s)); err != nil {
		t.Fatalf("second signature: %v", err)
	}
	if e.Same(&o) {
		t.Error("entries with different ML-DSA signatures are Same")
	}
}

// TestParseLineFormats (A10): one spelling per entry, and a clear message
// for a format or algorithm this version does not know.
// Counter-proof: treating "format":1 as a v1 line fails "format 1".
func TestParseLineFormats(t *testing.T) {
	v1 := sampleEntry()
	mustSign(t, &v1, testKey())
	l1, _ := MarshalLine(&v1)
	v2 := sampleEntry()
	mustSign(t, &v2, hybrid(t, 1))
	l2, _ := MarshalLine(&v2)
	for _, c := range []struct {
		name string
		line []byte
		want string
	}{
		{"format 1", bytes.Replace(l1, []byte(`{"seq"`), []byte(`{"format":1,"seq"`), 1), "format 1 is written without a format member"},
		{"format 0", bytes.Replace(l1, []byte(`{"seq"`), []byte(`{"format":0,"seq"`), 1), "format 1 is written without a format member"},
		{"empty alg in v1", bytes.Replace(l1, []byte(`{"seq"`), []byte(`{"alg":"","seq"`), 1), "alg, pq_key and pq_sig belong to format 2 only"},
		{"pq_sig in v1", bytes.Replace(l1, []byte(`,"sig"`), []byte(`,"pq_sig":"x","sig"`), 1), "alg, pq_key and pq_sig belong to format 2 only"},
		{"format 3", bytes.Replace(l2, []byte(`{"format":2`), []byte(`{"format":3`), 1),
			"attestation format 3 is not supported by this version of archivum; update it"},
		{"unknown alg", bytes.Replace(l2, []byte(AlgHybrid), []byte("ed25519+slh-dsa"), 1),
			`attestation algorithm "ed25519+slh-dsa" is not supported by this version of archivum; update it`},
		{"v2 without pq_sig", bytes.Replace(l2, []byte(`,"pq_sig":"`+v2.PQSig+`"`), nil, 1), "format 2 needs alg, pq_key and pq_sig"},
	} {
		if _, err := ParseLine(c.line); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// v1line is the line struct of keepia-archive before format 2, frozen
// here: it stands in for an older version reading a format 2 file.
type v1line struct {
	Seq            int64  `json:"seq"`
	Time           string `json:"time"`
	MessagesAfter  int64  `json:"messages_after"`
	MessagesUpto   int64  `json:"messages_upto"`
	MessagesCount  int64  `json:"messages_count"`
	DeletionsAfter int64  `json:"deletions_after"`
	DeletionsUpto  int64  `json:"deletions_upto"`
	DeletionsCount int64  `json:"deletions_count"`
	Total          int64  `json:"total"`
	Leaves         string `json:"leaves"`
	Prev           string `json:"prev"`
	Key            string `json:"key"`
	Hash           string `json:"hash"`
	Sig            string `json:"sig"`
}

// TestOlderParserNamesFormat (A11): "format" is the first member of a
// format 2 line, so the older parser, which refuses unknown members,
// stops at it and names it.
// Counter-proofs: moving format after seq in line fails the prefix check;
// moving alg before format fails the older parser's message (it names
// "alg").
func TestOlderParserNamesFormat(t *testing.T) {
	e := sampleEntry()
	mustSign(t, &e, hybrid(t, 1))
	b, _ := MarshalLine(&e)
	if !bytes.HasPrefix(b, []byte(`{"format":2,`)) {
		t.Fatalf("format is not the first member: %.40s", b)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var l v1line
	if err := dec.Decode(&l); err == nil || err.Error() != `json: unknown field "format"` {
		t.Fatalf("older parser: %v", err)
	}
}

// TestDomainSeparation (A12): the ML-DSA signature of an attestation has
// its own context; one made without it, or with the statement's, fails.
// Counter-proof: signing without a context in Sign fails the check of a
// correctly signed entry.
func TestDomainSeparation(t *testing.T) {
	s := hybrid(t, 1)
	trusted := trust(t, s)
	e := sampleEntry()
	mustSign(t, &e, s)
	if err := e.Check(trusted); err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []string{"", "keepia-archive export statement v2"} {
		c := e
		sig, err := s.PQ.Sign(nil, c.Text(), &mldsa.Options{Context: ctx})
		if err != nil {
			t.Fatal(err)
		}
		c.PQSig = base64.StdEncoding.EncodeToString(sig)
		if err := c.Check(trusted); err == nil || !strings.Contains(err.Error(), "bad ML-DSA-65 signature") {
			t.Errorf("context %q: %v", ctx, err)
		}
	}
}

// TestHybridKeyFiles (A13): the key file holds both private keys (ML-DSA
// as its 32-byte seed), signing.pub both public keys; LoadSigner compares
// both halves; ParseSigner refuses wrong orders and kinds; rotation
// retires an Ed25519-only and a hybrid set, in one write each, and every
// retired set's entries still check.
// Counter-proofs: comparing only the Ed25519 half in LoadSigner fails "ML-DSA
// mismatch"; refusing text outside PEM blocks fails "comment".
func TestHybridKeyFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "attest")
	keyFile := filepath.Join(dir, DefaultKeyFile)

	// An install from before format 2: an Ed25519-only key.
	old := &Signer{Ed: edKey(1)}
	if err := writeKeys(keyFile, dir, old, false); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadSigner(keyFile, dir); err != nil || s.PQ != nil {
		t.Fatalf("Ed25519-only key file: %v", err)
	}
	e1 := sampleEntry()
	e1.Seq = 1
	mustSign(t, &e1, old)

	set2, retired, err := Rotate(keyFile, dir)
	if err != nil || !retired.Equal(old.Set()) || !set2.Hybrid() {
		t.Fatalf("rotate from Ed25519-only: %v", err)
	}
	keyPEM, _ := os.ReadFile(keyFile)
	var blocks []*pem.Block
	for rest := keyPEM; ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		blocks = append(blocks, b)
	}
	if len(blocks) != 2 || len(blocks[1].Bytes) != 54 {
		t.Fatalf("key file: %d blocks", len(blocks))
	}
	if fi, _ := os.Stat(keyFile); fi.Mode().Perm() != 0o600 {
		t.Errorf("key mode %v", fi.Mode())
	}
	if pub, _ := os.ReadFile(filepath.Join(dir, PublicKeyFile)); strings.Count(string(pub), "BEGIN PUBLIC KEY") != 2 {
		t.Errorf("signing.pub:\n%s", pub)
	}
	s2, err := LoadSigner(keyFile, dir)
	if err != nil || !s2.Set().Equal(set2) {
		t.Fatal(err)
	}
	e2 := sampleEntry()
	e2.Seq = 2
	mustSign(t, &e2, s2)

	set3, retired, err := Rotate(keyFile, dir)
	if err != nil || !retired.Equal(set2) {
		t.Fatalf("rotate from hybrid: %v", err)
	}
	retiredPEM, _ := os.ReadFile(filepath.Join(dir, RetiredKeysFile))
	sets, err := ParsePublicKeys(retiredPEM)
	if err != nil || len(sets) != 2 || !sets[0].Equal(old.Set()) || !sets[1].Equal(set2) {
		t.Fatalf("retired-keys.pem: %v", err)
	}
	trusted, err := LoadTrusted(dir)
	if err != nil || len(trusted) != 3 || trusted[set3.EdKey()] != set3.PQKey() {
		t.Fatalf("trusted: %v", err)
	}
	for _, e := range []*Entry{&e1, &e2} {
		if err := e.Check(trusted); err != nil {
			t.Errorf("entry of a retired set: %v", err)
		}
	}

	// LoadSigner compares the ML-DSA half too.
	s3, _ := LoadSigner(keyFile, dir)
	mismatch, _ := MarshalSigner(&Signer{Ed: s3.Ed, PQ: pqKey(t, 9)})
	if err := os.WriteFile(keyFile, mismatch, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSigner(keyFile, dir); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("ML-DSA mismatch: %v", err)
	}
	// Text outside the blocks stays ignored, as before.
	good, _ := MarshalSigner(s3)
	if err := os.WriteFile(keyFile, append(append([]byte("comment before\n"), good...), "comment after\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSigner(keyFile, dir); err != nil {
		t.Errorf("comment: %v", err)
	}

	priv := func(keys ...any) []byte {
		var out []byte
		for _, k := range keys {
			der, err := x509.MarshalPKCS8PrivateKey(k)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})...)
		}
		return out
	}
	pq87, _ := mldsa.GenerateKey(mldsa.MLDSA87())
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	for _, c := range []struct {
		name string
		data []byte
		want string
	}{
		{"ML-DSA first", priv(pqKey(t, 1), edKey(1)), "block 1: ML-DSA-65 key without an Ed25519 key before it"},
		{"two Ed25519", priv(edKey(1), edKey(2)), "block 2: a second Ed25519 key"},
		{"two ML-DSA", priv(edKey(1), pqKey(t, 1), pqKey(t, 2)), "block 3: a second ML-DSA-65 key"},
		{"ML-DSA-87", priv(edKey(1), pq87), "block 2: not an Ed25519 or ML-DSA-65 key"},
		{"RSA", priv(edKey(1), rsaKey), "block 2: not an Ed25519 or ML-DSA-65 key"},
		{"none", []byte("no key here\n"), "not a PEM private key"},
	} {
		if _, err := ParseSigner(c.data); err == nil || err.Error() != c.want {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}
