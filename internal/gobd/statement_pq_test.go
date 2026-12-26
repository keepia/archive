package gobd

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/base64"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/attest"
)

// Tests of format 2 export statements and the streamed chain
// (pklnx/archivum#36, part 2). The test ids (B1, B2, ...) are those of the
// plan.

// ML-DSA contexts of attest, which the tests need to sign texts by hand.
const (
	attestPQContext    = "keepia-archive attestation v2"
	statementPQContext = "keepia-archive export statement v2"
)

func pqSign(t testing.TB, k *mldsa.PrivateKey, text []byte, context string) string {
	t.Helper()
	sig, err := k.Sign(nil, text, &mldsa.Options{Context: context})
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// keySet is a trusted set of the given signers' key sets.
func keySet(t testing.TB, signers ...*attest.Signer) attest.Keys {
	t.Helper()
	k := attest.Keys{}
	for _, s := range signers {
		if err := k.Add(s.Set()); err != nil {
			t.Fatal(err)
		}
	}
	return k
}

// hybridKeyN is a fixed hybrid signer other than hybridKey.
func hybridKeyN(t testing.TB, b byte) *attest.Signer {
	t.Helper()
	pq, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), bytes.Repeat([]byte{b}, mldsa.PrivateKeySize))
	if err != nil {
		t.Fatal(err)
	}
	return &attest.Signer{Ed: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{b}, ed25519.SeedSize)), PQ: pq}
}

// resignStatement signs the export's statement again with key, after
// mutate changed it; no other file changes.
func resignStatement(t testing.TB, files map[string][]byte, key *attest.Signer) {
	t.Helper()
	reseal(t, files, key, func(map[string][]byte, *attest.Statement) {})
}

func hasNote(res *VerifyResult, part string) bool {
	return slices.ContainsFunc(res.Notes, func(n string) bool { return strings.Contains(n, part) })
}

// TestVerifyStatementV2 (B1, B8): an export of a hybrid key set has a
// format 2 statement that verifies with --public-key and with the
// export's keys; its README names both algorithms and the minimum
// version. An Ed25519-only key still writes format 1.
// Counter-proof: Sign writing format 1 for a hybrid signer fails the
// header check.
func TestVerifyStatementV2(t *testing.T) {
	f := newFixtureKey(t, hybridKey(t))
	dir := filepath.Join(t.TempDir(), "export")
	f.write(t, dir)
	files := readTree(t, dir)
	if !bytes.HasPrefix(files[StatementFile], []byte(attest.StatementHeaderV2+"alg "+attest.AlgHybrid+"\n")) {
		t.Fatalf("statement: %.60s", files[StatementFile])
	}
	for name, opts := range map[string]VerifyOptions{"--public-key": {Trusted: f.trusted()}, "export keys": {}} {
		fs, res := verify(t, dir, opts)
		if len(fs) != 0 || hasNote(res, "Ed25519 only") || !res.Statement.V2() {
			t.Errorf("%s: %v %v", name, kinds(fs), res.Notes)
		}
	}
	readme := string(files[ReadmeFile])
	for _, want := range []string{"Ed25519 und ML-DSA-65", "Ed25519 and ML-DSA-65", "1.8.0"} {
		if !strings.Contains(readme, want) {
			t.Errorf("README lacks %q", want)
		}
	}

	g := newFixture(t)
	old := filepath.Join(t.TempDir(), "old")
	g.write(t, old)
	if files := readTree(t, old); !bytes.HasPrefix(files[StatementFile], []byte(attest.StatementHeader)) ||
		strings.Contains(string(files[ReadmeFile]), "ML-DSA") {
		t.Fatalf("Ed25519-only export: %.40s", files[StatementFile])
	}
}

