package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/text/unicode/norm"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store/db"
)

// Users' own tags and notes on messages (pklnx/archivum#269): one entry per
// user and message, only for its author and only while they see the message.
// See docs/development/architecture.md, "Tags and notes". Their sealed form
// is in annotations_seal.go.

// annotationLockClass is the first key of the advisory lock that lets only
// one change of a user's entries run at a time ("mk" in ASCII); the second
// key is the user ID. It is only ever tried, so nothing waits for it.
const annotationLockClass = 0x6d6b

// Limits of one entry and of one request.
const (
	MaxAnnotationChanges = 100
	MaxNoteBytes         = 16 << 10
	MaxTagLength         = 64 // characters
	MaxTagsPerMessage    = 32
)

// annotationLimits are the limits per user and the sizes of the pages.
// Variables for tests.
var annotationLimits = struct {
	messages, bytes     int64 // of a user's entries
	pageRows, pageBytes int64 // of AnnotationPage
	sweepRows           int32
	formRows            int32 // of a change of form and of verify
}{messages: 50_000, bytes: 32 << 20, pageRows: 200, pageBytes: 1 << 20, sweepRows: 1000, formRows: 500}

var (
	// ErrAnnotationInvalid means a malformed change; the request changed
	// nothing.
	ErrAnnotationInvalid = errors.New("invalid change of tags or notes")
	// ErrAnnotationsBusy means another change of the user's entries is
	// running.
	ErrAnnotationsBusy = errors.New("another change of the user's tags and notes is running")
	// ErrAnnotationsLocked means that a content key is being created or
	// retired and the entries change their form with it.
	ErrAnnotationsLocked = errors.New("tags and notes cannot be changed right now")
)

// Annotation is a user's own entry on a message. The versions are opaque:
// each change gives a new one, the note's only a change of the note.
type Annotation struct {
	SHA256  string
	Version pgtype.UUID
	Tags    []string // never nil, in the order they were added
	// Note is empty without a note; NoteVersion is then not valid.
	Note        string
	NoteVersion pgtype.UUID
	ChangedAt   time.Time
}

// bytes is what the entry counts in the total; 0 is no entry.
func (a *Annotation) bytes() int64 {
	n := len(a.Note)
	for _, t := range a.Tags {
		n += len(t)
	}
	return int64(n)
}

// AnnotationChange is what a client wants changed on one message.
type AnnotationChange struct {
	SHA256              string
	AddTags, RemoveTags []string
	Note                *NoteChange // nil: the note is not touched
}

// NoteChange replaces the note, with an empty Text it deletes it. Base is
// the NoteVersion the user's edit started from, not valid for no note.
type NoteChange struct {
	Text string
	Base pgtype.UUID
}

// DetailAnnotationChanges is the audit detail with one element per changed
// message.
const DetailAnnotationChanges = "changes"

// Results of a change (AnnotationResult.Result) and of its note
// (AnnotationResult.Note).
const (
	AnnotationDone     = "done"
	AnnotationNotFound = "not_found"
	// AnnotationUnreadable: the entry is damaged (it does not open), and
	// nothing changed.
	AnnotationUnreadable = "unreadable"

	NoteOK       = "ok"
	NoteConflict = "conflict"
	NoteLimit    = "limit"
)

// Limits a change can reach (AnnotationResult.Limits).
const (
	LimitTagsPerMessage = "tags_per_message"
	LimitNoteSize       = "note_size"
	LimitMessages       = "messages"
	LimitTotalSize      = "total_size"
)

var annotationLimitNames = []string{LimitTagsPerMessage, LimitNoteSize, LimitMessages, LimitTotalSize}

// AnnotationResult is what became of one change.
type AnnotationResult struct {
	SHA256 string
	Result string
	// TagsNotAdded are the tags a limit kept out.
	TagsNotAdded []string
	Note         string   // empty when the change had none
	Limits       []string // the limits reached
	// Changed: the change had an effect.
	Changed bool
	// Current is the entry after the request, nil without one.
	Current *Annotation
}

var annotationHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// normalizeChanges checks a request and returns it in the form that is
// stored: line ends as LF, no white space around a note, each tag once.
func normalizeChanges(changes []AnnotationChange) ([]AnnotationChange, error) {
	if len(changes) > MaxAnnotationChanges {
		return nil, fmt.Errorf("%w: more than %d changes", ErrAnnotationInvalid, MaxAnnotationChanges)
	}
	out := make([]AnnotationChange, len(changes))
	seen := map[string]bool{}
	for i, c := range changes {
		if !annotationHash.MatchString(c.SHA256) || seen[c.SHA256] {
			return nil, fmt.Errorf("%w: each change needs a SHA-256 of its own", ErrAnnotationInvalid)
		}
		seen[c.SHA256] = true
		n := AnnotationChange{SHA256: c.SHA256}
		// Each tag once and with one look: a request can name very many.
		removed := make(map[string]bool, len(c.RemoveTags))
		for _, t := range c.RemoveTags {
			if removed[t] {
				continue
			}
			if !validTag(t) {
				return nil, fmt.Errorf("%w: a tag", ErrAnnotationInvalid)
			}
			removed[t] = true
			n.RemoveTags = append(n.RemoveTags, t)
		}
		added := make(map[string]bool, len(c.AddTags))
		for _, t := range c.AddTags {
			if added[t] {
				continue
			}
			if !validTag(t) {
				return nil, fmt.Errorf("%w: a tag", ErrAnnotationInvalid)
			}
			if removed[t] {
				return nil, fmt.Errorf("%w: a tag to add and to remove", ErrAnnotationInvalid)
			}
			added[t] = true
			n.AddTags = append(n.AddTags, t)
		}
		if c.Note != nil {
			// PostgreSQL stores no NUL in a text.
			if !utf8.ValidString(c.Note.Text) || strings.ContainsRune(c.Note.Text, 0) {
				return nil, fmt.Errorf("%w: the text of a note", ErrAnnotationInvalid)
			}
			n.Note = &NoteChange{Text: normalizeNote(c.Note.Text)}
			if c.Note.Base.Valid {
				n.Note.Base = c.Note.Base
			}
		}
		out[i] = n
	}
	return out, nil
}

// validTag: 1 to MaxTagLength characters in NFC, without white space at
// the ends or control characters. A client checks a tag when it is typed.
func validTag(t string) bool {
	return t != "" && utf8.ValidString(t) && utf8.RuneCountInString(t) <= MaxTagLength &&
		strings.TrimSpace(t) == t && !strings.ContainsFunc(t, unicode.IsControl) && norm.NFC.IsNormalString(t)
}

func normalizeNote(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s))
}

// annotationTotals is what a user's entries take of the limits.
type annotationTotals struct{ messages, bytes int64 }

// reached are the limits that an entry of size bytes would pass with more
// bytes of content.
func (t *annotationTotals) reached(size, more int64) []string {
	var out []string
	if size == 0 && t.messages >= annotationLimits.messages {
		out = append(out, LimitMessages)
	}
	if t.bytes+more > annotationLimits.bytes {
		out = append(out, LimitTotalSize)
	}
	return out
}

// moved counts an entry that went from one size to another.
func (t *annotationTotals) moved(from, to int64) {
	t.bytes += to - from
	switch {
	case from == 0 && to > 0:
		t.messages++
	case from > 0 && to == 0:
		t.messages--
	}
}

// apply is the conflict rule: it applies c to the entry a (empty for none)
// and the user's totals t, and reports what changed. Tags come off first,
// then on, one by one, then the note: what a limit or a conflict refuses
// does not hold up the rest, and a limit is asked only for what makes the
// entry larger.
func (c *AnnotationChange) apply(a *Annotation, t *annotationTotals) (r AnnotationResult, e annotationEffect) {
	r = AnnotationResult{SHA256: c.SHA256, Result: AnnotationDone}
	limits := map[string]bool{}
	refused := func(names []string) bool {
		for _, n := range names {
			limits[n] = true
		}
		return len(names) > 0
	}
	for _, tag := range c.RemoveTags {
		if i := slices.Index(a.Tags, tag); i >= 0 {
			size := a.bytes()
			a.Tags = slices.Delete(a.Tags, i, i+1)
			t.moved(size, a.bytes())
			e.removed++
		}
	}
	for _, tag := range c.AddTags {
		if slices.Contains(a.Tags, tag) {
			continue
		}
		size := a.bytes()
		over := t.reached(size, int64(len(tag)))
		if len(a.Tags) >= MaxTagsPerMessage {
			over = append(over, LimitTagsPerMessage)
		}
		if refused(over) {
			r.TagsNotAdded = append(r.TagsNotAdded, tag)
			continue
		}
		a.Tags = append(a.Tags, tag)
		t.moved(size, a.bytes())
		e.added++
	}
	if n := c.Note; n != nil {
		size, more := a.bytes(), int64(len(n.Text)-len(a.Note))
		var over []string
		if len(n.Text) > MaxNoteBytes {
			over = append(over, LimitNoteSize)
		}
		if more > 0 {
			over = append(over, t.reached(size, more)...)
		}
		switch {
		case n.Text == a.Note:
			r.Note = NoteOK
		case n.Base != a.NoteVersion:
			r.Note = NoteConflict
		case refused(over):
			r.Note = NoteLimit
		default:
			r.Note = NoteOK
			a.Note = n.Text
			t.moved(size, a.bytes())
			e.note = true
		}
	}
	for _, n := range annotationLimitNames {
		if limits[n] {
			r.Limits = append(r.Limits, n)
		}
	}
	r.Changed = e != annotationEffect{}
	return r, e
}

