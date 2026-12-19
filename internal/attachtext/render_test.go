package attachtext

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/keepia/archive/internal/attachtext/pdftest"
)

// render renders one page with the shared engine and the production cap.
func render(t *testing.T, data []byte, index int) (grayPage, int, error) {
	t.Helper()
	pg, n, _, err := shared.pdf.renderPage(context.Background(), data, index, pixelCap{pixels: ocrMaxPixels, side: ocrMaxSide}, pdfTimeout)
	return pg, n, err
}

func TestRenderSize(t *testing.T) {
	c := pixelCap{pixels: 9_000_000, side: 4000}
	cases := []struct {
		name     string
		wpt, hpt float64
		w, h     int
		ok       bool
	}{
		{"A4 at 300 DPI", 595.2, 841.92, 2480, 3508, true},
		{"A5", 419.53, 595.28, 1748, 2480, true},
		{"too many pixels", 1000, 1000, 3000, 3000, true},
		{"too wide", 2000, 100, 4000, 200, true},
		{"huge", 14400, 14400, 3000, 3000, true},
		{"zero", 0, 842, 0, 0, false},
		{"negative", 595, -1, 0, 0, false},
	}
	for _, c2 := range cases {
		w, h, ok := renderSize(c2.wpt, c2.hpt, 300, c)
		if w != c2.w || h != c2.h || ok != c2.ok {
			t.Errorf("%s: %dx%d %v, want %dx%d %v", c2.name, w, h, ok, c2.w, c2.h, c2.ok)
		}
		if w*h > c.pixels || w > c.side || h > c.side {
			t.Errorf("%s: %dx%d above the cap", c2.name, w, h)
		}
	}
}

// The gray bitmap of a known page: white background (FillRect), black
// where the page draws, one byte per pixel packed to the width (101 px,
// whose stride in PDFium is 104). The pixels are read after renderPage
// has returned, when the instance is closed and its mapping unmapped.
func TestRenderGray(t *testing.T) {
	// 101 x 60 px at 300 DPI; a black rectangle from (10, 10) to (30, 20)
	// px in PDF coordinates, that is rows 40 to 50 from the top.
	data := pdftest.Raw("0 0 24.24 14.4", "0 g 2.4 2.4 4.8 2.4 re f\n")
	var unmapped int
	alloc := shared.pdf.alloc
	alloc.hooks = allocHooks{unmap: func() { unmapped++ }}
	t.Cleanup(func() { alloc.hooks = allocHooks{} })
	pg, n, err := render(t, data, 0)
	if err != nil || n != 1 {
		t.Fatalf("render: %v, %d pages", err, n)
	}
	if unmapped == 0 {
		t.Fatal("the instance's memory was not unmapped")
	}
	runtime.GC()
	if pg.w != 101 || pg.h != 60 || len(pg.pix) != pg.w*pg.h {
		t.Fatalf("%dx%d, %d bytes", pg.w, pg.h, len(pg.pix))
	}
	at := func(x, y int) byte { return pg.pix[y*pg.w+x] }
	for _, p := range [][2]int{{0, 0}, {100, 0}, {0, 59}, {100, 59}, {80, 10}, {50, 45}, {20, 30}} {
		if v := at(p[0], p[1]); v != 0xff {
			t.Errorf("background (%d, %d) is %d", p[0], p[1], v)
		}
	}
	for _, p := range [][2]int{{12, 42}, {20, 45}, {28, 48}} {
		if v := at(p[0], p[1]); v != 0 {
			t.Errorf("drawn (%d, %d) is %d", p[0], p[1], v)
		}
	}
}

// A scan renders to its image and has no text layer.
func TestRenderScan(t *testing.T) {
	data := pdftest.Scan("Rechnung")
	src := pdftest.ScanImage("Rechnung")
	pg, _, err := render(t, data, 0)
	if err != nil {
		t.Fatal(err)
	}
	if pg.w != src.Rect.Dx() || pg.h != src.Rect.Dy() {
		t.Fatalf("%dx%d, image %dx%d", pg.w, pg.h, src.Rect.Dx(), src.Rect.Dy())
	}
	diff := 0
	for i, v := range pg.pix {
		if d := int(v) - int(src.Pix[i]); d > 8 || d < -8 {
			diff++
		}
	}
	if diff > len(pg.pix)/1000 {
		t.Errorf("%d of %d pixels differ from the image", diff, len(pg.pix))
	}
	if res := extractPDF(t, data); res.Status != StatusNoText {
		t.Errorf("text extraction: %+v", res)
	}
}

func TestRenderPageErrors(t *testing.T) {
	data := pdftest.Scan("eins", "zwei")
	if _, n, err := render(t, data, 2); !errors.Is(err, errNoSuchPage) || n != 2 {
		t.Errorf("page 3 of 2: %v, %d", err, n)
	}
	if _, _, err := render(t, []byte("%PDF-1.4 broken"), 0); !errors.Is(err, errRenderFailed) {
		t.Errorf("broken: %v", err)
	}
	if _, _, err := render(t, readFixture(t, "testdata/encrypted-user.pdf"), 0); !errors.Is(err, errRenderFailed) {
		t.Errorf("encrypted: %v", err)
	}
	// A deadline that passes while the render runs.
	ctx := newDeadlineCtx()
	setHooks(t, pdfHooks{start: ctx.expire})
	_, _, _, err := shared.pdf.renderPage(ctx, data, 0, pixelCap{pixels: ocrMaxPixels, side: ocrMaxSide}, time.Minute)
	if !errors.Is(err, errKilled) {
		t.Errorf("deadline: %v", err)
	}
	shared.pdf.hooks = pdfHooks{}
	healthy(t)
}
