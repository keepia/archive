package archive

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/mime/mimetest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestStuckSwitchFinishes: a switch on that failed for good at a mail with
// more words than a sealed row takes finishes by itself once its job is
// queued again at start. A change of the content key and the switch off work
// with it as well, and the text stays as it was throughout.
//
// Counter-proofs: drop the cap from tokenSet.list: the job stays with "db
// 54000"; drop RequeueTooLongJobs: the account stays at enabling.
func TestStuckSwitchFinishes(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	keys := e.withContentKey()
	big := "Message-ID: <big@example.com>\r\nFrom: a@example.com\r\nSubject: big\r\n\r\n" + mimetest.Codes(mimetest.ManyCodes)
	e.saveRaw("alice", "a1", markedRaw("a1"))
	e.saveRaw("alice", "big", big)
	e.saveRaw("alice", "a2", markedRaw("a2"))
	alice := e.storeOf("alice")
	bodies := func() []string {
		var out []string
		for _, m := range storetest.Messages(t, e.url, keys, alice) {
			out = append(out, m.Content.Body)
		}
		return out
	}
	before := bodies()
	if !slices.ContainsFunc(before, func(b string) bool { return strings.Count(b, "-") >= mimetest.ManyCodes }) {
		t.Fatal("the text is not stored whole")
	}
	check := func(when string) {
		t.Helper()
		if !slices.Equal(bodies(), before) {
			t.Errorf("%s: the text changed", when)
		}
	}
	key := fmt.Sprintf("a%d", e.acc["alice"].ID)
	e.encrypt("alice", true)
	e.exec(`UPDATE jobs SET state = 'failed', attempts = 100, last_error = 'db 54000', finished_at = now() WHERE kind = 'content_crypt'`)
	e.runJobs()
	if got := e.contentState("alice"); got != store.ContentEnabling {
		t.Fatalf("a failed switch: %s", got)
	}
	if kinds, err := e.st.RequeueTooLongJobs(e.ctx); err != nil || !slices.Equal(kinds, []string{store.JobContentCrypt}) {
		t.Fatalf("queued again: %v, %v", kinds, err)
	}
	e.runJobs()
	if got := e.contentState("alice"); got != store.ContentOn {
		t.Fatalf("after one round: %s, job %s", got, e.jobState(store.JobContentCrypt, key))
	}
	check("on")

	k2 := make([]byte, contentcrypt.KeySize)
	if _, err := rand.Read(k2); err != nil {
		t.Fatal(err)
	}
	wrap := func(uint16) (store.WrappedContentKey, error) {
		return store.WrappedContentKey{DataKeyID: 2, Wrapped: make([]byte, 60), Key: bytes.Clone(k2)}, nil
	}
	rewrap := func(store.ContentKey) (store.WrappedContentKey, bool, error) {
		return store.WrappedContentKey{DataKeyID: 2, Wrapped: make([]byte, 60), Key: make([]byte, contentcrypt.KeySize)}, true, nil // no tags and notes here to open with it
	}
	if _, err := e.st.RekeyContentKeys(e.ctx, 2, wrap, rewrap); err != nil {
		t.Fatal(err)
	}
	if err := keys.Add(2, k2); err != nil {
		t.Fatal(err)
	}
	e.runJobs()
	if n := e.int(`SELECT count(*) FROM messages WHERE crypt_key_id = 2`); n != 3 {
		t.Errorf("rows under the new key: %d, job %s", n, e.jobState(store.JobContentCrypt, key))
	}
	check("under a new key")

	e.encrypt("alice", false)
	e.runUntil("alice", store.ContentOff, 3)
	check("off")
}
