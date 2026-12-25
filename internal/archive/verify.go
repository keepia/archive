package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/pklnx/archivum/internal/blobcrypt"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/store"
)

// StaleTempAge is how long a file in tmp/ must be untouched before verify
// reports it as left by an unfinished write. A younger one may belong to a
// write in progress: the SMTP receiver writes its files outside the blob
// lock and takes the lock only to commit.
const StaleTempAge = time.Hour

// Kinds of verify findings.
const (
	FindingMissing    = "missing"    // a messages row without its file
	FindingCorrupt    = "corrupt"    // the file's hash or size differs from the row
	FindingBadPath    = "bad-path"   // stored_path is not where the hash says
	FindingOrphan     = "orphan"     // a blob file without a messages row
	FindingStaleTemp  = "stale-temp" // a file left in tmp/ by an unfinished write
	FindingUnexpected = "unexpected" // anything else in messages/ or tmp/
	FindingIOError    = "io-error"   // a file that could not be checked
	// FindingPlaintext is a plaintext file (.eml) of a message while
	// encryption at rest is on (#392, part 2), also next to its encrypted
	// file. While an encryption is still in progress such files are only
	// counted (VerifyResult.Plaintext).
	FindingPlaintext = "plaintext"
	// FindingDeleted is the file of a message deleted (by retention or an
	// account purge) that is not scheduled for removal (#55, #155). Files waiting out their grace
	// period are no finding.
	FindingDeleted = "deleted"
	// FindingSharedRow is a message row that keeps message stores from
	// being apart (#35, part 3; store.StoreSharing): a location of another
	// customer group on a store's row or a holding that does not match the
	// locations (never legitimate), or work of the storage split or a
	// separation left over when neither is queued or running, such as a
	// row skipped because its file is missing or damaged (restore it and
	// run ./archivum storage split). While they are queued or running, their open
	// work is a note.
	FindingSharedRow = "shared-row"
	// Content encryption (#22, part 3a; store.CheckContent):
	// FindingPlaintextContent is a plaintext row, attachment text or
	// envelope in the store of an account whose content encryption is on;
	// FindingSealedUnreadable a sealed value that does not open under its
	// key and binding; FindingContentKey a sealed value under a content key
	// that is not live.
	FindingPlaintextContent = store.ContentPlaintext
	FindingSealedUnreadable = store.ContentUnreadable
	FindingContentKey       = store.ContentKeyGone
)

// Finding is one problem verify found.
type Finding struct {
	Kind   string
	SHA256 string
	// Store is the message store of the copy (#35), for findings about
	// a row or a message file.
	Store  int64
	Path   string // relative to the data directory
	Size   int64
	Detail string
	// Places tells owners what to restore, for missing and corrupt files.
	Places []store.MessagePlace
}

// VerifyOptions configures Verify.
type VerifyOptions struct {
	Jobs        int           // parallel hashing, 1 to 16 (default 4)
	LockTimeout time.Duration // how long to wait for the blob lock (default 1 minute)
	// FixOrphans moves orphans and stale temp files to orphans/<time>/ in
	// the data directory, after reporting them.
	FixOrphans bool
	// Attest, if set, checks the attestations first (CheckAttestations);
	// its OnFinding and Now are taken from these options.
	Attest    *AttestCheckOptions
	OnFinding func(Finding)
	Progress  func(checked int) // every 10,000 messages
	// Encryption is the state of encryption at rest (store.BlobOff,
	// store.BlobOn or a transitional state): with on, a plaintext file is
	// a finding; while encrypting it is counted.
	Encryption string
	// KeyMissing, if set, is why encrypted files cannot be read: Verify
	// checks the attestations (database only) and then fails with it.
	KeyMissing error
	Logger     *slog.Logger
	Now        func() time.Time

	beforeMove func() // for tests: runs between the check and the move
}

