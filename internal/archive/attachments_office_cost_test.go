package archive_test

import (
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/attachtext/officetest"
	"github.com/pklnx/archivum/internal/attachtext/pdftest"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
)

// costMessage is a message with the attachments given, base64 encoded.
func costMessage(subject string, atts ...[3]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Subject: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nSiehe Anhang.\r\n", subject)
	for _, a := range atts {
		fmt.Fprintf(&b, "--b\r\nContent-Type: %s\r\nContent-Disposition: attachment; filename=%q\r\nContent-Transfer-Encoding: base64\r\n\r\n", a[0], a[1])
		enc := base64.StdEncoding.EncodeToString([]byte(a[2]))
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		b.WriteString(enc + "\r\n")
	}
	b.WriteString("--b--\r\n")
	return b.String()
}

// costDOCX is a DOCX of about size bytes, shaped like a typical letter or
// offer: about 12 KB of text in 100 paragraphs, words of a fixed
// vocabulary in a skewed order (a few often, many rarely), and a stored
// image (not read) that makes up the rest of the file.
func costDOCX(size int) []byte {
	rng := rand.New(rand.NewPCG(127, 2))
	vocab := make([]string, 3000)
	for i := range vocab {
		w := make([]byte, 3+rng.IntN(8))
		for j := range w {
			w[j] = byte('a' + rng.IntN(26))
		}
		vocab[i] = string(w)
	}
	var body strings.Builder
	for range 100 {
		var p strings.Builder
		for range 18 {
			f := rng.Float64()
			p.WriteString(vocab[int(f*f*float64(len(vocab)))])
			p.WriteByte(' ')
		}
		body.WriteString(officetest.P(p.String()))
	}
	text := officetest.DOCX(body.String())
	image := make([]byte, max(size-len(text), 0))
	for i := range image {
		image[i] = byte(rng.Uint32())
	}
	return officetest.DOCX(body.String(), officetest.Part{Name: "word/media/image1.png", Data: image, Stored: true, NoOverride: true})
}

