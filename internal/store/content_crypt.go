package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/keepia/archive/internal/contentcrypt"
	"github.com/keepia/archive/internal/store/db"
)

// The switch of an account's content encryption (#22, part 3a): the
// operator switches an account on or off (SwitchContentEncryption); the
// job content_crypt then moves the account's legacy rows into its store
// (SettleRow with SettleMode.Encrypt), converts its rows with their
// attachment texts and envelopes in batches (ConvertContent), and ends the
// run when no row is left in the wrong form (FinishContentCrypt).
//
// Locks: a switch and the end of a run take the account FOR UPDATE first;
// every writer of the account's rows holds it FOR KEY SHARE before a row
// (lockAccountGroup, LockStoreAccounts, content_store_on), so it either
// commits before and is seen, or waits and then writes the new form. A
// conversion locks the account FOR KEY SHARE, then the rows' locations,
// then the rows (the order of the writers of attachment texts and
// envelopes); a reindex waits for the row.

// JobContentCrypt is the job of an account's switch, key "a<account id>".
const JobContentCrypt = "content_crypt"

// ContentCryptJob is the job of account accountID's switch. A run going on
// runs once more (a new switch in either direction).
func ContentCryptJob(accountID int64) NewJob {
	return NewJob{Kind: JobContentCrypt, Key: "a" + strconv.FormatInt(accountID, 10),
		Priority: PriorityBackfill, MaxAttempts: StoreJobMaxAttempts, RequeueIfRunning: true}
}

// ParseContentCryptKey returns the account of a content_crypt job key.
func ParseContentCryptKey(key string) (int64, bool) {
	a, _, ok := ParseSeparateKey(key)
	return a, ok && a != 0
}

// ErrContentUnchanged means that the account's content encryption is already on (or
// being switched on), or off (or being switched off).
var ErrContentUnchanged = errors.New("the account's content encryption is already switched that way")

// ErrNoContentKey means that switching on needs a content key, and none can be
// created without encryption at rest.
var ErrNoContentKey = errors.New("no content key: switching on needs encryption at rest (./ka encryption enable)")

// AtRestNotOnError means that switching on needs encryption at rest on,
// and it is State (BlobOff, or a conversion that has not finished).
type AtRestNotOnError struct{ State string }

func (e *AtRestNotOnError) Error() string {
	switch e.State {
	case BlobOff:
		return "switching on needs encryption at rest, which is off (./ka encryption enable)"
	case BlobEncrypting:
		return "switching on needs encryption at rest on; it is still encrypting (run ./ka encryption enable again to finish)"
	default:
		return fmt.Sprintf("switching on needs encryption at rest on; it is %s (finish that conversion first)", e.State)
	}
}

// atRestOn returns an *AtRestNotOnError unless encryption at rest is on.
func atRestOn(ctx context.Context, q *db.Queries) error {
	r, err := q.GetBlobEncryption(ctx)
	if isNoRows(err) {
		return &AtRestNotOnError{State: BlobOff}
	}
	if err != nil {
		return fmt.Errorf("encryption at rest: %w", err)
	}
	if st := blobEncryptionOf(r).State; st != BlobOn {
		return &AtRestNotOnError{State: st}
	}
	return nil
}

// ContentSwitch is what SwitchContentEncryption did.
type ContentSwitch struct {
	Account  int64
	Name     string
	From, To string
	// KeyCreated: the first content key was created with the switch.
	KeyCreated bool
	// Separation is the store switch of an account that wrote into its
	// group's store: it gets a store of its own first.
	Separation *Switch
}

