package attachtext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tesseract "github.com/pklnx/tesseract-wasm"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"

	"github.com/pklnx/archivum/internal/mime"
)

// ocrEngine runs Tesseract compiled to WebAssembly (the module
// github.com/pklnx/tesseract-wasm, German and English tessdata_fast) in
// wazero: one module instance per PDF, thrown away afterwards, and
// after any trap or other error of a call (the runtime does not close a
// trapped module, and its heap may be inconsistent).
//
// The sandbox is that of pdfEngine: an empty FSConfig (no preopened
// directories), no environment, no arguments, stdout and stderr
// discarded, WASI preview 1 without sockets, the module's imports checked
// against the allow-list of tesseract.Imports at compile, and linear memory
// limited to ocrMemoryLimit and backed by its own mmapAllocator, unmapped
// after each document. Tesseract only gets raw 8-bit gray pixels that
// PDFium rendered (render.go): it decodes no image format.
//
// Every call runs under a context without deadline or cancel
// (context.WithoutCancel), so only the Kill watcher of run ends a call
// early: it closes the instance when the page, document or message
// deadline passes or the job's context ends, and WithCloseOnContextDone
// makes the running code notice the close. A kill that lands while the
// module grows its memory races wazero's close as in pdfEngine; the tests
// kill from the progress import or hold the grow until Kill has returned.
//
// One document is recognised at a time in the process (ocrSlot). Its pages
// are rendered one by one, each in a fresh PDFium instance under pdfSlot,
// so that text extraction of new mail waits at most one page render.
type ocrEngine struct {
	mu       sync.Mutex // the fields below, and one document at a time
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	// err is the compile error, kept for the process. It is logged once.
	err       error
	errLogged bool
	alloc     *mmapAllocator
	logger    *slog.Logger
	hooks     ocrHooks
	// limit overrides ocrMemoryLimit, cap the pixel cap, fs the empty
	// FSConfig and env (name, value pairs) the empty environment; for
	// tests and the measurements only.
	limit uint64
	cap   pixelCap
	fs    wazero.FSConfig
	env   []string
	// peak is the largest linear memory of the last document, in bytes.
	peak atomic.Uint64
}

// ocrHooks are test seams (decision 17a of #23); nil hooks are skipped.
type ocrHooks struct {
	// progress runs inside the module's progress import (host module
	// tesseract.ImportModuleHost), that is while
	// WebAssembly code is blocked in a Go callback: once when each
	// ocr_recognize starts, then from Tesseract's progress monitor. page
	// is the page's index in the PDF.
	progress func(page int)
	// killed runs after Kill has returned.
	killed func()
	// pageCtx gives the context of one page's recognition; production
	// uses context.WithTimeout(parent, ocrPageTimeout).
	pageCtx func(parent context.Context) (context.Context, context.CancelFunc)
	// rendered receives each rendered page.
	rendered func(pg grayPage)
	// instance runs after a new instance has been created.
	instance func()
	// compile runs before the module is compiled; an error fails it.
	compile func() error
}

// ErrOCRUnavailable is returned by Extractor.OCR when the OCR module could
// not be compiled in this process. It stays so until the process restarts.
var ErrOCRUnavailable = errors.New("attachment text: OCR is unavailable")

// ErrMessageRead is returned by Extractor.OCR, with the Results it has,
// when the message cannot be read to its end (a read error of its file,
// or a MIME structure that breaks off).
var ErrMessageRead = errors.New("attachment text: the message cannot be read to its end")

// MessageReadError is the error of Extractor.OCR when the message cannot be
// read to its end. It wraps ErrMessageRead and the read error, and tells
// which attachments were read whole before the break.
type MessageReadError struct {
	// Last is the index of the last attachment part whose header was read
	// before the break, -1 if none; LastComplete is set when its body was
	// read whole too (it was passed on without an error).
	Last         int
	LastComplete bool
	// Err is the read error.
	Err error
}

// Reached reports whether the attachment part was read to its end before
// the break: every attachment before Last, and Last itself when
// LastComplete. A part after the break, or the one it broke in, was not.
func (e *MessageReadError) Reached(part int) bool {
	return part < e.Last || part == e.Last && e.LastComplete
}

