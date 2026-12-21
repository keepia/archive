package attachtext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	tesseract "github.com/pklnx/tesseract-wasm"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/sys"

	"github.com/pklnx/archivum/internal/attachtext/pdftest"
	"github.com/pklnx/archivum/internal/testwait"
)

// scanLines is a page of a German and English letter.
const scanLines = "Rechnungsbetrag: 1.234,56 EUR\nPrüfung der Unterlagen bis Freitag\nPlease pay this invoice within 14 days."

// ocrMessage OCRs a message with the given attachments, all parts wanted.
func ocrMessage(t *testing.T, e *Extractor, ctx context.Context, maxText int, parts ...part) ([]Result, error) {
	t.Helper()
	idx := make([]int, 0, len(parts)+1)
	for i := range len(parts) + 1 {
		idx = append(idx, i)
	}
	return e.OCR(ctx, strings.NewReader(message(parts...)), idx, maxText)
}

func TestOCRScan(t *testing.T) {
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText, attach("application/pdf", "scan.pdf", pdftest.Scan(scanLines)))
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Status != StatusOK || !res[0].PDF || res[0].Part != 0 || res[0].Filename != "scan.pdf" {
		t.Fatalf("got %+v", res)
	}
	for _, w := range []string{"Rechnungsbetrag", "Prüfung", "invoice"} {
		if !strings.Contains(res[0].Text, w) {
			t.Errorf("no %q in %q", w, res[0].Text)
		}
	}
	t.Logf("text %q, linear memory %d MiB", res[0].Text, shared.ocr.peak.Load()>>20)
}

// setOCRHooks installs OCR hooks on the shared engine for one test.
func setOCRHooks(t *testing.T, h ocrHooks) {
	t.Helper()
	shared.ocr.hooks = h
	t.Cleanup(func() { shared.ocr.hooks = ocrHooks{} })
}

// ocrHealthy checks that the engine still recognises a scan.
func ocrHealthy(t *testing.T) {
	t.Helper()
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText, attach("application/pdf", "next.pdf", pdftest.Scan("Rechnungsbetrag")))
	if err != nil || len(res) != 1 || res[0].Status != StatusOK || !strings.Contains(res[0].Text, "Rechnungsbetrag") {
		t.Fatalf("next document: %+v, %v", res, err)
	}
}

// waitKilled waits until the killed signal taken before fires.
func waitKilled(t *testing.T, wait <-chan struct{}) {
	t.Helper()
	select {
	case <-wait:
	case <-time.After(testwait.Limit(t)):
		t.Error("Kill did not return")
	}
}

// capSide is the side of the largest square page within the production
// pixel cap that renders pixel for pixel (a multiple of 25 px, a whole
// number of hundredths of a point; see pdftest.ScanDPI).
func capSide() int { return min(ocrMaxSide, int(math.Sqrt(ocrMaxPixels))/25*25) }

// A huge page is scaled down to the pixel cap before the bitmap exists.
func TestOCRPixelCap(t *testing.T) {
	var w, h int
	setOCRHooks(t, ocrHooks{rendered: func(pg grayPage) { w, h = pg.w, pg.h }})
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText, attach("application/pdf", "huge.pdf", pdftest.HugePage()))
	if err != nil || len(res) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	if w == 0 || w*h > ocrMaxPixels || w > ocrMaxSide || h > ocrMaxSide {
		t.Fatalf("rendered %dx%d (%d px), cap %d px and %d px per side", w, h, w*h, ocrMaxPixels, ocrMaxSide)
	}
	// A square page uses the whole cap.
	if side := int(math.Sqrt(ocrMaxPixels)); w < side-1 || h < side-1 {
		t.Errorf("rendered %dx%d, want about %dx%d", w, h, side, side)
	}
}

