package store

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/store/db"
)

// The feed of an offline copy (pklnx/archivum#245): a device reads the
// change log (offline_changes, 00060) from its cursor on, and walks the
// locations of an account once. docs/development/architecture.md, "Offline
// copies: the change log", describes the protocol.

// ErrResyncRequired is returned for a cursor, or a walk's after value,
// that cannot be continued: the device takes a new cursor and walks its
// accounts again.
var ErrResyncRequired = errors.New("the offline copy must be synced again")

const (
	// offlinePageSize is the number of log entries of a page that concern
	// the user, and of locations of a walk's page.
	offlinePageSize = 1000
	// offlineScanLimit is the number of text entries a page reads at most,
	// those of other users' copies in the same stores included, and of
	// entries about the user's own tags and notes, those on messages they
	// see only through a share or by address included.
	offlineScanLimit = 100_000
	// offlineKeepDays: a device ends after 60 days without a refresh, so
	// no living one falls behind the log.
	offlineKeepDays = 70
	// offlinePruneBatch is the number of entries pruned per transaction.
	offlinePruneBatch = 10_000
)

// The reasons of a new epoch, for its log line.
const (
	EpochDumpRestored    = "a dump was restored"
	EpochOtherDatabase   = "the database is another one than before"
	EpochDatabaseSetBack = "the database was set back"
	EpochReset           = "device-feed reset"
)

// OfflineFeed reads the feed and the walk for the devices of an instance.
type OfflineFeed struct {
	s      *Store
	sealer *crypto.Sealer
	log    *slog.Logger
	// pageSize and scanLimit are offlinePageSize and offlineScanLimit;
	// tests lower them.
	pageSize, scanLimit int
	// beforePosition runs between the reading of a page and the writing
	// of its position; tests hold a request there.
	beforePosition func()
}

// OfflineFeed returns the feed whose cursors sealer seals. log gets a line
// when the feed sets a new epoch.
func (s *Store) OfflineFeed(sealer *crypto.Sealer, log *slog.Logger) *OfflineFeed {
	return &OfflineFeed{s: s, sealer: sealer, log: log, pageSize: offlinePageSize, scanLimit: offlineScanLimit}
}

// OfflinePage is one page of changes.
type OfflinePage struct {
	// Cursor continues after this page.
	Cursor string
	// More: the next page may already have entries.
	More bool
	// Scope is the OfflineScope of this moment. The locations of an
	// account that left it get no removals of their own.
	Scope Scope
	// Accounts are the accounts of Scope with their folders.
	Accounts []OfflineAccount
	// Locations are the changed locations in their present state, by ID.
	Locations []OfflineLocation
	// Removed are the IDs of the locations that are gone.
	Removed []int64
}

// feedPosition is a place in the log: after the entry id of transaction
// xid. With id 0 it is before every entry of that transaction.
type feedPosition struct {
	xid uint64
	id  int64
}

func (p feedPosition) after(o feedPosition) bool {
	return p.xid > o.xid || p.xid == o.xid && p.id > o.id
}

// errSetBack: the cursor is ahead of the database.
var errSetBack = errors.New("the cursor is ahead of the database")

// Changes returns the changes for a user's device after cursor. An empty
// cursor starts: the page has no entries, its cursor is the present end of
// the log, and the device walks its accounts after it. ErrNotFound for a
// device that is not the user's; ErrResyncRequired for a cursor that
// cannot be continued.
func (f *OfflineFeed) Changes(ctx context.Context, userID, deviceID int64, cursor string) (OfflinePage, error) {
	var page OfflinePage
	var epoch pgtype.UUID
	var next feedPosition
	err := f.s.offlineSnapshot(ctx, func(q *db.Queries) error {
		row, err := q.DeviceFeedPosition(ctx, db.DeviceFeedPositionParams{ID: deviceID, UserID: userID})
		if isNoRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		feed, err := q.OfflineFeedState(ctx)
		if err != nil {
			return err
		}
		epoch = feed.Epoch
		if page.Scope, err = offlineScope(ctx, q, userID); err != nil {
			return err
		}
		if page.Accounts, err = offlineAccounts(ctx, q, page.Scope, page.Scope); err != nil {
			return err
		}
		if cursor == "" {
			next = feedPosition{xid: feed.OldestOpen}
			return nil
		}
		from, err := f.checkCursor(cursor, deviceID, row, feed)
		if err != nil {
			return err
		}
		next, err = f.readPage(ctx, q, &page, userID, row.Annotates, from, feed)
		return err
	})
	if errors.Is(err, errSetBack) {
		// Nobody can keep what they read from a database that has been set
		// back, so all cursors go; only once per epoch.
		n, err := f.s.q.ReplaceOfflineEpoch(ctx, epoch)
		if err != nil {
			return OfflinePage{}, err
		}
		if n > 0 {
			logNewEpoch(f.log, EpochDatabaseSetBack)
		}
		return OfflinePage{}, ErrResyncRequired
	}
	if err != nil {
		return OfflinePage{}, err
	}
	if page.Cursor, err = f.sealCursor(epoch.Bytes, deviceID, next); err != nil {
		return OfflinePage{}, err
	}
	if f.beforePosition != nil {
		f.beforePosition()
	}
	if err := f.savePosition(ctx, deviceID, epoch, next); err != nil {
		return OfflinePage{}, err
	}
	return page, nil
}