// annotationEffect is what a change did to an entry.
type annotationEffect struct {
	added, removed int // tags
	note           bool
}

// detail is the effect for the audit log: counts, and whether the note was
// set or removed. Never a tag, a text or a length.
func (e annotationEffect) detail(a *Annotation) map[string]any {
	d := map[string]any{"sha256": a.SHA256, "tags_added": e.added, "tags_removed": e.removed}
	if e.note {
		if d["note"] = "set"; a.Note == "" {
			d["note"] = "removed"
		}
	}
	return d
}

// ChangeAnnotations applies the changes of one request to the user's own
// entries, all in one transaction, and returns one result per change, in
// order. A message the user does not see now is AnnotationNotFound, as one
// that does not exist, and a damaged entry AnnotationUnreadable.
// ErrAnnotationInvalid, ErrAnnotationsBusy, ErrAnnotationsLocked,
// contentcrypt.ErrKeysNotOpen (nobody can tell what the user sees, or seal
// it) and ErrNotFound (the user is gone) change nothing. The entry of
// WithAudit gets the number of changed messages and the list of what was
// done to each; a request without an effect writes none.
//
// Lock order: the table, then the user's row, then the user's turn, then
// the entries by hash. The table's lock and the turn are only tried. The
// live content key is read after the table's lock, in a statement of its
// own: read before, one created in between would leave a plaintext entry
// beside it. The user's row comes before the entries because the removal of
// the user holds it when it deletes them (DeleteUser), and an insert would
// ask for it after them.
func (s *Store) ChangeAnnotations(ctx context.Context, userID int64, changes []AnnotationChange) ([]AnnotationResult, error) {
	if userID < 1 || userID > math.MaxInt32 {
		return nil, fmt.Errorf("user id %d out of range for the lock of tags and notes", userID)
	}
	changes, err := normalizeChanges(changes)
	if err != nil {
		return nil, err
	}
	shas := make([]string, len(changes))
	for i, c := range changes {
		shas[i] = c.SHA256
	}
	var seen map[string]bool
	err = s.visibleSnapshot(ctx, userID, func(_ *db.Queries, _ *contentcrypt.Keys, visible visibleFunc) error {
		seen, err = visible(shas)
		return err
	})
	if err != nil {
		return nil, err
	}
	shas = slices.DeleteFunc(shas, func(sha string) bool { return !seen[sha] })
	results := make([]AnnotationResult, len(changes))
	err = s.withLiveKeys(func(keys *contentcrypt.Keys) error {
		return s.inTx(ctx, func(q *db.Queries) error {
			return changeAnnotations(ctx, q, keys, userID, changes, shas, results)
		})
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// changeAnnotations is the transaction of ChangeAnnotations: it fills
// results. shas are the messages of changes that the user sees.
func changeAnnotations(ctx context.Context, q *db.Queries, keys *contentcrypt.Keys, userID int64, changes []AnnotationChange, shas []string, results []AnnotationResult) error {
	if err := q.TryLockAnnotationTable(ctx); err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" { // lock_not_available
			return ErrAnnotationsLocked
		}
		return err
	}
	w := annotationWriter{q: q, user: userID, keys: keys}
	var err error
	if w.key, err = liveKey(ctx, q, keys); err != nil {
		return err
	}
	if u, err := q.KeyShareUser(ctx, userID); err != nil {
		return err
	} else if len(u) == 0 {
		return ErrNotFound
	}
	turn, err := q.TryAnnotationTurn(ctx, db.TryAnnotationTurnParams{Class: annotationLockClass, UserID: int32(userID)}) //nolint:gosec // range checked by ChangeAnnotations
	if err != nil {
		return err
	}
	if !turn {
		return ErrAnnotationsBusy
	}
	rows, err := q.LockAnnotations(ctx, db.LockAnnotationsParams{UserID: userID, Hashes: shas})
	if err != nil {
		return err
	}
	entries := make(map[string]*Annotation, len(rows))
	damaged := map[string]bool{}
	for _, r := range rows {
		if a, err := openAnnotation(keys, userID, db.AnnotationsOfRow(r)); err != nil {
			damaged[r.Sha256] = true
		} else {
			entries[r.Sha256] = &a
		}
	}
	// After the locks: the sweep can only have made it less since.
	sum, err := q.AnnotationTotals(ctx, userID)
	if err != nil {
		return err
	}
	totals := annotationTotals{messages: sum.Messages, bytes: sum.Bytes}
	for i := range changes {
		c := &changes[i]
		switch {
		case !slices.Contains(shas, c.SHA256):
			results[i] = AnnotationResult{SHA256: c.SHA256, Result: AnnotationNotFound}
		case damaged[c.SHA256]:
			results[i] = AnnotationResult{SHA256: c.SHA256, Result: AnnotationUnreadable}
		default:
			if results[i], err = w.change(ctx, c, entries[c.SHA256], &totals); err != nil {
				return err
			}
		}
	}
	if len(w.effects) == 0 {
		skipAudit(ctx)
	} else if e := auditFrom(ctx); e != nil {
		e.Detail("messages", len(w.effects))
		e.Detail(DetailAnnotationChanges, w.effects)
	}
	return nil
}

// annotationWriter writes a user's entries: sealed under key, the live
// content key, or in plaintext when there is none (0).
type annotationWriter struct {
	q    *db.Queries
	user int64
	keys *contentcrypt.Keys
	key  uint16
	// effects are the details of the changes with an effect, for the audit
	// log.
	effects []any
}

// change applies c to the locked entry a, nil for none, and writes it.
func (w *annotationWriter) change(ctx context.Context, c *AnnotationChange, a *Annotation, t *annotationTotals) (AnnotationResult, error) {
	if a == nil {
		a = &Annotation{SHA256: c.SHA256, Tags: []string{}}
	}
	r, e := c.apply(a, t)
	size := a.bytes()
	if r.Changed {
		w.effects = append(w.effects, e.detail(a))
	}
	switch {
	case !r.Changed:
	case size == 0:
		if err := w.q.DeleteAnnotation(ctx, db.DeleteAnnotationParams{UserID: w.user, Sha256: a.SHA256}); err != nil {
			return r, err
		}
	default:
		p := db.SaveAnnotationParams{UserID: w.user, Sha256: a.SHA256, Size: int32(size), HasNote: a.Note != "", NoteChanged: e.note} //nolint:gosec // bounded by the limits of an entry
		if w.key != 0 {
			var err error
			if p.Sealed, err = sealAnnotation(w.keys, w.user, a); err != nil {
				return r, err
			}
			id := int16(w.key) //nolint:gosec // the ID of a row of content_keys, a SMALLINT
			p.KeyID = &id
		} else {
			p.Tags = a.Tags
			if a.Note != "" {
				p.Note = &a.Note
			}
		}
		row, err := w.q.SaveAnnotation(ctx, p)
		if err != nil {
			return r, err
		}
		a.Version, a.NoteVersion, a.ChangedAt = row.Version, row.NoteVersion, row.ChangedAt
	}
	if size > 0 {
		r.Current = a
	}
	return r, nil
}

// AnnotationSet is what a read of a user's entries found, by hash.
type AnnotationSet struct {
	Entries []Annotation
	// Unreadable are the messages whose entry is damaged: it does not open.
	// They are named so that a device keeps the copy it has.
	Unreadable []string
}

// Annotations returns the user's entries on the messages in shas that they
// see now. The others are missing, whatever the reason.
func (s *Store) Annotations(ctx context.Context, userID int64, shas []string) (AnnotationSet, error) {
	var out AnnotationSet
	err := s.visibleSnapshot(ctx, userID, func(q *db.Queries, keys *contentcrypt.Keys, visible visibleFunc) error {
		var err error
		out, err = visibleAnnotations(ctx, q, keys, userID, shas, visible)
		return err
	})
	return out, err
}

func visibleAnnotations(ctx context.Context, q *db.Queries, keys *contentcrypt.Keys, userID int64, shas []string, visible visibleFunc) (AnnotationSet, error) {
	var out AnnotationSet
	seen, err := visible(shas)
	if err != nil {
		return out, err
	}
	shas = slices.DeleteFunc(slices.Clone(shas), func(sha string) bool { return !seen[sha] })
	rows, err := q.AnnotationsOf(ctx, db.AnnotationsOfParams{UserID: userID, Hashes: shas})
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		if a, err := openAnnotation(keys, userID, r); err != nil {
			out.Unreadable = append(out.Unreadable, r.Sha256)
		} else {
			out.Entries = append(out.Entries, a)
		}
	}
	return out, nil
}