// Image bombs are bounded by PDFium's memory limit while a page renders:
// an image of 5,000 x 5,000 gray pixels (25 MB) from a Flate bomb (1 GiB
// of the byte 0x20 inflated) is decoded close to the limit, and one of
// 16,000 x 16,000 (256 MB) does not fit and is left out of the page,
// which stays white. Neither traps, and the next document works.
func TestOCRImageBomb(t *testing.T) {
	for _, c := range []struct {
		side int
		gray bool // the page shows the image
	}{{5000, true}, {16000, false}} {
		var (
			pdfPeak  uint64
			gray     int
			rendered bool
		)
		setOCRHooks(t, ocrHooks{rendered: func(pg grayPage) {
			rendered = true
			pdfPeak = shared.pdf.peak.Load()
			for _, v := range pg.pix {
				if v >= 0x10 && v <= 0x30 {
					gray++
				}
			}
			gray = gray * 100 / max(len(pg.pix), 1)
		}})
		res, err := ocrMessage(t, shared, context.Background(), MaxMessageText, attach("application/pdf", "bomb.pdf", pdftest.ImageBomb(c.side, 1<<30)))
		if err != nil || len(res) != 1 || res[0].Status != StatusNoText || !rendered {
			t.Fatalf("%d px: %+v, %v, rendered %v", c.side, res, err, rendered)
		}
		if pdfPeak == 0 || pdfPeak > pdfMemoryLimit {
			t.Errorf("%d px: PDFium linear memory peak %d, limit %d", c.side, pdfPeak, pdfMemoryLimit)
		}
		if c.gray != (gray > 90) {
			t.Errorf("%d px: %d %% of the page is the bomb's gray", c.side, gray)
		}
		t.Logf("%d px: PDFium peak %.1f MiB, %d %% gray", c.side, float64(pdfPeak)/(1<<20), gray)
	}
	shared.ocr.hooks = ocrHooks{}
	ocrHealthy(t)
}

// A page deadline that passes while a noise page is recognised kills the
// instance (the page's context, not the job's, ends): no text, and the
// next document works. The deadline passes at the progress import, which
// then waits until Kill has returned.
func TestOCRPageDeadline(t *testing.T) {
	var (
		killed testwait.Signal
		kills  atomic.Int32
		calls  int
		page   *deadlineCtx
	)
	setOCRHooks(t, ocrHooks{
		pageCtx: func(context.Context) (context.Context, context.CancelFunc) {
			page = newDeadlineCtx()
			return page, func() {}
		},
		progress: func(int) {
			calls++
			if calls != 1 {
				return
			}
			wait := killed.C()
			page.expire()
			waitKilled(t, wait)
		},
		killed: func() { kills.Add(1); killed.Notify() },
	})
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText, attach("application/pdf", "noise.pdf", pdftest.Noise(1000, 1000)))
	if err != nil || len(res) != 1 || res[0].Status != StatusTimeout || res[0].Text != "" {
		t.Fatalf("got %+v, %v", res, err)
	}
	if kills.Load() != 1 || calls != 1 {
		t.Errorf("%d kills, %d progress calls", kills.Load(), calls)
	}
	shared.ocr.hooks = ocrHooks{}
	ocrHealthy(t)
}

