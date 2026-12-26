package attachtext

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	ot "github.com/pklnx/archivum/internal/attachtext/officetest"
	"github.com/pklnx/archivum/internal/attachtext/pdftest"
	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/mime/mimetest"
)

// TestMessageBreaksRuns: the text of every kind of attachment is prepared
// for the search index (mime.IndexText), and a text that only the added
// blanks push over its limit is truncated.
//
// Counter-proofs: drop the prepare call in Message: every kind fails. Drop
// the status in prepare: "full.txt" stays ok.
func TestMessageBreaksRuns(t *testing.T) {
	run := strings.Repeat("a@1", 300)
	text := "Anfang " + run + " <!-- Ende"
	markup := "Anfang " + run + " &lt;!-- Ende"
	got := extractMessage(t, message(
		attach("text/plain", "a.txt", []byte(text)),
		attach("text/html", "a.html", []byte("<p>"+markup+"</p>")),
		attach("application/pdf", "a.pdf", pdftest.Text(text)),
		attach(ctDOCX, "a.docx", ot.DOCX(ot.P(markup))),
		attach("text/plain", "full.txt", []byte(strings.Repeat("a@1", MaxText/3))),
	))
	if len(got) != 5 {
		t.Fatalf("%d results", len(got))
	}
	for _, r := range got[:4] {
		if r.Status != StatusOK {
			t.Errorf("%s: %s", r.Filename, r.Status)
		}
		if m := mimetest.Unsafe(r.Text); m != "" {
			t.Errorf("%s: still has %q", r.Filename, m)
		}
		if strings.Join(strings.Fields(r.Text), "") != "Anfang"+run+"<!--Ende" {
			t.Errorf("%s: text changed: %q", r.Filename, r.Text)
		}
	}
	if full := got[4]; full.Status != StatusTruncated || len(full.Text) > MaxText || mimetest.Unsafe(full.Text) != "" {
		t.Errorf("full.txt: %s, %d bytes", full.Status, len(full.Text))
	}
}

// TestOCRBreaksRuns: recognised text is prepared too. A page is too narrow
// for a run of over 510 characters, so the scan shows "<!--".
//
// Counter-proof: drop the prepare call in OCR.
func TestOCRBreaksRuns(t *testing.T) {
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText,
		attach("application/pdf", "scan.pdf", pdftest.Scan("Rechnungsbetrag <!-- Kundennummer")))
	if err != nil || len(res) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	if want, _ := mime.IndexText("<!--", MaxText); res[0].Status != StatusOK || !strings.Contains(res[0].Text, want) {
		t.Errorf("%s, %q, want %q in it", res[0].Status, res[0].Text, want)
	}
}

// TestMessageKeepsOnlyTheText: the results of a message keep their texts in
// memory, not the attachments these were cut from.
//
// Counter-proof: drop the Clone in mime.IndexText: both messages fail.
func TestMessageKeepsOnlyTheText(t *testing.T) {
	build := func(n int, ctype, body string) string {
		parts := make([]part, n)
		for i := range parts {
			parts[i] = attach(ctype, fmt.Sprintf("f%d", i), []byte(body))
		}
		return message(parts...)
	}
	const size = 3 << 20
	for name, raw := range map[string]string{
		"text, cut":         build(4, "text/plain", strings.Repeat("Guten Tag. ", size/11)),
		"HTML, little text": build(8, "text/html", strings.Repeat("\n", size)+"<p>Guten Tag.</p>"),
	} {
		var a, b runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&a)
		res := extractMessage(t, raw)
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&b)
		texts := 0
		for _, r := range res {
			texts += len(r.Text)
		}
		if texts == 0 {
			t.Errorf("%s: no text", name)
		}
		kib := (int64(b.HeapAlloc) - int64(a.HeapAlloc)) >> 10
		if kib > int64(texts>>10)+3<<10 {
			t.Errorf("%s: %d results keep %d KiB, their texts are %d KiB", name, len(res), kib, texts>>10)
		}
	}
}
