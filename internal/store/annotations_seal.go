package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store/db"
)

// The sealed form of users' own tags and notes (pklnx/archivum#269, part
// 2). While the archive has a live content key, every entry is sealed: the
// transaction that creates the key seals them all, the one that retires the
// last key opens them all, and a change reads the live key under the
// table's lock.

// annotationContent is the record in a sealed entry: its tags in their
// order and its note, empty without one.
type annotationContent struct {
	Tags []string
	Note string
}

func (c annotationContent) encode() []byte {
	size := len(c.Note) + 8
	for _, t := range c.Tags {
		size += len(t) + 2
	}
	return newRecord(size).list(c.Tags).str(c.Note).b
}

func decodeAnnotationContent(b []byte) (annotationContent, error) {
	r := readRecord(b)
	c := annotationContent{Tags: r.list(), Note: r.str()}
	return c, r.done()
}

// sealAnnotation seals the user's entry a under the current key of keys.
func sealAnnotation(keys *contentcrypt.Keys, userID int64, a *Annotation) ([]byte, error) {
	b, err := contentcrypt.AnnotationBinding("sealed", userID, a.SHA256)
	if err != nil {
		return nil, err
	}
	return keys.Seal(b, annotationContent{Tags: a.Tags, Note: a.Note}.encode())
}

// openAnnotation returns the user's entry in r, whatever its form. With
// every live key in keys, an error means that the entry is damaged. It
// names the user, the message and the key, never content.
func openAnnotation(keys *contentcrypt.Keys, userID int64, r db.AnnotationsOfRow) (Annotation, error) {
	a := Annotation{SHA256: r.Sha256, Version: r.Version, Tags: nonNil(r.Tags), Note: deref(r.Note), NoteVersion: r.NoteVersion, ChangedAt: r.ChangedAt}
	if r.CryptVersion == 0 {
		return a, nil
	}
	b, err := contentcrypt.AnnotationBinding("sealed", userID, r.Sha256)
	if err != nil {
		return Annotation{}, err
	}
	plain, err := keys.Open(b, r.Sealed)
	if err != nil {
		return Annotation{}, err
	}
	c, err := decodeAnnotationContent(plain)
	if err != nil {
		return Annotation{}, fmt.Errorf("%s: %w", b, err)
	}
	// What the table's CHECK holds for an entry in plaintext.
	if (c.Note != "") != r.NoteVersion.Valid || c.Note == "" && len(c.Tags) == 0 {
		return Annotation{}, fmt.Errorf("%s: %w", b, errRecord)
	}
	a.Tags, a.Note = c.Tags, c.Note
	return a, nil
}

// AnnotationDamagedError stops the retirement of the content keys: a user's
// entry does not open, and without its key it never would again.
type AnnotationDamagedError struct {
	UserID int64
	SHA256 string
	Err    error
}

func (e *AnnotationDamagedError) Error() string {
	return fmt.Sprintf("a user's own tags and note do not open: %v", e.Err) // Err names the user and the message
}

func (e *AnnotationDamagedError) Unwrap() error { return e.Err }

// convertAnnotations seals every entry under the current key of to, or
// opens every one with to nil, page by page in the transaction of q, which
// holds the table (LockAnnotationForms). from has the live keys the entries
// are sealed under now. An entry that does not open keeps its form and its
// key when it is to be sealed, and is an *AnnotationDamagedError when it is
// to be opened. Version, note version, size and time stay.
func convertAnnotations(ctx context.Context, q *db.Queries, from, to *contentcrypt.Keys) error {
	next := db.AnnotationsAfterParams{RowLimit: annotationLimits.formRows}
	for {
		rows, err := q.AnnotationsAfter(ctx, next)
		if err != nil {
			return err
		}
		if to != nil {
			err = sealAnnotations(ctx, q, from, to, rows)
		} else {
			err = openAnnotations(ctx, q, from, rows)
		}
		if err != nil {
			return err
		}
		if len(rows) < int(next.RowLimit) {
			return nil
		}
		last := rows[len(rows)-1]
		next.AfterUser, next.AfterSha = last.UserID, last.Sha256
	}
}