// VerifyResult summarizes a verify run.
type VerifyResult struct {
	Checked        int            // messages rows checked
	Findings       map[string]int // count per kind
	OrphansSkipped bool           // the blob lock was busy, no orphan check
	Moved          int            // files moved by FixOrphans
	MovedBytes     int64
	MovedTo        string   // the directory they went to, relative to the data directory
	OldOrphanDirs  []string // orphans/ directories from earlier runs
	// PendingRemovals counts files of deleted messages waiting out their
	// grace period; Scheduled those FixOrphans scheduled for removal.
	PendingRemovals int
	Scheduled       int
	// Attestations is the number of attestations checked.
	Attestations int
	// AttestationsUnchecked: attestations exist but no trusted key, so
	// their signatures were not checked.
	AttestationsUnchecked bool
	Notes                 []string // from the attestation check and the storage split
	// Plaintext counts plaintext message files while encryption is in
	// progress (state encrypting); they are no finding then.
	Plaintext int
}

// Problems is the number of findings, without I/O errors.
func (r *VerifyResult) Problems() int {
	n := 0
	for k, c := range r.Findings {
		if k != FindingIOError {
			n += c
		}
	}
	return n
}

// Complete reports whether every file was checked.
func (r *VerifyResult) Complete() bool {
	return !r.OrphansSkipped && !r.AttestationsUnchecked && r.Findings[FindingIOError] == 0
}

// verifyPage is the number of rows, and of files, verify checks per page.
// A variable for tests.
var verifyPage int32 = 1000