func (e *MessageReadError) Error() string { return ErrMessageRead.Error() + ": " + e.Err.Error() }

func (e *MessageReadError) Unwrap() []error { return []error{ErrMessageRead, e.Err} }

// ocrSlot lets one document at a time be recognised in the process.
var ocrSlot = make(chan struct{}, 1)

// onOCRWait is a test seam: it runs when a document has to wait for
// another one's recognition.
var onOCRWait func()

// compileMu keeps the compiles of the PDF and the OCR module apart, so
// that their memory peaks never add up.
var compileMu sync.Mutex

// The error codes of ocr_last_error (the module's README, "Error codes"),
// and ocrResultTooLarge, which is not the module's: a page's text longer
// than maxOCRResult.
const (
	ocrOK             = 0
	ocrNoMemory       = 5
	ocrResultTooLarge = -1
)

// maxOCRResult is the longest text of one page read out of linear memory;
// a longer one is dropped with the page (the instance stays usable). A
// page at the pixel cap yields far less; a variable for tests.
var maxOCRResult = 2 * MaxText

// ocrCodeError is an error code the module returned normally: the instance
// stays usable.
type ocrCodeError struct{ code int32 }

func (e *ocrCodeError) Error() string { return fmt.Sprintf("ocr: error code %d", e.code) }

// progressKey carries the progress callback in a call's context; the host
// import reads it from there.
type progressKey struct{}

func (e *ocrEngine) memoryLimit() uint64 {
	if e.limit != 0 {
		return e.limit
	}
	return ocrMemoryLimit
}

func (e *ocrEngine) pixelCap() pixelCap {
	if e.cap.pixels != 0 {
		return e.cap
	}
	return pixelCap{pixels: ocrMaxPixels, side: ocrMaxSide}
}

// compile compiles the module once per process. There is no compilation
// cache on disk. The caller holds e.mu.
func (e *ocrEngine) compile() error {
	if e.compiled != nil || e.err != nil {
		return e.err
	}
	compileMu.Lock()
	defer compileMu.Unlock()
	e.err = e.compileModule()
	return e.err
}

func (e *ocrEngine) compileModule() (err error) {
	if e.hooks.compile != nil {
		if err := e.hooks.compile(); err != nil {
			return fmt.Errorf("ocr: compile: %w", err)
		}
	}
	ctx := context.Background()
	rc := wazero.NewRuntimeConfig().
		WithCoreFeatures(api.CoreFeaturesV2).
		WithMemoryLimitPages(uint32(e.memoryLimit() / 65536)). //nolint:gosec // a few thousand pages
		WithCloseOnContextDone(true)
	rt := wazero.NewRuntimeWithConfig(ctx, rc)
	defer func() {
		if err != nil {
			_ = rt.Close(ctx)
		}
	}()
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return fmt.Errorf("ocr: wasi: %w", err)
	}
	_, err = rt.NewHostModuleBuilder(tesseract.ImportModuleHost).
		NewFunctionBuilder().
		WithFunc(func(ctx context.Context, step int32) {
			if fn, ok := ctx.Value(progressKey{}).(func()); ok {
				fn()
			}
		}).
		Export("progress").
		Instantiate(ctx)
	if err != nil {
		return fmt.Errorf("ocr: host module: %w", err)
	}
	compiled, err := rt.CompileModule(ctx, tesseract.Wasm())
	if err != nil {
		return fmt.Errorf("ocr: compile: %w", err)
	}
	if err := checkImports(compiled); err != nil {
		return err
	}
	e.rt, e.compiled = rt, compiled
	// Give the compile's garbage back now, as for PDFium.
	debug.FreeOSMemory()
	return nil
}

// checkImports fails unless the module imports only functions of the
// allow-list, and no memory.
func checkImports(m wazero.CompiledModule) error {
	allow := tesseract.Imports()
	for _, f := range m.ImportedFunctions() {
		mod, name, _ := f.Import()
		if !slices.Contains(allow, mod+"."+name) {
			return fmt.Errorf("ocr: the module imports %s.%s, which is not allowed", mod, name)
		}
	}
	if n := len(m.ImportedMemories()); n != 0 {
		return fmt.Errorf("ocr: the module imports %d memories", n)
	}
	return nil
}

