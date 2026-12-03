package archive

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/keepia/archive/internal/attest"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// Tests of the streamed chain readers (keepia/archive#36, part 2); the
// ids are those of the plan and of its delta review.

// insertEntry signs the entry after the database's newest with key and
// inserts it without a leaves file or a line in the attestation file.
func (s *attestSetup) insertEntry(t *testing.T, key *attest.Signer) attest.Entry {
	t.Helper()
	ctx := context.Background()
	chain, err := dbChain(ctx, s.st)
	if err != nil || len(chain) == 0 {
		t.Fatalf("chain: %d %v", len(chain), err)
	}
	e := attest.Next(&chain[len(chain)-1])
	e.Time, e.Leaves = time.Now(), chain[0].Leaves
	e.MessagesUpto, e.DeletionsUpto, e.Total = e.MessagesAfter, e.DeletionsAfter, chain[len(chain)-1].Total
	if err := e.Sign(key); err != nil {
		t.Fatal(err)
	}
	if err := s.st.WithAttestSnapshot(ctx, func(snap *store.AttestSnapshot) error { return snap.Insert(ctx, &e) }); err != nil {
		t.Fatal(err)
	}
	return e
}

// TestCatchUpWritesNothingOnBrokenTail (B5): the file lags the database,
// and the database's tail ends with an entry under an untrusted key: the
// catch-up refuses, and the file is not changed, not even by the good
// entry before the broken one.
// Counter-proof: appending each database tail entry to the file in pass
// 1, as it is checked, fails "file unchanged".
func TestCatchUpWritesNothingOnBrokenTail(t *testing.T) {
	s := newAttestSetup(t)
	for i := range 3 {
		s.save(t, i+1)
		s.attest(t)
	}
	dropLastLine(t, s.chainFile())
	before, err := os.ReadFile(s.chainFile())
	if err != nil {
		t.Fatal(err)
	}
	other, err := attest.GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	s.insertEntry(t, other)

	_, err = CatchUpAttestations(context.Background(), s.st, s.dir)
	if !errors.Is(err, ErrAttestMismatch) || !strings.Contains(err.Error(), "database chain: attestation #4") {
		t.Fatalf("catch-up: %v", err)
	}
	if after, _ := os.ReadFile(s.chainFile()); !bytes.Equal(after, before) {
		t.Error("file unchanged: the catch-up wrote to it")
	}
}

// TestCatchUpRefusesUntrustedFileTail (PR review, fix round 1): the file is
// ahead of the database (a restore), and its surplus entry continues the
// chain, has its leaves file, and is signed with a key set that is not
// trusted. The catch-up refuses it: nothing is imported into the
// append-only table, and the file is not changed.
// Counter-proof: skipping checker.Check(&fe) for the file's surplus in
// catchUpPass1 fails it (the entry is imported, 3 rows).
func TestCatchUpRefusesUntrustedFileTail(t *testing.T) {
	ctx := context.Background()
	s := newAttestSetup(t)
	for i := range 2 {
		s.save(t, i+1)
		s.attest(t)
	}
	chain, err := dbChain(ctx, s.st)
	if err != nil || len(chain) != 2 {
		t.Fatalf("chain: %d %v", len(chain), err)
	}
	other, err := attest.GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	leaves, err := attest.CreateLeaves(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer leaves.Abort()
	sum, _, _, err := leaves.Finish()
	if err != nil {
		t.Fatal(err)
	}
	e := attest.Next(&chain[1])
	e.Time, e.Leaves = time.Now(), sum
	e.MessagesUpto, e.DeletionsUpto, e.Total = e.MessagesAfter, e.DeletionsAfter, chain[1].Total
	if err := e.Sign(other); err != nil {
		t.Fatal(err)
	}
	if err := leaves.Commit(e.Seq); err != nil {
		t.Fatal(err)
	}
	if err := attest.AppendFile(s.chainFile(), &e); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.chainFile())
	if err != nil {
		t.Fatal(err)
	}

	res, err := CatchUpAttestations(ctx, s.st, s.dir)
	if !errors.Is(err, ErrAttestMismatch) || !strings.Contains(err.Error(), "not trusted") {
		t.Errorf("catch-up: %+v %v", res, err)
	}
	if n, _ := s.st.CountAttestations(ctx); n != 2 {
		t.Errorf("%d attestations in the database, want 2: the untrusted entry was imported", n)
	}
	if after, _ := os.ReadFile(s.chainFile()); !bytes.Equal(after, before) {
		t.Error("file unchanged: the catch-up wrote to it")
	}
}

