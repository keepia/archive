package main

import (
	"context"
	"testing"
	"time"

	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// The demo's journal mail goes into the journal account's own message
// store, rows and files, and shares nothing with another store (#35,
// part 2, Done-when 1 for the demo). Counter-proof: let journal look the
// messages up for a gone account (st.NewLookup(1<<40)), so their files go
// into the legacy store 0: the test fails at "no file in the account's
// store".
func TestDemoJournalPerStore(t *testing.T) {
	st := storetest.New(t)
	blobs, err := blobstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	acc, err := journal(ctx, st, blobs, time.Date(2026, 10, 23, 8, 41, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	sid, err := st.AccountStoreID(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sid == store.LegacyStore {
		t.Fatal("the journal account writes into the legacy store")
	}
	n := 0
	if err := blobs.MessagesAfter(store.LegacyStore, "", func(fileStore int64, sha string, _ int64) error {
		n++
		if fileStore != sid {
			t.Errorf("%s: no file in the account's store %d, but in store %d", sha, sid, fileStore)
		}
		if keys, err := st.MessageCopies(ctx, sha); err != nil || len(keys) != 1 || keys[0].Store != sid {
			t.Errorf("%s: rows %v %v, want one in store %d", sha, keys, err, sid)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("%d message files, want 2", n)
	}
	if shared, err := st.StoreSharing(ctx); err != nil || len(shared) != 0 {
		t.Errorf("store sharing %+v %v, want none", shared, err)
	}
}