// warm compiles the module if it is not compiled yet.
func (e *ocrEngine) warm() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.compile()
}

func (e *ocrEngine) close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rt == nil {
		return nil
	}
	err := e.rt.Close(context.Background())
	e.rt, e.compiled = nil, nil
	return err
}

// ocrInstance is one module instance. dead is set after a kill or any
// error of a call: it is not called again.
type ocrInstance struct {
	mod  api.Module
	dead bool
}

// newInstance creates and initialises an instance: the reactor's
// _initialize, then both language models copied in and ocr_init. A failed
// mmap makes wazero panic while it creates the memory; that becomes an
// error here. The caller holds e.mu and has compiled the module; ctx
// bounds the initialisation through run's watcher.
func (e *ocrEngine) newInstance(ctx context.Context) (*ocrInstance, error) {
	inst := &ocrInstance{}
	err := protect(func() error {
		fs := e.fs
		if fs == nil {
			fs = wazero.NewFSConfig()
		}
		mc := wazero.NewModuleConfig().
			WithName("").
			WithStartFunctions("_initialize").
			WithFSConfig(fs).
			WithStdout(io.Discard).
			WithStderr(io.Discard)
		for i := 0; i+1 < len(e.env); i += 2 {
			mc = mc.WithEnv(e.env[i], e.env[i+1])
		}
		// wazero reads the allocator from the context the instance is
		// created with.
		ictx := experimental.WithMemoryAllocator(context.WithoutCancel(ctx), e.alloc.memoryAllocator())
		mod, err := e.rt.InstantiateModule(ictx, e.compiled, mc)
		if err != nil {
			return err
		}
		inst.mod = mod
		return nil
	})
	if err != nil {
		e.logger.Warn("attachment text: cannot create an OCR instance", "err", err)
		return nil, fmt.Errorf("ocr: instance: %w", err)
	}
	if e.hooks.instance != nil {
		e.hooks.instance()
	}
	err = e.run(ctx, inst, -1, func(ctx context.Context) error {
		deu, err := inst.put(ctx, tesseract.Deu())
		if err != nil {
			return err
		}
		eng, err := inst.put(ctx, tesseract.Eng())
		if err != nil {
			return err
		}
		rc, err := inst.call(ctx, "ocr_init", uint64(deu), uint64(len(tesseract.Deu())), uint64(eng), uint64(len(tesseract.Eng())))
		if err != nil {
			return err
		}
		if _, err := inst.call(ctx, "ocr_free", uint64(deu)); err != nil {
			return err
		}
		if _, err := inst.call(ctx, "ocr_free", uint64(eng)); err != nil {
			return err
		}
		if code := int32(rc); code != ocrOK { //nolint:gosec // an i32 result
			return fmt.Errorf("ocr: init: error code %d", code)
		}
		return nil
	})
	if err != nil {
		inst.discard()
		return nil, err
	}
	return inst, nil
}

// call calls an export. Any error (a trap, a closed module) marks the
// instance dead.
func (i *ocrInstance) call(ctx context.Context, name string, args ...uint64) (uint64, error) {
	res, err := i.mod.ExportedFunction(name).Call(ctx, args...)
	if err != nil {
		i.dead = true
		return 0, fmt.Errorf("ocr: %s: %w", name, err)
	}
	if len(res) == 0 {
		return 0, nil
	}
	return res[0], nil
}

// put copies b into a new guest buffer from ocr_alloc and returns its
// address. Out of memory is an ocrCodeError with ocrNoMemory.
func (i *ocrInstance) put(ctx context.Context, b []byte) (uint32, error) {
	r, err := i.call(ctx, "ocr_alloc", uint64(len(b)))
	if err != nil {
		return 0, err
	}
	p := uint32(r) //nolint:gosec // a wasm32 pointer
	if p == 0 {
		return 0, &ocrCodeError{code: ocrNoMemory}
	}
	if !i.mod.Memory().Write(p, b) {
		i.dead = true
		return 0, fmt.Errorf("ocr: buffer at %#x out of range", p)
	}
	return p, nil
}

