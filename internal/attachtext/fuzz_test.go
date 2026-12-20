package attachtext

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/attachtext/pdftest"
)

// FuzzExtract feeds arbitrary bytes to PDFium. Every input returns, with a
// status, and only ok or truncated come with text. CI runs the seeds.
func FuzzExtract(f *testing.F) {
	valid := pdftest.Text("seed one", "seed two")
	real, err := os.ReadFile("testdata/invoice.pdf")
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range [][]byte{
		nil, []byte("%PDF-"), valid, real, pdftest.Truncated(valid), pdftest.Truncated(real),
		pdftest.XrefPastEnd(), pdftest.CyclicPages(), pdftest.NestedArrays(1000),
		readFixture(f, "testdata/encrypted-user.pdf"), readFixture(f, "testdata/encrypted-owner.pdf"),
		pdftest.Pages(50, func(int) string { return "p" }), pdftest.Bomb(4 << 20),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		res, err := shared.PDF(context.Background(), data)
		if err != nil {
			t.Fatal(err)
		}
		switch res.Status {
		case StatusOK, StatusTruncated:
			if !utf8.ValidString(res.Text) || strings.ContainsRune(res.Text, 0) || len(res.Text) > MaxText {
				t.Fatalf("bad text for status %s", res.Status)
			}
		case StatusNoText, StatusEncrypted, StatusFailed, StatusTimeout, StatusTooLarge:
			if res.Text != "" {
				t.Fatalf("status %s with text", res.Status)
			}
		default:
			t.Fatalf("status %q", res.Status)
		}
	})
}

// FuzzRender renders the first page of arbitrary bytes for OCR. Every
// input returns, and a rendered page is within the pixel cap, w*h bytes.
// CI runs the seeds.
func FuzzRender(f *testing.F) {
	for _, seed := range [][]byte{
		nil, []byte("%PDF-"), pdftest.Text("seed"), pdftest.Scan("seed"), pdftest.Truncated(pdftest.Scan("seed")),
		pdftest.HugePage(), pdftest.ImageBomb(30000, 4<<20), pdftest.Checkerboard(50, 40, 2), pdftest.Noise(30, 20),
		pdftest.Raw("0 0 0 0", ""), pdftest.Raw("0 0 -10 1e30", "0 g 0 0 5 5 re f"), pdftest.CyclicPages(), pdftest.XrefPastEnd(),
		pdftest.NestedArrays(1000), readFixture(f, "testdata/encrypted-user.pdf"),
	} {
		f.Add(seed)
	}
	c := pixelCap{pixels: ocrMaxPixels, side: ocrMaxSide}
	f.Fuzz(func(t *testing.T, data []byte) {
		pg, _, _, err := shared.pdf.renderPage(context.Background(), data, 0, c, pdfTimeout)
		if err != nil {
			if !errors.Is(err, errRenderFailed) && !errors.Is(err, errPageBroken) && !errors.Is(err, errNoSuchPage) {
				t.Fatalf("error %v", err)
			}
			return
		}
		if pg.w <= 0 || pg.h <= 0 || pg.w*pg.h > c.pixels || pg.w > c.side || pg.h > c.side || len(pg.pix) != pg.w*pg.h {
			t.Fatalf("page %dx%d, %d bytes", pg.w, pg.h, len(pg.pix))
		}
	})
}
