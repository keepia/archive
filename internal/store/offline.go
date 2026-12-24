package store

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store/db"
)

// What a device may keep offline, and how an entry names it
// (pklnx/archivum#245; offline_feed.go reads the changes).

// OfflineScope returns the accounts whose mail a user's devices may keep:
// their own ones (OwnerScope: removed ones included, shared ones and those
// read by address never), without the encrypted accounts of a customer
// group with "no offline copies".
func (s *Store) OfflineScope(ctx context.Context, userID int64) (Scope, error) {
	var sc Scope
	err := s.offlineSnapshot(ctx, func(q *db.Queries) error {
		var err error
		sc, err = offlineScope(ctx, q, userID)
		return err
	})
	return sc, err
}

// offlineScope reads the OfflineScope on q, so in the snapshot of the data
// it is used for.
func offlineScope(ctx context.Context, q *db.Queries, userID int64) (Scope, error) {
	_, sc, err := offlineScopes(ctx, q, userID)
	return sc, err
}

// offlineScopes returns the user's own accounts and, of them, the
// OfflineScope.
func offlineScopes(ctx context.Context, q *db.Queries, userID int64) (own, allowed Scope, err error) {
	rows, err := q.ListScopeAccounts(ctx, db.ListScopeAccountsParams{UserID: userID, IncludeShared: false})
	if err != nil {
		return Scope{}, Scope{}, err
	}
	own, _ = scopeOf(userID, rows)
	blocked, err := q.OfflineBlockedAccounts(ctx, userID)
	if err != nil {
		return Scope{}, Scope{}, err
	}
	return own, own.filter(func(a ScopeAccount) bool { return !slices.Contains(blocked, a.ID) }), nil
}

// OfflineAccount is an own account as the user's devices see it.
type OfflineAccount struct {
	ID      int64
	Name    string
	Kind    AccountKind
	Removed bool
	// Blocked: the customer group rules out an offline copy of it; its
	// folders are not named then.
	Blocked bool
	Folders []OfflineFolder
}

// OfflineFolder is a folder of an OfflineAccount.
type OfflineFolder struct {
	ID          int64
	Name        string
	Delimiter   *string
	UIDValidity uint32
}

// OfflineAccounts returns a user's own accounts with their folders, the
// blocked ones included.
func (s *Store) OfflineAccounts(ctx context.Context, userID int64) ([]OfflineAccount, error) {
	var out []OfflineAccount
	err := s.offlineSnapshot(ctx, func(q *db.Queries) error {
		own, allowed, err := offlineScopes(ctx, q, userID)
		if err != nil {
			return err
		}
		out, err = offlineAccounts(ctx, q, own, allowed)
		return err
	})
	return out, err
}

// offlineAccounts returns the accounts of own with the folders of those in
// allowed; the others are blocked.
func offlineAccounts(ctx context.Context, q *db.Queries, own, allowed Scope) ([]OfflineAccount, error) {
	rows, err := q.OfflineFolders(ctx, allowed.ids())
	if err != nil {
		return nil, err
	}
	folders := map[int64][]OfflineFolder{}
	for _, f := range rows {
		folders[f.AccountID] = append(folders[f.AccountID], OfflineFolder{
			ID: f.ID, Name: f.Name, Delimiter: f.Delimiter, UIDValidity: uint32(f.Uidvalidity), //nolint:gosec // written from uint32
		})
	}
	out := make([]OfflineAccount, 0, len(own.Accounts))
	for _, a := range own.Accounts {
		_, ok := allowed.Account(a.ID)
		out = append(out, OfflineAccount{ID: a.ID, Name: a.Name, Kind: a.Kind, Removed: a.Removed, Blocked: !ok, Folders: folders[a.ID]})
	}
	return out, nil
}