// AnnotationPage returns the user's entries after the hash after ("" at
// the start), by hash, and the after of the next page, "" at the end. A
// page ends at 200 entries or 1 MiB of content; entries on messages the
// user does not see are left out, so it can be short or empty before the
// end.
func (s *Store) AnnotationPage(ctx context.Context, userID int64, after string) (page AnnotationSet, next string, err error) {
	rows := annotationLimits.pageRows
	err = s.visibleSnapshot(ctx, userID, func(q *db.Queries, keys *contentcrypt.Keys, visible visibleFunc) error {
		names, err := q.AnnotationKeys(ctx, db.AnnotationKeysParams{UserID: userID, After: after, RowLimit: int32(rows) + 1}) //nolint:gosec // small
		if err != nil {
			return err
		}
		var shas []string
		var size int64
		for _, k := range names {
			size += int64(k.Size)
			if len(shas) > 0 && (int64(len(shas)) == rows || size > annotationLimits.pageBytes) {
				next = shas[len(shas)-1]
				break
			}
			shas = append(shas, k.Sha256)
		}
		page, err = visibleAnnotations(ctx, q, keys, userID, shas, visible)
		return err
	})
	if err != nil {
		return AnnotationSet{}, "", err
	}
	return page, next, nil
}

// SweepAnnotations deletes the entries on messages that their user no
// longer sees, whatever ended that: a deletion, a share, an access by
// address, a move. A user whose scope cannot be read is skipped, and err
// names them; their entries stay for the next sweep.
func (s *Store) SweepAnnotations(ctx context.Context) (deleted int64, err error) {
	users, err := s.q.AnnotationUsers(ctx)
	if err != nil {
		return 0, err
	}
	var errs []error
	for _, id := range users {
		n, err := s.sweepAnnotations(ctx, id)
		deleted += n
		if ctx.Err() != nil {
			return deleted, ctx.Err()
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("user %d: %w", id, err))
		}
	}
	return deleted, errors.Join(errs...)
}

