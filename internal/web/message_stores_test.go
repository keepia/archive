package web

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/keepia/archive/internal/store/storetest"
)

// TestMessageRoutesWithCopies (#35, part 1): the message routes answer the
// same, through the real route table, after the messages got a second copy
// in another store: for the user whose scope holds the copy in store 0
// (tester, "alice") and for the user whose scope holds only the copy
// (other, "bob"). With store 0's files gone, other is still served from
// the copy's own file. Counter-proof: open store 0's file in the handlers
// (OpenMessageIn(0, sha) for OpenMessageIn(d.Store, sha) and in
// parseStored), and other's detail, raw, html and parts fail with 500 once
// store 0's files are gone.
func TestMessageRoutesWithCopies(t *testing.T) {
	f := newAPIFixture(t)
	ctx := context.Background()
	f.addMessage("bob", "INBOX", "rich", msgRich, 2)
	other, token := sessionFor(t, f.st, "other")
	bob, err := accountByName(f.st, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetAccountOwner(ctx, bob.Ref(), other.ID, false); err != nil {
		t.Fatal(err)
	}
	users := []credential{{name: "tester"}, {name: "other", cookie: token}}
	type answer struct {
		status int
		body   []byte
	}
	paths := []string{}
	for _, name := range []string{"invoice", "rich"} {
		for _, p := range []string{"", "/raw", "/html", "/parts/3", "/conversation"} {
			paths = append(paths, "/api/messages/"+f.ids[name]+p)
		}
	}
	fetchAll := func(c credential) map[string]answer {
		t.Helper()
		out := map[string]answer{}
		for _, p := range paths {
			status, body := f.fetch(c, p)
			out[p] = answer{status, body}
		}
		return out
	}
	before := map[string]map[string]answer{}
	for _, c := range users {
		before[c.name] = fetchAll(c)
	}
	if a := before["other"]["/api/messages/"+f.ids["rich"]+"/raw"]; a.status != http.StatusOK || string(a.body) != msgRich {
		t.Fatalf("fixture: other's raw of rich %d", a.status)
	}
	if a := before["tester"]["/api/messages/"+f.ids["rich"]+"/parts/3"]; a.status != http.StatusOK {
		t.Fatalf("fixture: tester's part 3 of rich %d", a.status)
	}

	// As an upgraded archive holds them: every message in store 0, then
	// bob's split off into bob's own store.
	storetest.UpgradedBlobs(t, f.dbURL, f.blobs)
	s := storetest.SplitToStore(t, f.dbURL, bob.ID, f.ids["invoice"], f.ids["rich"])
	storetest.CopyBlobs(t, f.blobs, s, f.ids["invoice"], f.ids["rich"])
	check := func(stage string, c credential) {
		t.Helper()
		for p, got := range fetchAll(c) {
			if want := before[c.name][p]; got.status != want.status || !bytes.Equal(got.body, want.body) {
				t.Errorf("%s, %s: GET %s: %d %.80q, want %d %.80q", stage, c.name, p, got.status, got.body, want.status, want.body)
			}
		}
	}
	for _, c := range users {
		check(fmt.Sprintf("copies in store %d", s), c)
	}
	for _, name := range []string{"invoice", "rich"} {
		if err := f.blobs.Remove(f.ids[name]); err != nil {
			t.Fatal(err)
		}
	}
	check("store 0's files gone", users[1])
}