// offlineSnapshot runs fn in one REPEATABLE READ, read-only transaction:
// scope, epoch, entries and locations are of one moment.
func (s *Store) offlineSnapshot(ctx context.Context, fn func(*db.Queries) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(s.q.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// OfflineLocation is the state of one location in the feed and the walk.
type OfflineLocation struct {
	ID           int64
	AccountID    int64
	FolderID     int64
	SHA256       string
	Size         int64
	UIDValidity  uint32
	UID          uint32
	Flags        []string
	InternalDate *time.Time
	SentAt       *time.Time
	SortAt       *time.Time
	GoneAt       *time.Time
	// Text names the text this location shows (textTag). The same message
	// with the same tag has the same text, except that the text of an
	// attachment with status truncated can be cut at another length.
	Text string
	// Envelope names the location's SMTP envelope (envelopeValue), empty
	// without one. It belongs to this location ID alone.
	Envelope string
	// Annotation names the state of the user's own tags and note on the
	// message (Annotation.Version), empty without any. nil for a device
	// without ScopeAnnotate.
	Annotation *string
}

// offlineLocations returns the state of the locations among ids that are
// in accounts, by ID. The others are gone, or not the user's.
func offlineLocations(ctx context.Context, q *db.Queries, epoch [16]byte, accounts, ids []int64) (map[int64]OfflineLocation, error) {
	out := make(map[int64]OfflineLocation, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.OfflineLocations(ctx, db.OfflineLocationsParams{Ids: ids, OfflineAccounts: accounts})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		l := OfflineLocation{
			ID: r.ID, AccountID: r.AccountID, FolderID: r.FolderID, SHA256: r.Sha256, Size: r.Size,
			UIDValidity: uint32(r.Uidvalidity), UID: uint32(r.Uid), //nolint:gosec // written from uint32
			Flags: r.Flags, InternalDate: r.InternalDate, SentAt: r.SentAt, SortAt: r.SortAt, GoneAt: r.GoneAt,
			Text: textTag(r),
		}
		if r.EnvelopeRevision != nil {
			l.Envelope = envelopeValue(epoch, r.Sha256, *r.EnvelopeRevision)
		}
		out[l.ID] = l
	}
	return out, nil
}

// offlineAnnotations sets Annotation on every location, for a device of
// the user that has ScopeAnnotate.
func offlineAnnotations(ctx context.Context, q *db.Queries, userID int64, locations map[int64]OfflineLocation) error {
	if len(locations) == 0 {
		return nil
	}
	shas := make([]string, 0, len(locations))
	for _, l := range locations {
		shas = append(shas, l.SHA256)
	}
	slices.Sort(shas)
	rows, err := q.AnnotationVersions(ctx, db.AnnotationVersionsParams{UserID: userID, Hashes: slices.Compact(shas)})
	if err != nil {
		return err
	}
	versions := make(map[string]string, len(rows))
	for _, r := range rows {
		versions[r.Sha256] = r.Version.String()
	}
	for id, l := range locations {
		v := versions[l.SHA256]
		l.Annotation = &v
		locations[id] = l
	}
	return nil
}

// textTag is a hash over the versions the text of a location is made from:
// the index version of the message and, if the location shows attachment
// texts and its copy has any, the version of their extraction with each
// part, status and OCR version. For a message without a date it covers
// the time the copy was stored, which is then its sort date and can differ
// between stores. It names no content, account or store. The columns are
// in the list of TestOfflineColumns: a new one needs a decision there.
func textTag(r db.OfflineLocationsRow) string {
	in := "text/1 " + strconv.Itoa(int(r.IndexVersion))
	if r.SentAt == nil {
		in += " stored " + strconv.FormatInt(r.CreatedAt.UnixMicro(), 10)
	}
	if r.Parts != "" {
		in += " attachments " + strconv.Itoa(int(r.AttachmentVersion)) + " " + r.Parts
	}
	return offlineHash([]byte(in))
}

// envelopeValue is a hash over the feed's epoch, the message and the
// envelope's revision. A restore sets revisions and location IDs back, and
// both are given out again with other recipients; the epoch tells them
// apart.
func envelopeValue(epoch [16]byte, sha string, revision int32) string {
	in := append([]byte("envelope/1 "), epoch[:]...)
	in = append(in, sha...)
	return offlineHash(binary.BigEndian.AppendUint32(in, uint32(revision))) //nolint:gosec // its bits only
}

func offlineHash(in []byte) string {
	h := sha256.Sum256(in)
	return base64.RawURLEncoding.EncodeToString(h[:16])
}