// Cancelling the job's context during a recognition kills the instance:
// the call's own context has no deadline and no cancel, so only the
// watcher ends it. The result is ctx's error and no Result.
func TestOCRKillDuringRecognition(t *testing.T) {
	var (
		killed testwait.Signal
		kills  atomic.Int32
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setOCRHooks(t, ocrHooks{
		progress: func(int) {
			if ctx.Err() != nil {
				t.Error("progress after the cancel")
				return
			}
			wait := killed.C()
			cancel()
			waitKilled(t, wait)
		},
		killed: func() { kills.Add(1); killed.Notify() },
	})
	res, err := ocrMessage(t, shared, ctx, MaxMessageText, attach("application/pdf", "scan.pdf", pdftest.Scan(scanLines)))
	if !errors.Is(err, context.Canceled) || res != nil {
		t.Fatalf("got %+v, %v", res, err)
	}
	if kills.Load() != 1 {
		t.Errorf("%d kills", kills.Load())
	}
	shared.ocr.hooks = ocrHooks{}
	ocrHealthy(t)
}

// A shutdown (the job's context cancelled) during a recognition returns
// ctx's error, not a status. The instance's memory is given back exactly
// once and unmapped only after the call has returned.
func TestOCRShutdownKills(t *testing.T) {
	var (
		mu     sync.Mutex
		events []string
		killed testwait.Signal
	)
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	alloc := shared.ocr.alloc
	alloc.hooks = allocHooks{free: func() { record("free") }, unmap: func() { record("unmap") }}
	t.Cleanup(func() { alloc.hooks = allocHooks{} })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setOCRHooks(t, ocrHooks{
		progress: func(int) {
			wait := killed.C()
			cancel()
			waitKilled(t, wait)
			record("call running")
		},
		killed: func() { record("killed"); killed.Notify() },
	})
	res, err := ocrMessage(t, shared, ctx, MaxMessageText, attach("application/pdf", "scan.pdf", pdftest.Scan(scanLines)))
	if !errors.Is(err, context.Canceled) || len(res) != 0 {
		t.Fatalf("got %+v, %v", res, err)
	}
	mu.Lock()
	got := strings.Join(events, ",")
	mu.Unlock()
	if got != "free,killed,call running,unmap" && got != "killed,call running,free,unmap" {
		t.Errorf("events %s", got)
	}
	alloc.hooks = allocHooks{}
	shared.ocr.hooks = ocrHooks{}
	ocrHealthy(t)
}

// A kill interrupts WebAssembly code that runs outside the progress
// import: the running ocr_recognize stops at once with a sys.ExitError,
// without growing its memory or calling the progress import again. Only
// WithCloseOnContextDone(true) gives that; without it the call runs to its
// end (calling the progress import for each word) and only then returns
// the sys.ExitError. The kill is sent while the module grows its memory
// at the start of the recognition of a scanned page;
// the grow waits until Kill has returned, so that it does not race
// wazero's close.
func TestOCRKillInterruptsRunningCode(t *testing.T) {
	o := shared.ocr
	if _, err := takeOCRSlot(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer releaseOCRSlot()
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.compile(); err != nil {
		t.Fatal(err)
	}
	defer o.alloc.release()
	inst, err := o.newInstance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer inst.discard()
	img := pdftest.ScanImage(strings.Repeat(scanLines+"\n", 12)) // large enough to grow the memory
	pg := grayPage{pix: img.Pix, w: img.Rect.Dx(), h: img.Rect.Dy()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		armed  atomic.Bool
		after  atomic.Bool // the kill has returned
		late   atomic.Int32
		killed testwait.Signal
		kills  atomic.Int32
	)
	o.hooks = ocrHooks{
		progress: func(int) {
			if after.Load() {
				late.Add(1)
			}
			armed.Store(true) // ocr_recognize has started
		},
		killed: func() { kills.Add(1); killed.Notify() },
	}
	o.alloc.hooks = allocHooks{grow: func() {
		if after.Load() {
			late.Add(1)
		}
		if !armed.CompareAndSwap(true, false) {
			return
		}
		wait := killed.C()
		cancel()
		waitKilled(t, wait)
		after.Store(true)
	}}
	t.Cleanup(func() { o.alloc.hooks = allocHooks{}; o.hooks = ocrHooks{} })
	var callErr error
	err = o.run(ctx, inst, 0, func(ctx context.Context) error {
		_, callErr = inst.recognize(ctx, pg)
		return callErr
	})
	if !errors.Is(err, errKilled) || kills.Load() != 1 || !inst.dead {
		t.Fatalf("run: %v, %d kills, dead %v", err, kills.Load(), inst.dead)
	}
	if armed.Load() {
		t.Fatal("the page was recognised without growing the memory")
	}
	// Interrupted, not run to its end: no memory growth and no progress
	// call after the kill.
	if n := late.Load(); n != 0 {
		t.Errorf("%d memory grows or progress calls after the kill", n)
	}
	var exit *sys.ExitError
	if !errors.As(callErr, &exit) {
		t.Fatalf("the running call ended with %v (%T), want a sys.ExitError", callErr, callErr)
	}
}

// A page kill ends the PDF: the earlier pages' text is kept (truncated),
// the later pages are not recognised, and the message's next PDF gets a
// fresh instance (decision 17b).
func TestOCRPageKillKeepsEarlierPages(t *testing.T) {
	var (
		killed    testwait.Signal
		instances atomic.Int32
		page      *deadlineCtx
		pageIdx   = -1
	)
	setOCRHooks(t, ocrHooks{
		instance: func() { instances.Add(1) },
		pageCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
			page = newDeadlineCtx()
			return page, func() {}
		},
		progress: func(i int) {
			if i != 1 || pageIdx == 1 {
				return
			}
			pageIdx = i
			wait := killed.C()
			page.expire()
			waitKilled(t, wait)
		},
		killed: func() { killed.Notify() },
	})
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText,
		attach("application/pdf", "three.pdf", pdftest.Scan("Apfelbaum Seite eins", "Birnbaum Seite zwei", "Kirschbaum Seite drei")),
		attach("application/pdf", "second.pdf", pdftest.Scan("Rechnungsbetrag")))
	if err != nil || len(res) != 2 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if res[0].Status != StatusTruncated || !strings.Contains(res[0].Text, "Apfelbaum") ||
		strings.Contains(res[0].Text, "Birnbaum") || strings.Contains(res[0].Text, "Kirschbaum") {
		t.Errorf("first PDF: %+v", res[0])
	}
	if res[1].Status != StatusOK || !strings.Contains(res[1].Text, "Rechnungsbetrag") {
		t.Errorf("second PDF: %+v", res[1])
	}
	if instances.Load() != 2 {
		t.Errorf("%d instances, want one per PDF", instances.Load())
	}
}

