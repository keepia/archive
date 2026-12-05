package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/keepia/archive/internal/attest"
	"github.com/keepia/archive/internal/store"
)

// Kinds of attestation findings.
const (
	FindingRemoved     = "removed"      // an attested message is gone, with no deletion recorded
	FindingUnattested  = "unattested"   // a row inside an attested range that the attestation does not list
	FindingAttestation = "attestation"  // an attestation no longer matches the database
	FindingAttestFile  = "attest-file"  // the attestation file or a leaves file is changed or missing
	FindingChain       = "chain"        // a broken chain, a bad signature or an untrusted key
	FindingAttestStale = "attest-stale" // the newest attestation is older than twice the interval
)

// AttestCheckOptions configures CheckAttestations.
type AttestCheckOptions struct {
	Dir string // attestation directory (<data dir>/attest)
	// PublicKeys, if set, are the only trusted keys, for example off-host
	// copies; otherwise signing.pub and the retired keys in Dir are.
	PublicKeys attest.Keys
	// File is the attestation file compared with the database (default
	// Dir/attestations.jsonl). Its leaves files are always read from Dir.
	File string
	// Copy tells that File is a copy kept elsewhere, not the file the
	// attestations are written to: it must then be a prefix of the
	// database chain, and entries the database lacks are findings.
	Copy bool
	// KeyExists tells that a signing key exists, so attestations are
	// expected every Interval (0: no schedule).
	KeyExists bool
	Interval  time.Duration
	OnFinding func(Finding)
	Now       func() time.Time
}

// AttestCheckResult summarizes CheckAttestations.
type AttestCheckResult struct {
	Attestations int // attestations in the database
	Findings     map[string]int
	// Unchecked is set when attestations exist but no trusted key does:
	// signatures were not checked.
	Unchecked bool
	Notes     []string
}

// Problems is the number of findings.
func (r *AttestCheckResult) Problems() int {
	n := 0
	for _, c := range r.Findings {
		n += c
	}
	return n
}

type attestChecker struct {
	st   *store.Store
	opts AttestCheckOptions
	res  *AttestCheckResult
}

func (c *attestChecker) report(f Finding) {
	c.res.Findings[f.Kind]++
	if c.opts.OnFinding != nil {
		c.opts.OnFinding(f)
	}
}

func (c *attestChecker) note(format string, args ...any) {
	c.res.Notes = append(c.res.Notes, fmt.Sprintf(format, args...))
}