// recognize recognises one page and returns its text, or an ocrCodeError
// when the module returned an error code.
func (i *ocrInstance) recognize(ctx context.Context, pg grayPage) (string, error) {
	pix, err := i.put(ctx, pg.pix)
	if err != nil {
		return "", err
	}
	out, err := i.call(ctx, "ocr_recognize", uint64(pix), uint64(pg.w), uint64(pg.h), uint64(pg.w)) //nolint:gosec // sizes within the pixel cap
	if err != nil {
		return "", err
	}
	if _, err := i.call(ctx, "ocr_free", uint64(pix)); err != nil {
		return "", err
	}
	if uint32(out) == 0 { //nolint:gosec // a wasm32 pointer
		code, err := i.call(ctx, "ocr_last_error")
		if err != nil {
			return "", err
		}
		return "", &ocrCodeError{code: int32(code)} //nolint:gosec // an i32 result
	}
	// ocr_result_len is a global of the last call: read it right away.
	n, err := i.call(ctx, "ocr_result_len")
	if err != nil {
		return "", err
	}
	if uint32(n) > uint32(maxOCRResult) { //nolint:gosec // wasm32 values, maxOCRResult is small
		if _, err := i.call(ctx, "ocr_free", out); err != nil {
			return "", err
		}
		return "", &ocrCodeError{code: ocrResultTooLarge}
	}
	b, ok := i.mod.Memory().Read(uint32(out), uint32(n)) //nolint:gosec // wasm32 values
	if !ok {
		i.dead = true
		return "", fmt.Errorf("ocr: result at %#x+%d out of range", out, n)
	}
	text := string(b) // a copy: the view dies with the instance
	if _, err := i.call(ctx, "ocr_free", out); err != nil {
		return "", err
	}
	return text, nil
}

// kill closes the instance from another goroutine while a call may run.
func (i *ocrInstance) kill() {
	_ = i.mod.CloseWithExitCode(context.Background(), sys.ExitCodeContextCanceled)
}

// discard closes the instance; closing an instance that was killed or
// trapped is fine (the runtime does not close a trapped one by itself).
func (i *ocrInstance) discard() {
	i.dead = true
	if i.mod != nil {
		_ = i.mod.Close(context.Background())
	}
}

// run runs fn, which calls inst with the context it gets, under a watcher
// that kills inst when ctx ends. fn's context has no deadline and no
// cancel, so only the watcher can end a call early. run returns errKilled
// after a kill; fn's result is to be dropped then. Any error but an
// ocrCodeError, a panic included, marks the instance dead. page is passed
// to the progress hook.
func (e *ocrEngine) run(ctx context.Context, inst *ocrInstance, page int, fn func(context.Context) error) error {
	done := make(chan struct{})
	watched := make(chan struct{})
	var killed atomic.Bool
	go func() {
		defer close(watched)
		select {
		case <-ctx.Done():
			killed.Store(true)
			inst.kill()
			if e.hooks.killed != nil {
				e.hooks.killed()
			}
		case <-done:
		}
	}()
	progress := func() {
		if e.hooks.progress != nil {
			e.hooks.progress(page)
		}
	}
	callCtx := context.WithValue(context.WithoutCancel(ctx), progressKey{}, progress)
	err := protect(func() error { return fn(callCtx) })
	close(done)
	<-watched
	if killed.Load() {
		inst.dead = true
		return errKilled
	}
	var code *ocrCodeError
	if err != nil && !errors.As(err, &code) {
		inst.dead = true
	}
	return err
}

// takeOCRSlot waits until no other document is recognised in the process,
// as takePDFSlot does for PDFs.
func takeOCRSlot(ctx context.Context) (time.Duration, error) {
	return takeSlot(ctx, ocrSlot, onOCRWait)
}

func releaseOCRSlot() { <-ocrSlot }

