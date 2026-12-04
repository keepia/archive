package blobstore

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestMessageStoreTrees: the copies of one message in store 0
// (messages/ab/cd/...) and in the stores 2 and 12 (messages/s<id>/ab/cd/...)
// are separate files that Put, ExistsIn, Walk, HasMessages, MessagesAfter,
// OrphansAfter and RemoveIn tell apart (#35). Counter-proofs: drop the
// s<id> level from storeRel (every store writes store 0's file), and Put
// into store 2 finds store 0's file and creates none; leave out the sort
// of the store trees in MessagesAfter (directory order, s12 before s2),
// and the walk returns store 12 before store 2.
func TestMessageStoreTrees(t *testing.T) {
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	raw := "Subject: copies\r\n\r\nbody\r\n"
	var hash string
	for _, id := range []int64{0, 2, 12} {
		b, created, err := s.Put(strings.NewReader(raw), IntoStore(id))
		if err != nil || !created {
			t.Fatalf("put into store %d: %v %v", id, created, err)
		}
		hash = b.SHA256
		if b.Store != id || b.Path != RelPathIn(id, hash) {
			t.Errorf("put into store %d: %+v", id, b)
		}
	}
	if RelPathIn(0, hash) != RelPath(hash) || RelPathIn(2, hash) != "messages/s2/"+hash[:2]+"/"+hash[2:4]+"/"+hash+".eml" ||
		EncPathIn(12, hash) != "messages/s12/"+hash[:2]+"/"+hash[2:4]+"/"+hash+".enc" {
		t.Errorf("paths %s %s %s", RelPathIn(0, hash), RelPathIn(2, hash), EncPathIn(12, hash))
	}
	if _, _, err := s.Put(strings.NewReader(raw), IntoStore(-1)); err == nil {
		t.Error("put into store -1")
	}
	// Names that are not a store's tree are reported, not walked.
	for _, rel := range []string{"messages/s0/" + hash[:2] + "/" + hash[2:4] + "/" + hash + ".eml", "messages/s02/x", "messages/s3"} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var blobs, unexpected []string
	if err := s.Walk(func(e Entry) error {
		switch e.Kind {
		case EntryBlob:
			blobs = append(blobs, fmt.Sprintf("%d %s", e.Store, e.Path))
			if e.SHA256 != hash {
				t.Errorf("entry %+v", e)
			}
		case EntryUnexpected:
			unexpected = append(unexpected, e.Path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(blobs)
	if want := []string{"0 " + RelPathIn(0, hash), "12 " + RelPathIn(12, hash), "2 " + RelPathIn(2, hash)}; !slices.Equal(blobs, want) {
		t.Errorf("walk found %v, want %v", blobs, want)
	}
	slices.Sort(unexpected)
	if want := []string{"messages/s0", "messages/s02", "messages/s3"}; !slices.Equal(unexpected, want) {
		t.Errorf("unexpected %v, want %v", unexpected, want)
	}
	for _, rel := range []string{"messages/s0", "messages/s02", "messages/s3"} {
		if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}

	type copyAt struct {
		store int64
		hash  string
	}
	after := func(store int64, h string) []copyAt {
		t.Helper()
		var got []copyAt
		if err := s.MessagesAfter(store, h, func(store int64, h string, size int64) error {
			if size != int64(len(raw)) {
				t.Errorf("size of %d/%s: %d", store, h, size)
			}
			got = append(got, copyAt{store, h})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	all := []copyAt{{0, hash}, {2, hash}, {12, hash}}
	for _, c := range []struct {
		store int64
		after string
		want  []copyAt
	}{
		{0, "", all}, {0, hash, all[1:]}, {2, "", all[1:]}, {2, hash, all[2:]}, {12, hash, nil},
	} {
		if got := after(c.store, c.after); !slices.Equal(got, c.want) {
			t.Errorf("after (%d, %.4s): %v, want %v", c.store, c.after, got, c.want)
		}
	}

	// The orphans of both layouts, as --fix-orphans moves them aside.
	for _, id := range []int64{0, 2} {
		if err := s.MoveAside(RelPathIn(id, hash), OrphansDir+"/t1"); err != nil {
			t.Fatal(err)
		}
	}
	var orphans []string
	if err := s.OrphansAfter("", func(rel string, _ int64) error { orphans = append(orphans, rel); return nil }); err != nil {
		t.Fatal(err)
	}
	if want := []string{OrphansDir + "/t1/" + RelPathIn(0, hash), OrphansDir + "/t1/" + RelPathIn(2, hash)}; !slices.Equal(orphans, want) {
		t.Errorf("orphans %v, want %v", orphans, want)
	}
	for _, id := range []int64{0, 2} {
		if s.ExistsIn(id, hash) {
			t.Errorf("store %d's file still there", id)
		}
	}

	// Removing store 12's copy leaves nothing below messages/.
	if has, err := HasMessages(root); err != nil || !has {
		t.Fatalf("HasMessages with store 12's file: %v %v", has, err)
	}
	if err := s.RemoveIn(12, hash); err != nil || s.ExistsIn(12, hash) {
		t.Fatalf("remove in store 12: %v", err)
	}
	if has, err := HasMessages(root); err != nil || has {
		t.Errorf("HasMessages with empty store trees: %v %v", has, err)
	}
}

// TestRemoveInLeavesOtherStores: RemoveIn takes the files of one store's
// copy, both forms, and leaves the other stores' copies. Counter-proof:
// RemoveIn removing RelPath (store 0's) instead of RelPathIn, and store 0's
// copy is gone.
func TestRemoveInLeavesOtherStores(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	for _, id := range []int64{0, 5} {
		b, _, err := s.Put(strings.NewReader("Subject: x\r\n\r\ny\r\n"), IntoStore(id))
		if err != nil {
			t.Fatal(err)
		}
		hash = b.SHA256
	}
	if err := s.RemoveIn(5, hash); err != nil {
		t.Fatal(err)
	}
	if s.ExistsIn(5, hash) || !s.ExistsIn(0, hash) {
		t.Errorf("after removing store 5's copy: store 5 %v, store 0 %v", s.ExistsIn(5, hash), s.ExistsIn(0, hash))
	}
	if err := s.RemoveIn(-1, hash); err == nil {
		t.Error("remove in store -1")
	}
	// Store 7 never had the copy: nothing to remove, no error.
	if err := s.RemoveIn(7, hash); err != nil {
		t.Errorf("remove in store 7: %v", err)
	}
}