// SwitchContentEncryption switches an account's content encryption on
// (enabling) or off (disabling) and queues the job that converts its rows.
// Switching on creates the first content key with wrap when none is live
// (wrap nil: ErrNoContentKey), and moves an account that writes into its
// group's store to a store of its own (a separation, SwitchSeparate), as
// a sealed row only lives in an account's own store. A switch while a run
// of the other direction is open ends that run (superseded) and starts the
// new one, which converts back what the old one converted. The pending
// audit entry (account.encryption) gets the target and the details.
func (s *Store) SwitchContentEncryption(ctx context.Context, accountID int64, on bool, wrap ContentKeyWrap) (ContentSwitch, error) {
	var sw ContentSwitch
	err := s.inWriteTx(ctx, true, func(q *db.Queries) error {
		sw = ContentSwitch{Account: accountID}
		// The content keys lock before the account: the order of
		// RetireContentKeysUnused, which then reads the accounts.
		if on {
			if err := q.LockContentKeys(ctx); err != nil {
				return err
			}
			// Encryption at rest must be on, read under the content keys
			// lock: the move to decrypting takes it too and refuses while
			// an account is not off (SetBlobEncryption), so a switch either
			// commits first and is refused there, or sees decrypting here.
			// A keyring that opens is not enough: it stays after a disable.
			if err := atRestOn(ctx, q); err != nil {
				return err
			}
			id, created, err := ensureContentKey(ctx, q, wrap)
			if err != nil {
				return fmt.Errorf("content key: %w", err)
			}
			if id == 0 {
				return ErrNoContentKey
			}
			sw.KeyCreated = created
		}
		acc, err := lockAccountContent(ctx, q, accountID)
		if err != nil {
			return err
		}
		sw.Name, sw.From = acc.Name, acc.ContentEncryption
		switch {
		case on && (acc.ContentEncryption == ContentOff || acc.ContentEncryption == ContentDisabling):
			sw.To = ContentEnabling
		case !on && (acc.ContentEncryption == ContentOn || acc.ContentEncryption == ContentEnabling):
			sw.To = ContentDisabling
		default:
			return ErrContentUnchanged
		}
		store := acc.StoreID
		if on && !acc.OwnStore {
			sep, _, err := switchStore(ctx, q, accountID, SwitchSeparate)
			if err != nil {
				return fmt.Errorf("own message store: %w", err)
			}
			sw.Separation, store = &sep, sep.To
		}
		if err := q.SetContentEncryption(ctx, db.SetContentEncryptionParams{ID: accountID, State: sw.To}); err != nil {
			return err
		}
		if _, err := q.EndContentCryptRun(ctx, db.EndContentCryptRunParams{AccountID: accountID, Outcome: "superseded"}); err != nil {
			return err
		}
		dir := "off"
		if on {
			dir = "on"
		}
		if err := q.StartContentCryptRun(ctx, db.StartContentCryptRunParams{AccountID: accountID, Direction: dir}); err != nil {
			return err
		}
		queue := []NewJob{ContentCryptJob(accountID)}
		if on {
			// Legacy rows the account shares with another store wait for
			// the split; queue it.
			if err := queueSplitIfShared(ctx, q, store, queue); err != nil {
				return err
			}
		} else if _, err := enqueueJobs(ctx, q, queue, true); err != nil {
			return err
		}
		// A queued job of the old run (one that waits) starts afresh at
		// once; a running one runs once more (RequeueIfRunning) and its
		// cursor, of the old run, is dropped by the job.
		if _, err := q.RestartQueuedJob(ctx, db.RestartQueuedJobParams{Kind: JobContentCrypt, Key: queue[0].Key, Payload: []byte("{}")}); err != nil {
			return err
		}
		if e := auditFrom(ctx); e != nil {
			e.SetTarget(TargetAccount, strconv.FormatInt(accountID, 10), acc.Name)
			e.Detail("from", sw.From)
			e.Detail("to", sw.To)
			if sw.KeyCreated {
				e.Detail("content_key_created", true)
			}
			if sw.Separation != nil {
				e.Detail("separation_from_store", sw.Separation.From)
				e.Detail("separation_to_store", sw.Separation.To)
			}
		}
		return nil
	})
	if err != nil {
		return ContentSwitch{}, err
	}
	return sw, nil
}

// accountContent is an account locked FOR UPDATE by lockAccountContent.
type accountContent struct {
	Name, ContentEncryption string
	StoreID                 int64
	// OwnStore: the account writes into a store of its own.
	OwnStore bool
}

// lockAccountContent locks the account FOR UPDATE, then reads whether its
// store is its own in a second statement, whose snapshot starts after the
// lock wait: a store switch that committed meanwhile is seen with its new
// store (lockAccountGroup).
func lockAccountContent(ctx context.Context, q *db.Queries, accountID int64) (accountContent, error) {
	r, err := q.LockAccountContent(ctx, accountID)
	if isNoRows(err) {
		return accountContent{}, fmt.Errorf("account %d: %w", accountID, ErrNotFound)
	}
	if err != nil {
		return accountContent{}, err
	}
	owner, err := q.StoreAccount(ctx, r.StoreID)
	if err != nil {
		return accountContent{}, fmt.Errorf("account %d: store %d: %w", accountID, r.StoreID, err)
	}
	return accountContent{Name: r.Name, ContentEncryption: r.ContentEncryption, StoreID: r.StoreID,
		OwnStore: owner != nil && *owner == accountID}, nil
}

