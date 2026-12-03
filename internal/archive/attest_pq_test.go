package archive

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/keepia/archive/internal/attest"
	"github.com/keepia/archive/internal/store/storetest"
)

// Tests of post-quantum attestations (keepia/archive#36, part 1); the ids
// are those of the plan.

// edOnly replaces the setup's hybrid key set with an Ed25519-only one, as
// an install from before format 2 has.
func (s *attestSetup) edOnly(t *testing.T) {
	t.Helper()
	old := &attest.Signer{Ed: s.key.Ed}
	keyPEM, err := attest.MarshalSigner(old)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM, err := attest.MarshalKeySet(old.Set())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, attest.DefaultKeyFile), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, attest.PublicKeyFile), pubPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	s.reload(t)
}

func (s *attestSetup) reload(t *testing.T) {
	t.Helper()
	key, err := attest.LoadSigner(filepath.Join(s.dir, attest.DefaultKeyFile), s.dir)
	if err != nil {
		t.Fatal(err)
	}
	s.key = key
}

func (s *attestSetup) rotate(t *testing.T) {
	t.Helper()
	if _, _, err := attest.Rotate(filepath.Join(s.dir, attest.DefaultKeyFile), s.dir); err != nil {
		t.Fatal(err)
	}
	s.reload(t)
}

