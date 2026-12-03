package gobd

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"os"
	"path/filepath"
	"testing"

	"github.com/keepia/archive/internal/attest"
)

// hybridKey is a fixed Ed25519 + ML-DSA-65 signer.
func hybridKey(t testing.TB) *attest.Signer {
	t.Helper()
	pq, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), bytes.Repeat([]byte{3}, mldsa.PrivateKeySize))
	if err != nil {
		t.Fatal(err)
	}
	return &attest.Signer{Ed: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, ed25519.SeedSize)), PQ: pq}
}

// TestVerifyHybridChain (A16, A7): a full chain of format 2 entries, whose
// lines are longer than 4096 bytes, verifies with --public-key, with the
// export's keys, and without any key (the self-check learns the ML-DSA
// key from each entry).
// Counter-proofs: maxChainLine back at 4096 fails "--public-key" (line 1
// is too long); a self-check set from the Ed25519 key only fails "no key".
func TestVerifyHybridChain(t *testing.T) {
	f := newFixtureKey(t, hybridKey(t))
	f.fullChain = true
	dir := filepath.Join(t.TempDir(), "export")
	f.write(t, dir)
	data, err := os.ReadFile(filepath.Join(dir, ChainFile))
	if err != nil {
		t.Fatal(err)
	}
	if first, _, _ := bytes.Cut(data, []byte("\n")); len(first) <= 4096 || !bytes.HasPrefix(first, []byte(`{"format":2,`)) {
		t.Fatalf("chain line of %d bytes: %.40s", len(first), first)
	}
	for name, opts := range map[string]VerifyOptions{"--public-key": {Trusted: f.trusted()}, "export keys": {}} {
		if fs, _ := verify(t, dir, opts); len(fs) != 0 {
			t.Errorf("%s: %v", name, kinds(fs))
		}
	}

	f.noKeys = true
	bare := filepath.Join(t.TempDir(), "bare")
	f.write(t, bare)
	if fs, _ := verify(t, bare, VerifyOptions{}); hasFinding(fs, KindChain, "") {
		t.Errorf("no key: %v", kinds(fs))
	}
	// The one-entry export checks its entry against itself, too.
	f.fullChain = false
	one := filepath.Join(t.TempDir(), "one")
	f.write(t, one)
	if fs, _ := verify(t, one, VerifyOptions{}); hasFinding(fs, KindChain, "") {
		t.Errorf("no key, one entry: %v", kinds(fs))
	}
}

// TestVerifyV1UnderHybridKey (A16, A5): a format 1 entry signed with the
// Ed25519 key of a hybrid set (the test holds the private key, standing in
// for a broken Ed25519) is a chain finding, with the export's keys and
// with --public-key, in a full chain and as the one entry.
// Counter-proof: dropping the partner check in Keys.Trust fails all four.
func TestVerifyV1UnderHybridKey(t *testing.T) {
	key := hybridKey(t)
	f := newFixtureKey(t, key)
	f.chain = resignChain(t, f.chain, &attest.Signer{Ed: key.Ed})
	for _, full := range []bool{true, false} {
		f.fullChain = full
		dir := filepath.Join(t.TempDir(), "export")
		f.write(t, dir)
		for name, opts := range map[string]VerifyOptions{"--public-key": {Trusted: f.trusted()}, "export keys": {}} {
			fs, _ := verify(t, dir, opts)
			if !hasFinding(fs, KindChain, "Ed25519-only signature is not accepted") {
				t.Errorf("full chain %v, %s: %v", full, name, kinds(fs))
			}
		}
	}
}

// TestExportKeysConflict (A4, export): conflicting key sets in the
// export's attest/ files are a chain finding.
// Counter-proof: ignoring the error of Keys.Add in exportKeys fails it.
func TestExportKeysConflict(t *testing.T) {
	key := hybridKey(t)
	f := newFixtureKey(t, key)
	f.retired, _ = attest.MarshalKeySet(attest.KeySet{Ed: key.Set().Ed})
	dir := filepath.Join(t.TempDir(), "export")
	f.write(t, dir)
	fs, _ := verify(t, dir, VerifyOptions{})
	if len(fs) != 1 || !hasFinding(fs, KindChain, RetiredFile+" key sets conflict: Ed25519 key") {
		t.Fatalf("conflict: %v", kinds(fs))
	}
}