// CheckAttestations checks the tamper-evidence chain: the chain in the
// database, the attestation file against it, and every attestation
// against today's database, by rebuilding its leaves. A mismatch is
// explained with the leaves file: removed messages, rows inserted into an
// attested range, changed deletions. It reads no message files. Errors
// other than findings (database, context) end it early.
func CheckAttestations(ctx context.Context, st *store.Store, opts AttestCheckOptions) (*AttestCheckResult, error) {
	if opts.File == "" {
		opts.File = filepath.Join(opts.Dir, attest.ChainFile)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	c := &attestChecker{st: st, opts: opts, res: &AttestCheckResult{Findings: map[string]int{}}}
	// The chain is read a page or a line at a time, in passes, so memory
	// does not grow with it. Pass 0 reads the file through: a file that
	// does not read is one finding, and is not compared.
	fileN, ferr := countFile(opts.File)
	if ferr != nil {
		fileN = 0
		c.report(Finding{Kind: FindingAttestFile, Path: opts.File, Detail: ferr.Error()})
	}
	dbN, err := st.CountAttestations(ctx)
	if err != nil {
		return c.res, err
	}
	if dbN == 0 && fileN == 0 {
		if !opts.KeyExists {
			c.note("tamper evidence off: no attestation key; create one with attest keygen")
		}
		return c.res, nil
	}

	trusted := opts.PublicKeys
	if trusted == nil {
		if trusted, err = attest.LoadTrusted(opts.Dir); err != nil {
			return c.res, err
		}
	}
	if len(trusted) == 0 {
		// Still check everything else, with the keys the entries carry
		// and the pairing the chain shows (the self-check, nil).
		c.res.Unchecked = true
		c.note("signatures not checked: no trusted public key (%s is missing; pass --public-key)",
			filepath.Join(opts.Dir, attest.PublicKeyFile))
		trusted = nil
	}

	// Pass 1: the database chain. Its newest seq bounds the later passes:
	// serve can append meanwhile, and they must see the same entries.
	checker := attest.NewChainChecker(trusted)
	var last attest.Entry
	problems := 0
	err = st.EachAttestation(ctx, 0, store.NoUpperSeq, func(e *attest.Entry) error {
		for _, p := range checker.Add(e) {
			c.report(Finding{Kind: FindingChain, Path: "database", Detail: p})
			problems++
		}
		c.res.Attestations++
		last = *e
		return nil
	})
	if err != nil {
		return c.res, err
	}
	upto := last.Seq
	var newest *attest.Entry
	if c.res.Attestations > 0 {
		newest = &last
	}
	for _, seq := range checker.KeyChanges() {
		c.note("attestation #%d is signed with a new key (key rotation)", seq)
	}
	c.res.Notes = append(c.res.Notes, pqNotes(problems, checker.FirstV2(), newest, trusted)...)
	if attestCheckBetweenPasses != nil {
		attestCheckBetweenPasses()
	}
	// Pass 2: the file against the database.
	if ferr == nil {
		if err := c.compareFile(ctx, fileN, int64(c.res.Attestations), upto, trusted); err != nil {
			return c.res, err
		}
	}
	// Pass 3: each attestation against today's database.
	err = st.EachAttestation(ctx, 0, upto, func(e *attest.Entry) error { return c.checkEntry(ctx, e) })
	if err != nil {
		return c.res, err
	}

	if newest != nil {
		if opts.KeyExists && opts.Interval > 0 && opts.Now().Sub(last.Time) > 2*opts.Interval {
			c.report(Finding{Kind: FindingAttestStale, Path: fmt.Sprintf("attestation #%d", last.Seq),
				Detail: fmt.Sprintf("the newest attestation is from %s; one is due every %s", last.Time.Format(time.RFC3339), opts.Interval)})
		}
		n, err := st.CountDeletionsAfter(ctx, last.DeletionsUpto)
		if err != nil {
			return c.res, err
		}
		if n > 0 {
			c.note("%d deletion(s) not yet covered by an attestation; the next one signs them", n)
		}
	}
	return c.res, nil
}

// attestCheckBetweenPasses, when set (tests only), runs after pass 1 of
// CheckAttestations.
var attestCheckBetweenPasses func()

// errStopPaging ends a page loop early; it is never returned.
var errStopPaging = errors.New("stop")

// countFile reads the attestation file at path through and returns how
// many entries it holds; a missing file holds none.
func countFile(path string) (int64, error) {
	var n int64
	err := eachFileEntry(path, -1, func(*attest.Entry) error { n++; return nil })
	return n, err
}

// eachFileEntry calls fn for the first limit entries of the attestation
// file at path, a line at a time (every entry for a negative limit).
func eachFileEntry(path string, limit int64, fn func(*attest.Entry) error) error {
	f, err := attest.OpenFile(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	for n := int64(0); limit < 0 || n < limit; n++ {
		e, ok, err := f.Next()
		if err != nil {
			return err
		}
		if !ok {
			if limit >= 0 {
				return fmt.Errorf("%s: became shorter while it was checked", path)
			}
			return nil
		}
		if err := fn(&e); err != nil {
			return err
		}
	}
	return nil
}

// compareFile compares the first fileN entries of the attestation file
// with the database chain up to seq upto (dbN entries). One side lagging
// is a note: the next attestation copies the database's entries to the
// file, and imports the file's (after a restore).
func (c *attestChecker) compareFile(ctx context.Context, fileN, dbN, upto int64, trusted attest.Keys) error {
	path := c.opts.File
	f, err := attest.OpenFile(path)
	if err != nil {
		c.report(Finding{Kind: FindingAttestFile, Path: path, Detail: err.Error()})
		return nil
	}
	defer func() { _ = f.Close() }()
	var read int64
	err = c.st.EachAttestation(ctx, 0, upto, func(e *attest.Entry) error {
		if read >= fileN {
			return errStopPaging
		}
		fe, ok, err := f.Next()
		if err == nil && !ok {
			err = errors.New("became shorter while it was checked")
		}
		if err != nil {
			c.report(Finding{Kind: FindingAttestFile, Path: path, Detail: err.Error()})
			return errStopPaging
		}
		read++
		if !fe.Same(e) {
			c.report(Finding{Kind: FindingAttestFile, Path: path,
				Detail: fmt.Sprintf("attestation #%d differs from the database", e.Seq)})
		}
		return nil
	})
	if err != nil && !errors.Is(err, errStopPaging) {
		return err
	}
	switch {
	case dbN > fileN:
		c.note("%s lacks %d attestation(s) from #%d that the database has; the next attestation copies them",
			path, dbN-fileN, fileN+1)
	case fileN > dbN && c.opts.Copy:
		c.report(Finding{Kind: FindingAttestFile, Path: path,
			Detail: fmt.Sprintf("has %d attestation(s) from #%d that the database lacks", fileN-dbN, dbN+1)})
	case fileN > dbN:
		checker := attest.NewChainChecker(trusted)
		err := eachFileEntry(path, fileN, func(e *attest.Entry) error {
			for _, p := range checker.Add(e) {
				c.report(Finding{Kind: FindingAttestFile, Path: path, Detail: p})
			}
			return nil
		})
		if err != nil {
			c.report(Finding{Kind: FindingAttestFile, Path: path, Detail: err.Error()})
		}
		c.note("%s has %d attestation(s) from #%d that the database lacks (restored from an older backup?); "+
			"serve or the next attestation imports them", path, fileN-dbN, dbN+1)
	}
	return nil
}

// checkEntry checks one attestation against today's database and its
// leaves file. Both are only hashed, as they can hold millions of lines;
// they are read into memory only to explain a mismatch.
func (c *attestChecker) checkEntry(ctx context.Context, e *attest.Entry) error {
	leavesPath := attest.LeavesPath(c.opts.Dir, e.Seq)
	leavesOK := true
	if err := checkLeavesDigest(c.opts.Dir, e); err != nil {
		c.report(Finding{Kind: FindingAttestFile, Path: leavesPath, Detail: err.Error()})
		leavesOK = false
	}
	sum, messages, deletions, err := c.rebuild(ctx, e, io.Discard)
	if err != nil || sum == e.Leaves {
		return err
	}
	var listed *attest.Leaves
	if leavesOK {
		if listed, err = readLeaves(c.opts.Dir, e); err != nil {
			c.report(Finding{Kind: FindingAttestFile, Path: leavesPath, Detail: err.Error()})
		}
	}
	if listed == nil {
		// Without the leaves file, only the counts tell what changed.
		c.report(Finding{Kind: FindingAttestation, Path: fmt.Sprintf("attestation #%d", e.Seq),
			Detail: fmt.Sprintf("no longer matches the database: it covers %d message(s) and %d deletion(s), "+
				"the database has %d and %d for its range", e.MessagesCount, e.DeletionsCount, messages, deletions)})
		return nil
	}
	var rebuilt bytes.Buffer
	if _, _, _, err := c.rebuild(ctx, e, &rebuilt); err != nil {
		return err
	}
	now, err := attest.ParseLeaves(rebuilt.Bytes())
	if err != nil {
		return err
	}
	found, err := c.diffLeaves(ctx, e, listed, now)
	if err != nil {
		return err
	}
	if !found {
		c.report(Finding{Kind: FindingAttestation, Path: fmt.Sprintf("attestation #%d", e.Seq),
			Detail: "its leaves cannot be rebuilt from the database"})
	}
	return nil
}

// rebuild writes the leaves of e as today's database has them to w.
func (c *attestChecker) rebuild(ctx context.Context, e *attest.Entry, w io.Writer) (sum string, messages, deletions int64, err error) {
	lw, err := attest.NewLeavesWriter(w)
	if err != nil {
		return "", 0, 0, err
	}
	if err := c.st.RebuildLeaves(ctx, e, lw); err != nil {
		return "", 0, 0, err
	}
	return lw.Finish()
}

// diffLeaves reports how the database (now) differs from what attestation
// e listed. It returns whether it found a difference to report.
func (c *attestChecker) diffLeaves(ctx context.Context, e *attest.Entry, listed, now *attest.Leaves) (bool, error) {
	attested := fmt.Sprintf("attested by #%d on %s", e.Seq, e.Time.Format("2006-01-02"))
	found := false
	a, b := listed.Messages, now.Messages
	for len(a) > 0 || len(b) > 0 {
		switch {
		case len(b) == 0 || (len(a) > 0 && a[0].Seq < b[0].Seq):
			// Listed, gone from its place.
			copies, err := c.st.MessageCopyNumbers(ctx, a[0].SHA256)
			if err != nil {
				return found, err
			}
			if len(copies) > 0 {
				c.note("%s", reArchivedNote(a[0].SHA256, attested, a[0].Seq, copies))
			} else {
				c.report(Finding{Kind: FindingRemoved, Path: a[0].SHA256, Detail: attested})
			}
			found = true
			a = a[1:]
		case len(a) == 0 || b[0].Seq < a[0].Seq:
			c.report(Finding{Kind: FindingUnattested, Path: b[0].SHA256,
				Detail: fmt.Sprintf("seq %d is inside the range of attestation #%d, which does not list it", b[0].Seq, e.Seq)})
			found = true
			b = b[1:]
		default:
			if a[0].SHA256 != b[0].SHA256 {
				c.report(Finding{Kind: FindingAttestation, Path: b[0].SHA256,
					Detail: fmt.Sprintf("seq %d holds another message than %s (%s)", b[0].Seq, a[0].SHA256, attested)})
				found = true
			}
			a, b = a[1:], b[1:]
		}
	}
	if !slices.Equal(listed.Deletions, now.Deletions) {
		c.report(Finding{Kind: FindingAttestation, Path: fmt.Sprintf("attestation #%d", e.Seq),
			Detail: fmt.Sprintf("its %d deletion(s) differ from the %d the database has for its range", len(listed.Deletions), len(now.Deletions))})
		found = true
	}
	return found, nil
}

// checkLeavesDigest hashes the leaves file of e in dir and compares it
// with the signed digest.
func checkLeavesDigest(dir string, e *attest.Entry) error {
	f, err := os.Open(attest.LeavesPath(dir, e.Seq)) //nolint:gosec // in the attestation directory
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the leaves file of attestation #%d is missing", e.Seq)
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != e.Leaves {
		return fmt.Errorf("the leaves file of attestation #%d does not match its signed digest", e.Seq)
	}
	return nil
}

// readLeaves reads and parses the leaves file of e from dir, after
// checking it against the signed digest.
func readLeaves(dir string, e *attest.Entry) (*attest.Leaves, error) {
	data, err := os.ReadFile(attest.LeavesPath(dir, e.Seq)) //nolint:gosec // in the attestation directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the leaves file of attestation #%d is missing", e.Seq)
	}
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != e.Leaves {
		return nil, fmt.Errorf("the leaves file of attestation #%d does not match its signed digest", e.Seq)
	}
	l, err := attest.ParseLeaves(data)
	if err != nil {
		return nil, fmt.Errorf("attestation #%d: %w", e.Seq, err)
	}
	if int64(len(l.Messages)) != e.MessagesCount || int64(len(l.Deletions)) != e.DeletionsCount {
		return nil, fmt.Errorf("the leaves file of attestation #%d does not have the signed counts", e.Seq)
	}
	return l, nil
}

// OfflineCheckResult summarizes CheckAttestFile.
type OfflineCheckResult struct {
	Attestations int
	Problems     []string
	KeyChanges   []int64
	Notes        []string // what the post-quantum signatures cover (pqNotes)
}

// pqNotes are the notes on the post-quantum signatures of a chain whose
// check found no problem: which format 1 entries the first format 2 entry
// (firstV2) covers through the hash chain, and, with a hybrid trusted key
// set, that the newest entry (last, nil for none) is still format 1
// (attest keygen --rotate was run, attest not yet).
func pqNotes(problems int, firstV2 int64, last *attest.Entry, trusted attest.Keys) []string {
	if problems > 0 || last == nil {
		return nil
	}
	var notes []string
	switch k := firstV2; {
	case k == 2:
		notes = append(notes, "attestation #1 is covered by the post-quantum signatures of #2 (hash chain)")
	case k > 2:
		notes = append(notes, fmt.Sprintf("attestations #1–#%d are covered by the post-quantum signatures of #%d (hash chain)", k-1, k))
	}
	if trusted.Hybrid() && !last.V2() {
		notes = append(notes, fmt.Sprintf("the newest attestation #%d has no post-quantum signature; run attest", last.Seq))
	}
	return notes
}

// CheckAttestFile checks an attestation file without a database: the
// chain, hashes, signatures and keys, every leaves file in leavesDir/leaves against its signed
// digest and counts, and each total against the previous one and the
// leaves. leavesDir is usually the directory of the file.
func CheckAttestFile(path, leavesDir string, trusted attest.Keys) (*OfflineCheckResult, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	// Pass 1, a line at a time: the chain.
	res := &OfflineCheckResult{}
	checker := attest.NewChainChecker(trusted)
	var last attest.Entry
	err := eachFileEntry(path, -1, func(e *attest.Entry) error {
		res.Problems = append(res.Problems, checker.Add(e)...)
		res.Attestations++
		last = *e
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.KeyChanges = checker.KeyChanges()
	var newest *attest.Entry
	if res.Attestations > 0 {
		newest = &last
	}
	res.Notes = pqNotes(len(res.Problems), checker.FirstV2(), newest, trusted)
	// Pass 2, again a line at a time: the leaves and the totals.
	var prevTotal int64
	err = eachFileEntry(path, int64(res.Attestations), func(e *attest.Entry) error {
		l, err := readLeaves(leavesDir, e)
		if err != nil {
			res.Problems = append(res.Problems, err.Error())
		} else {
			// Rows archived since the previous attestation and deleted
			// before this one were never in its total.
			var older int64
			for _, d := range l.Deletions {
				if d.MessageSeq <= e.MessagesAfter {
					older++
				}
			}
			if want := prevTotal + e.MessagesCount - older; e.Total != want {
				res.Problems = append(res.Problems, fmt.Sprintf("attestation #%d: total %d, expected %d from the previous total and its leaves",
					e.Seq, e.Total, want))
			}
		}
		prevTotal = e.Total
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// reArchivedNote words the note for an attested row that is gone while
// the same message is archived in another row: archived again under a
// new number (after a restore), or, with message stores (#35), kept by
// another store, such as a group's copy when a retention rule deleted
// another group's. A copy split from the attested row is named first: a
// GoBD export shows it with the attested number.
func reArchivedNote(sha, attested string, seq int64, copies []store.CopyNumber) string {
	c := copies[0]
	for _, x := range copies {
		if x.SplitFrom == seq {
			c = x
			break
		}
	}
	if c.SplitFrom == seq {
		return fmt.Sprintf("re-archived: %s (%s as #%d): that row is gone from its message store; "+
			"message store %d keeps a copy split from it as #%d, whose content the attested leaf proves (same hash)", sha, attested, seq, c.Store, c.Seq)
	}
	return fmt.Sprintf("re-archived: %s (%s as #%d): that row is gone; the same message is archived as #%d in message store %d "+
		"(archived again, or kept by another message store)", sha, attested, seq, c.Seq, c.Store)
}
