package archive

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/quota"
	"github.com/pklnx/archivum/internal/store"
)

// Sync and import store messages the same way: the raw bytes go into the
// blob store, the metadata comes from BuildMeta, and a folderWriter commits
// batches of messages with their locations.

// maxHeaderBytes bounds how much of a message is parsed for headers.
const maxHeaderBytes = 1 << 20

// Stored is a message written to the blob store for a save (PutFor).
type Stored struct {
	// Blob is the file, in the store of the row the save writes into.
	Blob blobstore.Blob
	// Created tells that the file was new on disk.
	Created bool
	// Find is what the store lookup found (store.Lookup.Find); nil
	// when the account was gone.
	Find *store.LookupResult
}

// PutFor writes r into the blob store for a save into the lookup's
// account (#35, part 2). As soon as the hash is known it asks the lookup
// (store.Lookup.Find) which row the save writes into, and the file
// goes into that row's store: the account's store, or the store of a row
// it holds. If the message is new to the account's store, the temporary
// file is synchronized as for a new blob, so that BuildMeta parses it:
// whether another store already holds the same bytes changes nothing in
// the work of the save. The save refuses the message if the account
// writes into another store by then (store.ErrStoreChanged, redoWork).
func PutFor(ctx context.Context, blobs *blobstore.Store, r io.Reader, lookup *store.Lookup) (Stored, error) {
	var find *store.LookupResult
	blob, created, err := blobs.Put(r, blobstore.StoreFor(func(sha string) (int64, bool, error) {
		f, ok, err := lookup.Find(ctx, sha)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			// The account is gone: the save fails as without a lookup.
			return store.LegacyStore, true, nil
		}
		find = &f
		return f.Row, !f.Known, nil
	}))
	return Stored{Blob: blob, Created: created, Find: find}, err
}

// PutForEach writes r, an SMTP delivery, into the blob store for saves
// into the accounts of the lookups (#35, part 2): once per store the
// lookups name, so that each recipient's row has its file in its own
// store. Every lookup is asked as soon as the hash is known, whatever the
// answers before; the received bytes go into the first lookup's store,
// and each further store gets a copy of that file. A lookup whose account
// is gone gets the first file (its save fails as without a lookup). The
// result has one Stored per lookup, in order.
func PutForEach(ctx context.Context, blobs *blobstore.Store, r io.Reader, lookups []*store.Lookup) ([]Stored, error) {
	out := make([]Stored, len(lookups))
	if len(lookups) == 0 {
		return out, errors.New("no recipient to store the message for")
	}
	blob, created, err := blobs.Put(r, blobstore.StoreFor(func(sha string) (int64, bool, error) {
		parse := false
		for i, l := range lookups {
			f, ok, err := l.Find(ctx, sha)
			if err != nil {
				return 0, false, err
			}
			if ok {
				out[i].Find = &f
				parse = parse || !f.Known
			}
		}
		if f := out[0].Find; f != nil {
			return f.Row, parse, nil
		}
		return store.LegacyStore, true, nil
	}))
	if err != nil {
		return nil, err
	}
	files := map[int64]Stored{blob.Store: {Blob: blob, Created: created}}
	for i := range out {
		row := blob.Store
		if f := out[i].Find; f != nil {
			row = f.Row
		}
		file, ok := files[row]
		if !ok {
			if file, err = copyInto(blobs, blob, row, !out[i].Find.Known); err != nil {
				return nil, err
			}
			files[row] = file
		}
		out[i].Blob, out[i].Created = file.Blob, file.Created
	}
	return out, nil
}

// copyInto writes the file of blob into the tree of store row: the copy
// of a delivery for a second store.
func copyInto(blobs *blobstore.Store, blob blobstore.Blob, row int64, syncTemp bool) (Stored, error) {
	f, err := blobs.OpenMessageIn(blob.Store, blob.SHA256)
	if err != nil {
		return Stored{}, err
	}
	defer func() { _ = f.Close() }()
	b, created, err := blobs.Put(f, blobstore.StoreFor(func(string) (int64, bool, error) { return row, syncTemp, nil }))
	if err != nil {
		return Stored{}, err
	}
	if b.SHA256 != blob.SHA256 {
		return Stored{}, fmt.Errorf("copy of %s reads as %s", blob.SHA256, b.SHA256)
	}
	return Stored{Blob: b, Created: created}, nil
}