// seedCopies inserts n copies at version 1 whose files are hard links to
// the blob of raw, with hashes prefix and a counter, sort_at from start
// back, and gives each the row of its PDF as version 1 left it.
func (e *reindexEnv) seedCopies(raw, prefix string, n int, start time.Time) []string {
	e.t.Helper()
	blob, _, err := e.blobs.Put(strings.NewReader(raw))
	if err != nil {
		e.t.Fatal(err)
	}
	shas := make([]string, n)
	for i := range n {
		shas[i] = prefix + fmt.Sprintf("%063x", i+1)
		dst := filepath.Join(e.blobs.Root(), filepath.FromSlash(blobstore.RelPath(shas[i])))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			e.t.Fatal(err)
		}
		if err := os.Link(filepath.Join(e.blobs.Root(), filepath.FromSlash(blob.Path)), dst); err != nil {
			e.t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO messages (sha256, size, stored_path, subject, sent_at, has_attachment, index_version)
			SELECT s, $3, $2, 'seeded', $4::timestamptz - o * interval '1 second', true, 3 FROM unnest($1::text[]) WITH ORDINALITY AS x (s, o)`,
		`INSERT INTO attachment_index_state (store_id, message_sha256, version) SELECT 0, s, 1 FROM unnest($1::text[]) s`,
		`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text)
			SELECT 0, s, 1, 'Rechnung.pdf', 'ok', 'Rechnung Betrag ' || s FROM unnest($1::text[]) s`,
	} {
		args := []any{shas}
		if strings.Contains(q, "$2") {
			args = append(args, blobstore.RelPath(blob.SHA256), len(raw), start)
		}
		if _, err := e.conn.Exec(e.ctx, q, args...); err != nil {
			e.t.Fatalf("%s: %v", q, err)
		}
	}
	return shas
}

// TestOfficeBackfillCost (#127, part 2) measures the upgrade of copies at
// extraction version 1 with the real extractor and one job worker:
// MAIL_ARCHIVE_BENCH_COPIES copies (default 1,000), a third with a 200 KiB
// PDF only, a third with the PDF and a 50 KiB DOCX, a third with a 5 MiB
// JPEG and the DOCX. It logs the time of CountAttachmentPending before the
// run, the ms per copy of each third and of all, and the database growth,
// which fill the slots of the upgrade row in the operations guide.
// Measurement only: no assertion, so no counter-proof. Skipped unless
// MAIL_ARCHIVE_BENCH=1.
func TestOfficeBackfillCost(t *testing.T) {
	if os.Getenv("MAIL_ARCHIVE_BENCH") != "1" {
		t.Skip("set MAIL_ARCHIVE_BENCH=1 to run")
	}
	n := 1000
	if v := os.Getenv("MAIL_ARCHIVE_BENCH_COPIES"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 3 {
			t.Fatalf("MAIL_ARCHIVE_BENCH_COPIES: %q", v)
		}
	}
	e := newReindexEnv(t)
	const ctDOCX = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	pdf := string(pdftest.Large(200<<10, "Rechnung Betrag"))
	docx := string(costDOCX(50 << 10))
	jpeg := make([]byte, 5<<20)
	rng := rand.New(rand.NewPCG(5, 5))
	for i := range jpeg {
		jpeg[i] = byte(rng.Uint32())
	}
	copy(jpeg, "\xff\xd8\xff\xe0\x00\x10JFIF\x00")
	classes := []struct {
		name string
		raw  string
	}{
		{"pdf only", costMessage("pdf", [3]string{"application/pdf", "Rechnung.pdf", pdf})},
		{"pdf + docx", costMessage("docx", [3]string{"application/pdf", "Rechnung.pdf", pdf}, [3]string{ctDOCX, "Angebot.docx", docx})},
		{"jpeg + docx", costMessage("jpeg", [3]string{"image/jpeg", "Foto.jpg", string(jpeg)}, [3]string{ctDOCX, "Angebot.docx", docx})},
	}
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	keys := make([][]string, len(classes))
	seedStart := time.Now()
	for i, c := range classes {
		keys[i] = e.seedCopies(c.raw, strconv.Itoa(i), n/3, start.Add(-time.Duration(i)*time.Duration(n)*time.Second))
	}
	t.Logf("seeded %d copies in %v; PDF %d B, DOCX %d B, JPEG %d B", 3*(n/3), time.Since(seedStart).Round(time.Second), len(pdf), len(docx), len(jpeg))
	if _, err := e.conn.Exec(e.ctx, `VACUUM ANALYZE`); err != nil {
		t.Fatal(err)
	}
	dbSize := func() int64 {
		var b int64
		if err := e.conn.QueryRow(e.ctx, `SELECT pg_database_size(current_database())`).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	countStart := time.Now()
	pending, err := e.st.CountAttachmentPending(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("CountAttachmentPending: %d in %v", pending, time.Since(countStart).Round(time.Millisecond))
	before := dbSize()
	x := e.indexer(attachtext.New(e.log))
	var total time.Duration
	perCopy := make([]float64, len(classes))
	for i, c := range classes {
		queued := make([]store.NewJob, len(keys[i]))
		for j, sha := range keys[i] {
			k := store.MessageKey{SHA256: sha}
			queued[j] = store.NewJob{Kind: store.JobAttachmentText, Key: store.MessageJobKey(k), MessageSHA256: sha, StoreID: 0,
				Priority: store.PriorityBackfill, MaxAttempts: store.AttachmentTextMaxAttempts}
		}
		if _, err := e.st.EnqueueJobs(e.ctx, queued, false); err != nil {
			t.Fatal(err)
		}
		runtime.GC()
		at := time.Now()
		// Directly, not e.work: a run of 100,000 copies takes longer than
		// testwait.Limit; the binary's -timeout bounds it.
		reg := &jobs.Registry{}
		if err := x.Register(reg); err != nil {
			t.Fatal(err)
		}
		if err := (&jobs.Pool{Store: e.st, Kinds: reg, Workers: 1, Logger: e.log, UntilIdle: true}).Run(e.ctx); err != nil {
			t.Fatal(err)
		}
		took := time.Since(at)
		total += took
		perCopy[i] = float64(took.Microseconds()) / 1000 / float64(len(keys[i]))
		t.Logf("%s: %d copies in %v, %.2f ms per copy", c.name, len(keys[i]), took.Round(time.Millisecond), perCopy[i])
	}
	after := dbSize()
	done := e.count(`SELECT count(*) FROM attachment_index_state WHERE version = $1`, store.AttachmentIndexVersion)
	office := e.count(`SELECT count(*) FROM attachment_texts WHERE filename = 'Angebot.docx' AND status = 'ok'`)
	all := float64(total.Microseconds()) / 1000 / float64(3*(n/3))
	t.Logf("all: %d copies in %v, %.2f ms per copy; %d at version %d, %d Office rows, extracted %d",
		3*(n/3), total.Round(time.Millisecond), all, done, store.AttachmentIndexVersion, office, x.Extracted())
	t.Logf("X (per copy without an Office file) %.1f ms; Y (per Office file) %.1f ms; 100,000 copies of this mix: %.1f min of one worker",
		perCopy[0], perCopy[1]-perCopy[0], all*100000/60000)
	t.Logf("database growth %.1f MB (%.0f B per Office row)", float64(after-before)/1e6, float64(after-before)/float64(max(office, 1)))
	t.Logf("machine: %s/%s, %d CPUs, %s", runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.Version())
}
