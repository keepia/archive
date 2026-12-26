package store

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store/db"
)

// SMTPFolder is the journal folder of an smtp account, its only folder:
// what arrives over SMTP, with an envelope, and what a fill imports from
// IMAP, without one (#112). Fills from before #112 wrote into folders of
// their own ("<prefix>/...").
const SMTPFolder = "JOURNAL"

// ErrAddressTaken is returned for an address another smtp account
// receives for.
var ErrAddressTaken = errors.New("another smtp account receives for this address")

// ErrBlobGone is returned by ReceiveMessage when the message file, or the
// row its metadata relied on, disappeared before the transaction took the
// blob lock: verify moved it as an orphan. Delivering again stores it anew.
var ErrBlobGone = errors.New("the message file or row disappeared before it was committed")

// ErrNoAddresses is returned when an smtp account would be left without
// an address.
var ErrNoAddresses = errors.New("an smtp account needs at least one address")

// ErrNotSMTP is returned when addresses are set on an account of another
// kind.
var ErrNotSMTP = errors.New("only smtp accounts have addresses")

// ErrNotReceiving is returned when a message arrives for an smtp account
// that is disabled or was removed meanwhile.
var ErrNotReceiving = errors.New("the account does not receive mail")

// NormalizeSMTPAddress checks an address an smtp account receives for and
// returns it in lower case. It must not carry a "+extension": that part of
// an incoming address encodes the original recipient.
func NormalizeSMTPAddress(addr string) (string, error) {
	a := strings.ToLower(strings.TrimSpace(addr))
	at := strings.LastIndexByte(a, '@')
	switch {
	case at < 1 || at == len(a)-1 || strings.Count(a, "@") != 1:
		return "", fmt.Errorf("invalid address %q", addr)
	case strings.ContainsAny(a, "+ \t\r\n<>\"\\,;"):
		return "", fmt.Errorf("invalid address %q: no \"+\", spaces or quotes; the part after \"+\" is the original recipient", addr)
	}
	return a, nil
}

func normalizeSMTPAddresses(addrs []string) ([]string, error) {
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		a, err := NormalizeSMTPAddress(addr)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out, nil
}

// CreateSMTPAccount creates an smtp account with its addresses and its
// folder in one transaction. It fails with ErrConflict if the owner has an
// account with the name, with ErrAddressTaken if another account receives
// for an address.
func (s *Store) CreateSMTPAccount(ctx context.Context, a *Account, addresses []string) error {
	addrs, err := normalizeSMTPAddresses(addresses)
	if err != nil {
		return err
	}
	if len(addrs) == 0 {
		return ErrNoAddresses
	}
	a.Kind = KindSMTP
	return s.inTx(ctx, func(q *db.Queries) error {
		if err := createAccount(ctx, q, a); err != nil {
			return err
		}
		if err := insertSMTPAddresses(ctx, q, a.ID, addrs); err != nil {
			return err
		}
		_, err := q.CreateSMTPFolder(ctx, db.CreateSMTPFolderParams{
			AccountID: a.ID, Name: SMTPFolder, Uidvalidity: time.Now().Unix() & 0xffffffff,
		})
		return err
	})
}

func insertSMTPAddresses(ctx context.Context, q *db.Queries, accountID int64, addrs []string) error {
	for _, addr := range addrs {
		n, err := q.InsertSMTPAddress(ctx, db.InsertSMTPAddressParams{Address: addr, AccountID: accountID})
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%s: %w", addr, ErrAddressTaken)
		}
	}
	return nil
}

// ChangeSMTPAddresses adds and removes addresses of an smtp account,
// checked against ref like UpdateAccount. An address of another account
// fails with ErrAddressTaken; the account keeps at least one address.
func (s *Store) ChangeSMTPAddresses(ctx context.Context, ref AccountRef, add, remove []string) error {
	add, err := normalizeSMTPAddresses(add)
	if err != nil {
		return err
	}
	remove, err = normalizeSMTPAddresses(remove)
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(q *db.Queries) error {
		r, err := lockAccount(ctx, q, ref)
		if err != nil {
			return err
		}
		if AccountKind(r.Kind) != KindSMTP {
			return fmt.Errorf("%q is not an smtp account", r.Name)
		}
		for _, addr := range remove {
			n, err := q.DeleteSMTPAddress(ctx, db.DeleteSMTPAddressParams{Address: addr, AccountID: r.ID})
			if err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("address %s: %w", addr, ErrNotFound)
			}
		}
		existing, err := q.AccountSMTPAddresses(ctx, r.ID)
		if err != nil {
			return err
		}
		var fresh []string
		for _, addr := range add {
			if !slices.Contains(existing, addr) {
				fresh = append(fresh, addr)
			}
		}
		if err := insertSMTPAddresses(ctx, q, r.ID, fresh); err != nil {
			return err
		}
		if len(existing)+len(fresh) == 0 {
			return ErrNoAddresses
		}
		return one(q.BumpAccountVersion(ctx, r.ID))
	})
}