// ContentState is an account's content encryption as the job reads it.
type ContentState struct {
	Name  string
	State string
	Store int64
	// OwnStore: the account writes into a store of its own.
	OwnStore bool
}

// AccountContentState reads an account's content encryption and store,
// without a lock.
func (s *Store) AccountContentState(ctx context.Context, accountID int64) (ContentState, error) {
	r, err := s.q.AccountContentState(ctx, accountID)
	if isNoRows(err) {
		return ContentState{}, fmt.Errorf("account %d: %w", accountID, ErrNotFound)
	}
	if err != nil {
		return ContentState{}, err
	}
	return ContentState{Name: r.Name, State: r.ContentEncryption, Store: r.StoreID, OwnStore: r.OwnStore}, nil
}

// ContentAccountRows counts the rows in an account's store and how many
// of them are sealed (what ./ka account encrypt off prints).
func (s *Store) ContentAccountRows(ctx context.Context, storeID int64) (rows, sealed int64, err error) {
	r, err := s.q.ContentAccountRows(ctx, storeID)
	return r.Rows, r.Sealed, err
}

// ContentHoldings are an account store's holdings of other stores' rows,
// by why they are left: rows of an active store (the separation has not
// ended), rows of retired stores another store holds too (the split).
type ContentHoldings struct {
	Active, Shared, Total int64
}

// ContentHoldingsOf counts an account store's holdings.
func (s *Store) ContentHoldingsOf(ctx context.Context, storeID int64) (ContentHoldings, error) {
	r, err := s.q.ContentHoldingCounts(ctx, storeID)
	return ContentHoldings{Active: r.Active, Shared: r.Shared, Total: r.Total}, err
}

// ContentWrongCount counts the rows of an account store that
// ConvertContent has yet to convert (the row, an attachment text or an
// envelope in the wrong form, or sealed under another key than the
// current one).
func (s *Store) ContentWrongCount(ctx context.Context, storeID int64, seal bool) (int64, error) {
	kid, err := s.convertKey(seal)
	if err != nil {
		return 0, err
	}
	return s.q.CountContentWrongRows(ctx, db.CountContentWrongRowsParams{StoreID: storeID, Seal: seal, KeyID: kid})
}

// convertKey is the content key id rows are sealed under (0 to decrypt).
func (s *Store) convertKey(seal bool) (int16, error) {
	if !seal {
		return 0, nil
	}
	keys := s.keysWith(0)
	id := keys.Current()
	if id == 0 {
		return 0, fmt.Errorf("converting to the sealed form: %w", contentcrypt.ErrKeysNotOpen)
	}
	return int16(id), nil //nolint:gosec // content key ids are positive SMALLINTs
}

// ContentBatch is what one ConvertContent call did.
type ContentBatch struct {
	// Converted rows (each with its attachment texts and envelopes).
	Converted int
	// Next is the hash the next batch starts after.
	Next string
	// End: no row after the cursor is in the wrong form.
	End bool
	// Changed: the account's state is not the one the batch was for (a
	// switch meanwhile); nothing was converted.
	Changed bool
}

// Batch limits of ConvertContent: rows, and bytes of content (the batch
// holds at least one row).
const (
	ContentBatchRows  = 200
	ContentBatchBytes = 32 << 20
)