// Verify checks the archive: every messages row against its file, then,
// under the exclusive blob lock, every file against the rows. It never
// changes a referenced file or a database row. Errors other than findings
// (database, context) end it early with an error.
func Verify(ctx context.Context, st *store.Store, blobs *blobstore.Store, opts VerifyOptions) (*VerifyResult, error) {
	if opts.Jobs == 0 {
		opts.Jobs = 4
	}
	if opts.Jobs < 1 || opts.Jobs > 16 {
		return nil, fmt.Errorf("jobs must be between 1 and 16, got %d", opts.Jobs)
	}
	if opts.LockTimeout == 0 {
		opts.LockTimeout = time.Minute
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	v := &verifier{st: st, blobs: blobs, opts: opts, res: &VerifyResult{Findings: map[string]int{}}}
	if opts.Attest != nil {
		// It reads no message files and is fast, so it comes first.
		ao := *opts.Attest
		ao.OnFinding, ao.Now = v.report, opts.Now
		ar, err := CheckAttestations(ctx, st, ao)
		if ar != nil {
			v.res.Attestations, v.res.AttestationsUnchecked, v.res.Notes = ar.Attestations, ar.Unchecked, ar.Notes
		}
		if err != nil {
			return v.res, err
		}
	}
	if opts.KeyMissing != nil {
		return v.res, fmt.Errorf("verify needs the archive key to read the encrypted message files: %w", opts.KeyMissing)
	}
	if err := v.checkRows(ctx); err != nil {
		return v.res, err
	}
	if err := v.checkFiles(ctx); err != nil {
		return v.res, err
	}
	if err := v.checkSharing(ctx); err != nil {
		return v.res, err
	}
	if err := v.checkContent(ctx); err != nil {
		return v.res, err
	}
	old, err := oldOrphanDirs(blobs.Root(), v.res.MovedTo)
	if err != nil {
		return v.res, err
	}
	v.res.OldOrphanDirs = old
	return v.res, nil
}

// checkSharing reports what keeps the message stores from being apart
// (FindingSharedRow).
func (v *verifier) checkSharing(ctx context.Context) error {
	entries, err := v.st.StoreSharing(ctx)
	if err != nil {
		return err
	}
	active, err := v.st.StoreJobsActive(ctx)
	if err != nil {
		return err
	}
	pending := 0
	for _, e := range entries {
		if e.Kind == store.SharingPending && active {
			pending++
			continue
		}
		v.report(Finding{Kind: FindingSharedRow, SHA256: e.SHA256, Store: e.Store, Detail: e.String()})
	}
	if pending > 0 {
		v.res.Notes = append(v.res.Notes, fmt.Sprintf("%d messages wait for the storage split or a separation, which are queued or running", pending))
	}
	return nil
}

// checkContent reports content in the wrong form or under a key that is
// gone or does not open (store.CheckContent).
func (v *verifier) checkContent(ctx context.Context) error {
	return v.st.CheckContent(ctx, func(f store.ContentFinding) {
		where := f.Table
		if f.UserID != 0 {
			v.report(Finding{Kind: f.Kind, SHA256: f.SHA256,
				Detail: fmt.Sprintf("%s of user %d on message %s: %s", f.Table, f.UserID, f.SHA256, f.Detail)})
			return
		}
		switch {
		case f.Location != 0:
			where = fmt.Sprintf("%s of location %d", f.Table, f.Location)
		case f.Table == "attachment_texts":
			where = fmt.Sprintf("%s part %d", f.Table, f.Part)
		}
		v.report(Finding{Kind: f.Kind, SHA256: f.SHA256, Store: f.Store,
			Detail: fmt.Sprintf("%s of message %s in store %d: %s", where, f.SHA256, f.Store, f.Detail)})
	})
}

type verifier struct {
	st    *store.Store
	blobs *blobstore.Store
	opts  VerifyOptions
	res   *VerifyResult
}

func (v *verifier) report(f Finding) {
	if f.Kind == FindingPlaintext && v.opts.Encryption != store.BlobOn {
		// Expected while the conversion runs.
		v.res.Plaintext++
		return
	}
	v.res.Findings[f.Kind]++
	if v.opts.OnFinding != nil {
		v.opts.OnFinding(f)
	}
}

// checkRows re-hashes the file of every messages row, page by page.
func (v *verifier) checkRows(ctx context.Context) error {
	var after store.MessageKey
	for {
		page, err := v.st.ListMessagesAfter(ctx, after, verifyPage)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		after = page[len(page)-1].Key()

		findings := make([][]Finding, len(page))
		jobs := make(chan int)
		var wg sync.WaitGroup
		for range v.opts.Jobs {
			wg.Go(func() {
				for i := range jobs {
					findings[i] = v.checkRow(page[i])
				}
			})
		}
	send:
		for i := range page {
			select {
			case jobs <- i:
			case <-ctx.Done():
				break send
			}
		}
		close(jobs)
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return err
		}

		var lost []store.MessageKey
		for _, list := range findings {
			for _, f := range list {
				if f.Kind == FindingMissing || f.Kind == FindingCorrupt {
					lost = append(lost, f.key())
				}
			}
		}
		places := map[store.MessageKey][]store.MessagePlace{}
		if len(lost) > 0 {
			rows, err := v.st.LocationsOfMessages(ctx, lost)
			if err != nil {
				return err
			}
			for _, p := range rows {
				k := store.MessageKey{Store: p.Store, SHA256: p.SHA256}
				places[k] = append(places[k], p)
			}
		}
		for _, list := range findings {
			for _, f := range list {
				f.Places = places[f.key()]
				v.report(f)
			}
		}
		before := v.res.Checked
		v.res.Checked += len(page)
		if v.opts.Progress != nil && v.res.Checked/10000 > before/10000 {
			v.opts.Progress(v.res.Checked)
		}
	}
}