// OCR recognises the text of the scanned PDFs among the attachments of a
// raw message whose leaf part indexes are in parts (the parts whose text
// extraction gave StatusNoText). Other parts, and parts that are not PDFs,
// get no Result. At most MaxAttachments PDFs are tried, within
// ocrMessageTimeout of work and maxText bytes of text in all (what the
// message has left of MaxMessageText); a PDF gets at most maxOCRPages
// pages, ocrDocTimeout and MaxText bytes. Waiting for another document's
// recognition or for a page render's turn does not count.
//
// A PDF's Result is StatusOK or StatusTruncated with text, StatusNoText
// when no page had text, StatusTimeout when a deadline ended it before any
// text, or StatusFailed. A page whose recognition is killed (its deadline)
// or traps (the memory limit) ends the PDF: the earlier pages' text is
// kept as StatusTruncated (decision 17b of #23); the next PDF gets a fresh
// instance. PDFs the message's time or text budget did not reach get no
// Result.
//
// When ctx's deadline passes, the PDFs not reached get no Result. The
// error is ctx's when ctx was cancelled (the results are incomplete then
// and must not be stored); it wraps ErrOCRUnavailable or
// ErrUnavailable when a module cannot be compiled, and is ErrBusy when
// ctx's deadline passed while waiting for a turn. It is a
// *MessageReadError (wrapping ErrMessageRead) when the message cannot be
// read to its end: the Results are then those of the PDFs before that
// point, and its Reached tells which parts were read whole; the others
// were not reached (they must not be taken as tried).
func (e *Extractor) OCR(ctx context.Context, r io.Reader, parts []int, maxText int) ([]Result, error) {
	var (
		out    []Result
		left   = maxText
		budget = ocrMessageTimeout
		ctxEr  error
		// last and lastDone track how far the walk got (MessageReadError).
		last     = -1
		lastDone bool
	)
	limit := func(p mime.Part) int64 {
		last, lastDone = p.Index, false
		if candidate(p) == kindPDF && slices.Contains(parts, p.Index) {
			return MaxPDFSize
		}
		return 0
	}
	readErr := mime.Attachments(r, limit, func(a mime.Attachment) bool {
		lastDone = a.Index == last && a.Err == nil && !a.TooLarge
		if err := ctx.Err(); err != nil {
			if !isDeadline(err) {
				ctxEr = err
			}
			return false
		}
		if budget <= 0 || left <= 0 {
			return false
		}
		res := Result{Part: a.Index, Filename: a.Filename}
		switch {
		case a.TooLarge || a.Err != nil || !isPDF(a.Data):
			return true // not a PDF that text extraction read
		}
		res.PDF = true
		start := now()
		t, waited, err := e.ocrPDF(ctx, a.Data, min(MaxText, left), budget)
		budget -= now().Sub(start) - waited
		if err != nil {
			ctxEr = err
			return false
		}
		res.Status, res.Text = t.status, t.text
		res.prepare(min(MaxText, left))
		left -= len(res.Text)
		out = append(out, res)
		return len(out) < MaxAttachments
	})
	if ctxEr != nil {
		return nil, ctxEr
	}
	if readErr != nil {
		return out, &MessageReadError{Last: last, LastComplete: lastDone, Err: readErr}
	}
	return out, nil
}

// WarmOCR compiles the OCR module now instead of on the first scan.
func (e *Extractor) WarmOCR() error { return e.ocr.warm() }

// ocrPDF recognises one PDF within min(ocrDocTimeout, budget) of work and
// returns how long it waited for its turns.
func (e *Extractor) ocrPDF(ctx context.Context, data []byte, maxText int, budget time.Duration) (pdfText, time.Duration, error) {
	waited, err := takeOCRSlot(ctx)
	if err != nil {
		return pdfText{}, waited, err
	}
	defer releaseOCRSlot()
	o := e.ocr
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.compile(); err != nil {
		if !o.errLogged {
			o.errLogged = true
			o.logger.Error("attachment text: cannot compile the OCR module; scans are not recognised until a restart", "err", err)
		}
		return pdfText{}, waited, fmt.Errorf("%w: %w", ErrOCRUnavailable, err)
	}
	// Unmap only after the instance is gone and Kill has returned.
	defer func() {
		o.alloc.release()
		o.peak.Store(o.alloc.peakAndReset())
	}()
	d := &ocrDoc{e: e, ctx: ctx, data: data, maxText: maxText, budget: min(ocrDocTimeout, budget)}
	t, w, err := d.recognize()
	return t, waited + w, err
}

// ocrDoc is the recognition of one PDF.
type ocrDoc struct {
	e       *Extractor
	ctx     context.Context
	data    []byte
	maxText int
	budget  time.Duration // work time for the document
	worked  time.Duration
	waited  time.Duration
	inst    *ocrInstance
}

