package archive

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/attachtext/officetest"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// TestAttachmentTextOfficeSealed is the sealed variant of
// TestAttachmentTextOfficeEndToEnd (#127): with content encryption on, the
// text of an Office attachment is stored sealed with keyed tokens, its word
// is in no table in plaintext, and a search finds the message, names the
// attachment and opens the snippet in Go.
//
// Counter-proof: remove kindOffice from candidate and nothing is
// extracted (no row, so the word cannot match).
func TestAttachmentTextOfficeSealed(t *testing.T) {
	e := newSplitEnv(t)
	def, err := e.st.GetGroupByName(e.ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	alice := e.account("alice", def)
	e.withContentKey()
	e.encrypt("alice", true)
	e.runUntil("alice", store.ContentOn, 3)

	const word = "Zäbrakartonsiegel" // FindMarkers needs a non-ASCII letter early
	docx := officetest.DOCX(officetest.P("Unser " + word + " im Angebot"))
	raw := fmt.Sprintf("Message-ID: <office@example.com>\r\nFrom: a@example.com\r\nSubject: Angebot\r\nDate: Fri, 5 Mar 2010 10:00:00 +0000\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nSiehe Anhang.\r\n"+
		"--b\r\nContent-Type: application/vnd.openxmlformats-officedocument.wordprocessingml.document\r\n"+
		"Content-Disposition: attachment; filename=\"Angebot.docx\"\r\nContent-Transfer-Encoding: base64\r\n\r\n%s\r\n--b--\r\n",
		base64.StdEncoding.EncodeToString(docx))
	k := e.saveRaw("alice", "o1", raw)

	ex := attachtext.New(e.log)
	t.Cleanup(func() { _ = ex.Close() })
	x := &AttachmentIndexer{Store: e.st, Blobs: e.blobs, Extractor: ex, Logger: e.log}
	reg := &jobs.Registry{}
	if err := x.Register(reg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, testwait.Limit(t))
	defer cancel()
	if err := (&jobs.Pool{Store: e.st, Kinds: reg, Workers: 1, Logger: e.log, UntilIdle: true}).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if x.Extracted() != 1 {
		t.Fatalf("extracted %d\n%s", x.Extracted(), e.logs.String())
	}
	if n := e.int(`SELECT count(*) FROM attachment_texts WHERE store_id = $1 AND message_sha256 = $2 AND crypt_version = 1`, k.Store, k.SHA256); n != 1 {
		t.Errorf("%d sealed rows", n)
	}
	if hits := storetest.FindMarkers(t, e.url, []string{word, strings.ToLower(word)}, nil); len(hits) != 0 {
		t.Errorf("the word in plaintext: %v", hits)
	}
	rows, err := e.st.SearchMessages(e.ctx, store.SearchFilter{Scope: storetest.Viewer(t, e.st, *alice.OwnerID), Query: word, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].MatchedAttachment == nil || rows[0].MatchedAttachment.Filename != "Angebot.docx" ||
		!strings.Contains(rows[0].Snippet, store.HighlightStart+word+store.HighlightEnd) {
		t.Errorf("%d rows: %+v", len(rows), rows)
	}
}