// ConvertContent converts the next rows of an account store after the
// hash after into the form of the account's state (enabling: sealed under
// the current content key; disabling: plaintext), each row with its
// attachment texts and the envelopes of its locations, in one
// transaction. state is the state the caller read; a row whose form is
// right already is left as it is.
func (s *Store) ConvertContent(ctx context.Context, accountID, storeID int64, state, after string, maxRows int, maxBytes int64) (ContentBatch, error) {
	seal := state == ContentEnabling
	if !seal && state != ContentDisabling {
		return ContentBatch{}, fmt.Errorf("account %d: nothing to convert in state %s", accountID, state)
	}
	kid, err := s.convertKey(seal)
	if err != nil {
		return ContentBatch{}, err
	}
	if maxRows <= 0 {
		maxRows = ContentBatchRows
	}
	if maxBytes <= 0 {
		maxBytes = ContentBatchBytes
	}
	cands, err := s.q.ContentWrongRows(ctx, db.ContentWrongRowsParams{StoreID: storeID, After: after, Seal: seal, KeyID: kid, RowLimit: int32(maxRows)}) //nolint:gosec // small
	if err != nil {
		return ContentBatch{}, err
	}
	if len(cands) == 0 {
		return ContentBatch{Next: after, End: true}, nil
	}
	var shas []string
	var bytes int64
	for _, c := range cands {
		if len(shas) > 0 && bytes+c.Bytes > maxBytes {
			break
		}
		shas = append(shas, c.Sha256)
		bytes += c.Bytes
	}
	out := ContentBatch{Next: shas[len(shas)-1]}
	// With the blob lock shared: deletion and purge batches hold it
	// exclusively and lock the locations in their own order, so the
	// conversion waits for them instead of deadlocking on the locations.
	err = s.inWriteTx(ctx, true, func(q *db.Queries) error {
		out.Converted, out.Changed = 0, false
		accs, err := q.LockStoreAccounts(ctx, []int64{storeID})
		if err != nil {
			return fmt.Errorf("lock accounts: %w", err)
		}
		if len(accs) != 1 || accs[0].ID != accountID || accs[0].ContentEncryption != state {
			out.Changed = true
			return nil
		}
		c := converter{s: s, q: q, store: storeID, seal: seal, key: kid}
		n, err := c.run(ctx, shas)
		out.Converted = n
		return err
	})
	if err != nil {
		return ContentBatch{}, err
	}
	if out.Changed {
		out.Next = after
	}
	return out, nil
}

// converter converts one batch of rows in a transaction that holds their
// account FOR KEY SHARE.
type converter struct {
	s     *Store
	q     *db.Queries
	store int64
	seal  bool
	key   int16

	keys *contentcrypt.Keys
	x    *contentcrypt.Indexer
}

// wrong reports whether a value of version v under key k is not in the
// batch's form.
func (c *converter) wrong(v int16, k *int16) bool {
	if c.seal {
		return v != 1 || k == nil || *k != c.key
	}
	return v != 0
}

