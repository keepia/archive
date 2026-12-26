package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store/db"
)

// Legal holds over sealed rows (#22, part 2; docs/development/
// architecture.md, "Content encryption"). A hold is never narrowed by
// content encryption: its filter's infix conditions (from:, to: on To and
// Cc, attachment:, q's substring arm) run on the decrypted values with
// ILIKE, as on plaintext, and q's full text on the tokens, which hold
// exactly the lexemes of the plaintext search vector, or the mark
// termsLeftOut, which every hold matches. Only phrases differ:
// tokens have no positions, so a phrase counts as all its words and a
// negated phrase as true (holdMode), which can only widen a hold.
//
// One pass serves all holds of a matching: it walks the account stores of
// the encrypted accounts in the holds' scopes by primary key, opens each
// row's sealed_meta once in Go (never sealed_body or attachment texts),
// and has one statement per batch evaluate every hold whose scope holds
// the store's account (MatchSealedHolds). The full text of a q without a
// negation, the usual hold, is looked up once per pass through the token
// indexes (SealedHoldHits), so the pass reads no row's tokens for it; only
// a negated q is evaluated on each row's tokens. Each hold's scope is the one its
// plaintext matching uses (holdScope): its owners' own accounts, never
// envelopes, and attachment text only through a location with
// attachment_text_ok.

// sealedHoldBatch is how many sealed rows one statement of the pass
// evaluates. A variable for tests.
var sealedHoldBatch = 2000

// sealedHold is one hold as the sealed pass evaluates it.
type sealedHold struct {
	id       int64
	bit      int // its index in the pass, its bit in hits
	accounts map[int64]bool
	p        db.SearchMessagesParams // its patterns, as the plaintext search builds them
	hasQ     bool                    // the filter has a q
	full     *tsNode                 // q's full text over words (holdMode); nil if q has no lexemes
	looked   bool                    // full was looked up through the token indexes (hits)
}

// hitKey is a sealed row of an account store: the store and the row's
// SHA-256, decoded.
type hitKey struct {
	store int64
	sha   [sha256.Size]byte
}

// sealedHoldPass matches the sealed rows of the stores the holds reach.
type sealedHoldPass struct {
	s     *Store
	holds []sealedHold
	// all are the accounts in the holds' scopes.
	all    []int64
	stores []db.SealedHoldStoresRow
	xs     []*contentcrypt.Indexer
	// hits are the rows whose tokens match the full text of the holds
	// that were looked up: per group of 64 holds, by row, a bit per hold
	// (sealedHold.bit).
	hits []map[hitKey]uint64
}

// newSealedHoldPass prepares the pass over the holds' scopes. When an
// account store in them may hold sealed rows, it needs the content keys:
// without them it fails, before anything is stored, rather than holding
// less. The stores and the full-text hits are read again when the pass
// runs, after the plaintext matching (run), so a row sealed meanwhile is
// found there.
func (s *Store) newSealedHoldPass(ctx context.Context, plans []holdPlan) (*sealedHoldPass, error) {
	pass := &sealedHoldPass{s: s}
	for _, p := range plans {
		h := sealedHold{id: p.id, bit: len(pass.holds), accounts: map[int64]bool{}}
		for _, sc := range p.scopes {
			for _, id := range sc.ids() {
				if !h.accounts[id] {
					h.accounts[id] = true
					pass.all = append(pass.all, id)
				}
			}
		}
		h.p = searchParams(holdSearchFilter(Scope{}, p.filter))
		pass.holds = append(pass.holds, h)
	}
	if len(pass.all) == 0 {
		return pass, nil
	}
	stores, err := s.q.SealedHoldStores(ctx, pass.all)
	if err != nil {
		return nil, err
	}
	if len(stores) == 0 {
		return pass, nil
	}
	if pass.xs, err = s.openIndexers("matching legal holds over accounts with content encryption"); err != nil {
		return nil, err
	}
	return pass, nil
}

