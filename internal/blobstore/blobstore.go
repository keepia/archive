// Package blobstore stores raw messages on disk, addressed by the SHA-256
// hash of their content. Identical messages are stored exactly once per
// message store (#35): store 0 keeps the layout from before stores,
// messages/ab/cd/<hash>, every other store has its own tree
// messages/s<id>/ab/cd/<hash>. With encryption at rest (#392) a message is
// stored encrypted as <hash>.enc; its identity stays the SHA-256 of the
// plaintext.
package blobstore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pklnx/archivum/internal/blobcrypt"
)

// Store is a content-addressed file store rooted at a directory.
//
// Durability: on Linux, New, Put and Remove return success only after
// the files and directory entries their result depends on have been
// synchronized with fsync. An error may still leave the result visible
// (a published file, a removed one); callers treat it as a failure and
// retry. Visibility, Stat and Exists are no durability barriers. See
// docs/development/architecture.md, "Blob durability".
type Store struct {
	root string // as configured, returned by Root
	// phys is the absolute root with symlinks resolved when New ran. The
	// directory barriers use it, so that the target's ancestry is
	// synchronized, not the lexical parents of a symlink.
	phys string
	ops  fsops

	// Encryption at rest (SetKeys): keys opens encrypted blobs; with
	// encrypt, Put writes them under the data key (keyID, dk).
	keys    blobcrypt.DataKeys
	encrypt bool
	keyID   uint32
	dk      []byte

	// beforeOpen, for tests, runs before a message file is opened.
	beforeOpen func(path string)
	// tempSynced, for tests of callers (OnTempSync), runs after Put
	// synchronized its temporary file.
	tempSynced atomic.Pointer[func(hash string)]
}

// OnTempSync sets fn, for tests of Put's callers: Put calls it with the
// hash after it synchronized its temporary file, so a test can tell
// whether a caller's SyncTempIf predicate asked for the sync (#539, part
// 3). nil removes it.
func (s *Store) OnTempSync(fn func(hash string)) {
	if fn == nil {
		s.tempSynced.Store(nil)
		return
	}
	s.tempSynced.Store(&fn)
}

// syncCloser is an open file or directory that can be synchronized.
type syncCloser interface {
	Sync() error
	Close() error
}

// fsops are the filesystem operations whose failure or order matters for
// durability. Production uses the os functions; tests of this package
// replace them per Store to inject failures and record the order.
type fsops struct {
	// open opens a file or directory read-only, to synchronize it.
	open func(name string) (syncCloser, error)
	// temp returns the handle Put synchronizes and closes its temporary
	// file through.
	temp func(f *os.File) syncCloser
	// link publishes the temporary file under its final name; it fails
	// with fs.ErrExist if the name exists and never replaces it.
	link func(oldname, newname string) error
	// unlink removes a name.
	unlink func(name string) error
	// rename replaces newname with oldname atomically.
	rename func(oldname, newname string) error
}

var osOps = fsops{
	open:   func(name string) (syncCloser, error) { return os.Open(name) }, //nolint:gosec // paths within the store and its ancestors
	temp:   func(f *os.File) syncCloser { return f },
	link:   os.Link,
	unlink: os.Remove,
	rename: os.Rename,
}

// Blob describes a stored object.
type Blob struct {
	SHA256 string // lowercase hex
	Store  int64  // the message store (IntoStore); 0 by default
	Size   int64
	Path   string // relative to the store root, slash separated
}

// AncestorError is a failed directory barrier on a parent of the store
// root. New synchronizes every ancestor of the root, so each of them must
// be readable by the service user.
type AncestorError struct {
	Dir string // the physical path of the ancestor
	Err error
}

// Error names the ancestor and the cause.
func (e *AncestorError) Error() string {
	return fmt.Sprintf("parent directory %s of the blob store: %v", e.Dir, e.Err)
}

// Unwrap returns the cause.
func (e *AncestorError) Unwrap() error { return e.Err }

