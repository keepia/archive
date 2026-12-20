package attachtext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	pdfiumerrors "github.com/klippa-app/go-pdfium/errors"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
)

// grayPage is one rendered page: w*h bytes, one 8-bit gray value per
// pixel, rows packed (w bytes apart), in Go memory.
type grayPage struct {
	pix  []byte
	w, h int
}

// pixelCap bounds a rendered page.
type pixelCap struct {
	pixels int // w*h
	side   int // w and h
}

// Render errors. errPageBroken skips the page, as the text pass skips a
// page it cannot read; the others end the document (decision 17b).
var (
	errPageBroken   = errors.New("pdf: page cannot be rendered")
	errRenderFailed = errors.New("pdf: render failed")
	errNoSuchPage   = errors.New("pdf: no such page")
)

// renderSize returns the pixel size of a page of wpt x hpt points at dpi,
// scaled down to fit c: the scale is the largest that keeps w*h within
// c.pixels and both sides within c.side. Rounding never goes above the
// cap. ok is false for a page without a usable size.
func renderSize(wpt, hpt float64, dpi int, c pixelCap) (w, h int, ok bool) {
	if !(wpt > 0) || !(hpt > 0) || math.IsInf(wpt, 0) || math.IsInf(hpt, 0) {
		return 0, 0, false
	}
	s := float64(dpi) / 72
	s = min(s, float64(c.side)/wpt, float64(c.side)/hpt, math.Sqrt(float64(c.pixels)/(wpt*hpt)))
	// A page whose size is a whole number of pixels at the scale renders
	// to exactly that, despite float error in its point size.
	px := func(pt float64) int { return max(1, int(math.Floor(pt*s+0.01))) }
	w, h = min(px(wpt), c.side), min(px(hpt), c.side)
	for w*h > c.pixels {
		if w >= h {
			w--
		} else {
			h--
		}
	}
	return w, h, true
}

// renderPage renders page index of data into gray pixels at ocrDPI,
// clamped to c, in a fresh instance (the instance and its memory are gone
// when it returns; the pixels are a copy in Go memory). It takes pdfSlot
// for the render, so a text PDF waits at most one page render, and
// returns how long it waited for it; the render gets limit once it is its
// turn. It also returns the page count.
//
// Errors: ctx's when ctx was cancelled; ErrBusy when ctx's deadline
// passed while waiting; ErrUnavailable when PDFium cannot be compiled;
// errPageBroken for a page that cannot be loaded; errNoSuchPage past the
// last page; errRenderFailed (wrapping the cause, errKilled for the time
// limit) for everything else.
func (e *pdfEngine) renderPage(ctx context.Context, data []byte, index int, c pixelCap, limit time.Duration) (grayPage, int, time.Duration, error) {
	waited, err := takePDFSlot(ctx)
	if err != nil {
		return grayPage{}, 0, waited, err
	}
	defer releasePDFSlot()
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.compile(); err != nil {
		if !e.errLogged {
			e.errLogged = true
			e.logger.Error("attachment text: cannot compile the PDF module; PDFs are not extracted until a restart", "err", err)
		}
		return grayPage{}, 0, waited, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if ctx.Err() != nil && !isDeadline(ctx.Err()) {
		return grayPage{}, 0, waited, ctx.Err()
	}
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var (
		page  grayPage
		count int
	)
	reader := &docReader{r: bytes.NewReader(data), start: e.hooks.start}
	defer reader.drop()
	err = e.run(rctx, func(inst pdfium.Pdfium) error {
		var err error
		page, count, err = e.render(inst, reader, int64(len(data)), index, c)
		return err
	})
	switch {
	case ctx.Err() != nil && !isDeadline(ctx.Err()):
		return grayPage{}, 0, waited, ctx.Err()
	case rctx.Err() != nil || errors.Is(err, errKilled):
		return grayPage{}, 0, waited, fmt.Errorf("%w: %w", errRenderFailed, errKilled)
	case errors.Is(err, errPageBroken), errors.Is(err, errNoSuchPage):
		return grayPage{}, count, waited, err
	case err != nil:
		return grayPage{}, count, waited, fmt.Errorf("%w: %w", errRenderFailed, err)
	}
	return page, count, waited, nil
}

// render opens the document, renders one page and copies its pixels out
// of linear memory before the bitmap is destroyed.
func (e *pdfEngine) render(inst pdfium.Pdfium, r *docReader, size int64, index int, c pixelCap) (grayPage, int, error) {
	if e.hooks.load != nil {
		e.hooks.load()
	}
	doc, err := inst.FPDF_LoadCustomDocument(&requests.FPDF_LoadCustomDocument{Reader: r, Size: size})
	if errors.Is(err, pdfiumerrors.ErrPassword) {
		return grayPage{}, 0, fmt.Errorf("pdf: encrypted: %w", err)
	}
	if err != nil {
		return grayPage{}, 0, err
	}
	defer func() { _, _ = inst.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.Document}) }()
	n, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return grayPage{}, 0, err
	}
	count := n.PageCount
	if index >= count {
		return grayPage{}, count, errNoSuchPage
	}
	pg, err := renderGray(inst, doc.Document, index, c)
	return pg, count, err
}

