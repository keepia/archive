package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/keepia/archive/internal/attest"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// seqsOf collects the seqs that each yields.
func seqsOf(t *testing.T, each func(fn func(*attest.Entry) error) error) []int64 {
	t.Helper()
	var out []int64
	if err := each(func(e *attest.Entry) error {
		out = append(out, e.Seq)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestEachAttestationPages (B3, delta review finding 2): the chain a page
// at a time, here two entries a page: every entry once, in order, within
// the bounds; in an export's snapshot, an entry added after the snapshot
// is not seen.
// Counter-proofs: "seq >= @after" in AttestationsPage fails "whole chain"
// (a duplicate at each page boundary); dropping "seq <= @upto" fails
// "bounded".
func TestEachAttestationPages(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	defer store.SetAttestChainPage(2)()
	key, err := attest.GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	var prev *attest.Entry
	add := func() {
		e := attest.Next(prev)
		e.Time, e.Leaves = time.Now(), shaOf(int(e.Seq))
		insertSigned(t, st, &e, key)
		prev = &e
	}
	for range 5 {
		add()
	}
	for _, c := range []struct {
		name        string
		after, upto int64
		want        []int64
	}{
		{"whole chain", 0, store.NoUpperSeq, []int64{1, 2, 3, 4, 5}},
		{"bounded", 1, 4, []int64{2, 3, 4}},
		{"one page exactly", 2, 4, []int64{3, 4}},
		{"empty", 5, store.NoUpperSeq, nil},
	} {
		got := seqsOf(t, func(fn func(*attest.Entry) error) error { return st.EachAttestation(ctx, c.after, c.upto, fn) })
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}

	conn, err := st.GoBDConn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var got []int64
	err = conn.Snapshot(ctx, func(snap *store.GoBDSnapshot) error {
		return snap.EachAttestation(ctx, store.NoUpperSeq, func(e *attest.Entry) error {
			if e.Seq == 1 {
				add() // after the snapshot's first statement
			}
			got = append(got, e.Seq)
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []int64{1, 2, 3, 4, 5}) {
		t.Errorf("snapshot: %v", got)
	}
	if got := seqsOf(t, func(fn func(*attest.Entry) error) error { return st.EachAttestation(ctx, 0, store.NoUpperSeq, fn) }); len(got) != 6 {
		t.Errorf("after the snapshot: %v", got)
	}
}