// TestVerifyStatementPairing (B2): a format 1 statement signed with the
// Ed25519 key of a hybrid set (the test holds the private key, standing in
// for a broken Ed25519) is a statement finding, whether the set is trusted
// through --public-key, the export's signing.pub or its retired-keys.pem;
// a format 2 statement naming another trusted set's ML-DSA-65 key is
// untrusted.
// Counter-proof: checking only that the statement's Ed25519 key is
// trusted (membership) in Statement.Verify fails every case.
func TestVerifyStatementPairing(t *testing.T) {
	key := hybridKey(t)
	f := newFixtureKey(t, key)
	dir := filepath.Join(t.TempDir(), "export")
	f.write(t, dir)
	files := readTree(t, dir)
	resignStatement(t, files, &attest.Signer{Ed: key.Ed})
	forged := writeTree(t, files)
	for name, opts := range map[string]VerifyOptions{"--public-key": {Trusted: f.trusted()}, "export signing.pub": {}} {
		fs, _ := verify(t, forged, opts)
		if !hasFinding(fs, KindStatement, "Ed25519-only signature is not accepted") {
			t.Errorf("%s: %v", name, kinds(fs))
		}
	}

	// The hybrid set is retired: signing.pub holds a newer set.
	newer := hybridKeyN(t, 4)
	g := newFixtureKey(t, newer)
	g.retired, _ = attest.MarshalKeySet(key.Set())
	rdir := filepath.Join(t.TempDir(), "retired")
	g.write(t, rdir)
	files = readTree(t, rdir)
	resignStatement(t, files, &attest.Signer{Ed: key.Ed})
	fs, _ := verify(t, writeTree(t, files), VerifyOptions{})
	if !hasFinding(fs, KindStatement, "Ed25519-only signature is not accepted") {
		t.Errorf("retired-keys.pem: %v", kinds(fs))
	}

	// Format 2, but with another trusted set's ML-DSA-65 key, signed with
	// both private keys.
	files = readTree(t, dir)
	st, err := attest.ParseStatement(files[StatementFile])
	if err != nil {
		t.Fatal(err)
	}
	st.PQKey = newer.Set().PQKey()
	text := st.Text()
	st.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key.Ed, text))
	st.PQSig = pqSign(t, newer.PQ, text, statementPQContext)
	files[StatementFile] = st.File()
	fs, _ = verify(t, writeTree(t, files), VerifyOptions{Trusted: keySet(t, key, newer)})
	if !hasFinding(fs, KindStatement, "not the one trusted with its Ed25519 key") {
		t.Errorf("other ML-DSA key: %v", kinds(fs))
	}
}

// TestVerifyV1StatementNamesV2Attestation (delta plan review, finding 4;
// coordinator decision 7381878709): a format 1 statement that names a
// format 2 attestation is a statement finding, even under a trusted
// Ed25519-only key (a retired one, which someone who broke Ed25519 could
// sign with). An unsigned statement and a format 1 statement naming a
// format 1 attestation get no such finding.
// Counter-proof: skipping the check in checkChain fails "retired
// Ed25519-only key" and "--public-key".
func TestVerifyV1StatementNamesV2Attestation(t *testing.T) {
	const finding = "signed with Ed25519 only, but it names the post-quantum attestation #2"
	old := testKey()
	f := newFixtureKey(t, hybridKey(t))
	f.retired, _ = attest.MarshalKeySet(old.Set())
	dir := filepath.Join(t.TempDir(), "export")
	f.write(t, dir)
	files := readTree(t, dir)
	resignStatement(t, files, old)
	forged := writeTree(t, files)
	for name, opts := range map[string]VerifyOptions{
		"retired Ed25519-only key": {},
		"--public-key":             {Trusted: keySet(t, old, f.key)},
	} {
		fs, _ := verify(t, forged, opts)
		if len(fs) != 1 || !hasFinding(fs, KindStatement, finding) {
			t.Errorf("%s: %v", name, kinds(fs))
		}
	}

	f.unsigned = true
	unsigned := filepath.Join(t.TempDir(), "unsigned")
	f.write(t, unsigned)
	if fs, _ := verify(t, unsigned, VerifyOptions{}); hasFinding(fs, KindStatement, "") {
		t.Errorf("unsigned: %v", kinds(fs))
	}
	g := newFixture(t)
	v1 := filepath.Join(t.TempDir(), "v1")
	g.write(t, v1)
	if fs, _ := verify(t, v1, VerifyOptions{Trusted: g.trusted()}); len(fs) != 0 {
		t.Errorf("format 1 throughout: %v", kinds(fs))
	}
}

// TestVerifyEd25519OnlyNote (B4): a format 1 statement verified against a
// trusted set with a hybrid set gets a note; against Ed25519-only sets it
// gets none.
// Counter-proof: noting every format 1 statement fails "Ed25519-only
// trusted".
func TestVerifyEd25519OnlyNote(t *testing.T) {
	const note = "the statement is signed with Ed25519 only (written before the key set became hybrid)"
	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "export")
	f.write(t, dir)
	fs, res := verify(t, dir, VerifyOptions{Trusted: keySet(t, f.key, hybridKey(t))})
	if len(fs) != 0 || !hasNote(res, note) {
		t.Errorf("hybrid trusted: %v %v", kinds(fs), res.Notes)
	}
	fs, res = verify(t, dir, VerifyOptions{Trusted: f.trusted()})
	if len(fs) != 0 || hasNote(res, "Ed25519 only") {
		t.Errorf("Ed25519-only trusted: %v %v", kinds(fs), res.Notes)
	}
}