func (c *converter) run(ctx context.Context, shas []string) (int, error) {
	q := c.q
	if c.seal {
		keys, x, err := c.s.indexer(fmt.Sprintf("the rows of store %d", c.store))
		if err != nil {
			return 0, err
		}
		if int16(x.KeyID()) != c.key { //nolint:gosec // positive SMALLINT
			return 0, fmt.Errorf("store %d: the current content key changed during the batch", c.store)
		}
		c.keys, c.x = keys, x
	}
	if err := q.LockConvertLocations(ctx, db.LockConvertLocationsParams{StoreID: c.store, Shas: shas}); err != nil {
		return 0, fmt.Errorf("lock locations: %w", err)
	}
	rows, err := q.LockConvertRows(ctx, db.LockConvertRowsParams{StoreID: c.store, Shas: shas})
	if err != nil {
		return 0, fmt.Errorf("lock rows: %w", err)
	}
	texts, err := q.ConvertTexts(ctx, db.ConvertTextsParams{StoreID: c.store, Shas: shas})
	if err != nil {
		return 0, err
	}
	envs, err := q.ConvertEnvelopes(ctx, db.ConvertEnvelopesParams{StoreID: c.store, Shas: shas})
	if err != nil {
		return 0, err
	}
	textsOf := map[string][]db.ConvertTextsRow{}
	for _, t := range texts {
		textsOf[t.Sha256] = append(textsOf[t.Sha256], t)
	}
	envsOf := map[string][]db.ConvertEnvelopesRow{}
	for _, e := range envs {
		envsOf[e.Sha256] = append(envsOf[e.Sha256], e)
	}
	// The rows to seal again, with their content, for one lexeme query.
	type sealing struct {
		r    *db.LockConvertRowsRow
		c    messageContent
		body string
	}
	var toSeal []sealing
	converted := 0
	for i := range rows {
		r := &rows[i]
		changed := false
		if c.wrong(r.CryptVersion, r.CryptKeyID) {
			mc, body, err := c.content(r)
			if err != nil {
				return 0, err
			}
			if c.seal {
				toSeal = append(toSeal, sealing{r: r, c: mc, body: body})
			} else if err := c.unsealRow(ctx, r, mc, body); err != nil {
				return 0, err
			}
			changed = true
		}
		n, err := c.convertTexts(ctx, r.Sha256, textsOf[r.Sha256])
		if err != nil {
			return 0, err
		}
		m, err := c.convertEnvelopes(ctx, envsOf[r.Sha256])
		if err != nil {
			return 0, err
		}
		if changed || n > 0 || m > 0 {
			converted++
		}
	}
	if len(toSeal) > 0 {
		in := make([]lexemeInput, len(toSeal))
		for i, t := range toSeal {
			in[i] = lexemeInput{t.c.Subject, t.c.From, t.body}
		}
		lex, err := contentLexemes(ctx, q, in)
		if err != nil {
			return 0, err
		}
		for i, t := range toSeal {
			sm, err := sealMessage(c.keys, c.x, c.store, t.r.Sha256, t.c, t.body, lex[i])
			if err != nil {
				return 0, err
			}
			n, err := q.SealMessageRow(ctx, db.SealMessageRowParams{
				CryptKeyID: sm.keyID, SealedMeta: sm.meta, SealedBody: sm.body, Tokens: sm.tokens,
				IDTag: sm.idTag, InReplyToTag: sm.inReplyToTag, ReferenceTags: sm.referenceTags, ThreadTag: sm.threadTag,
				StoreID: c.store, Sha256: t.r.Sha256,
			})
			if err != nil {
				return 0, fmt.Errorf("seal message %s in store %d: %w", t.r.Sha256, c.store, err)
			}
			if n != 1 {
				return 0, fmt.Errorf("seal message %s in store %d: %w", t.r.Sha256, c.store, ErrNotFound)
			}
		}
	}
	return converted, nil
}

// content is a row's content, from its plaintext columns or its opened
// sealed values.
func (c *converter) content(r *db.LockConvertRowsRow) (messageContent, string, error) {
	if r.CryptVersion > 0 {
		mc, err := c.s.rowContent(r.CryptVersion, c.store, r.Sha256, r.SealedMeta)
		if err != nil {
			return messageContent{}, "", err
		}
		body, err := c.s.openBody(c.store, r.Sha256, r.SealedBody)
		if err != nil {
			return messageContent{}, "", err
		}
		return *mc, body, nil
	}
	body := deref(r.BodyText)
	mc := messageContent{
		Subject: deref(r.Subject), From: deref(r.FromAddr), To: deref(r.ToAddr), Cc: deref(r.CcAddr),
		MessageID: deref(r.MessageID), InReplyTo: deref(r.InReplyTo), ReferenceIDs: r.ReferenceIds,
		ThreadID: deref(r.ThreadID), Preview: preview(body),
	}
	if n := deref(r.AttachmentNames); n != "" {
		mc.AttachmentNames = strings.Split(n, "\n")
	}
	return mc, body, nil
}

// unsealRow writes a sealed row back in the plaintext form InsertMessage
// and SetIndexData write: empty values NULL, the body text NULL only for a
// row that was never extracted.
func (c *converter) unsealRow(ctx context.Context, r *db.LockConvertRowsRow, mc messageContent, body string) error {
	var bodyText *string
	if r.SealedBody != nil || r.IndexVersion > 0 {
		bodyText = &body
	}
	refs := mc.ReferenceIDs
	if refs == nil {
		refs = []string{}
	}
	n, err := c.q.UnsealMessageRow(ctx, db.UnsealMessageRowParams{
		MessageID: mc.MessageID, Subject: mc.Subject, FromAddr: mc.From, BodyText: bodyText,
		ToAddr: mc.To, CcAddr: mc.Cc, AttachmentNames: strings.Join(mc.AttachmentNames, "\n"),
		InReplyTo: mc.InReplyTo, ReferenceIds: refs, ThreadID: mc.ThreadID,
		StoreID: c.store, Sha256: r.Sha256,
	})
	if err != nil {
		return fmt.Errorf("decrypt message %s in store %d: %w", r.Sha256, c.store, err)
	}
	if n != 1 {
		return fmt.Errorf("decrypt message %s in store %d: %w", r.Sha256, c.store, ErrNotFound)
	}
	return nil
}