func (s *Store) sweepAnnotations(ctx context.Context, userID int64) (deleted int64, err error) {
	for after, more := "", true; more; {
		p := db.SweepAnnotationsParams{UserID: userID}
		err := s.visibleSnapshot(ctx, userID, func(q *db.Queries, _ *contentcrypt.Keys, visible visibleFunc) error {
			keys, err := q.AnnotationKeys(ctx, db.AnnotationKeysParams{UserID: userID, After: after, RowLimit: annotationLimits.sweepRows})
			if err != nil {
				return err
			}
			more = len(keys) == int(annotationLimits.sweepRows)
			shas := make([]string, len(keys))
			for i, k := range keys {
				shas[i], after = k.Sha256, k.Sha256
			}
			seen, err := visible(shas)
			if err != nil {
				return err
			}
			for _, k := range keys {
				if !seen[k.Sha256] {
					p.Hashes, p.Versions = append(p.Hashes, k.Sha256), append(p.Versions, k.Version)
				}
			}
			return nil
		})
		if err != nil {
			return deleted, err
		}
		if len(p.Hashes) == 0 {
			continue
		}
		// The table, then the user's row, then the entries, as in
		// ChangeAnnotations; the sweep waits for the table. The entries of a
		// user removed meanwhile are gone.
		var n int64
		err = s.inTx(ctx, func(q *db.Queries) error {
			if err := q.LockAnnotationTable(ctx); err != nil {
				return err
			}
			if _, err := q.KeyShareUser(ctx, userID); err != nil {
				return err
			}
			var err error
			n, err = q.SweepAnnotations(ctx, p)
			return err
		})
		if err != nil {
			return deleted, err
		}
		deleted += n
	}
	return deleted, nil
}

