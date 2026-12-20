package pdftest

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"image"
	"image/draw"
	"math/rand/v2"
	"strings"
	"sync"

	xfont "golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// ScanDPI is the resolution of the images in the scan fixtures: a page of
// w x h pixels is w*72/ScanDPI x h*72/ScanDPI points, so that rendering
// it at ScanDPI gives back the image pixel for pixel. Sizes that are
// multiples of 25 pixels give whole hundredths of a point.
const ScanDPI = 300

// scanWidth is the width of a Scan page: A4 at 300 DPI.
const scanWidth = 2480

// scanLine is the line height of the text in Scan pages, in pixels; the
// glyphs are 46 px, 11 pt at 300 DPI.
const (
	scanFontPx = 46
	scanLine   = 74
	scanMargin = 150
)

var goFont = sync.OnceValues(func() (*opentype.Font, error) { return opentype.Parse(goregular.TTF) })

// Scan returns a PDF with one page per argument that shows the argument's
// lines as a scanned page would: an 8-bit gray image (FlateDecode) and no
// text layer, so text extraction finds no text. The page is A4 wide and
// as high as its lines need; the text is 11 pt (46 px) in the Go font.
func Scan(pages ...string) []byte {
	imgs := make([]*image.Gray, len(pages))
	for i, p := range pages {
		lines := strings.Split(p, "\n")
		imgs[i] = textImage(scanWidth, 2*scanMargin+len(lines)*scanLine, lines)
	}
	return imagePDF(imgs)
}

// ScanA4 is Scan with full A4 pages (2480 x 3508 pixels): a letter's
// lines at the top and white below, as a scanner gives it.
func ScanA4(pages ...string) []byte {
	imgs := make([]*image.Gray, len(pages))
	for i, p := range pages {
		imgs[i] = textImage(scanWidth, 3508, strings.Split(p, "\n"))
	}
	return imagePDF(imgs)
}

// textImage draws black lines of text on a white w x h image.
func textImage(w, h int, lines []string) *image.Gray {
	f, err := goFont()
	if err != nil {
		panic(err) // the embedded font always parses
	}
	face, err := opentype.NewFace(f, &opentype.FaceOptions{Size: scanFontPx, DPI: 72, Hinting: xfont.HintingFull})
	if err != nil {
		panic(err)
	}
	defer face.Close()
	g := image.NewGray(image.Rect(0, 0, w, h))
	draw.Draw(g, g.Rect, image.White, image.Point{}, draw.Src)
	d := &xfont.Drawer{Dst: g, Src: image.Black, Face: face}
	y := scanMargin + scanFontPx
	for _, line := range lines {
		if y > h-scanMargin/2 {
			break
		}
		d.Dot = fixed.P(scanMargin, y)
		d.DrawString(line)
		y += scanLine
	}
	return g
}

// Noise returns a one-page PDF of w x h pixels of uniform random gray
// from a fixed seed: no text, the most expensive kind of page for layout
// analysis after the checkerboards.
func Noise(w, h int) []byte {
	g := image.NewGray(image.Rect(0, 0, w, h))
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a fixed pattern, not a secret
	for i := range g.Pix {
		g.Pix[i] = uint8(r.Uint32()) //nolint:gosec // truncates on purpose
	}
	return imagePDF([]*image.Gray{g})
}

// Checkerboard returns a one-page PDF of w x h pixels showing a black and
// white checkerboard of n x n pixel squares. A dithered or halftone scan
// looks like this to OCR: with n = 2 or 3 it needs far more memory per
// pixel than text or noise.
func Checkerboard(w, h, n int) []byte {
	return imagePDF([]*image.Gray{CheckerboardImage(w, h, n)})
}

// CheckerboardImage returns the image that Checkerboard draws.
func CheckerboardImage(w, h, n int) *image.Gray {
	g := image.NewGray(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			if (x/n+y/n)%2 == 0 {
				g.Pix[y*w+x] = 0xff
			}
		}
	}
	return g
}

// Images returns a PDF with one page per image, each page sized so that
// rendering it at ScanDPI gives back the image pixel for pixel. With
// ScanImage and CheckerboardImage it mixes pages of both kinds.
func Images(imgs ...*image.Gray) []byte { return imagePDF(imgs) }

// ScanImage returns the image that Scan draws for one page.
func ScanImage(page string) *image.Gray {
	lines := strings.Split(page, "\n")
	return textImage(scanWidth, 2*scanMargin+len(lines)*scanLine, lines)
}

// Points returns the size in points of a page of n pixels at ScanDPI.
func Points(n int) string { return fmt.Sprintf("%.2f", float64(n)*72/ScanDPI) }

// Stretched returns a one-page PDF of w x h pixels at ScanDPI with img
// stretched over the page, so that rendering resamples it as it does
// most real scans.
func Stretched(img *image.Gray, w, h int) []byte {
	return imagePDFSized([]*image.Gray{img}, [][2]int{{w, h}})
}

// imagePDF writes one page per image: the image as an 8-bit DeviceGray
// XObject with FlateDecode, drawn over the whole page, and no fonts.
func imagePDF(imgs []*image.Gray) []byte {
	sizes := make([][2]int, len(imgs))
	for i, g := range imgs {
		sizes[i] = [2]int{g.Rect.Dx(), g.Rect.Dy()}
	}
	return imagePDFSized(imgs, sizes)
}