// prepare reads the stores to walk and, for each hold with a q, its full
// text, and looks up the hits of the holds whose q has no negation. It
// runs after the plaintext matching: a row sealed before is in the hits,
// one sealed later was found by the plaintext matching.
func (pass *sealedHoldPass) prepare(ctx context.Context) error {
	s := pass.s
	pass.stores, pass.hits = nil, nil
	if len(pass.all) == 0 {
		return nil
	}
	stores, err := s.q.SealedHoldStores(ctx, pass.all)
	if err != nil {
		return err
	}
	if len(stores) == 0 {
		return nil
	}
	if pass.xs, err = s.openIndexers("matching legal holds over accounts with content encryption"); err != nil {
		return err
	}
	pass.stores = stores
	for i, h := range pass.holds {
		pass.holds[i].looked = false
		if h.p.Query == nil {
			continue
		}
		in, err := s.q.SearchTokenInput(ctx, db.SearchTokenInputParams{Query: h.p.Query})
		if err != nil {
			return fmt.Errorf("legal hold #%d: %w", h.id, err)
		}
		full, err := fullTextQuery([]string{in.Simple, in.German, in.English}, holdMode)
		if err != nil {
			return fmt.Errorf("legal hold #%d: %w", h.id, err)
		}
		if full != nil {
			// A row that lacks tokens matches whatever its text.
			full = orNodes(full, &tsNode{op: tsLexeme, lex: termsLeftOut})
		}
		pass.holds[i].hasQ, pass.holds[i].full = true, full
		if full != nil && full.op != tsTrue && !full.hasNot() {
			if err := pass.lookUp(ctx, &pass.holds[i]); err != nil {
				return fmt.Errorf("legal hold #%d: %w", h.id, err)
			}
		}
	}
	return nil
}

// lookUp finds the sealed rows whose tokens match the full text of h, a
// query without a negation, under each content key, in the stores of h's
// accounts: one statement per key for the whole pass (SealedHoldHits).
// The walk then reads no row's tokens for h. A negation is left to the
// walk, as the token indexes cannot find the rows a word is missing from.
func (pass *sealedHoldPass) lookUp(ctx context.Context, h *sealedHold) error {
	var stores []int64
	for _, st := range pass.stores {
		if h.accounts[st.AccountID] {
			stores = append(stores, st.StoreID)
		}
	}
	h.looked = true
	if len(stores) == 0 {
		return nil
	}
	for len(pass.hits) <= h.bit/64 {
		pass.hits = append(pass.hits, map[hitKey]uint64{})
	}
	hits, bit := pass.hits[h.bit/64], uint64(1)<<(h.bit%64)
	for _, x := range pass.xs {
		var b strings.Builder
		h.full.render(&b, func(l string) string { return x.Token(fieldText, l) })
		rows, err := pass.hitsOf(ctx, db.SealedHoldHitsParams{Query: b.String(), KeyID: *keyID(x), StoreIds: stores})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if len(r.Sha) != sha256.Size {
				return fmt.Errorf("store %d: a message key of %d bytes", r.StoreID, len(r.Sha))
			}
			k := hitKey{store: r.StoreID}
			copy(k.sha[:], r.Sha)
			hits[k] |= bit
		}
	}
	return nil
}

// hit reports whether the row sha of store matches the full text of h,
// which was looked up.
func (pass *sealedHoldPass) hit(h sealedHold, store int64, sha [sha256.Size]byte) bool {
	if h.bit/64 >= len(pass.hits) {
		return false
	}
	return pass.hits[h.bit/64][hitKey{store: store, sha: sha}]&(uint64(1)<<(h.bit%64)) != 0
}

// run walks the stores and stores the matches; it returns how many were
// new.
func (pass *sealedHoldPass) run(ctx context.Context) (int64, error) {
	var added int64
	if err := pass.prepare(ctx); err != nil {
		return 0, err
	}
	for _, st := range pass.stores {
		var holds []sealedHold
		for _, h := range pass.holds {
			if h.accounts[st.AccountID] {
				holds = append(holds, h)
			}
		}
		if len(holds) == 0 {
			continue
		}
		n, err := pass.walk(ctx, pass.holdParams(st.StoreID, st.AccountID, holds), holds)
		added += n
		if err != nil {
			return added, err
		}
	}
	return added, nil
}

// Kinds of a hold's full-text query under one content key
// (MatchSealedHolds' ft).
const (
	ftNone  = 0 // no lexemes: matches nothing, as on plaintext
	ftAll   = 1 // a negated phrase alone, widened to true
	ftQuery = 2 // the query over tokens
)

// holdParams fills the hold arrays of MatchSealedHolds for the holds of
// one account store, each of whose scopes holds the store's account.
func (pass *sealedHoldPass) holdParams(store, account int64, holds []sealedHold) db.MatchSealedHoldsParams {
	p := db.MatchSealedHoldsParams{StoreID: store, AccountID: account}
	or := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	for _, h := range holds {
		p.HoldIds = append(p.HoldIds, h.id)
		p.Patterns = append(p.Patterns, or(h.p.Pattern))
		p.FromPatterns = append(p.FromPatterns, or(h.p.FromPattern))
		p.ToPatterns = append(p.ToPatterns, or(h.p.ToPattern))
		p.AttachmentPatterns = append(p.AttachmentPatterns, or(h.p.AttachmentPattern))
		p.HasAttachment = append(p.HasAttachment, h.p.HasAttachment)
		p.PerRow = append(p.PerRow, h.hasQ && !h.looked)
		if !h.hasQ || h.looked {
			continue
		}
		full := h.full
		for _, x := range pass.xs {
			kind, query := int16(ftNone), ""
			switch {
			case full == nil:
			case full.op == tsTrue:
				kind = ftAll
			default:
				var b strings.Builder
				full.render(&b, func(l string) string { return x.Token(fieldText, l) })
				kind, query = ftQuery, b.String()
			}
			p.FtHolds = append(p.FtHolds, h.id)
			p.FtKeys = append(p.FtKeys, *keyID(x))
			p.FtKinds = append(p.FtKinds, kind)
			p.FtQueries = append(p.FtQueries, query)
		}
	}
	return p
}