// convertTexts converts a row's attachment texts that are not in the
// batch's form; it returns how many.
func (c *converter) convertTexts(ctx context.Context, sha string, texts []db.ConvertTextsRow) (int, error) {
	var (
		wrong []db.ConvertTextsRow
		plain []AttachmentText
	)
	for _, t := range texts {
		if !c.wrong(t.CryptVersion, t.CryptKeyID) {
			continue
		}
		at := AttachmentText{Part: int(t.PartIndex), Filename: t.Filename, Status: t.Status, Text: deref(t.BodyText)}
		if t.CryptVersion > 0 {
			ac, err := c.s.openAttachment(c.store, sha, int(t.PartIndex), t.Sealed)
			if err != nil {
				return 0, err
			}
			at.Filename, at.Text = ac.Filename, ""
			if ac.HasText {
				at.Text = ac.Text
			}
		}
		wrong = append(wrong, t)
		plain = append(plain, at)
	}
	if len(wrong) == 0 {
		return 0, nil
	}
	k := MessageKey{Store: c.store, SHA256: sha}
	if c.seal {
		sealed, err := c.s.sealAttachments(ctx, c.q, k, plain)
		if err != nil {
			return 0, err
		}
		for i, t := range wrong {
			n, err := c.q.SealAttachmentText(ctx, db.SealAttachmentTextParams{
				CryptKeyID: sealed[i].keyID, Sealed: sealed[i].sealed, Tokens: sealed[i].tokens,
				StoreID: c.store, Sha256: sha, PartIndex: t.PartIndex,
			})
			if err != nil || n != 1 {
				return 0, fmt.Errorf("seal attachment text %d of message %s in store %d: %d rows, %w", t.PartIndex, sha, c.store, n, err)
			}
		}
		return len(wrong), nil
	}
	for i, t := range wrong {
		var body *string
		if plain[i].Status == "ok" || plain[i].Status == "truncated" {
			body = &plain[i].Text
		}
		n, err := c.q.UnsealAttachmentText(ctx, db.UnsealAttachmentTextParams{
			Filename: plain[i].Filename, BodyText: body, StoreID: c.store, Sha256: sha, PartIndex: t.PartIndex,
		})
		if err != nil || n != 1 {
			return 0, fmt.Errorf("decrypt attachment text %d of message %s in store %d: %d rows, %w", t.PartIndex, sha, c.store, n, err)
		}
	}
	return len(wrong), nil
}

// convertEnvelopes converts the envelopes of a row's locations that are
// not in the batch's form; it returns how many.
func (c *converter) convertEnvelopes(ctx context.Context, envs []db.ConvertEnvelopesRow) (int, error) {
	n := 0
	for _, e := range envs {
		if !c.wrong(e.CryptVersion, e.CryptKeyID) {
			continue
		}
		ec := envelopeContent{MailFrom: deref(e.MailFrom), RcptTo: e.RcptTo, HELO: e.Helo}
		if e.CryptVersion > 0 {
			o, err := c.s.envelopeOf(e.CryptVersion, e.LocationID, e.Sealed)
			if err != nil {
				return 0, err
			}
			ec = *o
		}
		if c.seal {
			sealed, tokens, err := sealEnvelope(c.keys, c.x, e.LocationID, ec)
			if err != nil {
				return 0, err
			}
			if err := c.q.SetSealedEnvelope(ctx, db.SetSealedEnvelopeParams{LocationID: e.LocationID, CryptKeyID: keyID(c.x), Sealed: sealed, RcptTokens: tokens}); err != nil {
				return 0, fmt.Errorf("seal the envelope of location %d: %w", e.LocationID, err)
			}
		} else {
			rcpts := ec.RcptTo
			if rcpts == nil {
				rcpts = []string{}
			}
			if err := c.q.SetPlainEnvelope(ctx, db.SetPlainEnvelopeParams{
				LocationID: e.LocationID, MailFrom: ec.MailFrom, RcptTo: rcpts, RcptText: strings.Join(rcpts, "\n"), Helo: ec.HELO,
			}); err != nil {
				return 0, fmt.Errorf("decrypt the envelope of location %d: %w", e.LocationID, err)
			}
		}
		n++
	}
	return n, nil
}