// imagePDFSized is imagePDF with each page's size in pixels at ScanDPI.
func imagePDFSized(imgs []*image.Gray, sizes [][2]int) []byte {
	w := &writer{}
	pagesObj := w.reserve()
	kids := make([]string, 0, len(imgs))
	for i, g := range imgs {
		pw, ph := Points(sizes[i][0]), Points(sizes[i][1])
		img := w.add(w.streamObj(fmt.Sprintf("/Type/XObject/Subtype/Image/Width %d/Height %d/ColorSpace/DeviceGray/BitsPerComponent 8/Filter/FlateDecode",
			g.Rect.Dx(), g.Rect.Dy()), deflate(packed(g))))
		content := w.add(w.streamObj("", fmt.Appendf(nil, "q %s 0 0 %s 0 0 cm /Im1 Do Q\n", pw, ph)))
		p := w.add(fmt.Sprintf("<</Type/Page/Parent %d 0 R/MediaBox[0 0 %s %s]/Resources<</XObject<</Im1 %d 0 R>>>>/Contents %d 0 R>>",
			pagesObj, pw, ph, img, content))
		kids = append(kids, fmt.Sprintf("%d 0 R", p))
	}
	w.set(pagesObj, fmt.Sprintf("<</Type/Pages/Kids[%s]/Count %d>>", strings.Join(kids, " "), len(kids)))
	cat := w.add(fmt.Sprintf("<</Type/Catalog/Pages %d 0 R>>", pagesObj))
	return w.bytes(fmt.Sprintf("/Root %d 0 R", cat))
}

// packed returns the image's rows without padding.
func packed(g *image.Gray) []byte {
	wd, h := g.Rect.Dx(), g.Rect.Dy()
	if g.Stride == wd {
		return g.Pix[:wd*h]
	}
	out := make([]byte, 0, wd*h)
	for y := range h {
		out = append(out, g.Pix[y*g.Stride:y*g.Stride+wd]...)
	}
	return out
}

func deflate(b []byte) []byte {
	var buf bytes.Buffer
	z, _ := zlib.NewWriterLevel(&buf, zlib.BestSpeed)
	_, _ = z.Write(b)
	_ = z.Close()
	return buf.Bytes()
}

// HugePage returns a one-page PDF of 14,400 x 14,400 points (200 inches,
// PDF's largest page) that shows a scanned text image stretched over the
// page: at 300 DPI it would be 60,000 x 60,000 pixels.
func HugePage() []byte {
	g := ScanImage("Riesenseite huge page")
	w := &writer{}
	pagesObj := w.reserve()
	img := w.add(w.streamObj(fmt.Sprintf("/Type/XObject/Subtype/Image/Width %d/Height %d/ColorSpace/DeviceGray/BitsPerComponent 8/Filter/FlateDecode",
		g.Rect.Dx(), g.Rect.Dy()), deflate(packed(g))))
	content := w.add(w.streamObj("", []byte("q 14400 0 0 14400 0 0 cm /Im1 Do Q\n")))
	p := w.add(fmt.Sprintf("<</Type/Page/Parent %d 0 R/MediaBox[0 0 14400 14400]/Resources<</XObject<</Im1 %d 0 R>>>>/Contents %d 0 R>>", pagesObj, img, content))
	w.set(pagesObj, fmt.Sprintf("<</Type/Pages/Kids[%d 0 R]/Count 1>>", p))
	cat := w.add(fmt.Sprintf("<</Type/Catalog/Pages %d 0 R>>", pagesObj))
	return w.bytes(fmt.Sprintf("/Root %d 0 R", cat))
}

// ImageBomb returns a one-page A4 PDF whose only content is an image
// XObject that declares side x side 8-bit gray pixels with a Flate stream
// that inflates to inflated bytes of it, at Deflate's best ratio (about
// 1 MiB of file per GiB).
func ImageBomb(side int, inflated int64) []byte {
	w := &writer{}
	pagesObj := w.reserve()
	img := w.add(w.streamObj(fmt.Sprintf("/Type/XObject/Subtype/Image/Width %d/Height %d/ColorSpace/DeviceGray/BitsPerComponent 8/Filter/FlateDecode", side, side),
		bombStream([]byte{0}, inflated)))
	content := w.add(w.streamObj("", []byte("q 595 0 0 842 0 0 cm /Im1 Do Q\n")))
	p := w.add(fmt.Sprintf("<</Type/Page/Parent %d 0 R/MediaBox[0 0 595 842]/Resources<</XObject<</Im1 %d 0 R>>>>/Contents %d 0 R>>", pagesObj, img, content))
	w.set(pagesObj, fmt.Sprintf("<</Type/Pages/Kids[%d 0 R]/Count 1>>", p))
	cat := w.add(fmt.Sprintf("<</Type/Catalog/Pages %d 0 R>>", pagesObj))
	return w.bytes(fmt.Sprintf("/Root %d 0 R", cat))
}

// Raw returns a one-page PDF with the given MediaBox ("0 0 w h", in
// points) and content stream, and no resources: for drawing shapes with
// path operators.
func Raw(mediaBox, content string) []byte {
	w := &writer{}
	pagesObj := w.reserve()
	cn := w.add(w.streamObj("", []byte(content)))
	p := w.add(fmt.Sprintf("<</Type/Page/Parent %d 0 R/MediaBox[%s]/Contents %d 0 R>>", pagesObj, mediaBox, cn))
	w.set(pagesObj, fmt.Sprintf("<</Type/Pages/Kids[%d 0 R]/Count 1>>", p))
	cat := w.add(fmt.Sprintf("<</Type/Catalog/Pages %d 0 R>>", pagesObj))
	return w.bytes(fmt.Sprintf("/Root %d 0 R", cat))
}