// A page that traps at the memory limit ends the PDF like a kill: a 2-px
// checkerboard needs far more memory than a lowered limit allows. The
// trapped instance is not called again; the next PDF gets a fresh one.
func TestOCRMemoryTrapEndsPDF(t *testing.T) {
	e := New(nil)
	t.Cleanup(func() { _ = e.Close() })
	e.ocr.limit = 64 << 20
	var instances atomic.Int32
	e.ocr.hooks = ocrHooks{instance: func() { instances.Add(1) }}
	mixed := pdftest.Images(pdftest.ScanImage("Apfelbaum Seite eins"), pdftest.CheckerboardImage(1500, 1500, 2), pdftest.ScanImage("Kirschbaum Seite drei"))
	res, err := ocrMessage(t, e, context.Background(), MaxMessageText,
		attach("application/pdf", "mixed.pdf", mixed),
		attach("application/pdf", "second.pdf", pdftest.Scan("Rechnungsbetrag")))
	if err != nil || len(res) != 2 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if res[0].Status != StatusTruncated || !strings.Contains(res[0].Text, "Apfelbaum") || strings.Contains(res[0].Text, "Kirschbaum") {
		t.Errorf("first PDF: %+v", res[0])
	}
	if res[1].Status != StatusOK || !strings.Contains(res[1].Text, "Rechnungsbetrag") {
		t.Errorf("second PDF: %+v", res[1])
	}
	if instances.Load() != 2 {
		t.Errorf("%d instances, want one per PDF", instances.Load())
	}
	// The checkerboard alone: nothing recognised, and the memory went to
	// the limit.
	res, err = ocrMessage(t, e, context.Background(), MaxMessageText, attach("application/pdf", "check.pdf", pdftest.Checkerboard(1500, 1500, 2)))
	if err != nil || len(res) != 1 || res[0].Status != StatusFailed {
		t.Fatalf("checkerboard: %+v, %v", res, err)
	}
	if peak := e.ocr.peak.Load(); peak < 60<<20 || peak > 64<<20 {
		t.Errorf("linear memory peak %d, limit %d", peak, 64<<20)
	}
}

// The worst pages measured fit the production memory limit at the pixel
// cap: 2-px and 3-px checkerboards are recognised without a trap.
func TestOCRWorstPagesFitMemoryLimit(t *testing.T) {
	// No page deadline: a slow machine must not turn the memory check into
	// a timeout.
	setOCRHooks(t, ocrHooks{pageCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
		return context.WithCancel(parent)
	}})
	side := capSide()
	for _, n := range []int{2, 3} {
		res, err := ocrMessage(t, shared, context.Background(), MaxMessageText,
			attach("application/pdf", "check.pdf", pdftest.Checkerboard(side, side, n)))
		if err != nil || len(res) != 1 {
			t.Fatalf("%d px: %+v, %v", n, res, err)
		}
		peak := shared.ocr.peak.Load()
		wantStatus(t, fmt.Sprintf("%d-px checkerboard", n), res[0], StatusNoText, StatusOK, StatusTruncated)
		if peak == 0 || peak > ocrMemoryLimit*9/10 {
			t.Errorf("%d px: linear memory peak %.1f MiB, limit %d MiB", n, float64(peak)/(1<<20), ocrMemoryLimit>>20)
		}
		t.Logf("%d-px checkerboard %dx%d: %s, linear memory %.1f MiB", n, side, side, res[0].Status, float64(peak)/(1<<20))
	}
}