// TestVerifyCopyDigests (B7): the customer's copy is compared by digest,
// so a copy whose entry has another valid ML-DSA-65 signature (hedged
// signing gives a new one for the same text) is reported; the ranges kept
// per entry still find a message outside its attestation.
// Counter-proof: comparing the spans' seq, range and leaves instead of
// their digests fails "second ML-DSA signature".
func TestVerifyCopyDigests(t *testing.T) {
	key := hybridKey(t)
	f := newFixtureKey(t, key)
	f.fullChain = true
	dir := filepath.Join(t.TempDir(), "export")
	f.write(t, dir)
	if fs, _ := verify(t, dir, VerifyOptions{Trusted: f.trusted(), Attestations: f.copyFile(t, f.chain, false)}); len(fs) != 0 {
		t.Fatalf("clean: %v", kinds(fs))
	}
	cp := slices.Clone(f.chain)
	cp[1].PQSig = pqSign(t, key.PQ, cp[1].Text(), attestPQContext)
	if err := cp[1].Check(f.trusted()); err != nil {
		t.Fatal(err)
	}
	fs, _ := verify(t, dir, VerifyOptions{Trusted: f.trusted(), Attestations: f.copyFile(t, cp, false)})
	if len(fs) != 1 || !hasFinding(fs, KindChain, "attestation #2: the chain is not a prefix of the copy") {
		t.Errorf("second ML-DSA signature: %v", kinds(fs))
	}

	files := readTree(t, dir)
	reseal(t, files, key, func(files map[string][]byte, _ *attest.Statement) {
		files[MessagesFile] = bytes.Replace(files[MessagesFile], []byte(";4;2\r\n"), []byte(";4;1\r\n"), 1)
	})
	fs, _ = verify(t, writeTree(t, files), VerifyOptions{Trusted: f.trusted(), Attestations: f.copyFile(t, f.chain, false)})
	if !hasFinding(fs, KindChain, "archive_seq 4 is outside attestation #1 (1 to 3)") {
		t.Errorf("range: %v", kinds(fs))
	}
}

// TestWriterStreamsChain (B3): the writer checks the streamed chain as it
// writes it: where it starts, gaps, the count and the last entry.
// Counter-proof: dropping the last-entry check in writeChain fails
// "another last entry".
func TestWriterStreamsChain(t *testing.T) {
	f := newFixture(t)
	other := f.chain[1]
	other.Total++
	mustSign(t, &other, f.key)
	for _, c := range []struct {
		name  string
		full  bool
		chain []attest.Entry
		want  string
	}{
		{"full chain from #2", true, f.chain[1:], "gobd: the chain has attestation #2 where #1 belongs"},
		{"gap", true, []attest.Entry{f.chain[0], f.chain[0]}, "gobd: the chain has attestation #1 where #2 belongs"},
		{"one too many", true, append(slices.Clone(f.chain), f.chain[1]), "gobd: the chain has more than the 2 entries the statement needs"},
		{"one too few", true, f.chain[:1], "gobd: the chain has 1 entries, the statement needs 2"},
		{"none", false, nil, "gobd: the chain has 0 entries, the statement needs 1"},
		{"another last entry", false, []attest.Entry{other}, "gobd: the chain does not end with the statement's attestation"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sink, err := NewDirSink(filepath.Join(t.TempDir(), "export"))
			if err != nil {
				t.Fatal(err)
			}
			st := f.st
			st.AttestationSeq, st.AttestationHash, st.FullChain = 2, f.chain[1].Hash, c.full
			w, err := NewWriter(sink, Options{Statement: st, Location: berlin(t)})
			if err != nil {
				t.Fatal(err)
			}
			final := Final{Files: func(func(string) error) error { return nil }}
			if c.chain != nil {
				final.Chain = chainOf(c.chain)
			}
			if _, err := w.Finish(final); err == nil || err.Error() != c.want {
				t.Fatalf("%v, want %q", err, c.want)
			}
		})
	}
}

// An export that carries a damaged key file verifies with --public-key: its
// key files are then only hashed. Without the option the file is a chain
// finding.
func TestVerifyDamagedKeyFile(t *testing.T) {
	f := newFixture(t)
	f.retired, _ = attest.MarshalKeySet(otherKey().Set())
	f.retired = append(bytes.Clone(f.retired), f.retired...)
	f.retired[40] = '!'
	p := filepath.Join(t.TempDir(), "export.zip")
	f.write(t, p)
	if fs, _ := verify(t, p, VerifyOptions{Trusted: f.trusted()}); len(fs) != 0 {
		t.Errorf("with --public-key: %v", kinds(fs))
	}
	if fs, _ := verify(t, p, VerifyOptions{}); len(fs) != 1 || !hasFinding(fs, KindChain, RetiredFile+" a damaged PEM block") {
		t.Errorf("without: %v", kinds(fs))
	}
}