// setSMTPAddresses replaces the addresses of an smtp account with list and
// returns what it added and removed. An address of another account fails
// with ErrAddressTaken, an empty list with ErrNoAddresses.
func setSMTPAddresses(ctx context.Context, q *db.Queries, accountID int64, list []string) (added, removed []string, err error) {
	want, err := normalizeSMTPAddresses(list)
	if err != nil {
		return nil, nil, err
	}
	if len(want) == 0 {
		return nil, nil, ErrNoAddresses
	}
	existing, err := q.AccountSMTPAddresses(ctx, accountID)
	if err != nil {
		return nil, nil, err
	}
	for _, addr := range existing {
		if slices.Contains(want, addr) {
			continue
		}
		if _, err := q.DeleteSMTPAddress(ctx, db.DeleteSMTPAddressParams{Address: addr, AccountID: accountID}); err != nil {
			return nil, nil, err
		}
		removed = append(removed, addr)
	}
	for _, addr := range want {
		if !slices.Contains(existing, addr) {
			added = append(added, addr)
		}
	}
	if err := insertSMTPAddresses(ctx, q, accountID, added); err != nil {
		return nil, nil, err
	}
	return added, removed, nil
}

// SMTPAddresses returns the addresses of all smtp accounts by account ID.
func (s *Store) SMTPAddresses(ctx context.Context) (map[int64][]string, error) {
	rows, err := s.q.ListSMTPAddresses(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64][]string)
	for _, r := range rows {
		out[r.AccountID] = append(out[r.AccountID], r.Address)
	}
	return out, nil
}

// LastReceived returns when each smtp account last accepted a message.
func (s *Store) LastReceived(ctx context.Context) (map[int64]time.Time, error) {
	rows, err := s.q.LastReceived(ctx, SMTPFolder)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]time.Time, len(rows))
	for _, r := range rows {
		out[r.AccountID] = *r.LastSyncedAt
	}
	return out, nil
}

// SMTPRoute is the account an address belongs to.
type SMTPRoute struct {
	AccountID int64
	Enabled   bool
	Removed   bool
	// GroupID is the customer group of the account's owner, read in the
	// same statement; nil without an owner (#397, the storage gate).
	GroupID *int64
}

// LookupSMTPAddress returns the account that receives for a normalized
// address, or ErrNotFound.
func (s *Store) LookupSMTPAddress(ctx context.Context, addr string) (SMTPRoute, error) {
	r, err := s.q.LookupSMTPAddress(ctx, addr)
	if errors.Is(err, pgx.ErrNoRows) {
		return SMTPRoute{}, ErrNotFound
	}
	if err != nil {
		return SMTPRoute{}, err
	}
	return SMTPRoute{AccountID: r.ID, Enabled: r.Enabled, Removed: r.Removed, GroupID: r.GroupID}, nil
}

// Envelope is the SMTP envelope of a received message.
type Envelope struct {
	MailFrom   string
	RcptTo     []string // original recipients
	ReceivedAt time.Time
	ClientIP   netip.Addr
	HELO       string
}

// ReceiveResult tells what ReceiveMessage stored.
type ReceiveResult struct {
	UID uint32
	// New is set when the message got a new location; otherwise it was
	// already received and only its recipients were merged.
	New bool
	// AddedRecipients counts recipients new to the envelope.
	AddedRecipients int
	// NewMessage is set when the message was new to the archive.
	NewMessage bool
	// Skipped: the message was deleted by retention and would already be
	// expired here, so it was not stored again.
	Skipped bool
}