// visibleFunc returns those of the hashes that the user of a
// visibleSnapshot sees.
type visibleFunc func(shas []string) (map[string]bool, error)

// visibleSnapshot runs fn in one snapshot with the one answer to "which of
// these messages does the user see now": through their ViewerScope, read in
// the same snapshot. Read apart, an account whose envelopes are sealed in
// between would hide the messages a user sees by address, and the sweep
// would delete notes on them. It fails rather than leave a message out: when
// the scope cannot be computed, and when a content key that is live in the
// snapshot is not open here (contentcrypt.ErrKeysNotOpen), after one try to
// load it. fn gets the open keys, every live one among them.
func (s *Store) visibleSnapshot(ctx context.Context, userID int64, fn func(q *db.Queries, keys *contentcrypt.Keys, visible visibleFunc) error) error {
	return s.withLiveKeys(func(keys *contentcrypt.Keys) error {
		return s.offlineSnapshot(ctx, func(q *db.Queries) error {
			visible, err := visibleIn(ctx, q, userID, keys)
			if err != nil {
				return err
			}
			return fn(q, keys, visible)
		})
	})
}

// withLiveKeys calls run with the open content keys, and once more after a
// load if run found a live one that is not open (liveKey).
func (s *Store) withLiveKeys(run func(keys *contentcrypt.Keys) error) error {
	err := run(s.contentKeys.Load())
	if missing, ok := errors.AsType[contentKeyMissing](err); ok {
		// Only now: the load takes a connection, and run held one.
		err = run(s.keysWith(uint16(missing)))
	}
	return err
}

// liveKey returns the current content key as q sees it, 0 when none is
// live. It fails with contentKeyMissing unless keys has every live key and
// seals under the current one.
func liveKey(ctx context.Context, q *db.Queries, keys *contentcrypt.Keys) (uint16, error) {
	live, err := q.LiveContentKeys(ctx)
	if err != nil {
		return 0, err
	}
	var id uint16
	for _, k := range live {
		id = uint16(k.ID) //nolint:gosec // CHECK (id > 0) on a SMALLINT
		if !hasKey(keys, id) {
			return 0, contentKeyMissing(id)
		}
	}
	if id != 0 && keys.Current() != id {
		return 0, contentKeyMissing(id)
	}
	return id, nil
}

// contentKeyMissing is the ID of a live content key that is not open.
type contentKeyMissing uint16

func (e contentKeyMissing) Error() string {
	return fmt.Sprintf("content key %d: %v", uint16(e), contentcrypt.ErrKeysNotOpen)
}

func (contentKeyMissing) Unwrap() error { return contentcrypt.ErrKeysNotOpen }

// visibleIn reads what visibleSnapshot needs in the snapshot of q, with
// the open content keys.
func visibleIn(ctx context.Context, q *db.Queries, userID int64, keys *contentcrypt.Keys) (visibleFunc, error) {
	sc, err := scopeIn(ctx, q, userID, true)
	if err != nil {
		return nil, err
	}
	if _, err := liveKey(ctx, q, keys); err != nil {
		return nil, err
	}
	ap, err := addressParamsWith(sc, func() *contentcrypt.Keys { return keys })
	if err != nil {
		return nil, err
	}
	all, folderAccounts, folders := sc.folderParams()
	if err := q.LocalHashLookup(ctx); err != nil {
		return nil, err
	}
	return func(shas []string) (map[string]bool, error) {
		found, err := q.VisibleHashes(ctx, db.VisibleHashesParams{
			Hashes: shas, Accounts: sc.ids(), ScopeAllFolderAccounts: all, ScopeFolderAccounts: folderAccounts, ScopeFolders: folders, ScopeAfter: sc.after, ScopeBefore: sc.before,
			ScopeAddressAccounts: ap.accounts, ScopeAddressKeys: ap.keys, ScopeAddressFrom: ap.from, ScopeAddressUntil: ap.until,
		})
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool, len(found))
		for _, sha := range found {
			seen[sha] = true
		}
		return seen, nil
	}, nil
}