// New creates the store directories if needed and makes their creation
// durable. Every call, also a retry after a failed one, synchronizes
// messages/ and tmp/, then the physical store root and each of its
// ancestors up to the filesystem root, bottom up: a directory that
// already existed may still be the unsynchronized result of an earlier
// attempt.
func New(root string) (*Store, error) {
	return newStore(root, osOps)
}

func newStore(root string, ops fsops) (*Store, error) {
	for _, dir := range []string{"messages", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			return nil, err
		}
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	phys, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	s := &Store{root: root, phys: phys, ops: ops}
	for _, dir := range []string{"messages", "tmp"} {
		if err := s.syncDir(filepath.Join(phys, dir)); err != nil {
			return nil, err
		}
	}
	if err := s.syncDir(phys); err != nil {
		return nil, err
	}
	for dir := phys; ; {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
		if err := s.syncDir(dir); err != nil {
			return nil, &AncestorError{Dir: dir, Err: err}
		}
	}
	return s, nil
}

// syncDir opens a directory, synchronizes and closes it. A close error
// after a failed sync does not hide the sync error.
func (s *Store) syncDir(dir string) error {
	d, err := s.ops.open(dir)
	if err != nil {
		return fmt.Errorf("sync directory: %w", err)
	}
	return syncClose(d, "sync directory "+dir)
}

// syncClose synchronizes and closes f; what names it in errors.
func syncClose(f syncCloser, what string) error {
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("%s: %w", what, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("%s: close: %w", what, err)
	}
	return nil
}

// RelPath returns the relative path of a plaintext blob of store 0:
// messages/ab/cd/<hash>.eml.
func RelPath(hash string) string { return RelPathIn(0, hash) }

// EncPath returns the relative path of an encrypted blob of store 0:
// messages/ab/cd/<hash>.enc.
func EncPath(hash string) string { return EncPathIn(0, hash) }

// RelPathIn returns the relative path of a plaintext blob of a message
// store: RelPath for store 0, messages/s<store>/ab/cd/<hash>.eml for the
// others.
func RelPathIn(store int64, hash string) string { return shardRel(store, hash) + "/" + hash + plainExt }

// EncPathIn returns the relative path of an encrypted blob of a message
// store: EncPath for store 0, messages/s<store>/ab/cd/<hash>.enc for the
// others.
func EncPathIn(store int64, hash string) string { return shardRel(store, hash) + "/" + hash + encExt }

// storeRel is the directory of a message store's tree, relative to the
// root: messages for store 0, messages/s<store> for the others.
func storeRel(store int64) string {
	if store == 0 {
		return "messages"
	}
	return "messages/" + StoreDirName(store)
}

// shardRel is the directory of a blob: <storeRel>/ab/cd.
func shardRel(store int64, hash string) string {
	return storeRel(store) + "/" + hash[0:2] + "/" + hash[2:4]
}

// StoreDirName is the name of the directory below messages/ that holds a
// message store other than 0: s<store>.
func StoreDirName(store int64) string { return "s" + strconv.FormatInt(store, 10) }

