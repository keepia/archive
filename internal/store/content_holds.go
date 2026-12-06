package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/contentcrypt"
	"github.com/keepia/archive/internal/store/db"
)

// Legal holds over sealed rows (#22, part 2; docs/development/
// architecture.md, "Content encryption"). A hold is never narrowed by
// content encryption: its filter's infix conditions (from:, to: on To and
// Cc, attachment:, q's substring arm) run on the decrypted values with
// ILIKE, as on plaintext, and q's full text on the tokens, which hold
// exactly the lexemes of the plaintext search vector. Only phrases differ:
// tokens have no positions, so a phrase counts as all its words and a
// negated phrase as true (holdMode), which can only widen a hold.
//
// One pass serves all holds of a matching: it walks the account stores of
// the encrypted accounts in the holds' scopes by primary key, opens each
// row's sealed_meta once in Go (never sealed_body or attachment texts),
// and has one statement per batch evaluate every hold whose scope holds
// the store's account (MatchSealedHolds). Each hold's scope is the one its
// plaintext matching uses (holdScope): its owners' own accounts, never
// envelopes, and attachment text only through a location with
// attachment_text_ok.

// sealedHoldBatch is how many sealed rows one statement of the pass
// evaluates. A variable for tests.
var sealedHoldBatch = 2000

// sealedHold is one hold as the sealed pass evaluates it.
type sealedHold struct {
	id       int64
	accounts map[int64]bool
	p        db.SearchMessagesParams // its patterns, as the plaintext search builds them
	configs  []string                // q's tsquery per configuration; nil without q
}

// sealedHoldPass matches the sealed rows of the stores the holds reach.
type sealedHoldPass struct {
	s      *Store
	holds  []sealedHold
	stores []db.SealedHoldStoresRow
	xs     []*contentcrypt.Indexer
}

// newSealedHoldPass finds the account stores with sealed rows in the
// holds' scopes. With one, it needs the content keys: without them it
// fails, before anything is stored, rather than holding less.
func (s *Store) newSealedHoldPass(ctx context.Context, plans []holdPlan) (*sealedHoldPass, error) {
	pass := &sealedHoldPass{s: s}
	var all []int64
	for _, p := range plans {
		h := sealedHold{id: p.id, accounts: map[int64]bool{}}
		for _, sc := range p.scopes {
			for _, id := range sc.ids() {
				if !h.accounts[id] {
					h.accounts[id] = true
					all = append(all, id)
				}
			}
		}
		h.p = searchParams(holdSearchFilter(Scope{}, p.filter))
		pass.holds = append(pass.holds, h)
	}
	if len(all) == 0 {
		return pass, nil
	}
	stores, err := s.q.SealedHoldStores(ctx, all)
	if err != nil {
		return nil, err
	}
	if len(stores) == 0 {
		return pass, nil
	}
	if pass.xs, err = s.openIndexers("matching legal holds over accounts with content encryption"); err != nil {
		return nil, err
	}
	pass.stores = stores
	for i, h := range pass.holds {
		if h.p.Query == nil {
			continue
		}
		in, err := s.q.SearchTokenInput(ctx, db.SearchTokenInputParams{Query: h.p.Query})
		if err != nil {
			return nil, fmt.Errorf("legal hold #%d: %w", h.id, err)
		}
		pass.holds[i].configs = []string{in.Simple, in.German, in.English}
	}
	return pass, nil
}

// run walks the stores and stores the matches; it returns how many were
// new.
func (pass *sealedHoldPass) run(ctx context.Context) (int64, error) {
	var added int64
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
		p, err := pass.holdParams(st.StoreID, st.AccountID, holds)
		if err != nil {
			return added, err
		}
		n, err := pass.walk(ctx, p)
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
func (pass *sealedHoldPass) holdParams(store, account int64, holds []sealedHold) (db.MatchSealedHoldsParams, error) {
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
		if h.configs == nil {
			continue
		}
		full, err := fullTextQuery(h.configs, holdMode)
		if err != nil {
			return p, fmt.Errorf("legal hold #%d: %w", h.id, err)
		}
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
	return p, nil
}

// walk evaluates the holds of p over the sealed rows of its store, batch
// by batch, and stores the matches.
func (pass *sealedHoldPass) walk(ctx context.Context, p db.MatchSealedHoldsParams) (int64, error) {
	keys := pass.s.contentKeys.Load()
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

// match runs MatchSealedHolds in a read-only transaction without JIT
// compilation (LocalJITOff).
func (pass *sealedHoldPass) match(ctx context.Context, p db.MatchSealedHoldsParams) ([]db.MatchSealedHoldsRow, error) {
	tx, err := pass.s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := pass.s.q.WithTx(tx)
	if err := q.LocalJITOff(ctx); err != nil {
		return nil, err
	}
	return q.MatchSealedHolds(ctx, p)
}
