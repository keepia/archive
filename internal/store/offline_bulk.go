package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/pklnx/archivum/internal/store/db"
)

// The bulk fetch of a device's offline copy (pklnx/archivum#245, part 4):
// the texts and envelopes of locations, from the database alone, and the
// files of messages. The device names what it lacks; whether it may have
// it is decided here, by the OfflineScope of the request's own snapshot.

// ErrOfflineDevice says that the device was revoked, or its user locked,
// after the request was let in.
var ErrOfflineDevice = errors.New("the device may no longer fetch an offline copy")

// OfflineText is the text a location shows, as the database has it. It is
// the same whether the row is sealed (#22) or not, and in every store.
type OfflineText struct {
	Location  int64
	AccountID int64
	SHA256    string
	// Tag is the location's OfflineLocation.Text in this snapshot.
	Tag       string
	Size      int64
	MessageID string
	InReplyTo string
	// References and AttachmentNames are never nil.
	References []string
	// Thread is the message's thread ID, else its hash: made from its
	// bytes alone, so never the thread tag of a sealed row.
	Thread          string
	Subject, From   string
	To, Cc          string
	SentAt, SortAt  *time.Time
	AttachmentNames []string
	HasAttachment   bool
	Body            string
	IndexVersion    int
	Attachments     []OfflineAttachment
}

// OfflineAttachment is the extracted text of one attachment.
type OfflineAttachment struct {
	Part     int
	Filename string
	Status   string
	Text     string
}

// OfflineEnvelope is the SMTP envelope of a location.
type OfflineEnvelope struct {
	Location  int64
	AccountID int64
	SHA256    string
	// Value is the location's OfflineLocation.Envelope in this snapshot.
	Value  string
	SortAt *time.Time
	Envelope
}

// OfflineIDs are location IDs by what was asked for them.
type OfflineIDs struct {
	Texts     []int64
	Envelopes []int64
}

// OfflineContent is the answer to a request for texts and envelopes.
type OfflineContent struct {
	Texts     []OfflineText
	Envelopes []OfflineEnvelope
	// OverLimit did not fit. NotAvailable does not exist or is outside
	// the scope, without a difference; also a location without an envelope.
	OverLimit, NotAvailable OfflineIDs
}

// offlineSealed are the sealed values (#22) of the texts and envelopes read,
// by the index of their record: opened once the connection is released.
type offlineSealed struct {
	texts       map[int]db.OfflineTextsRow
	attachments map[int]map[int][]byte // by text and attachment
	envelopes   map[int][]byte
	stores      []int64 // of each text
}

// offlineFetch runs fn in one snapshot with the user's OfflineScope.
func (s *Store) offlineFetch(ctx context.Context, userID, deviceID int64, fn func(*db.Queries, Scope) error) error {
	return s.offlineSnapshot(ctx, func(q *db.Queries) error {
		live, err := q.OfflineDeviceLive(ctx, db.OfflineDeviceLiveParams{ID: deviceID, UserID: userID})
		if err != nil {
			return err
		}
		if !live {
			return ErrOfflineDevice
		}
		sc, err := offlineScope(ctx, q, userID)
		if err != nil {
			return err
		}
		return fn(q, sc)
	})
}

// OfflineContent returns the texts and envelopes of the locations in ids,
// each at most once. Their stored lengths are read first: records are
// taken in the order asked, texts before envelopes, until maxBytes, but
// always one. Sealed values are opened after the connection is released;
// without the content keys that fails with contentcrypt.ErrKeysNotOpen.
func (s *Store) OfflineContent(ctx context.Context, userID, deviceID int64, ids OfflineIDs, maxBytes int64) (*OfflineContent, error) {
	out := &OfflineContent{}
	sealed := &offlineSealed{texts: map[int]db.OfflineTextsRow{}, attachments: map[int]map[int][]byte{}, envelopes: map[int][]byte{}}
	err := s.offlineFetch(ctx, userID, deviceID, func(q *db.Queries, sc Scope) error {
		return out.read(ctx, q, sc, ids, maxBytes, sealed)
	})
	if err != nil {
		return nil, err
	}
	if err := s.openOffline(out, sealed); err != nil {
		return nil, err
	}
	return out, nil
}