// parseStoreDir returns the store of a directory name s<id>, with id a
// positive decimal without leading zeros (the only form StoreDirName
// writes).
func parseStoreDir(name string) (int64, bool) {
	digits, ok := strings.CutPrefix(name, "s")
	if !ok || digits == "" || digits[0] == '0' || len(digits) > 18 {
		return 0, false
	}
	for _, c := range []byte(digits) {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(digits, 10, 64)
	return id, err == nil
}

// File name extensions of the two forms of a blob.
const (
	plainExt = ".eml"
	encExt   = ".enc"
)

// publishAttempts bounds how often Put switches between publishing its
// own file and synchronizing an existing one, when another writer
// creates the final name and a removal takes it away again meanwhile.
const publishAttempts = 3

// PutOption configures one Put.
type PutOption func(*putOptions)

type putOptions struct {
	syncTemp func(hash string) (bool, error)
	storeFor func(hash string) (store int64, syncTemp bool, err error)
	store    int64
}

// IntoStore makes Put store the blob in a message store's tree (#35);
// without it, Put stores into store 0.
func IntoStore(store int64) PutOption {
	return func(o *putOptions) { o.store = store }
}

// StoreFor makes Put ask fn, once the hash is known and before anything
// is published, which message store the blob goes into and whether to
// synchronize the temporary file at once, as SyncTempIf does (#35, part 2:
// the store a save writes into depends on what its store holds of the
// hash). It replaces IntoStore and SyncTempIf. An error from fn fails the
// Put; nothing is published then.
func StoreFor(fn func(hash string) (store int64, syncTemp bool, err error)) PutOption {
	return func(o *putOptions) { o.storeFor = fn }
}

// SyncTempIf makes Put call pred once with the hash, as soon as the hash is
// known, for a new and an existing blob alike. When pred returns true, the
// temporary file is synchronized and closed at once, so that a blob that
// exists already costs the same file sync as a new one (#539, part 3: a
// message new to the saving account's customer group). When it returns
// false, Put works as without the option. An error from pred fails the
// Put; nothing is published then.
func SyncTempIf(pred func(hash string) (bool, error)) PutOption {
	return func(o *putOptions) { o.syncTemp = pred }
}

// SyncTemp makes Put always synchronize the temporary file, also for a
// blob that exists already: the work of a new blob, without a lookup
// (./archivum import, tools/demo).
func SyncTemp() PutOption {
	return SyncTempIf(func(string) (bool, error) { return true, nil })
}

// Put streams r to disk while hashing it. If a blob with the same hash
// already exists in the form this store writes, the new copy is discarded
// and created is false. Options (SyncTempIf) run once the hash is known.
//
// With encryption on (SetKeys), the bytes are encrypted while they are
// hashed, under the keyring's current data key, and the blob is
// messages/ab/cd/<hash>.enc; tmp/ only ever holds ciphertext then.
// Otherwise it is the plaintext messages/ab/cd/<hash>.eml.
//
// The bytes go to a temporary file in tmp/, which is synchronized and
// closed, then hard-linked under its final name, which never replaces an
// existing file: of identical concurrent writers exactly one creates it
// (created is true). Every successful call, also one that found the file,
// synchronizes the final file and its directories (messages/ab/cd,
// messages/ab, messages) before it returns, so a retry after a failure
// completes what the failed call left. After an error the final file may
// exist; it stays for the retry. Files are readable only by the owner
// (mode 0600, from os.CreateTemp).
//
// Put never deduplicates onto a file of the other form, or onto an
// encrypted file whose header is invalid or names a data key the keyring
// does not hold (#392, part 2): such a file counts as absent. A file of
// the other form is unlinked once this call's file has been read back in
// full and its hash matches (created is false then: the message was
// there). An unusable encrypted file is replaced by this call's copy with
// an atomic rename, after the copy was read back, and the directory is
// synchronized. The same holds for an existing file that fails that
// read-back (damaged) while the other form exists: it is replaced, and
// then the other form unlinked.
func (s *Store) Put(r io.Reader, opts ...PutOption) (blob Blob, created bool, err error) {
	var o putOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.store < 0 {
		return Blob{}, false, fmt.Errorf("message store %d out of range", o.store)
	}
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "put-*")
	if err != nil {
		return Blob{}, false, err
	}
	tmpName := tmp.Name()
	open := true
	defer func() {
		if open {
			_ = tmp.Close()
		}
		// The temporary name goes in every case; after publication it is
		// a second link to the final file. Not durable: a stale name in
		// tmp/ after a crash is a known state (verify).
		_ = os.Remove(tmpName)
	}()

	h := sha256.New()
	var size int64
	if s.encrypt {
		size, err = s.writeEncrypted(tmp, h, r)
	} else {
		size, err = io.Copy(io.MultiWriter(tmp, h), r)
	}
	if err != nil {
		return Blob{}, false, fmt.Errorf("write temp file: %w", err)
	}
	hash := hex.EncodeToString(h.Sum(nil))
	if o.storeFor != nil {
		store, yes, err := o.storeFor(hash)
		if err != nil {
			return Blob{}, false, err
		}
		if store < 0 {
			return Blob{}, false, fmt.Errorf("message store %d out of range", store)
		}
		o.store = store
		o.syncTemp = func(string) (bool, error) { return yes, nil }
	}
	path, otherPath := RelPathIn(o.store, hash), EncPathIn(o.store, hash)
	if s.encrypt {
		path, otherPath = otherPath, path
	}
	blob = Blob{SHA256: hash, Store: o.store, Size: size, Path: path}
	final, other := s.abs(path), s.abs(otherPath)

	synced := false
	syncTemp := func() error {
		if synced {
			return nil
		}
		open = false
		if err := syncClose(s.ops.temp(tmp), "sync temp file"); err != nil {
			return err
		}
		synced = true
		if fn := s.tempSynced.Load(); fn != nil {
			(*fn)(hash)
		}
		return nil
	}
	if o.syncTemp != nil {
		yes, err := o.syncTemp(hash)
		if err != nil {
			return Blob{}, false, err
		}
		if yes {
			if err := syncTemp(); err != nil {
				return Blob{}, false, err
			}
		}
	}
	for attempt := 1; ; attempt++ {
		_, err := os.Lstat(final)
		if err == nil && s.encrypt && !s.usableHeader(final) {
			// Unreadable header or unknown data key: never dedup onto it.
			if err := syncTemp(); err != nil {
				return Blob{}, false, err
			}
			if err := s.readBack(tmpName, hash, true); err != nil {
				return Blob{}, false, err
			}
			if err := s.ops.rename(tmpName, final); err != nil {
				return Blob{}, false, fmt.Errorf("replace blob: %w", err)
			}
			if err := s.syncShard(o.store, hash); err != nil {
				return Blob{}, false, err
			}
			return blob, false, s.dropOtherForm(final, other, hash)
		}
		if err == nil {
			err = s.syncFile(final)
			if err == nil {
				if err := s.syncShard(o.store, hash); err != nil {
					return Blob{}, false, err
				}
				err := s.dropOtherForm(final, other, hash)
				if !damaged(err) {
					return blob, false, err
				}
				// The existing file is damaged and the other form is
				// still there (a crash between link and unlink, then a
				// damaged file): replace it by this call's copy, read
				// back first, as an unusable header is replaced. The
				// other form stays until the replacement is read back.
				if err := syncTemp(); err != nil {
					return Blob{}, false, err
				}
				if err := s.readBack(tmpName, hash, s.encrypt); err != nil {
					return Blob{}, false, err
				}
				if err := s.ops.rename(tmpName, final); err != nil {
					return Blob{}, false, fmt.Errorf("replace damaged blob: %w", err)
				}
				if err := s.syncShard(o.store, hash); err != nil {
					return Blob{}, false, err
				}
				return blob, false, s.unlinkOther(final, other)
			}
			// A removal (sweep, verify --fix-orphans) took the file away
			// between the lookup and the open: publish this call's copy.
			if !errors.Is(err, fs.ErrNotExist) || attempt == publishAttempts {
				return Blob{}, false, err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return Blob{}, false, err
		}

		if err := syncTemp(); err != nil {
			return Blob{}, false, err
		}
		if err := os.MkdirAll(filepath.Dir(final), 0o700); err != nil {
			return Blob{}, false, err
		}
		err = s.ops.link(tmpName, final)
		if err == nil {
			if err := s.syncShard(o.store, hash); err != nil {
				return Blob{}, false, err
			}
			if _, err := os.Lstat(other); err == nil {
				// The message was there in the other form.
				return blob, false, s.dropOtherForm(final, other, hash)
			}
			return blob, true, nil
		}
		// Another writer published the same content first: synchronize
		// its file instead.
		if !errors.Is(err, fs.ErrExist) || attempt == publishAttempts {
			return Blob{}, false, fmt.Errorf("publish blob: %w", err)
		}
	}
}

// dropOtherForm unlinks other, the blob's file in the form this store
// does not write, if it exists: only after final has been read back in
// full and its hash matches, and durably (the shard directory is
// synchronized). A final file that fails the read-back is reported and
// both files stay.
func (s *Store) dropOtherForm(final, other, hash string) error {
	if _, err := os.Lstat(other); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := s.readBack(final, hash, s.encrypt); err != nil {
		return err
	}
	return s.unlinkOther(final, other)
}

// unlinkOther unlinks other, once final has been read back, and
// synchronizes the shard directory.
func (s *Store) unlinkOther(final, other string) error {
	if err := s.ops.unlink(other); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.syncDir(filepath.Dir(final))
}

// syncFile synchronizes an existing file.
func (s *Store) syncFile(name string) error {
	f, err := s.ops.open(name)
	if err != nil {
		return err
	}
	return syncClose(f, "sync blob "+name)
}

// syncShard synchronizes the directories of a blob, bottom up:
// messages/ab/cd, messages/ab, messages, with messages/s<store> between
// for a store other than 0. They are synchronized on every call, also
// when they existed: another writer may have created them and not
// finished its barrier, or an earlier attempt failed after creating them.
// The store root was made durable by New.
func (s *Store) syncShard(store int64, hash string) error {
	top := filepath.Join(s.phys, "messages")
	for dir := filepath.Join(s.phys, filepath.FromSlash(shardRel(store, hash))); ; dir = filepath.Dir(dir) {
		if err := s.syncDir(dir); err != nil {
			return err
		}
		if dir == top {
			return nil
		}
	}
}

// Open opens a stored file by its relative path, as it is on disk: an
// encrypted blob is returned encrypted. Readers of messages use
// OpenMessage.
func (s *Store) Open(relPath string) (*os.File, error) {
	return os.Open(s.abs(relPath))
}

// Exists reports whether the blob for hash is present on disk in store 0,
// in either form.
func (s *Store) Exists(hash string) bool { return s.ExistsIn(0, hash) }

// ExistsIn reports whether the blob for hash is present on disk in a
// message store, in either form.
func (s *Store) ExistsIn(store int64, hash string) bool {
	for _, p := range []string{RelPathIn(store, hash), EncPathIn(store, hash)} {
		if _, err := os.Stat(s.abs(p)); err == nil {
			return true
		}
	}
	return false
}

// Remove is RemoveIn for store 0.
func (s *Store) Remove(hash string) error { return s.RemoveIn(0, hash) }

// RemoveIn deletes the blob for hash in a message store, both forms, and
// leaves the copies of other stores. It makes the removal durable before
// it returns nil: it synchronizes the containing directory, also when the
// file was already gone, since an earlier call may have unlinked it and
// failed before its barrier. If shard directories are missing, the
// nearest existing directory and its ancestors up to the store root are
// synchronized; a missing store root is an error. The caller holds the
// blob lock exclusively and has checked that no row refers to it.
func (s *Store) RemoveIn(store int64, hash string) error {
	if !IsHash(hash) {
		return fmt.Errorf("not a SHA-256: %q", hash)
	}
	if store < 0 {
		return fmt.Errorf("message store %d out of range", store)
	}
	for _, p := range []string{RelPathIn(store, hash), EncPathIn(store, hash)} {
		if err := s.ops.unlink(s.abs(p)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	dir := filepath.Join(s.phys, filepath.FromSlash(shardRel(store, hash)))
	err := s.syncDir(dir)
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// The shard is gone: the absence of the file is durable once the
	// removal of each missing directory is.
	for dir != s.phys {
		dir = filepath.Dir(dir)
		err := s.syncDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			if dir == s.phys {
				return fmt.Errorf("blob store root unavailable: %w", err)
			}
			continue
		}
		if err != nil {
			return err
		}
		// Found the nearest existing directory: synchronize the rest of
		// the chain through the root.
		for dir != s.phys {
			dir = filepath.Dir(dir)
			if err := s.syncDir(dir); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}

func (s *Store) abs(relPath string) string {
	return filepath.Join(s.root, filepath.FromSlash(relPath))
}

// Root returns the directory the store lives in, as passed to New.
func (s *Store) Root() string { return s.root }

// EntryKind classifies a file found by Walk.
type EntryKind int

const (
	// EntryBlob is a file named like a blob, in its directory.
	EntryBlob EntryKind = iota
	// EntryTemp is a regular file in tmp/, left by an unfinished Put.
	EntryTemp
	// EntryUnexpected is anything else: symlinks, other file types, wrong
	// names or depths. Walk does not descend into unexpected directories.
	EntryUnexpected
)

// Entry is a file or directory found by Walk.
type Entry struct {
	Kind   EntryKind
	Path   string // relative to the store root, slash separated
	SHA256 string // for EntryBlob
	Store  int64  // for EntryBlob: its message store
	// Encrypted is set for an EntryBlob in the encrypted form (.enc).
	Encrypted bool
	Size      int64  // for regular files
	Reason    string // for EntryUnexpected
	// ModTime is the last write of a file in tmp/, for EntryTemp.
	ModTime time.Time
}

// HasMessages reports whether the store rooted at root holds anything but
// directories below messages/: a message file, or anything else a message
// directory should not hold. It stops at the first such entry and follows
// no symlink: a symlink counts as an entry, messages/ itself too. A
// missing root or messages/ holds nothing; New creates an empty messages/,
// which holds nothing either. It needs no Store, so that the start-up guard
// can ask before anything opens the data directory.
func HasMessages(root string) (bool, error) {
	base := filepath.Join(root, "messages")
	if _, err := os.Lstat(base); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	found := false
	err := filepath.WalkDir(base, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found, err
}

// Walk calls fn for every entry below messages/ and tmp/, in the trees of
// every message store. Symlinks are reported, never followed.
func (s *Store) Walk(fn func(Entry) error) error {
	if err := s.walkMessages(fn); err != nil {
		return err
	}
	return s.walkTemp(fn)
}

func (s *Store) walkMessages(fn func(Entry) error) error {
	base := filepath.Join(s.root, "messages")
	return filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == base {
			return nil
		}
		rel, err := filepath.Rel(s.root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		// messages, [s<id>,] ab, cd, <hash>.eml or .enc
		parts := strings.Split(rel, "/")
		var store int64
		if len(parts) > 1 {
			if id, ok := parseStoreDir(parts[1]); ok && (d.IsDir() || len(parts) > 2) {
				store = id
				parts = append(parts[:1:1], parts[2:]...)
			}
		}
		unexpected := func(reason string) error {
			if err := fn(Entry{Kind: EntryUnexpected, Path: rel, Reason: reason}); err != nil {
				return err
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return unexpected("symlink")
		}
		depth := len(parts) - 1
		if d.IsDir() {
			if depth == 0 {
				return nil // a store's tree, messages/s<id>
			}
			if depth > 2 || !isHex(parts[depth], 2) {
				return unexpected("unexpected directory")
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return unexpected("not a regular file")
		}
		hash, ok := strings.CutSuffix(parts[depth], plainExt)
		encrypted := false
		if !ok {
			hash, ok = strings.CutSuffix(parts[depth], encExt)
			encrypted = ok
		}
		if depth != 3 || !ok || !isHex(hash, 64) || hash[0:2] != parts[1] || hash[2:4] != parts[2] {
			return unexpected("unexpected file name or place")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return fn(Entry{Kind: EntryBlob, Path: rel, SHA256: hash, Store: store, Encrypted: encrypted, Size: info.Size()})
	})
}

func (s *Store) walkTemp(fn func(Entry) error) error {
	entries, err := os.ReadDir(filepath.Join(s.root, "tmp"))
	if err != nil {
		return err
	}
	for _, d := range entries {
		e := Entry{Kind: EntryTemp, Path: "tmp/" + d.Name()}
		if !d.Type().IsRegular() {
			e.Kind, e.Reason = EntryUnexpected, "not a regular file"
		} else if info, err := d.Info(); errors.Is(err, fs.ErrNotExist) {
			continue // a write finished meanwhile: Put removed its temporary name
		} else if err != nil {
			return err
		} else {
			e.Size, e.ModTime = info.Size(), info.ModTime()
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

// IsHash reports whether s is a lowercase hex SHA-256.
func IsHash(s string) bool { return isHex(s, 64) }

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
