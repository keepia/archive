package pdftest_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"io"
	"regexp"
	"strconv"
	"testing"

	"github.com/keepia/archive/internal/attachtext"
	"github.com/keepia/archive/internal/attachtext/pdftest"
)

var lengthRe = regexp.MustCompile(`/Subtype/Image/Width (\d+)/Height (\d+)[^>]*/Length (\d+)>>\nstream\n`)

// imageData returns the size and the inflated pixels of the first image
// XObject of pdf.
func imageData(t *testing.T, pdf []byte) (w, h int, pix []byte) {
	t.Helper()
	m := lengthRe.FindSubmatchIndex(pdf)
	if m == nil {
		t.Fatal("no image XObject")
	}
	num := func(i int) int {
		n, err := strconv.Atoi(string(pdf[m[2*i]:m[2*i+1]]))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	w, h = num(1), num(2)
	stream := pdf[m[1] : m[1]+num(3)]
	z, err := zlib.NewReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	pix, err = io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return w, h, pix
}

// A scan has no text layer: text extraction finds no text. Its image is
// the drawn text, dark on white.
func TestScanHasNoTextLayer(t *testing.T) {
	e := attachtext.New(nil)
	t.Cleanup(func() { _ = e.Close() })
	scan := pdftest.Scan("Rechnungsbetrag 1.234,56 EUR", "zweite Seite")
	res, err := e.PDF(context.Background(), scan)
	if err != nil || res.Status != attachtext.StatusNoText {
		t.Fatalf("text extraction: %+v, %v", res, err)
	}
	w, h, pix := imageData(t, scan)
	if w != 2480 || len(pix) != w*h {
		t.Fatalf("image %dx%d, %d bytes", w, h, len(pix))
	}
	dark, white := 0, 0
	for _, v := range pix {
		switch {
		case v < 64:
			dark++
		case v == 0xff:
			white++
		}
	}
	if dark < 1000 || white < len(pix)*9/10 {
		t.Errorf("%d dark and %d white of %d pixels", dark, white, len(pix))
	}
	if !bytes.Equal(pix, pdftest.ScanImage("Rechnungsbetrag 1.234,56 EUR").Pix) {
		t.Error("the image is not ScanImage's")
	}
}

func TestCheckerboardAndNoise(t *testing.T) {
	w, h, pix := imageData(t, pdftest.Checkerboard(10, 6, 2))
	want := "" +
		"XX..XX..XX" +
		"XX..XX..XX" +
		"..XX..XX.." +
		"..XX..XX.." +
		"XX..XX..XX" +
		"XX..XX..XX"
	if w != 10 || h != 6 || len(pix) != 60 {
		t.Fatalf("%dx%d, %d bytes", w, h, len(pix))
	}
	for i, v := range pix {
		if c := want[i]; (c == 'X') != (v == 0xff) || v != 0 && v != 0xff {
			t.Fatalf("pixel %d is %d, want %c", i, v, c)
		}
	}
	_, _, noise := imageData(t, pdftest.Noise(100, 100))
	seen := map[byte]bool{}
	for _, v := range noise {
		seen[v] = true
	}
	if len(seen) < 200 {
		t.Errorf("noise has %d gray values", len(seen))
	}
	if !bytes.Equal(noise, func() []byte { _, _, p := imageData(t, pdftest.Noise(100, 100)); return p }()) {
		t.Error("noise is not deterministic")
	}
}

func TestHostilePages(t *testing.T) {
	huge := pdftest.HugePage()
	if !bytes.Contains(huge, []byte("/MediaBox[0 0 14400 14400]")) {
		t.Error("huge page size")
	}
	bomb := pdftest.ImageBomb(30000, 1<<30)
	if len(bomb) > 1200<<10 || !bytes.Contains(bomb, []byte("/Width 30000/Height 30000")) {
		t.Errorf("image bomb: %d bytes", len(bomb))
	}
}