// openOffline opens the sealed values of an answer and gives every record
// the form both kinds of rows share.
func (s *Store) openOffline(c *OfflineContent, sealed *offlineSealed) error {
	for i := range c.Texts {
		t := &c.Texts[i]
		store := sealed.stores[i]
		if r, ok := sealed.texts[i]; ok {
			m, err := s.rowContent(r.CryptVersion, store, t.SHA256, r.SealedMeta)
			if err != nil {
				return err
			}
			t.MessageID, t.InReplyTo, t.References, t.Thread = m.MessageID, m.InReplyTo, m.ReferenceIDs, m.ThreadID
			t.Subject, t.From, t.To, t.Cc, t.AttachmentNames = m.Subject, m.From, m.To, m.Cc, m.AttachmentNames
			if t.Body, err = s.openBody(store, t.SHA256, r.SealedBody); err != nil {
				return err
			}
		}
		for n, value := range sealed.attachments[i] {
			a, err := s.openAttachment(store, t.SHA256, t.Attachments[n].Part, value)
			if err != nil {
				return err
			}
			t.Attachments[n].Filename, t.Attachments[n].Text = a.Filename, a.Text
		}
		if t.Thread == "" {
			t.Thread = t.SHA256
		}
		t.References, t.AttachmentNames = nonNil(t.References), nonNil(t.AttachmentNames)
	}
	for i, value := range sealed.envelopes {
		e := &c.Envelopes[i]
		m, err := s.envelopeOf(1, e.Location, value)
		if err != nil {
			return err
		}
		e.MailFrom, e.RcptTo, e.HELO = m.MailFrom, m.RcptTo, m.HELO
	}
	for i := range c.Envelopes {
		c.Envelopes[i].RcptTo = nonNil(c.Envelopes[i].RcptTo)
	}
	return nil
}

func (c *OfflineContent) read(ctx context.Context, q *db.Queries, sc Scope, ids OfflineIDs, maxBytes int64, sealed *offlineSealed) error {
	ids = OfflineIDs{Texts: distinct(ids.Texts), Envelopes: distinct(ids.Envelopes)}
	accounts := sc.ids()
	st, err := q.OfflineFeedState(ctx)
	if err != nil {
		return err
	}
	locs, err := offlineLocations(ctx, q, st.Epoch.Bytes, accounts, append(append([]int64{}, ids.Texts...), ids.Envelopes...))
	if err != nil {
		return err
	}

	// The envelopes only of own smtp accounts in the scope. Not
	// Scope.envelopeIDs: that list keeps the accounts a narrowing left
	// out, so those the customer group rules out as well.
	smtp := []int64{}
	for _, a := range sc.Accounts {
		if a.Own && a.Kind == KindSMTP {
			smtp = append(smtp, a.ID)
		}
	}
	textSizes, err := q.OfflineTextSizes(ctx, db.OfflineTextSizesParams{Ids: ids.Texts, OfflineAccounts: accounts})
	if err != nil {
		return err
	}
	envelopeSizes, err := q.OfflineEnvelopeSizes(ctx, db.OfflineEnvelopeSizesParams{Ids: ids.Envelopes, OfflineAccounts: smtp})
	if err != nil {
		return err
	}
	sizes := make(map[int64]int64, len(textSizes))
	for _, r := range textSizes {
		sizes[r.ID] = r.Size
	}
	b := offlineBudget{left: maxBytes}
	texts := b.choose(ids.Texts, sizes, &c.OverLimit.Texts, &c.NotAvailable.Texts)
	sizes = make(map[int64]int64, len(envelopeSizes))
	for _, r := range envelopeSizes {
		sizes[r.LocationID] = r.Size
	}
	envelopes := b.choose(ids.Envelopes, sizes, &c.OverLimit.Envelopes, &c.NotAvailable.Envelopes)

	if err := c.readTexts(ctx, q, accounts, texts, locs, sealed); err != nil {
		return err
	}
	return c.readEnvelopes(ctx, q, smtp, envelopes, locs, sealed)
}

// offlineBudget is what is left of an answer's bytes.
type offlineBudget struct {
	left        int64
	taken, full bool
}

// choose returns the ids that fit, in their order. The first record of the
// answer always does; after one that does not, none is taken.
func (b *offlineBudget) choose(ids []int64, sizes map[int64]int64, over, missing *[]int64) []int64 {
	chosen := []int64{}
	for _, id := range ids {
		size, ok := sizes[id]
		switch {
		case !ok:
			*missing = append(*missing, id)
		case b.full || b.taken && size > b.left:
			b.full = true
			*over = append(*over, id)
		default:
			b.taken = true
			b.left -= size
			chosen = append(chosen, id)
		}
	}
	return chosen
}

