package store_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// OCR of scanned PDF attachments (pklnx/archivum#23, part 2).

// scanText is a PDF row without text, as the text pass stores a scan.
func scanText(part int) store.AttachmentText {
	return store.AttachmentText{Part: part, Filename: "scan.pdf", Status: "no_text", PDF: true}
}

// ocrRow is the status, ocr_version and plaintext text of a part.
func (f *searchFixture) ocrRow(sha string, part int) (status string, version int, text string) {
	f.t.Helper()
	var body *string
	if err := f.st.QueryRowForTest(f.ctx, `SELECT status, ocr_version, body_text FROM attachment_texts WHERE message_sha256 = $1 AND part_index = $2`, sha, part).
		Scan(&status, &version, &body); err != nil {
		f.t.Fatalf("row %s/%d: %v", sha, part, err)
	}
	if body != nil {
		text = *body
	}
	return status, version, text
}

func (f *searchFixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.st.QueryRowForTest(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// TestAttachmentOCRMigration: 00057 gives existing rows ocr_version 0 and
// adds the partial index of the rows OCR still has to try; Down removes
// both, and Up again works. AttachmentOCRReady follows the column, so
// that status skips the OCR line while 00057 is pending. Counter-proofs:
// change the index predicate (status = 'no_text' only): the definition
// check fails; AttachmentOCRReady always true: fails at "ready after Down".
func TestAttachmentOCRMigration(t *testing.T) {
	f := newSearchFixture(t)
	storetest.DownAbove(t, f.st, 57)
	if m, err := f.st.MigrateDown(f.ctx); err != nil || !strings.Contains(m, "00057_attachment_ocr") {
		t.Fatalf("down: %q %v", m, err)
	}
	if n := f.count(`SELECT count(*) FROM pg_attribute WHERE attrelid = 'attachment_texts'::regclass AND attname = 'ocr_version' AND NOT attisdropped`); n != 0 {
		t.Fatal("ocr_version after Down")
	}
	if n := f.count(`SELECT count(*) FROM pg_indexes WHERE indexname = 'attachment_texts_ocr_pending_idx'`); n != 0 {
		t.Fatal("the index after Down")
	}
	if ok, err := f.st.AttachmentOCRReady(f.ctx); err != nil || ok {
		t.Fatalf("ready after Down: %v %v", ok, err)
	}
	f.add("privat/INBOX", withAttachment(searchMsg{sha: "alt", subject: "Scan", from: "x@example.com", sent: "2026-01-01T00:00:00Z", body: "x"}))
	k := storetest.KeyOf(t, f.st, "alt")
	var one int
	if err := f.st.QueryRowForTest(f.ctx, `INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status) VALUES ($1, $2, 1, 'scan.pdf', 'no_text') RETURNING 1`, k.Store, k.SHA256).Scan(&one); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Migrate(f.ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.AttachmentOCRReady(f.ctx); err != nil || !ok {
		t.Fatalf("ready after Up: %v %v", ok, err)
	}
	if _, version, _ := f.ocrRow("alt", 1); version != 0 {
		t.Errorf("existing row: ocr_version %d", version)
	}
	var def string
	if err := f.st.QueryRowForTest(f.ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'attachment_texts_ocr_pending_idx'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if want := "ON public.attachment_texts USING btree (store_id, message_sha256) WHERE ((status = 'no_text'::text) AND (ocr_version = 0))"; !strings.Contains(def, want) {
		t.Errorf("index %q, want %q", def, want)
	}
	if n, err := f.st.CountAttachmentOCRPending(f.ctx); err != nil || n != 1 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// TestSaveAttachmentTextsQueuesOCR: a stored OCR candidate queues the
// copy's OCR job at PriorityOCRNew, in the transaction of the texts;
// texts without a candidate queue nothing, nor does a save that stores
// nothing (the copy is done already). Counter-proof: drop queueOCR from
// SaveAttachmentTexts: no job, and the test fails at "candidate".
func TestSaveAttachmentTextsQueuesOCR(t *testing.T) {
	f := newSearchFixture(t)
	for _, sha := range []string{"scan", "plain"} {
		f.add("privat/INBOX", withAttachment(searchMsg{sha: sha, subject: sha, from: "x@example.com", sent: "2026-01-01T00:00:00Z", body: "x"}))
	}
	cand := scanText(1)
	cand.OCRCandidate = true
	f.texts("scan", cand)
	f.texts("plain", scanText(1))
	jobs := func(sha string) []string {
		t.Helper()
		k := storetest.KeyOf(t, f.st, sha)
		var s string
		if err := f.st.QueryRowForTest(f.ctx, `SELECT coalesce(string_agg(state || ' ' || priority || ' ' || max_attempts, ','), '') FROM jobs
			WHERE kind = 'attachment_ocr' AND key = $1 AND store_id = $2 AND message_sha256 = $3`, store.MessageJobKey(k), k.Store, k.SHA256).Scan(&s); err != nil {
			t.Fatal(err)
		}
		if s == "" {
			return nil
		}
		return strings.Split(s, ",")
	}
	if got := jobs("scan"); !slices.Equal(got, []string{"queued 10 3"}) {
		t.Errorf("candidate: jobs %q", got)
	}
	if got := jobs("plain"); got != nil {
		t.Errorf("no candidate: jobs %q", got)
	}
	// Done already: the texts are not stored, and no job is queued.
	k := storetest.KeyOf(t, f.st, "plain")
	saved, err := f.st.SaveAttachmentTexts(f.ctx, k, []store.AttachmentText{cand}, nil, 0)
	if err != nil || saved.Stored {
		t.Fatalf("second save: %v %v", saved.Stored, err)
	}
	if got := jobs("plain"); got != nil {
		t.Errorf("not stored: jobs %q", got)
	}
}

// TestSaveAttachmentTextsNonPDFOutsideBacklog (finding 3, option b): a
// no_text row that is not a PDF is stored as tried, a PDF's with 0; rows
// with text keep 0; CountAttachmentOCRPending counts only the copy with
// the PDF. Counter-proof: insert every row with 0 (ocrVersion returning
// 0): the count is 2 and the test fails.
func TestSaveAttachmentTextsNonPDFOutsideBacklog(t *testing.T) {
	f := newSearchFixture(t)
	for _, sha := range []string{"text", "scan"} {
		f.add("privat/INBOX", withAttachment(searchMsg{sha: sha, subject: sha, from: "x@example.com", sent: "2026-01-01T00:00:00Z", body: "x"}))
	}
	f.texts("text", store.AttachmentText{Part: 1, Filename: "leer.txt", Status: "no_text"}, pdfText(2, "Rechnung"))
	f.texts("scan", scanText(1))
	for _, c := range []struct {
		sha     string
		part    int
		version int
	}{{"text", 1, store.AttachmentOCRVersion}, {"text", 2, 0}, {"scan", 1, 0}} {
		if _, version, _ := f.ocrRow(c.sha, c.part); version != c.version {
			t.Errorf("%s/%d: ocr_version %d, want %d", c.sha, c.part, version, c.version)
		}
	}
	if n, err := f.st.CountAttachmentOCRPending(f.ctx); err != nil || n != 1 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// TestSaveAttachmentOCR: OCR text replaces a plaintext row's no_text,
// with ocr_version 1, and search finds it through a location that shows
// the attachment text; the other parts read at the start are marked
// tried and keep no_text; a second writer with the same start gets false
// and changes nothing. Counter-proof: drop "status = 'no_text' AND
// ocr_version = 0" from SetAttachmentOCRText: the second write overwrites the text and the
// test fails at "second writer".
func TestSaveAttachmentOCR(t *testing.T) {
	f := newSearchFixture(t)
	f.add("privat/INBOX", withAttachment(searchMsg{sha: "scan", subject: "Scan", from: "x@example.com", sent: "2026-01-01T00:00:00Z", body: "x"}))
	f.texts("scan", scanText(1), scanText(2), pdfText(3, "Lieferschein"))
	k := storetest.KeyOf(t, f.st, "scan")
	w, err := f.st.AttachmentOCRPending(f.ctx, k)
	if err != nil || !slices.Equal(w.Parts, []int{1, 2}) || w.Version != store.AttachmentIndexVersion || w.TextBytes != int64(len("Lieferschein")) {
		t.Fatalf("work %+v, %v", w, err)
	}
	if got := f.search(store.SearchFilter{Query: "Mahnbescheid"}); len(got) != 0 {
		t.Fatalf("found before OCR: %v", got)
	}
	wrote, err := f.st.SaveAttachmentOCR(f.ctx, k, w, []store.AttachmentText{{Part: 1, Filename: "scan.pdf", Status: "ok", Text: "Mahnbescheid erkannt", PDF: true}})
	if err != nil || !wrote {
		t.Fatalf("save: %v %v", wrote, err)
	}
	if status, version, text := f.ocrRow("scan", 1); status != "ok" || version != store.AttachmentOCRVersion || text != "Mahnbescheid erkannt" {
		t.Errorf("part 1: %s, %d, %q", status, version, text)
	}
	if status, version, text := f.ocrRow("scan", 2); status != "no_text" || version != store.AttachmentOCRVersion || text != "" {
		t.Errorf("part 2: %s, %d, %q", status, version, text)
	}
	if status, version, _ := f.ocrRow("scan", 3); status != "ok" || version != 0 {
		t.Errorf("part 3: %s, %d", status, version)
	}
	if got := f.search(store.SearchFilter{Query: "Mahnbescheid"}); !slices.Equal(got, []string{"scan"}) {
		t.Errorf("search: %v", got)
	}
	wrote, err = f.st.SaveAttachmentOCR(f.ctx, k, w, []store.AttachmentText{{Part: 1, Filename: "scan.pdf", Status: "ok", Text: "Anderes", PDF: true}})
	if err != nil || wrote {
		t.Errorf("second writer: %v %v", wrote, err)
	}
	if _, _, text := f.ocrRow("scan", 1); text != "Mahnbescheid erkannt" {
		t.Errorf("second writer: text %q", text)
	}
	if n, err := f.st.CountAttachmentOCRPending(f.ctx); err != nil || n != 0 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// TestSaveAttachmentOCRAfterReextraction: when the copy's extraction
// state changed after the OCR job read its work (a new extraction), the
// result is dropped. Counter-proof: keep only the plan's
// "v >= AttachmentIndexVersion" (no comparison with the version read at
// the start): the text is written and the test fails.
func TestSaveAttachmentOCRAfterReextraction(t *testing.T) {
	f := newSearchFixture(t)
	f.add("privat/INBOX", withAttachment(searchMsg{sha: "scan", subject: "Scan", from: "x@example.com", sent: "2026-01-01T00:00:00Z", body: "x"}))
	f.texts("scan", scanText(1))
	k := storetest.KeyOf(t, f.st, "scan")
	w, err := f.st.AttachmentOCRPending(f.ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	var one int
	if err := f.st.QueryRowForTest(f.ctx, `UPDATE attachment_index_state SET version = version + 1 WHERE message_sha256 = $1 RETURNING 1`, k.SHA256).Scan(&one); err != nil {
		t.Fatal(err)
	}
	wrote, err := f.st.SaveAttachmentOCR(f.ctx, k, w, []store.AttachmentText{{Part: 1, Filename: "scan.pdf", Status: "ok", Text: "Mahnbescheid", PDF: true}})
	if err != nil || wrote {
		t.Errorf("save: %v %v", wrote, err)
	}
	if status, version, _ := f.ocrRow("scan", 1); status != "no_text" || version != 0 {
		t.Errorf("row %s, %d", status, version)
	}
}

// TestSaveAttachmentOCRAcrossOfficeUpgrade (#127, part 2): an OCR job
// that read its work while the copy was at version 1 writes its text
// while the copy is still at 1, and also after the copy was upgraded to 2
// by adding its Office rows, which keeps its rows (rowsKept).
// TestSaveAttachmentOCRAfterReextraction (2 → 3) still drops. Counter-
// proof: restore "v != w.Version || v < AttachmentIndexVersion": both
// cases write nothing and the test fails.
func TestSaveAttachmentOCRAcrossOfficeUpgrade(t *testing.T) {
	f := newSearchFixture(t)
	for _, c := range []struct {
		sha     string
		upgrade bool
	}{{"still1", false}, {"upgraded", true}} {
		f.add("privat/INBOX", withAttachment(searchMsg{sha: c.sha, subject: c.sha, from: "x@example.com", sent: "2026-01-01T00:00:00Z", body: "x"}))
		f.texts(c.sha, scanText(1))
		cp := copyRef{t: t, ctx: f.ctx, st: f.st, k: storetest.KeyOf(t, f.st, c.sha)}
		cp.setVersion(1)
		w, err := f.st.AttachmentOCRPending(f.ctx, cp.k)
		if err != nil || w.Version != 1 || len(w.Parts) != 1 {
			t.Fatalf("%s: work %+v, %v", c.sha, w, err)
		}
		if c.upgrade {
			if saved := cp.save([]store.AttachmentText{officeText(2, "Angebot")}, nil, 1); !saved.Stored {
				t.Fatalf("%s: upgrade not stored", c.sha)
			}
		}
		wrote, err := f.st.SaveAttachmentOCR(f.ctx, cp.k, w, []store.AttachmentText{{Part: 1, Filename: "scan.pdf", Status: "ok", Text: "Mahnbescheid " + c.sha, PDF: true}})
		if err != nil || !wrote {
			t.Errorf("%s: save %v %v", c.sha, wrote, err)
		}
		if status, version, text := f.ocrRow(c.sha, 1); status != "ok" || version != store.AttachmentOCRVersion || text != "Mahnbescheid "+c.sha {
			t.Errorf("%s: row %s %d %q", c.sha, status, version, text)
		}
	}
}

// TestAttachmentOCRBackfill: the walk queues the copies that wait for OCR
// at PriorityBackfill, newest first over batches, and skips copies whose
// OCR job is queued, running or failed, and copies without a pending
// part. Counter-proof: drop 'failed' from the skipped states in
// ListAttachmentOCRPending: the failed copy is walked and the test fails.
func TestAttachmentOCRBackfill(t *testing.T) {
	f := newSearchFixture(t)
	names := []string{"s1", "s2", "s3", "s4", "s5", "s6", "done"}
	for i, sha := range names {
		f.add("privat/INBOX", withAttachment(searchMsg{sha: sha, subject: sha, from: "x@example.com", sent: "2026-01-0" + string(rune('1'+i)) + "T00:00:00Z", body: "x"}))
		if sha == "done" {
			f.texts(sha, pdfText(1, "Text"))
			continue
		}
		f.texts(sha, scanText(1))
	}
	// s4 queued, s5 running, s6 failed.
	for sha, state := range map[string]string{"s4": "queued", "s5": "running", "s6": "failed"} {
		k := storetest.KeyOf(t, f.st, sha)
		if _, err := f.st.EnqueueJobs(f.ctx, []store.NewJob{{Kind: store.JobAttachmentOCR, Key: store.MessageJobKey(k), MessageSHA256: k.SHA256, StoreID: k.Store, MaxAttempts: 3}}, false); err != nil {
			t.Fatal(err)
		}
		var one int
		if err := f.st.QueryRowForTest(f.ctx, `UPDATE jobs SET state = $1,
			lease_token = CASE WHEN $1 = 'running' THEN '\x01'::bytea END, lease_until = CASE WHEN $1 = 'running' THEN now() + interval '1 hour' END,
			finished_at = CASE WHEN $1 = 'failed' THEN now() END
			WHERE kind = 'attachment_ocr' AND key = $2 RETURNING 1`, state, store.MessageJobKey(k)).Scan(&one); err != nil {
			t.Fatal(err)
		}
	}
	var walked []string
	cur := store.AttachmentCursor{}
	for range 10 {
		n, next, err := f.st.EnqueueAttachmentOCRBackfill(f.ctx, cur, 2)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			walked = append(walked, strings.TrimSpace(next.SHA256))
		}
		cur = next
		if n < 2 {
			break
		}
	}
	// Batches of two: s3 and s2, then s1; the cursor is the last of each.
	if !slices.Equal(walked, []string{"s2", "s1"}) {
		t.Errorf("cursors %v", walked)
	}
	if n := f.count(`SELECT count(*) FROM jobs WHERE kind = 'attachment_ocr' AND priority = $1 AND state = 'queued'`, store.PriorityBackfill); n != 3 {
		t.Errorf("%d queued by the backfill", n)
	}
	if n := f.count(`SELECT count(*) FROM jobs WHERE kind = 'attachment_ocr' AND message_sha256 = $1`, storetest.KeyOf(t, f.st, "done").SHA256); n != 0 {
		t.Error("a copy without a pending part was queued")
	}
	// The failed copy is not counted as pending; the others are.
	if n, err := f.st.CountAttachmentOCRPending(f.ctx); err != nil || n != 5 {
		t.Errorf("pending %d, %v", n, err)
	}
}

// TestHoldMatchesOCRText: a filter hold matches a word that is only in a
// scan's OCR text, once it is recognised (holds only ever add matches).
// Counter-proof: SaveAttachmentOCR writes no text (its texts filter never
// matches): the hold matches nothing and the test fails.
func TestHoldMatchesOCRText(t *testing.T) {
	f := newHoldFixture(t)
	m := holdMsg(1, "Unterlagen", "Siehe Anhang")
	m.AttachmentNames, m.HasAttachment = []string{"scan.pdf"}, true
	f.save(t, m)
	k := store.MessageKey{Store: f.sid, SHA256: m.SHA256}
	needed, err := f.st.AttachmentTextNeeded(f.ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.SaveAttachmentTexts(f.ctx, k, []store.AttachmentText{scanText(1)}, needed, 0); err != nil {
		t.Fatal(err)
	}
	if _, added, held := f.hold(t, f.st, "vorher", "Mahnbescheid"); added != 0 || len(held) != 0 {
		t.Fatalf("before OCR: added %d, held %v", added, held)
	}
	w, err := f.st.AttachmentOCRPending(f.ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.SaveAttachmentOCR(f.ctx, k, w, []store.AttachmentText{{Part: 1, Filename: "scan.pdf", Status: "ok", Text: "Mahnbescheid Aktenzeichen", PDF: true}}); err != nil {
		t.Fatal(err)
	}
	if _, added, held := f.hold(t, f.st, "nachher", "Mahnbescheid"); added != 1 || !slices.Equal(held, []string{m.SHA256}) {
		t.Errorf("after OCR: added %d, held %v", added, held)
	}
}

// ocrVersions is the ocr_version of each part of sha in store st.
func (f *writeFixture) ocrVersions(t *testing.T, st int64, sha string) []int {
	t.Helper()
	rows, err := f.c.Query(f.ctx, `SELECT ocr_version FROM attachment_texts WHERE store_id = $1 AND message_sha256 = $2 ORDER BY part_index`, st, sha)
	if err != nil {
		t.Fatal(err)
	}
	v, err := pgx.CollectRows(rows, pgx.RowTo[int16])
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int, len(v))
	for i := range v {
		out[i] = int(v[i])
	}
	return out
}

// expectOCRSealed checks that part 1 of sha in a's store holds the OCR
// text sealed with its file name, and carries the text's tokens.
func (f *writeFixture) expectOCRSealed(t *testing.T, a *store.Account, sha string) {
	t.Helper()
	st := f.storeOf(t, a)
	got := storetest.AttachmentTexts(t, f.url, f.keys, st, sha)
	if len(got) != 1 {
		t.Fatalf("%d attachment texts", len(got))
	}
	g := got[0]
	if g.CryptVersion != 1 || g.Status != "ok" || g.Filename != "scan.pdf" || !g.HasText || g.Text != "Mahnbescheid zîqocr" {
		t.Errorf("attachment text %+v", g)
	}
	x, _ := f.keys.Indexer(f.keys.Current())
	for _, tok := range [][2]string{{"t", "mahnbescheid"}, {"t", "zîqocr"}, {"a", "scan"}} {
		if !slices.Contains(g.Tokens, x.Token(tok[0], tok[1])) {
			t.Errorf("no token %v", tok)
		}
	}
	if n := f.count(t, `SELECT count(*) FROM attachment_texts WHERE store_id = $1 AND message_sha256 = $2 AND body_text IS NULL AND filename = ''`, st, sha); n != 1 {
		t.Error("plaintext left in the sealed row")
	}
	if v := f.ocrVersions(t, st, sha); !slices.Equal(v, []int{store.AttachmentOCRVersion}) {
		t.Errorf("ocr_version %v", v)
	}
}

func ocrResult() []store.AttachmentText {
	return []store.AttachmentText{{Part: 1, Filename: "scan.pdf", Status: "ok", Text: "Mahnbescheid zîqocr", PDF: true}}
}

// TestAttachmentOCRSealed: in a sealed row's store the OCR text is sealed
// with the file name, with its tokens, and no plaintext is left.
// Counter-proof: always the plaintext update in SaveAttachmentOCR (form
// branch dropped): SetAttachmentOCRText finds no plaintext row, nothing
// is written, and the test fails at "attachment text".
func TestAttachmentOCRSealed(t *testing.T) {
	f := newWriteFixture(t)
	meta := writeMeta(1)
	if err := f.save(t, f.encFolder, 1, meta); err != nil {
		t.Fatal(err)
	}
	k := store.MessageKey{Store: f.storeOf(t, f.enc), SHA256: meta.SHA256}
	if saved, err := f.st.SaveAttachmentTexts(f.ctx, k, []store.AttachmentText{scanText(1)}, nil, 0); err != nil || !saved.Stored {
		t.Fatalf("save texts: %v %v", saved.Stored, err)
	}
	w, err := f.st.AttachmentOCRPending(f.ctx, k)
	if err != nil || !slices.Equal(w.Parts, []int{1}) {
		t.Fatalf("work %+v, %v", w, err)
	}
	if wrote, err := f.st.SaveAttachmentOCR(f.ctx, k, w, ocrResult()); err != nil || !wrote {
		t.Fatalf("save OCR: %v %v", wrote, err)
	}
	f.expectOCRSealed(t, f.enc, meta.SHA256)
}

// TestAttachmentOCRRaceConversion: OCR text of a plaintext row that is
// converted while the job runs lands sealed: the writer waits for the
// row's lock and writes in the row's new form. Counter-proof: read the
// row's form without its lock (LockMessageForText without FOR SHARE):
// the writer takes the plaintext branch, finds no plaintext row after
// the conversion, and the test fails at "attachment text".
func TestAttachmentOCRRaceConversion(t *testing.T) {
	f := newWriteFixture(t)
	storetest.SetContentState(t, f.url, f.enc.ID, store.ContentOff)
	meta := writeMeta(1)
	if err := f.save(t, f.encFolder, 1, meta); err != nil {
		t.Fatal(err)
	}
	st := f.storeOf(t, f.enc)
	k := store.MessageKey{Store: st, SHA256: meta.SHA256}
	if saved, err := f.st.SaveAttachmentTexts(f.ctx, k, []store.AttachmentText{scanText(1)}, nil, 0); err != nil || !saved.Stored {
		t.Fatalf("save texts: %v %v", saved.Stored, err)
	}
	w, err := f.st.AttachmentOCRPending(f.ctx, k)
	if err != nil || !slices.Equal(w.Parts, []int{1}) {
		t.Fatalf("work %+v, %v", w, err)
	}
	storetest.SetContentState(t, f.url, f.enc.ID, store.ContentEnabling)
	tx, err := f.c.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	f.convert(t, tx, f.enc, meta.SHA256)
	sealed := storetest.SealAttachment(t, f.keys, st, meta.SHA256, 1, "scan.pdf", false, "")
	if _, err := tx.Exec(f.ctx, `UPDATE attachment_texts SET filename = '', body_text = NULL, crypt_version = 1, crypt_key_id = $3, sealed = $4, tokens = ''
		WHERE store_id = $1 AND message_sha256 = $2`, st, meta.SHA256, int16(f.keys.Current()), sealed); err != nil { //nolint:gosec // key id 1
		t.Fatal(err)
	}
	var wrote bool
	done := race(func() error {
		var err error
		wrote, err = f.st.SaveAttachmentOCR(f.ctx, k, w, ocrResult())
		return err
	})
	waitForLockWait(t, f.c2(t), done)
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := waitDone(t, done); err != nil || !wrote {
		t.Fatalf("save OCR: %v %v", wrote, err)
	}
	f.expectOCRSealed(t, f.enc, meta.SHA256)
}

// TestSaveAttachmentTextsRequeuesRunningOCR: texts stored while the copy's
// OCR job runs (it read its parts before them) make that job run once
// more after its run, instead of leaving the new scan to the backfill.
// Counter-proof: queueOCR without RequeueIfRunning: the job is done after
// its run and the test fails.
func TestSaveAttachmentTextsRequeuesRunningOCR(t *testing.T) {
	f := newSearchFixture(t)
	f.add("privat/INBOX", withAttachment(searchMsg{sha: "scan", subject: "Scan", from: "x@example.com", sent: "2026-01-01T00:00:00Z", body: "x"}))
	k := storetest.KeyOf(t, f.st, "scan")
	if _, err := f.st.EnqueueJobs(f.ctx, []store.NewJob{{Kind: store.JobAttachmentOCR, Key: store.MessageJobKey(k), MessageSHA256: k.SHA256,
		StoreID: k.Store, Priority: store.PriorityOCRNew, MaxAttempts: store.AttachmentOCRMaxAttempts}}, false); err != nil {
		t.Fatal(err)
	}
	lease := []byte{7}
	claimed, err := f.st.ClaimJobs(f.ctx, []string{store.JobAttachmentOCR}, lease, time.Minute, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	cand := scanText(1)
	cand.OCRCandidate = true
	f.texts("scan", cand)
	if err := f.st.FinishJob(f.ctx, claimed[0].ID, lease); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM jobs WHERE kind = 'attachment_ocr' AND state = 'queued' AND attempts = 0`); n != 1 {
		t.Errorf("%d OCR jobs queued again after the run", n)
	}
}
