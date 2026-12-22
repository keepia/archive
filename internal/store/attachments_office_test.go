package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Office text for older messages (#127, part 2): extraction version 2
// adds the rows of Office parts to a copy at version 1 and keeps its other
// rows, the text OCR recognised included.

// copyRef is one copy of a message in a test's store.
type copyRef struct {
	t   *testing.T
	ctx context.Context
	st  *store.Store
	k   store.MessageKey
}

func (c copyRef) version() int16 {
	c.t.Helper()
	v, err := c.st.AttachmentIndexState(c.ctx, c.k)
	if err != nil {
		c.t.Fatal(err)
	}
	return v
}

// setVersion sets the copy's extraction state, as a process of that
// version leaves it.
func (c copyRef) setVersion(v int) {
	c.t.Helper()
	var n int
	if err := c.st.QueryRowForTest(c.ctx, `WITH u AS (UPDATE attachment_index_state SET version = $3
		WHERE store_id = $1 AND message_sha256 = $2 RETURNING 1) SELECT count(*) FROM u`, c.k.Store, c.k.SHA256, v).Scan(&n); err != nil || n != 1 {
		c.t.Fatalf("set version %d: %d rows, %v", v, n, err)
	}
}

// rows returns every column of the copy's attachment texts that a save
// could change, one line per part, so that two calls compare byte for
// byte.
func (c copyRef) rows() map[int]string {
	c.t.Helper()
	var js string
	if err := c.st.QueryRowForTest(c.ctx, `SELECT coalesce(json_object_agg(part_index, concat_ws('|', status, ocr_version, crypt_version, crypt_key_id, filename,
			coalesce(body_text, '<null>'), coalesce(encode(sealed, 'hex'), '<null>'), coalesce(tokens::text, '<null>'))), '{}')::text
		FROM attachment_texts WHERE store_id = $1 AND message_sha256 = $2`, c.k.Store, c.k.SHA256).Scan(&js); err != nil {
		c.t.Fatal(err)
	}
	out := map[int]string{}
	if err := json.Unmarshal([]byte(js), &out); err != nil {
		c.t.Fatal(err)
	}
	return out
}

func (c copyRef) save(texts []store.AttachmentText, needed []int64, read int16) store.SavedTexts {
	c.t.Helper()
	saved, err := c.st.SaveAttachmentTexts(c.ctx, c.k, texts, needed, read)
	if err != nil {
		c.t.Fatalf("save: %v", err)
	}
	return saved
}

// ocrJobs counts the copy's attachment_ocr jobs.
func (c copyRef) ocrJobs() int {
	c.t.Helper()
	var n int
	if err := c.st.QueryRowForTest(c.ctx, `SELECT count(*) FROM jobs WHERE kind = $1 AND store_id = $2 AND message_sha256 = $3`,
		store.JobAttachmentOCR, c.k.Store, c.k.SHA256).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}

// asVersion1 leaves the copy as a process at version 1 does: a scan
// (part 1) whose text OCR recognised, a PDF without text that OCR tried
// (part 2), and the texts of extra, at version 1.
func (c copyRef) asVersion1(extra ...store.AttachmentText) {
	c.t.Helper()
	texts := append([]store.AttachmentText{scanText(1), {Part: 2, Filename: "leer.pdf", Status: "no_text", PDF: true}}, extra...)
	if saved := c.save(texts, nil, 0); !saved.Stored {
		c.t.Fatal("version-1 texts not stored")
	}
	w, err := c.st.AttachmentOCRPending(c.ctx, c.k)
	if err != nil || len(w.Parts) != 2 {
		c.t.Fatalf("OCR work %+v, %v", w, err)
	}
	if wrote, err := c.st.SaveAttachmentOCR(c.ctx, c.k, w, []store.AttachmentText{{Part: 1, Filename: "scan.pdf", Status: "ok", Text: "Mahnbescheid erkannt", PDF: true}}); err != nil || !wrote {
		c.t.Fatalf("OCR: %v %v", wrote, err)
	}
	c.setVersion(1)
}

func officeText(part int, text string) store.AttachmentText {
	return store.AttachmentText{Part: part, Filename: "Angebot.docx", Status: "ok", Text: text, Office: true}
}

// copyIn saves message n into the account of folder and returns its copy.
func (f *writeFixture) copyIn(t *testing.T, a *store.Account, folder int64, n int) copyRef {
	t.Helper()
	m := writeMeta(n)
	if err := f.save(t, folder, uint32(n*10), m); err != nil { //nolint:gosec // small test counts
		t.Fatal(err)
	}
	return copyRef{t: t, ctx: f.ctx, st: f.st, k: store.MessageKey{Store: f.storeOf(t, a), SHA256: m.SHA256}}
}

// TestSaveAttachmentTextsAddMode: a copy at version 1 with an OCR'd PDF
// and a PDF without text gets the row of its Office part added (read 1):
// its rows stay byte for byte (text, status, ocr_version), the Office row
// is there, the version is 2 and WithText 1, plaintext and sealed. A text
// that is not an Office part (a full extraction passed in) is not
// inserted, an Office row already there is kept, the rows stay within 20
// and 1 MiB with an exact cut at a rune boundary, a cut that would be
// empty inserts nothing, and no OCR job is queued for a PDF that was not
// inserted.
//
// Counter-proofs: take the full path (delete and insert all texts) for
// read 1: the OCR text is gone ("rows kept"); count WithText from the
// texts instead of the inserted rows: "row there already" gives 1; drop
// the row cap: 21 rows; drop the empty-cut stop: an empty truncated row;
// pass all texts to queueOCR: an attachment_ocr job.
func TestSaveAttachmentTextsAddMode(t *testing.T) {
	f := newWriteFixture(t)
	n := 0
	next := func(sealed bool) copyRef {
		n++
		if sealed {
			return f.copyIn(t, f.enc, f.encFolder, n)
		}
		return f.copyIn(t, f.plain, f.plainFol, n)
	}
	for _, sealed := range []bool{false, true} {
		name := map[bool]string{false: "plaintext", true: "sealed"}[sealed]
		t.Run(name, func(t *testing.T) {
			c := next(sealed)
			c.t = t
			c.asVersion1()
			before := c.rows()
			saved := c.save([]store.AttachmentText{
				scanText(1),
				officeText(3, "Angebot Wartungsvertrag"),
				{Part: 4, Filename: "notiz.txt", Status: "ok", Text: "Fremdtext"},
			}, nil, 1)
			if !saved.Stored || saved.WithText != 1 {
				t.Errorf("saved %+v", saved)
			}
			after := c.rows()
			for _, p := range []int{1, 2} {
				if after[p] != before[p] {
					t.Errorf("rows kept: part %d\n was %s\n now %s", p, before[p], after[p])
				}
			}
			if _, ok := after[4]; ok || len(after) != 3 {
				t.Errorf("rows %v: want parts 1-3, not the text that is not an Office part", after)
			}
			got := storetest.AttachmentTexts(t, f.url, f.keys, c.k.Store, c.k.SHA256)
			if len(got) != 3 || got[0].Text != "Mahnbescheid erkannt" || got[2].Part != 3 || got[2].Status != "ok" || got[2].Text != "Angebot Wartungsvertrag" ||
				got[2].CryptVersion != map[bool]int{false: 0, true: 1}[sealed] {
				t.Errorf("texts %+v", got)
			}
			if v := c.version(); v != 2 {
				t.Errorf("version %d", v)
			}
		})
	}

	t.Run("row there already", func(t *testing.T) {
		c := next(false)
		c.t = t
		c.asVersion1(officeText(3, "aus Teil eins"))
		before := c.rows()
		saved := c.save([]store.AttachmentText{officeText(3, "neu gelesen")}, nil, 1)
		if !saved.Stored || saved.WithText != 0 {
			t.Errorf("saved %+v", saved)
		}
		if after := c.rows(); after[3] != before[3] || !strings.Contains(after[3], "aus Teil eins") {
			t.Errorf("Office row %q, was %q", after[3], before[3])
		}
		if v := c.version(); v != 2 {
			t.Errorf("version %d", v)
		}
	})

	t.Run("20 rows", func(t *testing.T) {
		c := next(false)
		c.t = t
		var extra []store.AttachmentText
		for p := 3; p <= 19; p++ {
			extra = append(extra, store.AttachmentText{Part: p, Filename: "a.txt", Status: "ok", Text: "kurz"})
		}
		c.asVersion1(extra...)
		if got := len(c.rows()); got != 19 {
			t.Fatalf("%d rows before", got)
		}
		saved := c.save([]store.AttachmentText{officeText(20, "zwanzig"), officeText(21, "einundzwanzig")}, nil, 1)
		rows := c.rows()
		if _, ok := rows[21]; ok || len(rows) != 20 || saved.WithText != 1 {
			t.Errorf("%d rows, part 21 %v, saved %+v", len(rows), ok, saved)
		}
	})

	// fill gives the copy texts of size bytes in all after its OCR text.
	fill := func(c copyRef, size int) {
		size -= len("Mahnbescheid erkannt")
		var extra []store.AttachmentText
		for p := 3; size > 0; p++ {
			n := min(size, 256<<10)
			extra = append(extra, store.AttachmentText{Part: p, Filename: "a.txt", Status: "ok", Text: strings.Repeat("x", n)})
			size -= n
		}
		c.asVersion1(extra...)
	}
	t.Run("cut at a rune", func(t *testing.T) {
		c := next(false)
		c.t = t
		fill(c, store.AttachmentMaxBytes-10)
		text := "abcdefghiüjklmnopqr" // ü takes bytes 9 and 10
		if len(text) != 20 {
			t.Fatalf("fixture: %d bytes", len(text))
		}
		saved := c.save([]store.AttachmentText{officeText(10, text)}, nil, 1)
		got := c.rows()[10]
		if saved.WithText != 1 || !strings.HasPrefix(got, "truncated|") || !strings.Contains(got, "|abcdefghi|") {
			t.Errorf("row %q, saved %+v", got, saved)
		}
		for _, a := range storetest.AttachmentTexts(t, f.url, f.keys, c.k.Store, c.k.SHA256) {
			if a.Part == 10 && (len(a.Text) > 10 || !utf8.ValidString(a.Text)) {
				t.Errorf("cut %q", a.Text)
			}
		}
	})
	t.Run("empty cut", func(t *testing.T) {
		c := next(false)
		c.t = t
		fill(c, store.AttachmentMaxBytes-2)
		before := c.rows()
		saved := c.save([]store.AttachmentText{officeText(10, "中文")}, nil, 1)
		if after := c.rows(); len(after) != len(before) || saved.WithText != 0 || !saved.Stored {
			t.Errorf("%d rows, was %d; saved %+v", len(after), len(before), saved)
		}
		var empty int
		if err := f.st.QueryRowForTest(f.ctx, `SELECT count(*) FROM attachment_texts WHERE store_id = $1 AND message_sha256 = $2 AND status = 'truncated' AND body_text = ''`,
			c.k.Store, c.k.SHA256).Scan(&empty); err != nil || empty != 0 {
			t.Errorf("empty truncated rows %d, %v", empty, err)
		}
		if v := c.version(); v != 2 {
			t.Errorf("version %d", v)
		}
	})

	t.Run("no OCR job", func(t *testing.T) {
		c := next(false)
		c.t = t
		c.asVersion1()
		cand := store.AttachmentText{Part: 5, Filename: "neu.pdf", Status: "no_text", PDF: true, OCRCandidate: true}
		c.save([]store.AttachmentText{cand, officeText(3, "Angebot")}, nil, 1)
		if got := c.ocrJobs(); got != 0 {
			t.Errorf("%d attachment_ocr jobs", got)
		}
	})
}

// TestSaveAttachmentTextsAddModeRace: another writer moved the copy to
// version 2 after the job read 1: nothing is inserted, the locations
// needed show the text, and Stored is false. Counter-proof: drop "AND
// version = @from_version" from UpgradeAttachmentsIndexed: the Office row
// is inserted.
func TestSaveAttachmentTextsAddModeRace(t *testing.T) {
	f := newWriteFixture(t)
	c := f.copyIn(t, f.plain, f.plainFol, 1)
	c.asVersion1()
	needed, err := f.st.AttachmentTextNeeded(f.ctx, c.k)
	if err != nil || len(needed) != 1 {
		t.Fatalf("needed %v, %v", needed, err)
	}
	before := c.rows()
	c.setVersion(2)
	saved := c.save([]store.AttachmentText{officeText(3, "Angebot")}, needed, 1)
	if saved.Stored || saved.WithText != 0 {
		t.Errorf("saved %+v", saved)
	}
	if after := c.rows(); len(after) != len(before) {
		t.Errorf("rows %v", after)
	}
	if left, err := f.st.AttachmentTextNeeded(f.ctx, c.k); err != nil || len(left) != 0 {
		t.Errorf("needed after: %v, %v", left, err)
	}
}

// TestSaveAttachmentTextsFullMeetsVersion1 (finding 5 of the plan
// review): the job read version 0, and before its save a process at
// version 1 stored the copy with an OCR'd PDF. The save (read 0) keeps
// that row byte for byte, adds the Office row and sets version 2. When
// the copy is at version 2 already, nothing is inserted. Counter-proof:
// MarkAttachmentsIndexed as the old upsert WHERE s.version < EXCLUDED.version:
// the OCR text is replaced.
func TestSaveAttachmentTextsFullMeetsVersion1(t *testing.T) {
	f := newWriteFixture(t)
	for _, sealed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plaintext", true: "sealed"}[sealed], func(t *testing.T) {
			a, fo, n := f.plain, f.plainFol, 1
			if sealed {
				a, fo, n = f.enc, f.encFolder, 2
			}
			c := f.copyIn(t, a, fo, n)
			if v := c.version(); v != 0 {
				t.Fatalf("read %d", v)
			}
			c.asVersion1() // the older process, after the job read 0
			before := c.rows()
			saved := c.save([]store.AttachmentText{scanText(1), {Part: 2, Filename: "leer.pdf", Status: "no_text", PDF: true}, officeText(3, "Angebot Wartung")}, nil, 0)
			after := c.rows()
			if !saved.Stored || saved.WithText != 1 || after[1] != before[1] || after[2] != before[2] || len(after) != 3 {
				t.Errorf("saved %+v\n before %v\n after %v", saved, before, after)
			}
			if v := c.version(); v != 2 {
				t.Errorf("version %d", v)
			}
		})
	}
	t.Run("done at 2 meanwhile", func(t *testing.T) {
		c := f.copyIn(t, f.plain, f.plainFol, 3)
		c.asVersion1()
		c.setVersion(2)
		before := c.rows()
		saved := c.save([]store.AttachmentText{scanText(1), officeText(3, "Angebot")}, nil, 0)
		if saved.Stored || len(c.rows()) != len(before) {
			t.Errorf("saved %+v, rows %v", saved, c.rows())
		}
	})
}