// ContentRun is an open run of the job content_crypt.
type ContentRun struct {
	ID, Account    int64
	AccountName    string
	OwnerName      string
	Direction      string
	StartedAt      time.Time
	Total, Done    int64
	Moves          int64
	Waiting        string // "" while it works
	WaitingRows    int64
	SeparationSkip int64
}

// ContentCryptRuns returns the open runs, oldest first.
func (s *Store) ContentCryptRuns(ctx context.Context) ([]ContentRun, error) {
	rows, err := s.q.ContentCryptRuns(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ContentRun, len(rows))
	for i, r := range rows {
		out[i] = ContentRun{ID: r.ID, Account: r.AccountID, AccountName: r.Account, OwnerName: r.Owner, Direction: r.Direction,
			StartedAt: r.StartedAt, Total: r.RowsTotal, Done: r.RowsDone, Moves: r.Moves, Waiting: deref(r.Waiting),
			WaitingRows: r.WaitingRows, SeparationSkip: r.SeparationSkipped}
	}
	return out, nil
}

// OpenContentCryptRun returns the id of the account's open run, 0 without
// one.
func (s *Store) OpenContentCryptRun(ctx context.Context, accountID int64) (int64, error) {
	r, err := s.q.OpenContentCryptRun(ctx, accountID)
	if isNoRows(err) {
		return 0, nil
	}
	return r.ID, err
}

// SetContentCryptTotal records, at the start of a walk, how many rows the
// run still has to convert.
func (s *Store) SetContentCryptTotal(ctx context.Context, accountID, remaining int64) error {
	return s.q.SetContentCryptTotal(ctx, db.SetContentCryptTotalParams{AccountID: accountID, Remaining: remaining})
}

// AddContentCryptDone adds converted rows to the open run.
func (s *Store) AddContentCryptDone(ctx context.Context, accountID, done int64) error {
	return s.q.AddContentCryptProgress(ctx, db.AddContentCryptProgressParams{AccountID: accountID, Done: done})
}

// Why a run waits (content_crypt_runs.waiting).
const (
	ContentWaitSeparation = "separation"
	ContentWaitSplit      = "split"
	ContentWaitFile       = "file"
	ContentWaitDeferred   = "deferred"
)

// SetContentCryptWaiting records why the open run waits and for how many
// rows ("" while it works).
func (s *Store) SetContentCryptWaiting(ctx context.Context, accountID int64, why string, rows int64) error {
	var w *string
	if why != "" {
		w = &why
	}
	return s.q.SetContentCryptWaiting(ctx, db.SetContentCryptWaitingParams{AccountID: accountID, Waiting: w, WaitingRows: rows})
}

// FinishContentCrypt ends an account's switch when nothing is left: for
// enabling, no holding of another store's row and no row, attachment text
// or envelope of its store that is not sealed under the current content
// key; for disabling, none that is sealed. It records on or off, ends the
// open run (done) and writes the account.encryption_done entry, in one
// transaction under the account FOR UPDATE, which waits for every writer
// of the account's rows. It returns the account's state afterwards and
// whether the switch is over (also when it was over already).
func (s *Store) FinishContentCrypt(ctx context.Context, accountID int64) (state string, done bool, err error) {
	err = s.inTx(ctx, func(q *db.Queries) error {
		state, done = "", false
		acc, err := lockAccountContent(ctx, q, accountID)
		if err != nil {
			return err
		}
		state = acc.ContentEncryption
		var next string
		switch state {
		case ContentEnabling:
			if !acc.OwnStore {
				return nil
			}
			held, err := q.StoreHasHoldings(ctx, acc.StoreID)
			if err != nil || held {
				return err
			}
			kid, _, err := ensureContentKey(ctx, q, nil)
			if err != nil {
				return err
			}
			if kid == 0 {
				return ErrNoContentKey
			}
			if wrong, err := storeWrong(ctx, q, acc.StoreID, true, int16(kid)); err != nil || wrong { //nolint:gosec // positive SMALLINT
				return err
			}
			next = ContentOn
		case ContentDisabling:
			if wrong, err := storeWrong(ctx, q, acc.StoreID, false, 0); err != nil || wrong {
				return err
			}
			next = ContentOff
		default:
			// Over already: a run left open (a crash between) ends.
			done = true
			_, err := q.EndContentCryptRun(ctx, db.EndContentCryptRunParams{AccountID: accountID, Outcome: "done"})
			return err
		}
		if err := q.SetContentEncryption(ctx, db.SetContentEncryptionParams{ID: accountID, State: next}); err != nil {
			return err
		}
		run, err := q.OpenContentCryptRun(ctx, accountID)
		if err != nil && !isNoRows(err) {
			return err
		}
		if _, err := q.EndContentCryptRun(ctx, db.EndContentCryptRunParams{AccountID: accountID, Outcome: "done"}); err != nil {
			return err
		}
		e := TargetedEntry(ActorCLI, "account.encryption_done")
		e.SetTarget(TargetAccount, strconv.FormatInt(accountID, 10), acc.Name)
		e.Detail("by", JobContentCrypt)
		e.Detail("from", state)
		e.Detail("to", next)
		e.Detail("rows_converted", run.RowsDone)
		e.Detail("moves", run.Moves)
		if err := insertAudit(ctx, q, e, nil); err != nil {
			return fmt.Errorf("%w: %w", ErrAuditUnavailable, err)
		}
		state, done = next, true
		return nil
	})
	return state, done, err
}