// left is the work time the document has left.
func (d *ocrDoc) left() time.Duration { return d.budget - d.worked }

// step returns a context for the next step that ends when the document's
// time is up.
func (d *ocrDoc) step() (context.Context, context.CancelFunc) {
	return context.WithTimeout(d.ctx, d.left())
}

func (d *ocrDoc) recognize() (pdfText, time.Duration, error) {
	o := d.e.ocr
	defer func() {
		if d.inst != nil {
			d.inst.discard()
		}
	}()
	var (
		b         strings.Builder
		truncated bool
		ended     Status // set when the PDF ended early
		count     = -1
	)
	for i := 0; count < 0 || i < count; i++ {
		if i >= maxOCRPages {
			truncated = true
			break
		}
		if d.left() <= 0 {
			ended = StatusTimeout
			break
		}
		start := now()
		pg, n, w, err := d.e.pdf.renderPage(d.ctx, d.data, i, o.pixelCap(), min(pdfTimeout, d.left()))
		d.waited += w
		d.worked += now().Sub(start) - w
		if n > 0 {
			count = n
		}
		switch {
		case errors.Is(err, ErrUnavailable), errors.Is(err, ErrBusy):
			return pdfText{}, d.waited, err
		case err != nil && d.ctx.Err() != nil && !isDeadline(d.ctx.Err()):
			return pdfText{}, d.waited, d.ctx.Err()
		case errors.Is(err, errNoSuchPage):
			count = i
			continue
		case errors.Is(err, errPageBroken):
			if count < 0 {
				count = i + 1 // unknown count: stop after this page
			}
			continue
		case err != nil:
			// Timeout, out of memory or an unreadable document.
			ended = StatusFailed
			if errors.Is(err, errKilled) {
				ended = StatusTimeout
			}
		}
		if ended == "" && d.left() <= 0 {
			// The render used the time up: do not start the recognition.
			ended = StatusTimeout
		}
		if ended != "" {
			break
		}
		if o.hooks.rendered != nil {
			o.hooks.rendered(pg)
		}
		text, err := d.page(i, pg)
		switch {
		case err != nil && d.ctx.Err() != nil && !isDeadline(d.ctx.Err()):
			return pdfText{}, d.waited, d.ctx.Err()
		case errors.Is(err, errKilled):
			ended = StatusTimeout
		case err != nil:
			var code *ocrCodeError
			if errors.As(err, &code) && code.code != ocrNoMemory {
				continue // this page only
			}
			ended = StatusFailed // a trap, or out of memory
		}
		if ended != "" {
			break
		}
		if strings.TrimSpace(text) != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(strings.TrimRight(text, "\n"))
		}
		if b.Len() > d.maxText {
			truncated = true
			break
		}
	}
	text := normalizePDFText(b.String())
	if len(text) > d.maxText {
		text, truncated = truncateText(text, d.maxText), true
	}
	switch {
	case strings.TrimSpace(text) == "" && ended != "":
		return pdfText{status: ended}, d.waited, nil
	case strings.TrimSpace(text) == "":
		return pdfText{status: StatusNoText}, d.waited, nil
	case truncated || ended != "":
		return pdfText{text: text, status: StatusTruncated}, d.waited, nil
	}
	return pdfText{text: text, status: StatusOK}, d.waited, nil
}

// page recognises one rendered page, creating the document's instance on
// the first page. errKilled means a deadline or ctx ended it.
func (d *ocrDoc) page(i int, pg grayPage) (string, error) {
	o := d.e.ocr
	start := now()
	defer func() { d.worked += now().Sub(start) }()
	sctx, cancel := d.step()
	defer cancel()
	if d.inst == nil {
		inst, err := o.newInstance(sctx)
		if err != nil {
			return "", err
		}
		d.inst = inst
	}
	newPageCtx := o.hooks.pageCtx
	if newPageCtx == nil {
		newPageCtx = func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(parent, ocrPageTimeout)
		}
	}
	pctx, pcancel := newPageCtx(sctx)
	defer pcancel()
	var text string
	err := o.run(pctx, d.inst, i, func(ctx context.Context) error {
		var err error
		text, err = d.inst.recognize(ctx, pg)
		return err
	})
	return text, err
}