// TestCatchUpRechecksBetweenPasses (delta plan review, finding 1): the file
// is ahead of the database (a restore), and between the two passes of the
// catch-up its last entry is replaced by one with another valid ML-DSA-65
// signature. Pass 2 sees that it is not the entry pass 1 checked and
// imports nothing.
// Counter-proof: skipping the digest comparison in importFromFile fails
// it (three entries are imported).
func TestCatchUpRechecksBetweenPasses(t *testing.T) {
	ctx := context.Background()
	s := newAttestSetup(t)
	for i := range 3 {
		s.save(t, i+1)
		s.attest(t)
	}
	file, err := attest.ReadFile(s.chainFile())
	if err != nil {
		t.Fatal(err)
	}
	last := file[len(file)-1]
	sig, err := s.key.PQ.Sign(nil, last.Text(), &mldsa.Options{Context: "keepia-archive attestation v2"})
	if err != nil {
		t.Fatal(err)
	}
	last.PQSig = base64.StdEncoding.EncodeToString(sig)
	trusted, _ := attest.LoadTrusted(s.dir)
	if err := last.Check(trusted); err != nil {
		t.Fatal(err)
	}
	replaced := false
	catchUpBetweenPasses = func() {
		dropLastLine(t, s.chainFile())
		if err := attest.AppendFile(s.chainFile(), &last); err != nil {
			t.Error(err)
		}
		replaced = true
	}
	t.Cleanup(func() { catchUpBetweenPasses = nil })

	restored := storetest.New(t)
	_, err = CatchUpAttestations(ctx, restored, s.dir)
	if !replaced || !errors.Is(err, ErrAttestMismatch) || !strings.Contains(err.Error(), "attestation #3 in ") ||
		!strings.Contains(err.Error(), "changed during the catch-up") {
		t.Fatalf("catch-up: %v", err)
	}
	if n, _ := restored.CountAttestations(ctx); n != 0 {
		t.Errorf("%d attestation(s) imported", n)
	}

	// Without the change, the same import goes through.
	catchUpBetweenPasses = nil
	if res, err := CatchUpAttestations(ctx, restored, s.dir); err != nil || res.Imported != 3 {
		t.Fatalf("import: %+v %v", res, err)
	}
}

// TestCheckBoundedByFirstPass (delta plan review, finding 2): an
// attestation appended to the database while attest check runs (serve
// writes one) is not part of this check: the later passes stop at the
// first pass's newest entry.
// Counter-proof: no upper bound in pass 3 (store.NoUpperSeq) fails it:
// the new entry is checked without its leaves file.
func TestCheckBoundedByFirstPass(t *testing.T) {
	s := newAttestSetup(t)
	for i := range 2 {
		s.save(t, i+1)
		s.attest(t)
	}
	attestCheckBetweenPasses = func() { s.insertEntry(t, s.key) }
	t.Cleanup(func() { attestCheckBetweenPasses = nil })
	found, res := s.check(t, s.st, AttestCheckOptions{})
	if len(found) != 0 || res.Attestations != 2 {
		t.Fatalf("findings %v, %d attestations", found, res.Attestations)
	}
	attestCheckBetweenPasses = nil
	if found, res := s.check(t, s.st, AttestCheckOptions{}); res.Attestations != 3 || len(found) == 0 {
		t.Fatalf("the next check: %v, %d attestations", found, res.Attestations)
	}
}