// storeWrong reports whether any message row, attachment text or envelope
// of a store is not in the form (sealed under key, or plaintext).
func storeWrong(ctx context.Context, q *db.Queries, store int64, seal bool, key int16) (bool, error) {
	if w, err := q.ContentWrongMessages(ctx, db.ContentWrongMessagesParams{StoreID: store, Seal: seal, KeyID: key}); err != nil || w {
		return w, err
	}
	if w, err := q.ContentWrongTexts(ctx, db.ContentWrongTextsParams{StoreID: store, Seal: seal, KeyID: key}); err != nil || w {
		return w, err
	}
	return q.ContentWrongEnvelopes(ctx, db.ContentWrongEnvelopesParams{StoreID: store, Seal: seal, KeyID: key})
}

// AbandonContentCrypt ends the open run of an account that is gone (a
// purge); nothing is left to convert.
func (s *Store) AbandonContentCrypt(ctx context.Context, accountID int64) error {
	_, err := s.q.EndContentCryptRun(ctx, db.EndContentCryptRunParams{AccountID: accountID, Outcome: "superseded"})
	return err
}

// ContentEncryptionInUse reports whether any account's content encryption
// is not off.
func (s *Store) ContentEncryptionInUse(ctx context.Context) (bool, error) {
	return s.q.ContentEncryptionInUse(ctx)
}

// PostgresLogging is the server's statement logging (./ka status), as
// current_setting gives it.
type PostgresLogging struct {
	Statement, MinDuration                        string
	MinDurationSample, StatementSampleRate        string
	TransactionSampleRate                         string
	ParameterMaxLength, ParameterMaxLengthOnError string
}

// LogsParameters reports whether the server writes statements with their
// parameters to its log: sealed content is written as parameters, and so
// are the texts its tokens are computed from. Statements are logged by
// log_statement, log_min_duration_statement, log_min_duration_sample with
// a log_statement_sample_rate above 0, and log_transaction_sample_rate
// above 0; failing ones with their parameters by
// log_parameter_max_length_on_error.
func (l PostgresLogging) LogsParameters() bool {
	logged := l.Statement != "none" || l.MinDuration != "-1" ||
		(l.MinDurationSample != "-1" && l.StatementSampleRate != "0") || l.TransactionSampleRate != "0"
	return (logged && l.ParameterMaxLength != "0") || l.ParameterMaxLengthOnError != "0"
}

// PostgresLogSettings reads the server's statement logging.
func (s *Store) PostgresLogSettings(ctx context.Context) (PostgresLogging, error) {
	r, err := s.q.PostgresLogSettings(ctx)
	if err != nil {
		return PostgresLogging{}, err
	}
	return PostgresLogging{Statement: r.LogStatement, MinDuration: r.LogMinDurationStatement,
		MinDurationSample: r.LogMinDurationSample, StatementSampleRate: r.LogStatementSampleRate,
		TransactionSampleRate: r.LogTransactionSampleRate,
		ParameterMaxLength:    r.LogParameterMaxLength, ParameterMaxLengthOnError: r.LogParameterMaxLengthOnError}, nil
}