// The module has no file system and no environment, and imports nothing
// outside the allow-list. The same probes see a mounted directory and an
// environment entry, so a zero means "sandboxed", not "broken".
func TestOCRSandbox(t *testing.T) {
	hostFile := filepath.Join(t.TempDir(), "host.txt")
	if err := os.WriteFile(hostFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := shared.ocr
	if _, err := takeOCRSlot(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer releaseOCRSlot()
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.compile(); err != nil {
		t.Fatal(err)
	}
	probe := func(fs wazero.FSConfig, env []string, path string) [3]int32 {
		t.Helper()
		o.fs, o.env = fs, env
		defer func() { o.fs, o.env = nil, nil }()
		defer o.alloc.release()
		inst, err := o.newInstance(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer inst.discard()
		var got [3]int32
		err = o.run(context.Background(), inst, -1, func(ctx context.Context) error {
			buf, err := inst.call(ctx, "ocr_probe_buf")
			if err != nil {
				return err
			}
			if !inst.mod.Memory().Write(uint32(buf), append([]byte(path), 0)) {
				return errors.New("probe buffer out of range")
			}
			for mode := range 3 {
				r, err := inst.call(ctx, "ocr_probe", uint64(mode))
				if err != nil {
					return err
				}
				got[mode] = int32(r)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := probe(nil, nil, hostFile); got != [3]int32{0, 0, 0} {
		t.Errorf("open(\"/\"), open(host file), environment entries: %v, want all 0", got)
	}
	if got := probe(wazero.NewFSConfig().WithDirMount(filepath.Dir(hostFile), "/"), []string{"PROBE", "1"}, "/host.txt"); got[0] != 1 || got[1] != 1 || got[2] < 1 {
		t.Errorf("control with a mount: %v", got)
	}
	allow := tesseract.Imports()
	// The module's own list, pinned here too, so that a module update that
	// adds an import fails until it is reviewed. The progress import's host
	// module comes from the module's constant.
	pinned := []string{
		tesseract.ImportModuleHost + ".progress",
		"wasi_snapshot_preview1.clock_time_get",
		"wasi_snapshot_preview1.environ_get",
		"wasi_snapshot_preview1.environ_sizes_get",
		"wasi_snapshot_preview1.fd_close",
		"wasi_snapshot_preview1.fd_fdstat_get",
		"wasi_snapshot_preview1.fd_fdstat_set_flags",
		"wasi_snapshot_preview1.fd_filestat_get",
		"wasi_snapshot_preview1.fd_prestat_dir_name",
		"wasi_snapshot_preview1.fd_prestat_get",
		"wasi_snapshot_preview1.fd_read",
		"wasi_snapshot_preview1.fd_readdir",
		"wasi_snapshot_preview1.fd_seek",
		"wasi_snapshot_preview1.fd_write",
		"wasi_snapshot_preview1.path_create_directory",
		"wasi_snapshot_preview1.path_filestat_get",
		"wasi_snapshot_preview1.path_open",
		"wasi_snapshot_preview1.path_readlink",
		"wasi_snapshot_preview1.path_remove_directory",
		"wasi_snapshot_preview1.path_unlink_file",
		"wasi_snapshot_preview1.poll_oneoff",
		"wasi_snapshot_preview1.proc_exit",
	}
	if !slices.Equal(slices.Sorted(slices.Values(allow)), pinned) {
		t.Errorf("the module's import list changed:\n%q\nwant\n%q", allow, pinned)
	}
	for _, f := range o.compiled.ImportedFunctions() {
		mod, name, _ := f.Import()
		if !slices.Contains(allow, mod+"."+name) {
			t.Errorf("the module imports %s.%s", mod, name)
		}
	}
	if err := checkImports(o.compiled); err != nil {
		t.Error(err)
	}
}

func TestOCRPageLimit(t *testing.T) {
	old := maxOCRPages
	maxOCRPages = 2
	t.Cleanup(func() { maxOCRPages = old })
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText,
		attach("application/pdf", "three.pdf", pdftest.Scan("Apfelbaum", "Birnbaum", "Kirschbaum")))
	if err != nil || len(res) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	if res[0].Status != StatusTruncated || !strings.Contains(res[0].Text, "Apfelbaum") || !strings.Contains(res[0].Text, "Birnbaum") || strings.Contains(res[0].Text, "Kirschbaum") {
		t.Errorf("got %+v", res[0])
	}
}

// The text is cut to what the message has left, not to MaxText.
func TestOCRTextLimit(t *testing.T) {
	res, err := ocrMessage(t, shared, context.Background(), 20, attach("application/pdf", "scan.pdf", pdftest.Scan(scanLines)))
	if err != nil || len(res) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	if res[0].Status != StatusTruncated || len(res[0].Text) > 20 || len(res[0].Text) < 12 || !utf8.ValidString(res[0].Text) {
		t.Errorf("got %+v", res[0])
	}
	// Nothing left: no PDF is tried.
	res, err = ocrMessage(t, shared, context.Background(), 0, attach("application/pdf", "scan.pdf", pdftest.Scan(scanLines)))
	if err != nil || len(res) != 0 {
		t.Errorf("no budget: %+v, %v", res, err)
	}
}

// The second PDF gets only what the first left of the message's text, and
// none once nothing is left (decision 14 of #23).
func TestOCRTextLimitAcrossPDFs(t *testing.T) {
	a := attach("application/pdf", "a.pdf", pdftest.Scan("Apfelbaum"))
	b := attach("application/pdf", "b.pdf", pdftest.Scan("Kirschbaum"))
	alone, err := ocrMessage(t, shared, context.Background(), MaxMessageText, a)
	if err != nil || len(alone) != 1 || alone[0].Status != StatusOK || alone[0].Text == "" {
		t.Fatalf("first PDF alone: %+v, %v", alone, err)
	}
	n := len(alone[0].Text)
	res, err := ocrMessage(t, shared, context.Background(), n+6, a, b)
	if err != nil || len(res) != 2 {
		t.Fatalf("6 bytes left: %+v, %v", res, err)
	}
	if res[0] != alone[0] {
		t.Errorf("first PDF: %+v, want %+v", res[0], alone[0])
	}
	if res[1].Status != StatusTruncated || res[1].Text == "" || len(res[1].Text) > 6 || !utf8.ValidString(res[1].Text) {
		t.Errorf("second PDF with 6 bytes left: %+v", res[1])
	}
	res, err = ocrMessage(t, shared, context.Background(), n, a, b)
	if err != nil || len(res) != 1 || res[0] != alone[0] {
		t.Errorf("nothing left for the second PDF: %+v, %v", res, err)
	}
}

// A PDF's work time (ocrDocTimeout) ends it once used up, whether by the
// recognition or by the render of a page; the earlier pages' text is kept
// and the next PDF still runs. The fake clock moves only inside a hook.
func TestOCRDocTimeout(t *testing.T) {
	long := attach("application/pdf", "long.pdf", pdftest.Scan("Apfelbaum", "Birnbaum"))
	next := attach("application/pdf", "next.pdf", pdftest.Scan("Kirschbaum"))
	check := func(t *testing.T, res []Result, err error, first ...Status) {
		t.Helper()
		if err != nil || len(res) != 2 {
			t.Fatalf("%+v, %v", res, err)
		}
		wantStatus(t, "long.pdf", res[0], first...)
		if strings.Contains(res[0].Text, "Birnbaum") {
			t.Errorf("long.pdf went on after its time: %+v", res[0])
		}
		if res[1].Status != StatusOK || !strings.Contains(res[1].Text, "Kirschbaum") {
			t.Errorf("next.pdf: %+v", res[1])
		}
	}
	t.Run("recognition", func(t *testing.T) {
		c := useFakeClock(t, messageTimeout)
		var once sync.Once
		setOCRHooks(t, ocrHooks{progress: func(page int) {
			if page == 0 {
				once.Do(func() { c.advance(ocrDocTimeout) })
			}
		}})
		res, err := ocrMessage(t, shared, context.Background(), MaxMessageText, long, next)
		check(t, res, err, StatusTruncated)
		if !strings.Contains(res[0].Text, "Apfelbaum") {
			t.Errorf("the first page's text is lost: %+v", res[0])
		}
	})
	t.Run("render", func(t *testing.T) {
		c := useFakeClock(t, messageTimeout)
		var once sync.Once
		shared.pdf.hooks.load = func() { once.Do(func() { c.advance(ocrDocTimeout) }) }
		t.Cleanup(func() { shared.pdf.hooks.load = nil })
		var instances atomic.Int32
		setOCRHooks(t, ocrHooks{instance: func() { instances.Add(1) }})
		res, err := ocrMessage(t, shared, context.Background(), MaxMessageText, long, next)
		// The render of the first page used the time up: its recognition
		// was not started, so only next.pdf created an instance.
		check(t, res, err, StatusTimeout)
		if n := instances.Load(); n != 1 {
			t.Errorf("%d instances, want 1 (next.pdf only)", n)
		}
	})
}

// The message's work time (ocrMessageTimeout) is shared by its PDFs: once
// used up, the next PDF gets no Result.
func TestOCRMessageTimeout(t *testing.T) {
	c := useFakeClock(t, messageTimeout)
	// Each of the first two PDFs uses a whole document's time, once, at
	// its first progress call (an instance is created per PDF).
	var calls atomic.Int32
	var armed atomic.Bool
	setOCRHooks(t, ocrHooks{
		instance: func() { armed.Store(calls.Add(1) <= 2) },
		progress: func(page int) {
			if page == 0 && armed.Swap(false) {
				c.advance(ocrDocTimeout)
			}
		},
	})
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText,
		attach("application/pdf", "a.pdf", pdftest.Scan("Apfelbaum")),
		attach("application/pdf", "b.pdf", pdftest.Scan("Birnbaum")),
		attach("application/pdf", "c.pdf", pdftest.Scan("Kirschbaum")))
	if err != nil || len(res) != 2 {
		t.Fatalf("want two Results: %+v, %v", res, err)
	}
	for i, w := range []string{"Apfelbaum", "Birnbaum"} {
		if res[i].Status != StatusOK || !strings.Contains(res[i].Text, w) {
			t.Errorf("PDF %d: %+v", i, res[i])
		}
	}
}

// A page whose text is longer than maxOCRResult is dropped without reading
// it; the other pages are kept and the instance stays usable.
func TestOCRResultBound(t *testing.T) {
	old := maxOCRResult
	maxOCRResult = 30
	t.Cleanup(func() { maxOCRResult = old })
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText,
		attach("application/pdf", "scan.pdf", pdftest.Scan(scanLines, "Apfelbaum")))
	if err != nil || len(res) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	if res[0].Status != StatusOK || !strings.Contains(res[0].Text, "Apfelbaum") || strings.Contains(res[0].Text, "Rechnungsbetrag") {
		t.Errorf("got %+v", res[0])
	}
}

// While a page is recognised, the PDF slot is free: a text PDF is read.
func TestOCRReleasesPDFSlot(t *testing.T) {
	var once sync.Once
	setOCRHooks(t, ocrHooks{progress: func(int) {
		once.Do(func() {
			done := make(chan Result, 1)
			go func() {
				r, _ := shared.PDF(context.Background(), pdftest.Text("während der Erkennung"))
				done <- r
			}()
			select {
			case r := <-done:
				if r.Status != StatusOK {
					t.Errorf("text PDF: %+v", r)
				}
			case <-time.After(testwait.Limit(t)):
				t.Error("the text PDF waited for the recognition")
			}
		})
	}})
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText, attach("application/pdf", "scan.pdf", pdftest.Scan("Rechnungsbetrag")))
	if err != nil || len(res) != 1 || res[0].Status != StatusOK {
		t.Fatalf("%+v, %v", res, err)
	}
}

// A second recognition in the process waits for the first, also from
// another Extractor.
func TestOCROneAtATimePerProcess(t *testing.T) {
	var (
		waiting testwait.Signal
		once    sync.Once
		second  = make(chan error, 1)
	)
	other := New(nil)
	t.Cleanup(func() { _ = other.Close() })
	onOCRWait = func() { waiting.Notify() }
	t.Cleanup(func() { onOCRWait = nil })
	setOCRHooks(t, ocrHooks{progress: func(int) {
		once.Do(func() {
			wait := waiting.C()
			go func() {
				_, err := ocrMessage(t, other, context.Background(), MaxMessageText, attach("application/pdf", "b.pdf", pdftest.Scan("zweite")))
				second <- err
			}()
			select {
			case <-wait:
			case <-time.After(testwait.Limit(t)):
				t.Error("the second recognition did not wait")
			}
		})
	}})
	if _, err := ocrMessage(t, shared, context.Background(), MaxMessageText, attach("application/pdf", "a.pdf", pdftest.Scan("erste"))); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
}

// countHandler counts log records.
type countHandler struct {
	slog.Handler
	n *atomic.Int32
}

func (h countHandler) Handle(context.Context, slog.Record) error { h.n.Add(1); return nil }
func (h countHandler) Enabled(context.Context, slog.Level) bool  { return true }

func TestOCRCompileFailureCached(t *testing.T) {
	var logged, compiles atomic.Int32
	e := New(slog.New(countHandler{Handler: slog.DiscardHandler, n: &logged}))
	t.Cleanup(func() { _ = e.Close() })
	e.ocr.hooks.compile = func() error { compiles.Add(1); return errors.New("injected") }
	for i := range 2 {
		_, err := ocrMessage(t, e, context.Background(), MaxMessageText, attach("application/pdf", "scan.pdf", pdftest.Scan("x")))
		if !errors.Is(err, ErrOCRUnavailable) {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if logged.Load() != 1 || compiles.Load() != 1 {
		t.Errorf("logged %d times, compiled %d times", logged.Load(), compiles.Load())
	}
	if err := e.WarmOCR(); err == nil {
		t.Error("WarmOCR after a failed compile")
	}
}

func TestOCRMmapFailure(t *testing.T) {
	alloc := shared.ocr.alloc
	orig := alloc.mmap
	alloc.mmap = func(int) ([]byte, error) { return nil, errors.New("injected: cannot allocate memory") }
	t.Cleanup(func() { alloc.mmap = orig })
	res, err := ocrMessage(t, shared, context.Background(), MaxMessageText, attach("application/pdf", "scan.pdf", pdftest.Scan("x")))
	if err != nil || len(res) != 1 || res[0].Status != StatusFailed {
		t.Fatalf("%+v, %v", res, err)
	}
	alloc.mmap = orig
	ocrHealthy(t)
}

// Only listed PDF parts get a Result: not a text file, not a file named
// .pdf that is not one, not a scan that is not listed.
func TestOCRSkipsNonPDFParts(t *testing.T) {
	raw := message(
		attach("text/plain", "empty.txt", []byte(" ")),
		attach("application/octet-stream", "fake.pdf", []byte("not a pdf")),
		attach("application/pdf", "listed.pdf", pdftest.Scan("Rechnungsbetrag")),
		attach("application/pdf", "unlisted.pdf", pdftest.Scan("Prüfung")),
	)
	res, err := shared.OCR(context.Background(), strings.NewReader(raw), []int{0, 1, 2}, MaxMessageText)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Part != 2 || res[0].Filename != "listed.pdf" || res[0].Status != StatusOK {
		t.Errorf("got %+v", res)
	}
}

// Message marks the Results of PDFs, so that a no_text PDF can be told
// from an empty text file.
func TestMessageMarksPDFs(t *testing.T) {
	got := extractMessage(t, message(
		attach("application/pdf", "scan.pdf", pdftest.Scan("x")),
		attach("text/plain", "empty.txt", []byte(" ")),
		attach("application/pdf", "text.pdf", pdftest.Text("words")),
	))
	if len(got) != 3 || got[0].Status != StatusNoText || !got[0].PDF || got[1].Status != StatusNoText || got[1].PDF || !got[2].PDF {
		t.Errorf("got %+v", got)
	}
}

// A message that cannot be read to its end (pklnx/archivum#163): the PDFs
// before the break keep their Results, and the error wraps ErrMessageRead,
// so that the parts after it are not taken as tried; the part it broke in
// is not reached. Counter-proofs: the read error ignored: no error;
// lastDone set without checking the part's error: part 1 counts as
// reached.
func TestOCRMessageReadError(t *testing.T) {
	raw := message(
		attach("application/pdf", "first.pdf", pdftest.Scan("Rechnungsbetrag")),
		attach("application/pdf", "second.pdf", pdftest.Scan("Prüfung")),
	)
	// The break comes in the second attachment's body.
	second := strings.LastIndex(raw[:strings.Index(raw, "second.pdf")], "--b\r\n")
	broken := errors.New("disk read error")
	r := io.MultiReader(strings.NewReader(raw[:second+200]), iotest.ErrReader(broken))
	res, err := shared.OCR(context.Background(), r, []int{0, 1}, MaxMessageText)
	if !errors.Is(err, ErrMessageRead) || !strings.Contains(err.Error(), broken.Error()) {
		t.Fatalf("error %v", err)
	}
	if len(res) != 1 || res[0].Part != 0 || res[0].Status != StatusOK || !strings.Contains(res[0].Text, "Rechnungsbetrag") {
		t.Errorf("got %+v", res)
	}
	// The first part was read whole, the second broke off.
	var mre *MessageReadError
	if !errors.As(err, &mre) || !mre.Reached(0) || mre.Reached(1) || mre.Reached(2) {
		t.Errorf("reached: %+v", mre)
	}
}

// TestOCRMissingFinalBoundary (review of pklnx/archivum#192): a message
// cut off in its last attachment, after a whole scan, reports the scan as
// reached and the cut part as not. Counter-proof: Reached without the
// LastComplete condition (part == Last always reached): the cut part
// counts as reached and the test fails.
func TestOCRMissingFinalBoundary(t *testing.T) {
	raw := message(
		attach("application/pdf", "scan.pdf", pdftest.Scan("Rechnungsbetrag")),
		attach("application/pdf", "cut.pdf", pdftest.Scan("Prüfung")),
	)
	// No final boundary: the message ends inside the second PDF's body.
	cut := strings.LastIndex(raw[:strings.Index(raw, "cut.pdf")], "--b\r\n")
	res, err := shared.OCR(context.Background(), strings.NewReader(raw[:cut+400]), []int{0}, MaxMessageText)
	var mre *MessageReadError
	if !errors.As(err, &mre) || !errors.Is(err, ErrMessageRead) {
		t.Fatalf("error %v", err)
	}
	if !mre.Reached(0) || mre.Reached(1) {
		t.Errorf("reached: %+v", mre)
	}
	if len(res) != 1 || res[0].Part != 0 || !strings.Contains(res[0].Text, "Rechnungsbetrag") {
		t.Errorf("got %+v", res)
	}
}