// TestAttestUpgrade (A15): an Ed25519-only key writes format 1, unchanged;
// after keygen --rotate the next attestation is format 2 and chains to
// the format 1 head. The checks report the coverage, the catch-up copies
// and imports format 2 entries, and with only the old Ed25519 key trusted
// the format 2 entries are untrusted.
// Counter-proof: Attest writing format 1 with a hybrid signer (Sign
// ignoring PQ) fails "after rotate".
func TestAttestUpgrade(t *testing.T) {
	s := newAttestSetup(t)
	s.edOnly(t)
	oldSet := s.key.Set()
	s.save(t, 1)
	e1 := s.attest(t).Entry
	if e1.V2() {
		t.Fatalf("Ed25519-only key wrote format %d", e1.Format)
	}
	line, _ := os.ReadFile(s.chainFile())
	if bytes.Contains(line, []byte(`"format"`)) || bytes.Contains(line, []byte(`"pq_`)) {
		t.Fatalf("format 1 line with format 2 members: %s", line)
	}

	// Rotated, not yet attested: the newest entry has no post-quantum
	// signature, and the check says so.
	s.rotate(t)
	if _, res := s.check(t, s.st, AttestCheckOptions{KeyExists: true}); !slices.Contains(res.Notes,
		"the newest attestation #1 has no post-quantum signature; run attest") {
		t.Errorf("notes after rotate: %q", res.Notes)
	}

	s.save(t, 2)
	e2 := s.attest(t).Entry
	if !e2.V2() || e2.Prev != e1.Hash || e2.PQKey != s.key.Set().PQKey() {
		t.Fatalf("after rotate: format %d, prev %s, v1 head %s", e2.Format, e2.Prev, e1.Hash)
	}
	s.save(t, 3)
	s.attest(t)
	s.checkFileMatchesDB(t)

	found, res := s.check(t, s.st, AttestCheckOptions{KeyExists: true})
	if len(found) != 0 || !slices.Contains(res.Notes, "attestation #1 is covered by the post-quantum signatures of #2 (hash chain)") ||
		slices.ContainsFunc(res.Notes, func(n string) bool { return strings.Contains(n, "no post-quantum signature") }) {
		t.Fatalf("check: %v %q", found, res.Notes)
	}
	trusted, err := attest.LoadTrusted(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	off, err := CheckAttestFile(s.chainFile(), s.dir, trusted)
	if err != nil || len(off.Problems) != 0 || !slices.Equal(off.Notes, []string{"attestation #1 is covered by the post-quantum signatures of #2 (hash chain)"}) {
		t.Fatalf("offline: %+v %v", off, err)
	}

	// Only the old Ed25519-only set trusted (--public-key): the format 2
	// entries are untrusted.
	found, _ = s.check(t, s.st, AttestCheckOptions{KeyExists: true, PublicKeys: attest.Keys{oldSet.EdKey(): ""}})
	if n := len(found); n != 2 || !strings.Contains(found[0].Detail, "#2: signed with a key that is not trusted") {
		t.Fatalf("old key only: %+v", found)
	}

	// Catch-up, database to file: a format 2 entry the file lacks.
	dropLastLine(t, s.chainFile())
	if res := s.attest(t); res.CaughtUp != 1 || !res.Entry.V2() {
		t.Fatalf("catch-up: %+v", res.CatchUp)
	}
	s.checkFileMatchesDB(t)

	// Catch-up, file to database: a new database next to the same
	// attestation directory (a restore) imports the mixed chain.
	other := storetest.New(t)
	res2, err := Attest(context.Background(), other, s.dir, s.key)
	if err != nil || res2.Imported != 4 || res2.Entry.Seq != 5 {
		t.Fatalf("import: %+v %v", res2.CatchUp, err)
	}
	imported, err := other.Attestations(context.Background())
	if err != nil || len(imported) != 5 || imported[0].V2() || !imported[1].V2() {
		t.Fatalf("imported chain: %d %v", len(imported), err)
	}
}

// TestCatchUpSamePQSig (A9): a file entry whose ML-DSA signature is a
// second valid one over the same text is not the database's entry: the
// catch-up refuses with ErrAttestMismatch and writes nothing.
// Counter-proof: dropping PQSig from Entry.Same fails it.
func TestCatchUpSamePQSig(t *testing.T) {
	s := newAttestSetup(t)
	s.save(t, 1)
	e := s.attest(t).Entry
	sig, err := s.key.PQ.Sign(nil, e.Text(), &mldsa.Options{Context: "keepia-archive attestation v2"})
	if err != nil {
		t.Fatal(err)
	}
	o := e
	o.PQSig = base64.StdEncoding.EncodeToString(sig)
	trusted, _ := attest.LoadTrusted(s.dir)
	if err := o.Check(trusted); err != nil || o.PQSig == e.PQSig {
		t.Fatalf("second signature: %v", err)
	}
	line, _ := attest.MarshalLine(&o)
	if err := os.WriteFile(s.chainFile(), line, 0o600); err != nil {
		t.Fatal(err)
	}
	s.save(t, 2)
	if _, err := Attest(context.Background(), s.st, s.dir, s.key); !errors.Is(err, ErrAttestMismatch) || !strings.Contains(err.Error(), "#1 differs") {
		t.Fatalf("attest: %v", err)
	}
	if n, _ := s.st.CountAttestations(context.Background()); n != 1 {
		t.Errorf("%d attestations, want 1", n)
	}
	if got, _ := os.ReadFile(s.chainFile()); !bytes.Equal(got, line) {
		t.Error("the file was changed")
	}
}

// TestCheckSelfTrustHybrid (A7, archive): without any trusted key, a
// hybrid chain passes the self-check, which learns each entry's ML-DSA
// key; a format 1 entry under the hybrid set's Ed25519 key is reported.
// Counter-proof: a self-check set built from the Ed25519 keys only
// (Keys{e.Key: ""}) fails "clean".
func TestCheckSelfTrustHybrid(t *testing.T) {
	s := newAttestSetup(t)
	s.save(t, 1)
	s.attest(t)
	if err := os.Remove(filepath.Join(s.dir, attest.PublicKeyFile)); err != nil {
		t.Fatal(err)
	}
	found, res := s.check(t, s.st, AttestCheckOptions{KeyExists: true})
	if len(found) != 0 || !res.Unchecked {
		t.Fatalf("clean: %+v %+v", found, res)
	}

	// A format 1 entry signed with the set's Ed25519 key, appended to
	// the file (a broken Ed25519 key stands in here).
	chain, _ := s.st.Attestations(context.Background())
	forged := attest.Next(&chain[0])
	forged.Time, forged.Leaves = chain[0].Time, chain[0].Leaves
	forged.MessagesUpto, forged.DeletionsUpto = forged.MessagesAfter, forged.DeletionsAfter
	if err := forged.Sign(&attest.Signer{Ed: s.key.Ed}); err != nil {
		t.Fatal(err)
	}
	if err := attest.AppendFile(s.chainFile(), &forged); err != nil {
		t.Fatal(err)
	}
	found, _ = s.check(t, s.st, AttestCheckOptions{KeyExists: true})
	if !slices.ContainsFunc(found, func(f Finding) bool {
		return f.Kind == FindingAttestFile && strings.Contains(f.Detail, "#2: signed with Ed25519 only after the post-quantum attestation #1")
	}) || !slices.ContainsFunc(found, func(f Finding) bool { return strings.Contains(f.Detail, "Ed25519-only signature is not accepted") }) {
		t.Fatalf("forged v1 entry: %+v", found)
	}
}

// TestAttestStaleSignerAfterRotate (review of #39, finding 2): a web
// server started with an Ed25519-only key, then keygen --rotate and attest
// on the command line. The signer the server loaded at start is refused,
// and the server's Attester signs its next attestation with the new key,
// without a restart. Before the fix the stale signer wrote a format 1
// entry after the format 2 one, and the chain was broken for good.
// Counter-proofs: Attest without the current-set check and without the
// downgrade check (the code before the fix) fails "stale signer" (#3 is
// written as format 1); without the current-set check alone it fails
// "stale signer" with the downgrade error; an Attester that keeps the
// signer it loaded first fails "server after rotate".
func TestAttestStaleSignerAfterRotate(t *testing.T) {
	ctx := context.Background()
	s := newAttestSetup(t)
	s.edOnly(t)
	server := &Attester{Store: s.st, Dir: s.dir, KeyFile: filepath.Join(s.dir, attest.DefaultKeyFile),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s.save(t, 1)
	if err := server.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	stale := s.key

	// The documented upgrade: attest keygen --rotate, then attest.
	s.rotate(t)
	s.save(t, 2)
	if e := s.attest(t).Entry; e.Seq != 2 || !e.V2() {
		t.Fatalf("after rotate: %+v", e)
	}

	s.save(t, 3)
	if _, err := Attest(ctx, s.st, s.dir, stale); err == nil || !strings.Contains(err.Error(), "not the current key set") {
		t.Errorf("stale signer: %v", err)
	}
	if n, _ := s.st.CountAttestations(ctx); n != 2 {
		t.Fatalf("stale signer: %d attestations, want 2", n)
	}

	if err := server.RunOnce(ctx); err != nil {
		t.Fatalf("server after rotate: %v", err)
	}
	chain, err := s.st.Attestations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != 3 || !chain[2].V2() || chain[2].PQKey != s.key.Set().PQKey() {
		t.Fatalf("server after rotate: %d entries, last %+v", len(chain), chain[len(chain)-1])
	}
	if found, _ := s.check(t, s.st, AttestCheckOptions{KeyExists: true}); len(found) != 0 {
		t.Fatalf("check: %+v", found)
	}
	s.checkFileMatchesDB(t)
}

// TestAttestRefusesDowngrade (review of #39, finding 2): Attest never
// writes a format 1 entry after a format 2 one, even with a current,
// trusted Ed25519-only key set (here signing.pub replaced by hand, the
// hybrid set kept in retired-keys.pem).
// Counter-proof: Attest without the downgrade check fails "Ed25519-only
// after format 2" (#2 is written as format 1).
func TestAttestRefusesDowngrade(t *testing.T) {
	ctx := context.Background()
	s := newAttestSetup(t)
	s.save(t, 1)
	if e := s.attest(t).Entry; !e.V2() {
		t.Fatalf("hybrid key wrote format %d", e.Format)
	}
	hybrid, err := attest.MarshalKeySet(s.key.Set())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, attest.RetiredKeysFile), hybrid, 0o600); err != nil {
		t.Fatal(err)
	}
	_, other, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	s.key = &attest.Signer{Ed: other}
	s.edOnly(t)
	if s.key.Set().Hybrid() || s.key.Set().EdKey() != attest.EncodeKey(other.Public().(ed25519.PublicKey)) {
		t.Fatal("setup: not the new Ed25519-only key")
	}

	s.save(t, 2)
	if _, err := Attest(ctx, s.st, s.dir, s.key); err == nil || !strings.Contains(err.Error(), "no ML-DSA-65 key, but attestation #1 is post-quantum") {
		t.Errorf("Ed25519-only after format 2: %v", err)
	}
	if n, _ := s.st.CountAttestations(ctx); n != 1 {
		t.Fatalf("Ed25519-only after format 2: %d attestations, want 1", n)
	}
	if found, _ := s.check(t, s.st, AttestCheckOptions{KeyExists: true}); len(found) != 0 {
		t.Fatalf("check: %+v", found)
	}
}
