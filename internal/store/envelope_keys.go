package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store/db"
)

// Envelope address keys (pklnx/archivum#128, part 1): every envelope
// carries addr_keys, the whole addresses of its MAIL FROM and recipients
// in a normalised form, so that a later step can find the envelopes that
// name an address. A plaintext envelope holds the addresses themselves
// (they add nothing a reader of the database does not see in mail_from
// and rcpt_to); a sealed one their tags under the content key it is sealed
// with (contentcrypt.Indexer.AddressTag). See
// docs/development/architecture.md, "Envelope address keys".

// EnvelopeAddressKeys returns the address keys of an envelope: each
// non-empty address of MAIL FROM and of every recipient in the form of
// NormalizeAddress (ASCII white space trimmed, A to Z lower-cased, so that
// Go and PostgreSQL agree and an entry of access by address compares
// with the same function), without duplicates, sorted. The + part of a
// local part is kept: an address with one is another address. Never nil.
func EnvelopeAddressKeys(mailFrom string, rcpt []string) []string {
	keys := make([]string, 0, len(rcpt)+1)
	add := func(a string) {
		if a = NormalizeAddress(a); a != "" {
			keys = append(keys, a)
		}
	}
	add(mailFrom)
	for _, r := range rcpt {
		add(r)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// asciiLower lower-cases A to Z and leaves every other byte as it is.
func asciiLower(s string) string {
	i := strings.IndexFunc(s, func(r rune) bool { return 'A' <= r && r <= 'Z' })
	if i < 0 {
		return s
	}
	b := []byte(s)
	for ; i < len(b); i++ {
		if 'A' <= b[i] && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// envelopeAddressTags returns the address keys of a sealed envelope: the
// tag of each key of EnvelopeAddressKeys under x, the indexer of the
// content key the envelope is sealed with; without duplicates, sorted.
// Never nil.
func envelopeAddressTags(x *contentcrypt.Indexer, mailFrom string, rcpt []string) []string {
	keys := EnvelopeAddressKeys(mailFrom, rcpt)
	for i, k := range keys {
		keys[i] = x.AddressTag(k)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// The backfill of the envelopes written before 00058 (job
// envelope_address_keys, registered in internal/jobs).
const (
	// JobEnvelopeAddressKeys gives the envelopes written before 00058
	// their keys, a batch at a time, with its cursor in the payload
	// (AddressKeysCursor). One job, key AddressKeysJobKey, queued by the
	// migration.
	JobEnvelopeAddressKeys = "envelope_address_keys"
	// AddressKeysJobKey is the key of that job.
	AddressKeysJobKey = "all"
	// AddressKeysMaxAttempts: the job retries (content keys that are not
	// open yet) for days rather than fail.
	AddressKeysMaxAttempts = 100
	// AddressKeysBatch is how many envelopes one run of the job handles.
	AddressKeysBatch = 500
)

// AddressKeysCursor is the payload of the backfill job.
type AddressKeysCursor struct {
	// After is the last location handled.
	After int64 `json:"after"`
	// Left estimates the envelopes left: counted once at the first run,
	// then lowered by what each batch passed. Envelopes deleted meanwhile
	// keep it too high. Nil before the first run.
	Left *int64 `json:"left,omitempty"`
	// Skipped counts the sealed envelopes that did not open (damaged, or
	// under a content key that is not live): they keep no keys, and
	// verify reports them.
	Skipped int64 `json:"skipped,omitempty"`
}

// AddressKeysBatchResult is what one batch of FillEnvelopeAddressKeys did.
type AddressKeysBatchResult struct {
	// Done is set when no envelope without keys was left after the
	// cursor.
	Done bool
	// Next is the cursor after the batch.
	Next int64
	// Seen counts the envelopes the batch passed: written, skipped, gone
	// or given their keys by a writer first.
	Seen int64
	// Written counts the envelopes that got their keys.
	Written int64
	// Skipped are the locations of the sealed envelopes that did not
	// open.
	Skipped []int64
}

// CountEnvelopesWithoutAddressKeys counts the envelopes without keys, in
// one pass over the envelopes.
func (s *Store) CountEnvelopesWithoutAddressKeys(ctx context.Context) (int64, error) {
	return s.q.CountEnvelopesWithoutAddressKeys(ctx)
}

// FillEnvelopeAddressKeys gives up to limit envelopes without keys after
// the location after their keys, in one transaction, in the form of each
// envelope. Locks, in the order every writer and a purge take them: the
// blob lock shared and the attestation fence (inWriteTx, as the writers
// and the content conversion), the accounts of the batch's stores once
// (LockStoreAccounts, id order), then each location and its message row
// in location order, then its envelope. The blob lock keeps the batch
// apart from a retention deletion batch and a purge, which hold it
// exclusively and delete their locations in no order of the batch's. A location that moved to another store since the batch was
// read ends the batch before it; the next batch reads it again. A sealed
// envelope that does not open is skipped and reported; without open
// content keys the batch fails (contentcrypt.ErrKeysNotOpen) and writes
// nothing.
func (s *Store) FillEnvelopeAddressKeys(ctx context.Context, after int64, limit int) (AddressKeysBatchResult, error) {
	res := AddressKeysBatchResult{Next: after}
	rows, err := s.q.EnvelopesWithoutAddressKeys(ctx, db.EnvelopesWithoutAddressKeysParams{
		AfterLocation: after, RowLimit: int32(min(limit, 1<<20)), //nolint:gosec // bounded above
	})
	if err != nil {
		return res, err
	}
	if len(rows) == 0 {
		res.Done = true
		return res, nil
	}
	stores := make([]int64, 0, len(rows))
	for _, r := range rows {
		stores = append(stores, r.StoreID)
	}
	slices.Sort(stores)
	stores = slices.Compact(stores)
	err = s.inWriteTx(ctx, true, func(q *db.Queries) error {
		res = AddressKeysBatchResult{Next: after}
		if err := lockStoreAccounts(ctx, q, stores...); err != nil {
			return err
		}
		for _, r := range rows {
			store, err := q.LockLocationForAddressKeys(ctx, r.LocationID)
			if errors.Is(err, pgx.ErrNoRows) {
				res.Next, res.Seen = r.LocationID, res.Seen+1 // deleted meanwhile
				continue
			}
			if err != nil {
				return fmt.Errorf("lock location %d: %w", r.LocationID, err)
			}
			if store != r.StoreID {
				return nil // moved: the next batch reads it again
			}
			written, skipped, err := s.fillAddressKeys(ctx, q, r.LocationID)
			if err != nil {
				return err
			}
			res.Next, res.Seen = r.LocationID, res.Seen+1
			if written {
				res.Written++
			}
			if skipped {
				res.Skipped = append(res.Skipped, r.LocationID)
			}
		}
		return nil
	})
	if err != nil {
		return AddressKeysBatchResult{Next: after}, err
	}
	return res, nil
}

// fillAddressKeys gives the envelope of a locked location its keys. It
// reports whether it wrote them, and whether it skipped a sealed envelope
// that does not open.
func (s *Store) fillAddressKeys(ctx context.Context, q *db.Queries, location int64) (written, skipped bool, err error) {
	e, err := q.GetEnvelopeForAddressKeys(ctx, location)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("envelope of location %d: %w", location, err)
	}
	if e.HasKeys {
		return false, false, nil
	}
	var keys []string
	if e.CryptVersion == 0 {
		keys = EnvelopeAddressKeys(deref(e.MailFrom), e.RcptTo)
	} else {
		c, err := s.envelopeOf(e.CryptVersion, location, e.Sealed)
		var x *contentcrypt.Indexer
		if err == nil {
			if e.CryptKeyID == nil || *e.CryptKeyID <= 0 {
				err = fmt.Errorf("envelope of location %d: no content key id", location)
			} else {
				x, err = s.keysFor(e.Sealed).Indexer(uint16(*e.CryptKeyID)) //nolint:gosec // positive SMALLINT
			}
		}
		switch {
		case errors.Is(err, contentcrypt.ErrKeysNotOpen):
			return false, false, err
		case err != nil:
			// Damaged, or under a key that is not live: skipped and
			// reported by the caller, so the backfill goes on.
			return false, true, nil //nolint:nilerr // a skip, not a failure of the batch
		}
		keys = envelopeAddressTags(x, c.MailFrom, c.RcptTo)
	}
	n, err := q.SetEnvelopeAddressKeys(ctx, db.SetEnvelopeAddressKeysParams{LocationID: location, AddrKeys: keys})
	if err != nil {
		return false, false, fmt.Errorf("address keys of location %d: %w", location, err)
	}
	return n == 1, false, nil
}

// AddressKeysStatus is the state of the backfill.
type AddressKeysStatus struct {
	// Pending is set while its job is not done (queued, running or
	// failed).
	Pending bool
	// State is the job's state; "" without a job.
	State string
	// Cursor is the job's payload; zero when it does not decode.
	Cursor AddressKeysCursor
}

// AddressKeysStatus reads the backfill's job: no count, only its row.
func (s *Store) AddressKeysStatus(ctx context.Context) (AddressKeysStatus, error) {
	rows, err := s.q.AddressKeysJob(ctx)
	if err != nil || len(rows) == 0 {
		return AddressKeysStatus{}, err
	}
	st := AddressKeysStatus{State: rows[0].State, Pending: rows[0].State != "done"}
	_ = json.Unmarshal(rows[0].Payload, &st.Cursor)
	return st, nil
}