// checkCursor returns the cursor's position if it can be continued. The
// order matters: only a cursor of this device and of the present epoch may
// say that the database was set back (errSetBack), because that sends
// every device of the instance back to a full sync.
func (f *OfflineFeed) checkCursor(cursor string, deviceID int64, row db.DeviceFeedPositionRow, feed db.OfflineFeedStateRow) (feedPosition, error) {
	c, ok := f.openCursor(cursor)
	switch {
	case !ok || c.device != deviceID:
		return feedPosition{}, ErrResyncRequired
	case c.epoch != feed.Epoch.Bytes:
		return feedPosition{}, ErrResyncRequired
	case row.FeedXid == nil || row.FeedEpoch != feed.Epoch || c.pos.xid > *row.FeedXid || c.pos.xid > feed.NextXid:
		return feedPosition{}, errSetBack
	case c.pos.xid <= feed.Horizon:
		// Its entries, or a part of its transaction, may be pruned.
		return feedPosition{}, ErrResyncRequired
	}
	return c.pos, nil
}

// readPage reads the entries after from into page and returns the position
// after them. It stops before the oldest open transaction: all below it
// have ended, so nothing appears behind the position later. annotates: the
// device also learns of the user's own tags and notes.
func (f *OfflineFeed) readPage(ctx context.Context, q *db.Queries, page *OfflinePage, userID int64, annotates bool, from feedPosition, feed db.OfflineFeedStateRow) (feedPosition, error) {
	accounts := page.Scope.ids()
	stores, err := q.OfflineStores(ctx, accounts)
	if err != nil {
		return feedPosition{}, err
	}
	locs, err := q.OfflineLocationChanges(ctx, db.OfflineLocationChangesParams{
		OfflineAccounts: accounts, AfterXid: from.xid, AfterID: from.id, UntilXid: feed.OldestOpen,
		RowLimit: int32(f.pageSize) + 1, //nolint:gosec // a constant, or a test's
	})
	if err != nil {
		return feedPosition{}, err
	}
	// Where the entries read end, if there may be more of them: the first
	// such place among the text entries and those about tags and notes.
	texts, bound, err := f.messageEntries(from, textEntries(ctx, q, stores, accounts, feed.OldestOpen))
	if err != nil {
		return feedPosition{}, err
	}
	var notes []feedEntry
	if annotates {
		var end *feedPosition
		if notes, end, err = f.messageEntries(from, annotationEntries(ctx, q, userID, accounts, feed.OldestOpen)); err != nil {
			return feedPosition{}, err
		}
		if end != nil && (bound == nil || bound.after(*end)) {
			bound = end
		}
	}

	entries := make([]feedEntry, 0, len(locs)+len(texts)+len(notes))
	add := func(e feedEntry) {
		if bound == nil || !e.pos.after(*bound) {
			entries = append(entries, e)
		}
	}
	for _, r := range locs {
		add(feedEntry{feedPosition{r.Xid, r.ID}, []int64{r.LocationID}})
	}
	for _, e := range slices.Concat(texts, notes) {
		add(e)
	}
	slices.SortFunc(entries, func(a, b feedEntry) int {
		if a.pos.after(b.pos) {
			return 1
		}
		return -1 // ids are unique
	})
	// At the end of the log the position is its end, not the last entry:
	// a user without changes keeps a fresh cursor.
	next := feedPosition{xid: feed.OldestOpen}
	switch {
	case len(entries) > f.pageSize:
		entries = entries[:f.pageSize]
		next, page.More = entries[f.pageSize-1].pos, true
	case bound != nil:
		next, page.More = *bound, true
	}

	var ids []int64
	for _, e := range entries {
		ids = append(ids, e.ids...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	state, err := offlineLocations(ctx, q, feed.Epoch.Bytes, accounts, ids)
	if err != nil {
		return feedPosition{}, err
	}
	if annotates {
		if err := offlineAnnotations(ctx, q, userID, state); err != nil {
			return feedPosition{}, err
		}
	}
	for _, id := range ids {
		if l, ok := state[id]; ok {
			page.Locations = append(page.Locations, l)
		} else {
			page.Removed = append(page.Removed, id)
		}
	}
	return next, nil
}

// feedEntry is a log entry that concerns locations of the user. ids are
// these locations, empty when an earlier entry of the same source has them.
type feedEntry struct {
	pos feedPosition
	ids []int64
}

// messageEntry is a log entry about a message: about the text of its copy
// in a store (kind 2 and 3), or about the user's own tags and notes on it.
type messageEntry struct {
	pos feedPosition
	key messageKey
}

// messageKey is what decides which locations an entry concerns. kind and
// store are 0 for tags and notes.
type messageKey struct {
	kind  int16
	store int64
	sha   string
}

// messageSource is one source of messageEntries.
type messageSource struct {
	// read returns the next entries after a position, oldest first.
	read func(after feedPosition, limit int32) ([]messageEntry, error)
	// locate adds the locations of each of the keys to found; a key
	// without any may be left out.
	locate func(keys []messageKey, found map[messageKey][]int64) error
}

// messageEntries reads the entries of a source after from, oldest first, in
// steps: each step finds the locations of its messages in the accounts, and
// an entry without any is skipped, because it is about other users' copies,
// or its message is seen only through a share, by address, or not at all.
// The locations of a message are looked up once per page and stand at its
// first entry alone, however many entries it has. The first step reads what
// fills a page; the ones after it are there for skipped entries, and each
// is ten times the one before, as a look costs much the same for few
// messages as for many (annotationEntries). It stops when it has more
// entries than a page holds, or has read scanLimit. end is then the last
// entry it read, and a page may not pass it: the ones behind it are read
// next time.
func (f *OfflineFeed) messageEntries(from feedPosition, src messageSource) (entries []feedEntry, end *feedPosition, err error) {
	located, given := map[messageKey][]int64{}, map[messageKey]bool{}
	for read, size := 0, f.pageSize+1; len(entries) <= f.pageSize && read < f.scanLimit; size *= 10 {
		step := min(size, f.scanLimit-read)
		rows, err := src.read(from, int32(step)) //nolint:gosec // constants, or a test's
		if err != nil {
			return nil, nil, err
		}
		read += len(rows)
		var keys []messageKey
		for _, r := range rows {
			if _, ok := located[r.key]; !ok {
				located[r.key] = nil
				keys = append(keys, r.key)
			}
		}
		if len(keys) > 0 {
			if err := src.locate(keys, located); err != nil {
				return nil, nil, err
			}
		}
		for _, r := range rows {
			from = r.pos
			switch ids := located[r.key]; {
			case len(ids) == 0:
			case given[r.key]:
				entries = append(entries, feedEntry{pos: from})
			default:
				given[r.key] = true
				entries = append(entries, feedEntry{from, ids})
			}
		}
		if len(rows) < step {
			return entries, nil, nil
		}
	}
	return entries, &from, nil
}

// The kinds of entries about a text (00060).
const (
	offlineKindText       = 2 // the message's own text
	offlineKindAttachment = 3 // an attachment's, for the locations that show it
)

// textEntries are the entries about the texts of the stores' copies.
func textEntries(ctx context.Context, q *db.Queries, stores, accounts []int64, until uint64) messageSource {
	return messageSource{
		read: func(after feedPosition, limit int32) ([]messageEntry, error) {
			rows, err := q.OfflineTextEntries(ctx, db.OfflineTextEntriesParams{
				Stores: stores, AfterXid: after.xid, AfterID: after.id, UntilXid: until, RowLimit: limit,
			})
			out := make([]messageEntry, len(rows))
			for i, r := range rows {
				out[i] = messageEntry{feedPosition{r.Xid, r.ID}, messageKey{r.Kind, r.StoreID, r.Sha256}}
			}
			return out, err
		},
		locate: func(keys []messageKey, found map[messageKey][]int64) error {
			// Both kinds of a copy with one look.
			p := db.OfflineTextLocationsParams{OfflineAccounts: accounts}
			asked := make(map[messageKey]bool, len(keys))
			for _, k := range keys {
				if k.kind = 0; !asked[k] {
					asked[k] = true
					p.Stores, p.Hashes = append(p.Stores, k.store), append(p.Hashes, k.sha)
				}
			}
			rows, err := q.OfflineTextLocations(ctx, p)
			if err != nil {
				return err
			}
			for k := range asked {
				for _, kind := range []int16{offlineKindText, offlineKindAttachment} {
					k.kind = kind
					found[k] = nil
				}
			}
			for _, r := range rows {
				found[messageKey{offlineKindText, r.StoreID, r.Sha256}] = r.Ids
				found[messageKey{offlineKindAttachment, r.StoreID, r.Sha256}] = r.Showing
			}
			return nil
		},
	}
}

// annotationEntries are the entries about the user's own tags and notes. A
// look for locations costs about one scan of the accounts' index entries,
// however many messages it is for.
func annotationEntries(ctx context.Context, q *db.Queries, userID int64, accounts []int64, until uint64) messageSource {
	local := false
	return messageSource{
		read: func(after feedPosition, limit int32) ([]messageEntry, error) {
			rows, err := q.OfflineAnnotationEntries(ctx, db.OfflineAnnotationEntriesParams{
				UserID: userID, AfterXid: after.xid, AfterID: after.id, UntilXid: until, RowLimit: limit,
			})
			out := make([]messageEntry, len(rows))
			for i, r := range rows {
				out[i] = messageEntry{feedPosition{r.Xid, r.ID}, messageKey{sha: r.Sha256}}
			}
			return out, err
		},
		locate: func(keys []messageKey, found map[messageKey][]int64) error {
			if !local {
				// The plan settings hold for the rest of the snapshot.
				if err := q.LocalHashLookup(ctx); err != nil {
					return err
				}
				local = true
			}
			shas := make([]string, len(keys))
			for i, k := range keys {
				shas[i] = k.sha
			}
			locs, err := q.OfflineHashLocations(ctx, db.OfflineHashLocationsParams{OfflineAccounts: accounts, Hashes: shas})
			for _, l := range locs {
				k := messageKey{sha: l.Sha256}
				found[k] = append(found[k], l.ID)
			}
			return err
		},
	}
}

// savePosition writes the position handed out next to the device's row,
// before the answer goes out: a later cursor above it means that the
// database was set back. It writes only while epoch is the feed's. A
// request that read before a new epoch would else put the old one back,
// and the device's next check would look like a database set back.
func (f *OfflineFeed) savePosition(ctx context.Context, deviceID int64, epoch pgtype.UUID, p feedPosition) error {
	tx, err := f.s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := f.s.q.WithTx(tx)
	if _, err := q.LockDeviceFeed(ctx, deviceID); isNoRows(err) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	n, err := q.SetDeviceFeedPosition(ctx, db.SetDeviceFeedPositionParams{ID: deviceID, Epoch: epoch, Xid: p.xid})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrResyncRequired
	}
	return tx.Commit(ctx)
}

// OfflineWalkPage is one page of a walk.
type OfflineWalkPage struct {
	// Account is the account, as the page's snapshot sees it.
	Account   ScopeAccount
	Locations []OfflineLocation
	// After continues the walk; empty at its end.
	After string
}

// Walk returns the locations of an account of the device's user after the
// value after, by folder, UIDVALIDITY and UID; an empty one starts. The
// device takes its cursor before the walk: what changes meanwhile comes
// through Changes. ErrNotFound for an account outside the OfflineScope
// or a device that is not the user's; ErrResyncRequired for an after value
// of another epoch, device or account, or one that does not open.
func (f *OfflineFeed) Walk(ctx context.Context, userID, deviceID, accountID int64, after string) (OfflineWalkPage, error) {
	var page OfflineWalkPage
	err := f.s.offlineSnapshot(ctx, func(q *db.Queries) error {
		sc, err := offlineScope(ctx, q, userID)
		if err != nil {
			return err
		}
		var ok bool
		if page.Account, ok = sc.Account(accountID); !ok {
			return ErrNotFound
		}
		device, err := q.DeviceFeedPosition(ctx, db.DeviceFeedPositionParams{ID: deviceID, UserID: userID})
		if isNoRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		feed, err := q.OfflineFeedState(ctx)
		if err != nil {
			return err
		}
		at := walkPlace{epoch: feed.Epoch.Bytes, device: deviceID, account: accountID}
		if after != "" {
			from, ok := f.openAfter(after)
			if !ok || from.epoch != at.epoch || from.device != deviceID || from.account != accountID {
				return ErrResyncRequired
			}
			at = from
		}
		rows, err := q.OfflineWalk(ctx, db.OfflineWalkParams{
			AccountID: accountID, AfterFolder: at.folder, AfterUidvalidity: at.uidValidity, AfterUid: at.uid,
			RowLimit: int32(f.pageSize) + 1, //nolint:gosec // a constant, or a test's
		})
		if err != nil {
			return err
		}
		if len(rows) > f.pageSize {
			rows = rows[:f.pageSize]
			last := rows[f.pageSize-1]
			at.folder, at.uidValidity, at.uid = last.FolderID, last.Uidvalidity, last.Uid
			if page.After, err = f.sealAfter(at); err != nil {
				return err
			}
		}
		ids := make([]int64, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		state, err := offlineLocations(ctx, q, feed.Epoch.Bytes, []int64{accountID}, ids)
		if err != nil {
			return err
		}
		if device.Annotates {
			if err := offlineAnnotations(ctx, q, userID, state); err != nil {
				return err
			}
		}
		page.Locations = make([]OfflineLocation, 0, len(ids))
		for _, id := range ids {
			page.Locations = append(page.Locations, state[id])
		}
		return nil
	})
	if err != nil {
		return OfflineWalkPage{}, err
	}
	return page, nil
}

// feedCursor is what a cursor holds, and walkPlace what an after value
// holds. Both are sealed with the instance's secret key and always of the
// same length: a client can neither read nor make one.
type feedCursor struct {
	epoch  [16]byte
	device int64
	pos    feedPosition
}

type walkPlace struct {
	epoch                    [16]byte
	device, account          int64
	folder, uidValidity, uid int64
}

// offlineValueVersion is the first byte of both.
const offlineValueVersion = 1

var (
	cursorContext = []byte("offline-feed:cursor")
	afterContext  = []byte("offline-feed:after")
)

func (f *OfflineFeed) sealCursor(epoch [16]byte, device int64, p feedPosition) (string, error) {
	return f.sealValue(cursorContext, epoch, device, int64(p.xid), p.id) //nolint:gosec // its bits, see openCursor
}

func (f *OfflineFeed) openCursor(v string) (feedCursor, bool) {
	epoch, n, ok := f.openValue(cursorContext, v, 3)
	if !ok {
		return feedCursor{}, false
	}
	return feedCursor{epoch: epoch, device: n[0], pos: feedPosition{xid: uint64(n[1]), id: n[2]}}, true //nolint:gosec // see sealCursor
}

func (f *OfflineFeed) sealAfter(p walkPlace) (string, error) {
	return f.sealValue(afterContext, p.epoch, p.device, p.account, p.folder, p.uidValidity, p.uid)
}

func (f *OfflineFeed) openAfter(v string) (walkPlace, bool) {
	epoch, n, ok := f.openValue(afterContext, v, 5)
	if !ok {
		return walkPlace{}, false
	}
	return walkPlace{epoch: epoch, device: n[0], account: n[1], folder: n[2], uidValidity: n[3], uid: n[4]}, true
}

func (f *OfflineFeed) sealValue(associated []byte, epoch [16]byte, numbers ...int64) (string, error) {
	b := append([]byte{offlineValueVersion}, epoch[:]...)
	for _, n := range numbers {
		b = binary.BigEndian.AppendUint64(b, uint64(n)) //nolint:gosec // its bits only
	}
	sealed, err := f.sealer.Seal(b, associated)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// openValue opens a value of sealValue with count numbers; ok is false for
// another key, version or length.
func (f *OfflineFeed) openValue(associated []byte, v string, count int) (epoch [16]byte, numbers []int64, ok bool) {
	sealed, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return epoch, nil, false
	}
	b, err := f.sealer.Open(sealed, associated)
	if err != nil || len(b) != 17+8*count || b[0] != offlineValueVersion {
		return epoch, nil, false
	}
	copy(epoch[:], b[1:17])
	for b = b[17:]; len(b) > 0; b = b[8:] {
		numbers = append(numbers, int64(binary.BigEndian.Uint64(b))) //nolint:gosec // see sealValue
	}
	return epoch, numbers, true
}

func logNewEpoch(log *slog.Logger, reason string) {
	log.Warn("new epoch of the offline feed: every device syncs its offline copy again", "reason", reason)
}

// NewOfflineEpoch sets a new epoch, which refuses every cursor given out
// so far, and logs reason (one of the Epoch constants). It empties the log
// and takes over the identity of the database: transaction ids and the
// horizon of a dump can lie ahead of this database's counter. It does
// nothing in a restored database from before the change log: the migration
// creates the epoch there.
func (s *Store) NewOfflineEpoch(ctx context.Context, log *slog.Logger, reason string) error {
	_, err := s.newOfflineEpoch(ctx, log, reason, func(db.LockOfflineFeedRow) bool { return true })
	return err
}

// CheckOfflineIdentity sets a new epoch if the feed was written in another
// database: a dump loaded by hand into another cluster, or into a database
// created again. serve calls it before it is ready.
func (s *Store) CheckOfflineIdentity(ctx context.Context, log *slog.Logger) (changed bool, err error) {
	return s.newOfflineEpoch(ctx, log, EpochOtherDatabase, func(r db.LockOfflineFeedRow) bool {
		return r.Identity != r.CurrentIdentity
	})
}

func (s *Store) newOfflineEpoch(ctx context.Context, log *slog.Logger, reason string, needed func(db.LockOfflineFeedRow) bool) (bool, error) {
	var set bool
	err := s.inTx(ctx, func(q *db.Queries) error {
		set = false
		exists, err := q.OfflineFeedExists(ctx)
		if err != nil || !exists {
			return err
		}
		row, err := q.LockOfflineFeed(ctx)
		if err != nil {
			return err
		}
		if !needed(row) {
			return nil
		}
		if _, err := q.DeleteOfflineChanges(ctx); err != nil {
			return err
		}
		set = true
		return q.ResetOfflineFeed(ctx)
	})
	if err != nil {
		return false, fmt.Errorf("set a new epoch of the offline feed: %w", err)
	}
	if set {
		logNewEpoch(log, reason)
	}
	return set, nil
}

// PruneOfflineChanges deletes the log entries older than 70 days, in
// batches of 10,000, each with the horizon in its transaction: a cursor at
// or below it is refused, one above it has missed nothing. Entries of
// transactions at or above the oldest open one stay.
func (s *Store) PruneOfflineChanges(ctx context.Context) (int64, error) {
	return s.pruneOfflineChanges(ctx, offlinePruneBatch, 0)
}

// pruneOfflineChanges prunes up to batches batches; 0 is no limit.
func (s *Store) pruneOfflineChanges(ctx context.Context, batch int32, batches int) (int64, error) {
	var total int64
	for i := 0; batches == 0 || i < batches; i++ {
		var xids []uint64
		err := s.inTx(ctx, func(q *db.Queries) error {
			if _, err := q.LockOfflineFeed(ctx); err != nil {
				return err
			}
			var err error
			xids, err = q.PruneOfflineChanges(ctx, db.PruneOfflineChangesParams{KeepDays: offlineKeepDays, RowLimit: batch})
			if err != nil || len(xids) == 0 {
				return err
			}
			return q.RaiseOfflineHorizon(ctx, slices.Max(xids))
		})
		if err != nil {
			return total, err
		}
		total += int64(len(xids))
		if len(xids) < int(batch) {
			break
		}
	}
	return total, nil
}

// OfflineFeedWaiting returns how long the oldest change has waited that the
// feed holds back: a transaction that began before it is still open, in any
// database of the server. 0 without one. Entries above that transaction are
// not pruned either.
func (s *Store) OfflineFeedWaiting(ctx context.Context) (time.Duration, error) {
	secs, err := s.q.OfflineFeedWaiting(ctx)
	return time.Duration(max(secs, 0) * float64(time.Second)), err
}
