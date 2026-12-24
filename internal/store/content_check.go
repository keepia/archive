package store

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store/db"
)

// The checks of content encryption for verify (#22, part 3a).

// Kinds of ContentFinding.
const (
	// ContentPlaintext: a plaintext row, attachment text or envelope in
	// the store of an account whose content encryption is on, or a user's
	// own tags and note in plaintext while a content key is live.
	ContentPlaintext = "plaintext-content"
	// ContentUnreadable: a sealed value that does not open under its key
	// and binding, or whose record does not decode.
	ContentUnreadable = "sealed-unreadable"
	// ContentKeyGone: a sealed value under a content key that is not live
	// (retired or never created).
	ContentKeyGone = "content-key"
)

// ContentFinding is one problem CheckContent found. It names the table,
// the row (store and hash, the part of an attachment text, the location
// of an envelope, the user of own tags and notes) and the key; never
// content.
type ContentFinding struct {
	Kind     string
	Table    string
	Store    int64
	SHA256   string
	Part     int32
	Location int64
	UserID   int64
	KeyID    int16
	Detail   string
}

// contentCheckPage is how many values one statement of CheckContent reads.
// A variable for tests.
var contentCheckPage int32 = 1000

// CheckContent reports the plaintext content in the stores of accounts
// whose content encryption is on, users' own tags and notes in plaintext
// while a content key is live, and every sealed value that is under a
// content key that is not live or does not open (with the store's content
// keys, SetContentKeys). It reads page by page and changes nothing.
func (s *Store) CheckContent(ctx context.Context, report func(ContentFinding)) error {
	if err := s.checkPlaintextContent(ctx, report); err != nil {
		return err
	}
	c := contentChecker{s: s, report: report}
	var err error
	if c.live, err = c.liveKeys(ctx); err != nil {
		return err
	}
	if err := c.messages(ctx); err != nil {
		return err
	}
	if err := c.texts(ctx); err != nil {
		return err
	}
	if err := c.envelopes(ctx); err != nil {
		return err
	}
	return c.annotations(ctx)
}

func (s *Store) checkPlaintextContent(ctx context.Context, report func(ContentFinding)) error {
	const detail = "plaintext in the store of an account whose content encryption is on"
	for store, sha := int64(0), ""; ; {
		rows, err := s.q.PlaintextMessagesInOn(ctx, db.PlaintextMessagesInOnParams{AfterStore: store, AfterSha: sha, RowLimit: contentCheckPage})
		if err != nil {
			return err
		}
		for _, r := range rows {
			report(ContentFinding{Kind: ContentPlaintext, Table: "messages", Store: r.StoreID, SHA256: r.Sha256, Detail: detail})
		}
		if len(rows) < int(contentCheckPage) {
			break
		}
		store, sha = rows[len(rows)-1].StoreID, rows[len(rows)-1].Sha256
	}
	for p := (db.PlaintextTextsInOnParams{RowLimit: contentCheckPage}); ; {
		rows, err := s.q.PlaintextTextsInOn(ctx, p)
		if err != nil {
			return err
		}
		for _, r := range rows {
			report(ContentFinding{Kind: ContentPlaintext, Table: "attachment_texts", Store: r.StoreID, SHA256: r.Sha256, Part: r.PartIndex, Detail: detail})
		}
		if len(rows) < int(contentCheckPage) {
			break
		}
		l := rows[len(rows)-1]
		p.AfterStore, p.AfterSha, p.AfterPart = l.StoreID, l.Sha256, l.PartIndex
	}
	for after := int64(0); ; {
		rows, err := s.q.PlaintextEnvelopesInOn(ctx, db.PlaintextEnvelopesInOnParams{AfterLocation: after, RowLimit: contentCheckPage})
		if err != nil {
			return err
		}
		for _, r := range rows {
			report(ContentFinding{Kind: ContentPlaintext, Table: "envelopes", Store: r.StoreID, SHA256: r.Sha256, Location: r.LocationID, Detail: detail})
		}
		if len(rows) < int(contentCheckPage) {
			return nil
		}
		after = rows[len(rows)-1].LocationID
	}
}

type contentChecker struct {
	s      *Store
	live   []int16
	report func(ContentFinding)
}

func (c *contentChecker) liveKeys(ctx context.Context) ([]int16, error) {
	live, err := c.s.q.LiveContentKeys(ctx)
	ids := make([]int16, len(live))
	for i, k := range live {
		ids[i] = k.ID
	}
	return ids, err
}

// check reports f for a value under key k that is not live, or whose open
// failed with err.
func (c *contentChecker) check(f ContentFinding, k *int16, err error) {
	if k != nil {
		f.KeyID = *k
	}
	switch {
	case k == nil || !slices.Contains(c.live, *k):
		f.Kind, f.Detail = ContentKeyGone, fmt.Sprintf("sealed under content key %d, which is not live", f.KeyID)
	case errors.Is(err, contentcrypt.ErrKeysNotOpen):
		f.Kind, f.Detail = ContentUnreadable, "the content keys are not open"
	case err != nil:
		f.Kind, f.Detail = ContentUnreadable, err.Error()
	default:
		return
	}
	c.report(f)
}

func (c *contentChecker) messages(ctx context.Context) error {
	p := db.SealedMessagesAfterParams{RowLimit: contentCheckPage}
	for {
		rows, err := c.s.q.SealedMessagesAfter(ctx, p)
		if err != nil {
			return err
		}
		for _, r := range rows {
			_, err := c.s.rowContent(1, r.StoreID, r.Sha256, r.SealedMeta)
			if err == nil {
				_, err = c.s.openBody(r.StoreID, r.Sha256, r.SealedBody)
			}
			c.check(ContentFinding{Table: "messages", Store: r.StoreID, SHA256: r.Sha256}, r.CryptKeyID, err)
		}
		if len(rows) < int(contentCheckPage) {
			return nil
		}
		p.AfterStore, p.AfterSha = rows[len(rows)-1].StoreID, rows[len(rows)-1].Sha256
	}
}

func (c *contentChecker) texts(ctx context.Context) error {
	p := db.SealedTextsAfterParams{RowLimit: contentCheckPage}
	for {
		rows, err := c.s.q.SealedTextsAfter(ctx, p)
		if err != nil {
			return err
		}
		for _, r := range rows {
			_, err := c.s.openAttachment(r.StoreID, r.Sha256, int(r.PartIndex), r.Sealed)
			c.check(ContentFinding{Table: "attachment_texts", Store: r.StoreID, SHA256: r.Sha256, Part: r.PartIndex}, r.CryptKeyID, err)
		}
		if len(rows) < int(contentCheckPage) {
			return nil
		}
		l := rows[len(rows)-1]
		p.AfterStore, p.AfterSha, p.AfterPart = l.StoreID, l.Sha256, l.PartIndex
	}
}

func (c *contentChecker) envelopes(ctx context.Context) error {
	after := int64(0)
	for {
		rows, err := c.s.q.SealedEnvelopesAfter(ctx, db.SealedEnvelopesAfterParams{AfterLocation: after, RowLimit: contentCheckPage})
		if err != nil {
			return err
		}
		for _, r := range rows {
			_, err := c.s.envelopeOf(1, r.LocationID, r.Sealed)
			c.check(ContentFinding{Table: "envelopes", Store: r.StoreID, SHA256: r.Sha256, Location: r.LocationID}, r.CryptKeyID, err)
		}
		if len(rows) < int(contentCheckPage) {
			return nil
		}
		after = rows[len(rows)-1].LocationID
	}
}