func sealAnnotations(ctx context.Context, q *db.Queries, from, to *contentcrypt.Keys, rows []db.AnnotationsAfterRow) error {
	p := db.SealAnnotationsParams{KeyID: int16(to.Current())} //nolint:gosec // the ID of a row of content_keys, a SMALLINT
	for _, r := range rows {
		a, err := openAnnotation(from, r.UserID, entryOf(r))
		if err != nil {
			continue // damaged; verify names it
		}
		sealed, err := sealAnnotation(to, r.UserID, &a)
		if err != nil {
			return err
		}
		p.Users, p.Hashes, p.Sealed = append(p.Users, r.UserID), append(p.Hashes, r.Sha256), append(p.Sealed, sealed)
	}
	n, err := q.SealAnnotations(ctx, p)
	return converted(n, len(p.Users), err)
}

func openAnnotations(ctx context.Context, q *db.Queries, from *contentcrypt.Keys, rows []db.AnnotationsAfterRow) error {
	var p db.OpenAnnotationsParams
	for _, r := range rows {
		if r.CryptVersion == 0 {
			continue
		}
		a, err := openAnnotation(from, r.UserID, entryOf(r))
		if err != nil {
			return &AnnotationDamagedError{UserID: r.UserID, SHA256: r.Sha256, Err: err}
		}
		tags, err := json.Marshal(a.Tags)
		if err != nil {
			return err
		}
		p.Users, p.Hashes = append(p.Users, r.UserID), append(p.Hashes, r.Sha256)
		p.Tags, p.Notes = append(p.Tags, string(tags)), append(p.Notes, a.Note)
	}
	n, err := q.OpenAnnotations(ctx, p)
	return converted(n, len(p.Users), err)
}

func converted(n int64, want int, err error) error {
	if err == nil && n != int64(want) {
		err = fmt.Errorf("changed the form of %d tags and notes, not %d", n, want)
	}
	return err
}

func entryOf(r db.AnnotationsAfterRow) db.AnnotationsOfRow {
	return db.AnnotationsOfRow{Sha256: r.Sha256, Version: r.Version, NoteVersion: r.NoteVersion, ChangedAt: r.ChangedAt,
		CryptVersion: r.CryptVersion, Tags: r.Tags, Note: r.Note, Sealed: r.Sealed}
}

// annotations reports the entries that do not open, that name a content key
// that is not live, and that are in plaintext while one is. A key can be
// created meanwhile, and all entries change their form with it, so the live
// keys are read before each page for what is in plaintext and after it for
// what is sealed.
func (c *contentChecker) annotations(ctx context.Context) error {
	next := db.AnnotationsAfterParams{RowLimit: annotationLimits.formRows}
	for {
		before, err := c.liveKeys(ctx)
		if err != nil {
			return err
		}
		rows, err := c.s.q.AnnotationsAfter(ctx, next)
		if err != nil {
			return err
		}
		if c.live, err = c.liveKeys(ctx); err != nil {
			return err
		}
		for _, r := range rows {
			f := ContentFinding{Table: "message_annotations", UserID: r.UserID, SHA256: r.Sha256}
			if r.CryptVersion == 0 {
				if len(before) > 0 {
					f.Kind, f.Detail = ContentPlaintext, "plaintext while the archive has a content key"
					c.report(f)
				}
				continue
			}
			_, err := openAnnotation(c.s.keysFor(r.Sealed), r.UserID, entryOf(r))
			c.check(f, r.CryptKeyID, err)
		}
		if len(rows) < int(next.RowLimit) {
			return nil
		}
		last := rows[len(rows)-1]
		next.AfterUser, next.AfterSha = last.UserID, last.Sha256
	}
}