// renderGray renders one page on a white gray bitmap that PDFium
// allocates inside linear memory (go-pdfium's WebAssembly implementation
// takes no Go buffer), and copies the rows out packed to w bytes.
func renderGray(inst pdfium.Pdfium, doc references.FPDF_DOCUMENT, index int, c pixelCap) (grayPage, error) {
	page, err := inst.FPDF_LoadPage(&requests.FPDF_LoadPage{Document: doc, Index: index})
	if err != nil {
		return grayPage{}, fmt.Errorf("%w: %w", errPageBroken, err)
	}
	ref := requests.Page{ByReference: &page.Page}
	defer func() { _, _ = inst.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: page.Page}) }()
	pw, err := inst.FPDF_GetPageWidthF(&requests.FPDF_GetPageWidthF{Page: ref})
	if err != nil {
		return grayPage{}, fmt.Errorf("%w: %w", errPageBroken, err)
	}
	ph, err := inst.FPDF_GetPageHeightF(&requests.FPDF_GetPageHeightF{Page: ref})
	if err != nil {
		return grayPage{}, fmt.Errorf("%w: %w", errPageBroken, err)
	}
	w, h, ok := renderSize(float64(pw.PageWidth), float64(ph.PageHeight), ocrDPI, c)
	if !ok {
		return grayPage{}, errPageBroken
	}
	bm, err := inst.FPDFBitmap_CreateEx(&requests.FPDFBitmap_CreateEx{Width: w, Height: h, Format: enums.FPDF_BITMAP_FORMAT_GRAY, Pointer: uint64(0)})
	if err != nil {
		return grayPage{}, err
	}
	defer func() { _, _ = inst.FPDFBitmap_Destroy(&requests.FPDFBitmap_Destroy{Bitmap: bm.Bitmap}) }()
	if _, err := inst.FPDFBitmap_FillRect(&requests.FPDFBitmap_FillRect{Bitmap: bm.Bitmap, Left: 0, Top: 0, Width: w, Height: h, Color: 0xFFFFFFFF}); err != nil {
		return grayPage{}, err
	}
	if _, err := inst.FPDF_RenderPageBitmap(&requests.FPDF_RenderPageBitmap{
		Bitmap: bm.Bitmap, Page: ref, SizeX: w, SizeY: h, Flags: enums.FPDF_RENDER_FLAG_GRAYSCALE,
	}); err != nil {
		return grayPage{}, err
	}
	st, err := inst.FPDFBitmap_GetStride(&requests.FPDFBitmap_GetStride{Bitmap: bm.Bitmap})
	if err != nil {
		return grayPage{}, err
	}
	// The buffer is a view into linear memory, valid until the bitmap is
	// destroyed: copy it out now.
	buf, err := inst.FPDFBitmap_GetBuffer(&requests.FPDFBitmap_GetBuffer{Bitmap: bm.Bitmap})
	if err != nil {
		return grayPage{}, err
	}
	stride := st.Stride
	if stride < w || len(buf.Buffer) < stride*(h-1)+w {
		// A bitmap PDFium could not allocate (out of memory).
		return grayPage{}, fmt.Errorf("pdf: bitmap %dx%d, stride %d, %d bytes", w, h, stride, len(buf.Buffer))
	}
	pix := make([]byte, w*h)
	for y := range h {
		copy(pix[y*w:(y+1)*w], buf.Buffer[y*stride:y*stride+w])
	}
	return grayPage{pix: pix, w: w, h: h}, nil
}