// maxRedos bounds how often a sync or fill redoes a batch that a save
// refused because the account's store changed (store.ErrStoreChanged).
const maxRedos = 3

// redoWork does the lookup and the work of a queued message again, for the
// store the account writes into now, after a save refused its batch
// (store.ErrStoreChanged): its stored file goes through PutFor and
// BuildMeta as the fetched bytes did, so the save gets the work of the
// current store, never of the old one.
func redoWork(ctx context.Context, blobs *blobstore.Store, lookup *store.Lookup, k store.MessageKey) (store.MessageMeta, error) {
	f, err := blobs.OpenMessageIn(k.Store, k.SHA256)
	if err != nil {
		return store.MessageMeta{}, err
	}
	defer func() { _ = f.Close() }()
	stored, err := PutFor(ctx, blobs, f, lookup)
	if err != nil {
		return store.MessageMeta{}, err
	}
	if stored.Blob.SHA256 != k.SHA256 {
		return store.MessageMeta{}, fmt.Errorf("stored file of %s reads as %s", k.SHA256, stored.Blob.SHA256)
	}
	return BuildMeta(blobs, stored, false)
}

// saveRedoing calls save and, while it refuses the batch because the
// account's store changed, redoes the work of each message for the
// current store (redoWork) and saves again, at most maxRedos times. After
// that it returns the refusal: the run stops, and the next one fetches the
// batch again.
func saveRedoing(ctx context.Context, blobs *blobstore.Store, lookup *store.Lookup, metas []store.MessageMeta, save func() error) error {
	err := save()
	for redo := 0; errors.Is(err, store.ErrStoreChanged) && lookup != nil; redo++ {
		if redo == maxRedos {
			return fmt.Errorf("the batch is stored by the next run: %w", err)
		}
		for i := range metas {
			m, rerr := redoWork(ctx, blobs, lookup, metaKey(metas[i]))
			if rerr != nil {
				return rerr
			}
			metas[i] = m
		}
		err = save()
	}
	return err
}

// metaKey is the copy whose file a message's metadata was built from.
func metaKey(m store.MessageMeta) store.MessageKey {
	k := store.MessageKey{SHA256: m.SHA256}
	if m.Lookup != nil {
		k.Store = m.Lookup.Row
	}
	return k
}

// BuildMeta returns the metadata of a stored blob for a save. Headers and
// body text are extracted for messages new to the saving account's store
// (not s.Find.Known), and always with full (./archivum import, tools/demo: the
// work of a new message, without regard to what the store holds). A known
// message keeps Known: its row is not written again (#35). Without a
// lookup (s.Find nil) the message counts as new.
func BuildMeta(blobs *blobstore.Store, s Stored, full bool) (store.MessageMeta, error) {
	blob := s.Blob
	meta := store.MessageMeta{SHA256: blob.SHA256, Size: blob.Size, StoredPath: blob.Path, Lookup: s.Find}
	if s.Find != nil && s.Find.Known {
		meta.Known = true // ON CONFLICT ignores this row
		if !full {
			return meta, nil // the store holds it: nothing to parse
		}
	}
	h, idx, err := extract(blobs, store.MessageKey{Store: blob.Store, SHA256: blob.SHA256})
	if err != nil {
		return meta, err
	}
	meta.MessageID, meta.Subject, meta.From, meta.SentAt = h.MessageID, h.Subject, h.From, h.Date
	meta.IndexData = indexData(h, idx)
	return meta, nil
}

// PutMeta writes r into the blob store for a save into the account and
// returns its metadata (PutFor, then BuildMeta): one message stored the
// way a sync or a delivery stores it.
func PutMeta(ctx context.Context, st *store.Store, blobs *blobstore.Store, r io.Reader, account int64, full bool) (store.MessageMeta, error) {
	stored, err := PutFor(ctx, blobs, r, st.NewLookup(account))
	if err != nil {
		return store.MessageMeta{}, err
	}
	return BuildMeta(blobs, stored, full)
}