// walk evaluates the holds of p over the sealed rows of its store, batch
// by batch, and stores the matches.
func (pass *sealedHoldPass) walk(ctx context.Context, p db.MatchSealedHoldsParams, holds []sealedHold) (int64, error) {
	keys := pass.s.keysWith(0)
	ids := make([]int16, 0, len(pass.xs))
	for _, x := range pass.xs {
		ids = append(ids, *keyID(x))
	}
	var added int64
	after := ""
	for {
		rows, err := pass.s.q.SealedHoldBatch(ctx, db.SealedHoldBatchParams{
			StoreID: p.StoreID, After: after, RowLimit: int32(sealedHoldBatch), Keys: ids, //nolint:gosec // small
		})
		if err != nil {
			return added, err
		}
		if len(rows) == 0 {
			return added, nil
		}
		p.Shas, p.Subjects, p.Froms, p.Recipients, p.AttachmentNames = p.Shas[:0], p.Subjects[:0], p.Froms[:0], p.Recipients[:0], p.AttachmentNames[:0]
		p.HitHolds, p.HitShas = p.HitHolds[:0], p.HitShas[:0]
		for _, r := range rows {
			sha := strings.TrimRight(r.Sha256, " ")
			if r.ForeignTexts {
				return added, fmt.Errorf("message %s in store %d: an attachment text %w", sha, p.StoreID, contentcrypt.ErrUnknownKey)
			}
			c, err := openMessageContent(keys, p.StoreID, sha, r.SealedMeta)
			if err != nil {
				return added, err
			}
			p.Shas = append(p.Shas, r.Sha256)
			p.Subjects = append(p.Subjects, c.Subject)
			p.Froms = append(p.Froms, c.From)
			// As the plaintext arm joins To and Cc, and the writers join
			// the attachment names.
			p.Recipients = append(p.Recipients, c.To+"\n"+c.Cc)
			p.AttachmentNames = append(p.AttachmentNames, strings.Join(c.AttachmentNames, "\n"))
			var key [sha256.Size]byte
			if n, err := hex.Decode(key[:], []byte(sha)); err != nil || n != sha256.Size {
				return added, fmt.Errorf("message %s in store %d: not a SHA-256", sha, p.StoreID)
			}
			for _, h := range holds {
				if h.looked && pass.hit(h, p.StoreID, key) {
					p.HitHolds = append(p.HitHolds, h.id)
					p.HitShas = append(p.HitShas, r.Sha256)
				}
			}
		}
		p.After, p.Upto = after, rows[len(rows)-1].Sha256
		matched, err := pass.match(ctx, p)
		if err != nil {
			return added, err
		}
		byHold := map[int64][]string{}
		for _, m := range matched {
			byHold[m.HoldID] = append(byHold[m.HoldID], m.Sha256)
		}
		for _, id := range p.HoldIds {
			if len(byHold[id]) == 0 {
				continue
			}
			n, err := pass.s.q.AddLegalHoldMessages(ctx, db.AddLegalHoldMessagesParams{HoldID: id, Shas: byHold[id]})
			added += n
			if err != nil {
				return added, err
			}
		}
		if len(rows) < sealedHoldBatch {
			return added, nil
		}
		after = p.Upto
	}
}

// hitsOf runs SealedHoldHits in a read-only transaction with its plan
// (LocalTokenLookup).
func (pass *sealedHoldPass) hitsOf(ctx context.Context, p db.SealedHoldHitsParams) ([]db.SealedHoldHitsRow, error) {
	tx, err := pass.s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := pass.s.q.WithTx(tx)
	if err := q.LocalTokenLookup(ctx); err != nil {
		return nil, err
	}
	return q.SealedHoldHits(ctx, p)
}

// match runs MatchSealedHolds in a read-only transaction without JIT
// compilation and with a plan for its values (LocalMatchPlan).
func (pass *sealedHoldPass) match(ctx context.Context, p db.MatchSealedHoldsParams) ([]db.MatchSealedHoldsRow, error) {
	tx, err := pass.s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := pass.s.q.WithTx(tx)
	if err := q.LocalMatchPlan(ctx); err != nil {
		return nil, err
	}
	return q.MatchSealedHolds(ctx, p)
}
