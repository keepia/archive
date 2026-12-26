package archive

import (
	"slices"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// TestConvertKeepsStoredText: switching an account's content encryption on
// and off changes only the form of a text stored before mime.IndexText
// existed. A body and an attachment text with a long run and "<!--" stay as
// they are, sealed and opened again, and so does the attachment's status:
// legal holds with a search text keep what they cover, and the text tag
// stays right.
//
// Counter-proof: call mime.IndexText on the texts in the converter: the
// sealed text already differs.
func TestConvertKeepsStoredText(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	e.account("alice", def)
	keys := e.withContentKey()
	e.saveRaw("alice", "a1", markedRaw("a1"))
	e.contentExtras("alice", "a1")
	alice := e.storeOf("alice")
	old := "Anfang " + strings.Repeat("a@1", 700) + " <!-- Ende"
	e.exec(`UPDATE messages SET body_text = $1 WHERE store_id = $2`, old, alice)
	e.exec(`UPDATE attachment_texts SET body_text = $1 WHERE store_id = $2 AND part_index = 1`, old, alice)
	before := e.snapshot(alice)

	check := func(when string, version int) {
		t.Helper()
		msgs := storetest.Messages(t, e.url, keys, alice)
		if len(msgs) != 1 || msgs[0].CryptVersion != version || msgs[0].Content.Body != old {
			t.Fatalf("%s: %+v", when, msgs)
		}
		texts := storetest.AttachmentTexts(t, e.url, keys, alice, e.shas["a1"])
		if len(texts) != 2 || texts[0].CryptVersion != version || texts[0].Text != old || texts[0].Status != "ok" || texts[1].Status != "failed" {
			t.Fatalf("%s: %+v", when, texts)
		}
	}
	check("before", 0)
	e.encrypt("alice", true)
	e.runUntil("alice", store.ContentOn, 3)
	check("on", 1)
	e.encrypt("alice", false)
	e.runUntil("alice", store.ContentOff, 3)
	check("off", 0)
	if got := e.snapshot(alice); !slices.Equal(got, before) {
		t.Errorf("rows changed:\n%q\nwant\n%q", got, before)
	}
}