// extract parses the headers and the body of a stored message.
func extract(blobs *blobstore.Store, k store.MessageKey) (Headers, mime.Indexed, error) {
	f, err := blobs.OpenMessageIn(k.Store, k.SHA256)
	if err != nil {
		return Headers{}, mime.Indexed{}, err
	}
	defer func() { _ = f.Close() }()
	h := ParseHeaders(io.LimitReader(f, maxHeaderBytes))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return Headers{}, mime.Indexed{}, err
	}
	return h, mime.Index(f), nil
}

func indexData(h Headers, idx mime.Indexed) store.IndexData {
	return store.IndexData{
		BodyText: idx.Text, To: h.To, Cc: h.Cc,
		AttachmentNames: idx.AttachmentNames, HasAttachment: idx.HasAttachment,
		InReplyTo: h.InReplyTo, ReferenceIDs: h.References, ThreadID: h.ThreadID,
	}
}

// folderWriter collects the messages of one folder and commits them in
// batches, together with the folder's last UID.
type folderWriter struct {
	st        *store.Store
	folderID  int64
	batchSize int
	metas     []store.MessageMeta
	locs      []store.Location
	maxUID    uint32
	added     int // messages new to the account, over all batches
	skipped   int // deleted by retention and not archived again
	// flushed is called after each committed batch.
	flushed func(batch int)
	// pending counts the files of the queued messages for the storage
	// gate (#397); every flush settles it. Nil: no gate.
	pending *quota.Pending
	// blobs and lookup, set by a sync and an import, redo the batch's
	// work when a save refuses it because the account's store changed
	// (saveRedoing). Nil lookup: no redo.
	blobs  *blobstore.Store
	lookup *store.Lookup
}

func newFolderWriter(st *store.Store, folderID int64, batchSize int, flushed func(batch int)) *folderWriter {
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	return &folderWriter{st: st, folderID: folderID, batchSize: batchSize, flushed: flushed}
}

// add queues a message and commits the batch when it is full.
func (w *folderWriter) add(ctx context.Context, meta store.MessageMeta, loc store.Location) error {
	w.metas = append(w.metas, meta)
	w.locs = append(w.locs, loc)
	w.maxUID = max(w.maxUID, loc.UID)
	if len(w.metas) >= w.batchSize {
		return w.flush(ctx)
	}
	return nil
}

// below reports whether every queued message has a UID below uid.
func (w *folderWriter) below(uid uint32) bool {
	for _, l := range w.locs {
		if l.UID >= uid {
			return false
		}
	}
	return true
}

// admit asks the storage gate whether the group may store another
// message. When it may not while files of this batch are pending, these
// may be duplicates or what crossed the limit: the batch is committed
// first (the store then tells the gate what it really added) and the gate
// is asked again, so that known mail never pauses a sync or import, and
// new mail stops within one message of the limit.
func (w *folderWriter) admit(ctx context.Context, gate *quota.Gate, group *int64) error {
	err := gate.Admit(group)
	if err == nil || w.pending.Bytes() == 0 {
		return err
	}
	if ferr := w.flush(ctx); ferr != nil {
		return ferr
	}
	return gate.Admit(group)
}

// flush commits the queued messages, if any.
func (w *folderWriter) flush(ctx context.Context) error {
	if len(w.metas) == 0 {
		return nil
	}
	var res store.SaveResult
	err := saveRedoing(ctx, w.blobs, w.lookup, w.metas, func() error {
		var err error
		res, err = w.st.SaveBatch(ctx, w.folderID, w.maxUID, w.metas, w.locs)
		return err
	})
	// Committed (the store told the gate what it added) or failed: either
	// way these files are no longer pending.
	w.pending.Settle()
	if err != nil {
		return err
	}
	w.added += res.Added
	w.skipped += res.Skipped
	batch := len(w.metas)
	w.metas, w.locs = w.metas[:0], w.locs[:0]
	if w.flushed != nil {
		w.flushed(batch)
	}
	return nil
}