// ReceiveMessage stores a message received over SMTP for an smtp account,
// with its envelope, in one transaction. A message the folder already holds
// with an envelope (a retry, or a delivery Postfix split into several
// transactions) gets no second location: its envelope gains the new
// recipients instead. A location a fill imported (no envelope) does not
// count: the delivery adds its own next to it. It
// fails with ErrNotReceiving if the account is disabled or removed.
//
// The message file is written before, without a lock. The transaction
// takes the blob lock shared, like sync and import, and the attestation
// fence (inWriteTx), and then checks with
// fileExists that the file is still there, so verify can never have moved
// it as an orphan; otherwise it fails with ErrBlobGone. Metadata that
// relied on an existing row (meta.Known) whose row is gone, or a lookup
// for another store than the account's, fail with ErrStoreChanged (#35).
func (s *Store) ReceiveMessage(ctx context.Context, accountID int64, meta MessageMeta, env Envelope, fileExists func() bool) (ReceiveResult, error) {
	var (
		res   ReceiveResult
		wrote storageWrite
	)
	fitted, err := s.fitMessages(ctx, []MessageMeta{meta})
	if err != nil {
		return res, err
	}
	meta = fitted[0]
	err = s.inWriteTx(ctx, true, func(q *db.Queries) error {
		res, wrote = ReceiveResult{}, storageWrite{}
		if err := s.checkBlobGeneration(ctx, q); err != nil {
			return err
		}
		if !fileExists() {
			return ErrBlobGone
		}
		acc, err := q.ShareAccount(ctx, accountID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotReceiving
		}
		if err != nil {
			return err
		}
		if AccountKind(acc.Kind) != KindSMTP || !acc.Enabled || acc.Removed {
			return ErrNotReceiving
		}
		group, err := lockAccountGroup(ctx, q, byAccount(accountID))
		if err != nil {
			return err
		}
		rows, err := rowStores(ctx, q, group, []MessageMeta{meta})
		if err != nil {
			return err
		}
		row := rows[0]
		wrote.group = group.Group
		folder, err := q.LockFolder(ctx, db.LockFolderParams{AccountID: accountID, Name: SMTPFolder})
		if err != nil {
			return fmt.Errorf("lock folder: %w", err)
		}
		rcpts := uniqueRecipients(nil, env.RcptTo)
		existing, err := folderLookup(ctx, q, func() (db.FindReceivedLocationRow, error) {
			return q.FindReceivedLocation(ctx, db.FindReceivedLocationParams{Sha256: meta.SHA256, FolderID: folder.ID})
		})
		switch {
		case err == nil:
			// The envelope takes the form of the row its location is on
			// (#22), read under the row's lock.
			form, err := lockLocationRow(ctx, q, existing.StoreID, existing.ID)
			if err != nil {
				return err
			}
			res.UID = uint32(existing.Uid) //nolint:gosec // UIDs stay below 2^32
			if res.AddedRecipients, err = s.mergeRecipients(ctx, q, existing.ID, form, rcpts); err != nil {
				return err
			}
			return q.TouchReceivedFolder(ctx, folder.ID)
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		received := env.ReceivedAt
		skip, err := skipDeleted(ctx, q, group, folder.ID, []MessageMeta{meta}, []Location{{InternalDate: received}})
		if err != nil {
			return err
		}
		if skip[meta.SHA256] {
			res.Skipped = true
			return nil
		}
		att, err := newAttachmentText(ctx, q, group, []MessageKey{{Store: row, SHA256: meta.SHA256}})
		if err != nil {
			return err
		}
		mw, err := s.newMessageWriter(ctx, q, group, []MessageMeta{meta}, []int64{row}, nil)
		if err != nil {
			return err
		}
		sp, err := mw.sealedParams(&meta, row)
		if err != nil {
			return err
		}
		var n int64
		if sp != nil {
			n, err = q.InsertSealedMessage(ctx, *sp)
		} else {
			n, err = q.InsertMessage(ctx, insertMessageParams(&meta, row))
		}
		n, err = insertedCopy(&meta, row, n, err)
		if err != nil {
			return err
		}
		res.NewMessage = n == 1
		textOK := att.flag(&meta, n)
		uid, err := q.NextUID(ctx, folder.ID)
		if err != nil {
			return err
		}
		locID, err := q.InsertReceivedLocation(ctx, db.InsertReceivedLocationParams{
			StoreID: row, MessageSha256: meta.SHA256, FolderID: folder.ID, Uidvalidity: folder.Uidvalidity, Uid: uid,
			InternalDate: &received, AttachmentTextOk: textOK,
		})
		if err != nil {
			return locationError(err)
		}
		if err := att.inserted(ctx, q, meta.SHA256, textOK); err != nil {
			return err
		}
		var ip *netip.Addr
		if env.ClientIP.IsValid() {
			ip = &env.ClientIP
		}
		form, err := lockLocationRow(ctx, q, row, locID)
		if err != nil {
			return err
		}
		err = s.writeEnvelope(ctx, q, form, db.InsertEnvelopeParams{
			LocationID: locID, MailFrom: env.MailFrom, RcptTo: rcpts, RcptText: strings.Join(rcpts, "\n"),
			ReceivedAt: received, ClientIp: ip, Helo: env.HELO,
		})
		if err != nil {
			return fmt.Errorf("insert envelope: %w", err)
		}
		if n == 1 {
			if wrote.bytes, err = recordGroupUsage(ctx, q, group, []*MessageMeta{&meta}); err != nil {
				return err
			}
		}
		res.UID, res.New, res.AddedRecipients = uint32(uid), true, len(rcpts) //nolint:gosec // UIDs stay below 2^32
		return nil
	})
	if err == nil {
		s.noteWrite(wrote)
	}
	return res, err
}

// uniqueRecipients appends the recipients of add that have not been seen,
// ignoring case, to have, in their order. It runs in linear time through a
// set: a journal report may carry 10 000 recipients (pklnx/archivum#21).
func uniqueRecipients(have, add []string) []string {
	out := slices.Clone(have)
	if out == nil {
		out = []string{}
	}
	seen := make(map[string]struct{}, len(have)+len(add))
	for _, r := range have {
		seen[foldKey(r)] = struct{}{}
	}
	for _, r := range add {
		k := foldKey(r)
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, r)
		}
	}
	return out
}

// foldKey maps the case variants of an address to one key, as
// strings.EqualFold compares them for the usual characters.
func foldKey(s string) string { return strings.ToLower(strings.ToUpper(s)) }