func (c *OfflineContent) readTexts(ctx context.Context, q *db.Queries, accounts, ids []int64, locs map[int64]OfflineLocation, sealed *offlineSealed) error {
	rows, err := q.OfflineTexts(ctx, db.OfflineTextsParams{Ids: ids, OfflineAccounts: accounts})
	if err != nil {
		return err
	}
	at := make(map[int64]int, len(ids))
	for i, id := range ids {
		at[id] = i
	}
	c.Texts, sealed.stores = make([]OfflineText, len(ids)), make([]int64, len(ids))
	for _, r := range rows {
		i, l := at[r.ID], locs[r.ID]
		t := OfflineText{
			Location: r.ID, AccountID: l.AccountID, SHA256: l.SHA256, Tag: l.Text, Size: l.Size, SentAt: l.SentAt, SortAt: l.SortAt,
			MessageID: deref(r.MessageID), InReplyTo: deref(r.InReplyTo), References: r.ReferenceIds, Thread: deref(r.ThreadID),
			Subject: deref(r.Subject), From: deref(r.FromAddr), To: deref(r.ToAddr), Cc: deref(r.CcAddr),
			HasAttachment: r.HasAttachment, Body: deref(r.BodyText), IndexVersion: int(r.IndexVersion), Attachments: []OfflineAttachment{},
		}
		if n := deref(r.AttachmentNames); n != "" {
			t.AttachmentNames = strings.Split(n, "\n")
		}
		c.Texts[i], sealed.stores[i] = t, r.StoreID
		if r.CryptVersion != 0 {
			sealed.texts[i] = r
		}
	}
	parts, err := q.OfflineAttachmentTexts(ctx, db.OfflineAttachmentTextsParams{Ids: ids, OfflineAccounts: accounts})
	if err != nil {
		return err
	}
	for _, r := range parts {
		i := at[r.ID]
		t := &c.Texts[i]
		if r.CryptVersion != 0 {
			if sealed.attachments[i] == nil {
				sealed.attachments[i] = map[int][]byte{}
			}
			sealed.attachments[i][len(t.Attachments)] = r.Sealed
		}
		t.Attachments = append(t.Attachments, OfflineAttachment{Part: int(r.PartIndex), Filename: r.Filename, Status: r.Status, Text: deref(r.BodyText)})
	}
	return nil
}

func (c *OfflineContent) readEnvelopes(ctx context.Context, q *db.Queries, accounts, ids []int64, locs map[int64]OfflineLocation, sealed *offlineSealed) error {
	rows, err := q.OfflineEnvelopes(ctx, db.OfflineEnvelopesParams{Ids: ids, OfflineAccounts: accounts})
	if err != nil {
		return err
	}
	at := make(map[int64]int, len(ids))
	for i, id := range ids {
		at[id] = i
	}
	c.Envelopes = make([]OfflineEnvelope, len(ids))
	for _, r := range rows {
		i, l := at[r.LocationID], locs[r.LocationID]
		e := OfflineEnvelope{
			Location: r.LocationID, AccountID: l.AccountID, SHA256: l.SHA256, Value: l.Envelope, SortAt: l.SortAt,
			Envelope: Envelope{MailFrom: deref(r.MailFrom), RcptTo: r.RcptTo, ReceivedAt: r.ReceivedAt, HELO: r.Helo},
		}
		if r.ClientIp != nil {
			e.ClientIP = *r.ClientIp
		}
		c.Envelopes[i] = e
		if r.CryptVersion != 0 {
			sealed.envelopes[i] = r.Sealed
		}
	}
	return nil
}

// OfflineFile is the copy of a message that a device may fetch.
type OfflineFile struct {
	SHA256    string
	Store     int64
	AccountID int64 // the account it is released through
	Size      int64
	SortAt    *time.Time
}

// OfflineFiles returns the files of the messages in shas that an account
// of the user's OfflineScope holds, by hash. The others do not exist or are
// not the device's, without a difference.
func (s *Store) OfflineFiles(ctx context.Context, userID, deviceID int64, shas []string) (map[string]OfflineFile, error) {
	out := make(map[string]OfflineFile, len(shas))
	err := s.offlineFetch(ctx, userID, deviceID, func(q *db.Queries, sc Scope) error {
		if err := q.LocalHashLookup(ctx); err != nil {
			return err
		}
		rows, err := q.OfflineFiles(ctx, db.OfflineFilesParams{Hashes: shas, OfflineAccounts: sc.ids()})
		if err != nil {
			return err
		}
		for _, r := range rows {
			out[r.Sha256] = OfflineFile{SHA256: r.Sha256, Store: r.StoreID, AccountID: r.AccountID, Size: r.Size, SortAt: r.SortAt}
		}
		return nil
	})
	return out, err
}

// distinct returns ids without repeats, in their order.
func distinct(ids []int64) []int64 {
	out := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