// checkRow checks one row. Files are opened only by the paths the hash
// and the row's message store give (#35: messages/s<id>/... outside store
// 0), never by the stored path, in either form (OpenMessageIn); an
// encrypted file is decrypted and its plaintext hashed.
func (v *verifier) checkRow(m store.StoredMessage) []Finding {
	if !blobstore.IsHash(m.SHA256) {
		return []Finding{{Kind: FindingBadPath, SHA256: m.SHA256, Store: m.Store, Path: m.StoredPath, Detail: "the hash is not 64 lowercase hex digits"}}
	}
	var out []Finding
	plain, enc := blobstore.RelPathIn(m.Store, m.SHA256), blobstore.EncPathIn(m.Store, m.SHA256)
	if m.StoredPath != plain && m.StoredPath != enc {
		out = append(out, Finding{Kind: FindingBadPath, SHA256: m.SHA256, Store: m.Store, Path: m.StoredPath, Detail: "expected " + plain + " or " + enc})
	}
	expected := plain
	if v.opts.Encryption != store.BlobOff {
		expected = enc
	}
	f, err := v.blobs.OpenMessageIn(m.Store, m.SHA256)
	if errors.Is(err, fs.ErrNotExist) {
		return append(out, Finding{Kind: FindingMissing, SHA256: m.SHA256, Store: m.Store, Path: expected, Size: m.Size})
	}
	if errors.Is(err, blobcrypt.ErrCorrupt) || errors.Is(err, blobcrypt.ErrUnknownKey) {
		return append(out, Finding{Kind: FindingCorrupt, SHA256: m.SHA256, Store: m.Store, Path: enc, Detail: err.Error()})
	}
	if err != nil {
		return append(out, Finding{Kind: FindingIOError, SHA256: m.SHA256, Store: m.Store, Path: expected, Detail: err.Error()})
	}
	defer func() { _ = f.Close() }()
	rel := f.Path()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if errors.Is(err, blobcrypt.ErrCorrupt) {
		// A chunk that fails authentication.
		return append(out, Finding{Kind: FindingCorrupt, SHA256: m.SHA256, Store: m.Store, Path: rel, Detail: err.Error()})
	}
	if err != nil {
		return append(out, Finding{Kind: FindingIOError, SHA256: m.SHA256, Store: m.Store, Path: rel, Detail: err.Error()})
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != m.SHA256 || n != m.Size {
		detail := fmt.Sprintf("size %d, want %d", n, m.Size)
		if got != m.SHA256 {
			detail = fmt.Sprintf("content hash %s, size %d (want %d)", got, n, m.Size)
		}
		out = append(out, Finding{Kind: FindingCorrupt, SHA256: m.SHA256, Store: m.Store, Path: rel, Size: n, Detail: detail})
	}
	if v.opts.Encryption == store.BlobOn || v.opts.Encryption == store.BlobEncrypting {
		if !f.Encrypted() || v.blobs.HasPlaintextIn(m.Store, m.SHA256) {
			out = append(out, Finding{Kind: FindingPlaintext, SHA256: m.SHA256, Store: m.Store, Path: plain, Size: m.Size,
				Detail: "a plaintext file while encryption at rest is " + v.opts.Encryption})
		}
	}
	return out
}

// checkFiles looks for files without rows, under the exclusive blob lock so
// that no sync writes a blob whose row is not committed yet.
func (v *verifier) checkFiles(ctx context.Context) error {
	unlock, err := v.lockBlobs(ctx)
	if err != nil {
		return err
	}
	if unlock == nil {
		v.res.OrphansSkipped = true
		return nil
	}
	defer unlock()

	var batch []blobstore.Entry
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := v.checkOrphans(ctx, batch)
		batch = batch[:0]
		return err
	}
	err = v.blobs.Walk(func(e blobstore.Entry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch e.Kind {
		case blobstore.EntryBlob:
			batch = append(batch, e)
			if len(batch) >= int(verifyPage) {
				return flush()
			}
		case blobstore.EntryTemp:
			if time.Since(e.ModTime) < StaleTempAge {
				return nil // a write in progress
			}
			f := Finding{Kind: FindingStaleTemp, Path: e.Path, Size: e.Size}
			v.report(f)
			if v.opts.FixOrphans {
				return v.move(f)
			}
		default:
			v.report(Finding{Kind: FindingUnexpected, Path: e.Path, Detail: e.Reason})
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}
	if v.res.Moved > 0 {
		v.opts.Logger.Info("verify moved orphans", "files", v.res.Moved, "bytes", v.res.MovedBytes, "to", v.res.MovedTo)
	}
	return nil
}

// lockBlobs takes the exclusive blob lock, retrying until LockTimeout. It
// returns a nil unlock when the lock stayed busy.
func (v *verifier) lockBlobs(ctx context.Context) (func(), error) {
	return waitBlobLock(ctx, v.st, v.opts.LockTimeout)
}

// checkOrphans reports the blobs of a batch that have no row and, with
// FixOrphans, moves them after checking again.
func (v *verifier) checkOrphans(ctx context.Context, batch []blobstore.Entry) error {
	exist, err := v.st.ExistingMessages(ctx, entryKeys(batch))
	if err != nil {
		return err
	}
	var missing []store.MessageKey
	for _, e := range batch {
		if !exist[entryKey(e)] {
			missing = append(missing, entryKey(e))
		}
	}
	// Files of messages deleted (retention or account purge): removed by
	// the sweep once their grace period ends.
	deleted, err := v.st.DeletedFiles(ctx, missing)
	if err != nil {
		return err
	}
	var orphans, unscheduled []blobstore.Entry
	for _, e := range batch {
		scheduled, isDeleted := deleted[entryKey(e)]
		switch {
		case exist[entryKey(e)]:
		case isDeleted && scheduled:
			v.res.PendingRemovals++
		case isDeleted:
			unscheduled = append(unscheduled, e)
			v.report(Finding{Kind: FindingDeleted, SHA256: e.SHA256, Store: e.Store, Path: e.Path, Size: e.Size,
				Detail: "deleted (retention or account purge), but not scheduled for removal"})
		default:
			orphans = append(orphans, e)
			v.report(Finding{Kind: FindingOrphan, SHA256: e.SHA256, Store: e.Store, Path: e.Path, Size: e.Size})
		}
	}
	if v.opts.FixOrphans {
		// Moving them to orphans/ would keep deleted mail; the sweep
		// removes them instead.
		for _, e := range unscheduled {
			if err := v.st.ScheduleBlobRemoval(ctx, entryKey(e), v.opts.Now()); err != nil {
				return err
			}
			v.res.Scheduled++
		}
	}
	if !v.opts.FixOrphans || len(orphans) == 0 {
		return nil
	}
	if v.opts.beforeMove != nil {
		v.opts.beforeMove()
	}
	// No sync can add a row while the lock is held, but check again so
	// that nothing referenced is ever moved.
	exist, err = v.st.ExistingMessages(ctx, entryKeys(orphans))
	if err != nil {
		return err
	}
	for _, e := range orphans {
		if exist[entryKey(e)] {
			v.opts.Logger.Warn("verify keeps a file that has a row now", "sha256", e.SHA256, "store", e.Store)
			continue
		}
		if err := v.move(Finding{Kind: FindingOrphan, SHA256: e.SHA256, Store: e.Store, Path: e.Path, Size: e.Size}); err != nil {
			return err
		}
	}
	return nil
}

// move renames a file into orphans/<time>/, keeping its relative path.
func (v *verifier) move(f Finding) error {
	if v.res.MovedTo == "" {
		v.res.MovedTo = "orphans/" + v.opts.Now().UTC().Format("20060102T150405Z")
	}
	root := v.blobs.Root()
	src := filepath.Join(root, filepath.FromSlash(f.Path))
	dst := filepath.Join(root, filepath.FromSlash(v.res.MovedTo), filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("%s already exists", dst)
	}
	if err := os.Rename(src, dst); err != nil {
		if errors.Is(err, fs.ErrNotExist) && f.Kind == FindingStaleTemp {
			// Its write finished after all, or another verify moved it.
			v.opts.Logger.Info("verify skipped a temp file that is gone", "path", f.Path)
			return nil
		}
		return err
	}
	v.res.Moved++
	v.res.MovedBytes += f.Size
	v.opts.Logger.Info("verify moved file", "kind", f.Kind, "sha256", f.SHA256, "path", f.Path, "size", f.Size)
	return nil
}

// entryKey is the copy a message file belongs to: its hash in the store
// of its tree (#35).
func entryKey(e blobstore.Entry) store.MessageKey {
	return store.MessageKey{Store: e.Store, SHA256: e.SHA256}
}

func entryKeys(entries []blobstore.Entry) []store.MessageKey {
	out := make([]store.MessageKey, len(entries))
	for i, e := range entries {
		out[i] = entryKey(e)
	}
	return out
}

func (f Finding) key() store.MessageKey { return store.MessageKey{Store: f.Store, SHA256: f.SHA256} }

// oldOrphanDirs lists orphans/<time> directories other than skip, relative
// to root.
func oldOrphanDirs(root, skip string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "orphans"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if p := "orphans/" + e.Name(); p != skip {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}
