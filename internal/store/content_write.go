package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store/db"
)

// The write paths of content encryption (#22, part 1b): every writer of
// message rows, attachment texts and envelopes decides the form of what it
// writes itself, under the locks below, and writes either the plaintext
// columns or the sealed values with their tokens and tags, never both.
// The form CHECKs and the triggers of 00053 only back that decision: a
// refused row would be quoted in PostgreSQL's own log.
//
// The form rule:
//   - A new message row is sealed if and only if it goes into the account
//     store of an account whose content encryption is enabling or on,
//     decided under the account's lock (lockAccountGroup, sealsInto). A
//     save that reuses a held row of another store inserts no row.
//   - Attachment texts and envelopes take the form of their message row
//     (for an envelope, the row its location is on), read under the row's
//     lock (LockMessageForText, LockLocationRow); so does a reindex of the
//     row (LockMessageForIndex).
//   - Every writer locks the account of a store FOR KEY SHARE before a row
//     of that store (lockAccountGroup, LockStoreAccounts), the order a
//     purge takes (the account FOR UPDATE, then its rows).

// Token fields (docs/development/architecture.md, "Content encryption").
const (
	fieldText       = "t" // full text: lexemes of subject, sender and body, or of an attachment text
	fieldSubject    = "s"
	fieldFrom       = "f"
	fieldRecipients = "r" // To and Cc
	fieldAttachment = "a" // attachment file names
	fieldEnvelope   = "e" // envelope recipients
)

// Prefix tokens of the short fields: every prefix of 3 to 24 characters
// of a word; a shorter word gives its own token.
const (
	minPrefixRunes = 3
	maxPrefixRunes = 24
)

// SetContentKeys sets the open content keys (archive.OpenAtRest) the
// writers seal with. Without them, a write into an encrypted account's
// store fails with contentcrypt.ErrKeysNotOpen and stores nothing.
func (s *Store) SetContentKeys(k *contentcrypt.Keys) { s.contentKeys.Store(k) }

// indexer returns the open content keys and the indexer of the current
// one, or an error naming what was to be written.
func (s *Store) indexer(what string) (*contentcrypt.Keys, *contentcrypt.Indexer, error) {
	keys := s.keysWith(0)
	x, err := keys.Indexer(keys.Current())
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", what, err)
	}
	return keys, x, nil
}

// sealsInto reports whether a new row of the save goes in sealed: into the
// account's own store while its content encryption is enabling or on.
func (g accountGroup) sealsInto(row int64) bool {
	return row == g.Store && g.OwnStore && (g.Content == ContentEnabling || g.Content == ContentOn)
}

// keyID is the crypt_key_id of a row under x.
func keyID(x *contentcrypt.Indexer) *int16 {
	id := int16(x.KeyID()) //nolint:gosec // content key ids are positive SMALLINTs (content_keys.id)
	return &id
}

// maxTokens is how many tokens of 13 bytes PostgreSQL takes in one tsvector
// (1,048,575 bytes).
const maxTokens = 80_659

// termsLeftOut is the word whose token marks a row that lacks some of its
// tokens (tokenSet.list). No text can contain it: PostgreSQL has no NUL in a
// text. Every legal hold with a full-text query matches it
// (content_holds.go).
const termsLeftOut = "\x00"

// tokenSet collects the tokens of one row, each with its rank: the lower
// ones stay when there are too many (list).
type tokenSet struct {
	x   *contentcrypt.Indexer
	set map[string]int
}

func newTokenSet(x *contentcrypt.Indexer) *tokenSet {
	return &tokenSet{x: x, set: map[string]int{}}
}

// lexemes adds the full-text tokens of PostgreSQL's lexemes, ranked by
// length after those of the short fields.
func (t *tokenSet) lexemes(lexemes []string) {
	for _, l := range lexemes {
		t.set[t.x.Token(fieldText, l)] = maxPrefixRunes + len(l)
	}
}

// words adds the tokens of a short field: each word, lower-cased and
// split at every character that is not a letter or a digit, gives a token
// for every prefix of 3 to 24 characters, or its own token if shorter.
func (t *tokenSet) words(field, text string) {
	for _, w := range shortWords(text) {
		r := []rune(w)
		if len(r) < minPrefixRunes {
			t.set[t.x.Token(field, w)] = len(r)
			continue
		}
		for n := minPrefixRunes; n <= min(len(r), maxPrefixRunes); n++ {
			t.set[t.x.Token(field, string(r[:n]))] = n
		}
	}
}

// list returns the tokens sorted, so a row's tokens do not depend on map
// order. Of more than maxTokens it leaves out those of the highest rank, the
// longest words of the text, and adds the token of termsLeftOut.
func (t *tokenSet) list() []string {
	out := make([]string, 0, len(t.set))
	for k := range t.set {
		out = append(out, k)
	}
	slices.Sort(out)
	if len(out) > maxTokens {
		slices.SortStableFunc(out, func(a, b string) int { return cmp.Compare(t.set[a], t.set[b]) })
		out = append(out[:maxTokens-1], t.x.Token(fieldText, termsLeftOut))
		slices.Sort(out)
	}
	return out
}

// lexemeInput is the text of one sealed row whose full-text lexemes
// PostgreSQL computes (ContentLexemes).
type lexemeInput struct{ subject, sender, body string }

// contentLexemes computes the lexemes of each input in one statement, as
// the generated search columns would; the texts go as parameters and
// nothing is stored.
func contentLexemes(ctx context.Context, q *db.Queries, in []lexemeInput) ([][]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	p := db.ContentLexemesParams{Subjects: make([]string, len(in)), Senders: make([]string, len(in)), Bodies: make([]string, len(in))}
	for i, v := range in {
		p.Subjects[i], p.Senders[i], p.Bodies[i] = v.subject, v.sender, v.body
	}
	rows, err := q.ContentLexemes(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("lexemes: %w", err)
	}
	return placeLexemes(len(in), rows)
}

// placeLexemes puts the rows of ContentLexemes for n texts into their
// slots by ord, whatever order they came in. With n rows, every ord in 1..n
// and none twice, every slot is set exactly once: a missing slot would be a
// row without tokens, which search and legal holds would then miss.
func placeLexemes(n int, rows []db.ContentLexemesRow) ([][]string, error) {
	if len(rows) != n {
		return nil, fmt.Errorf("lexemes: %d rows for %d texts", len(rows), n)
	}
	out := make([][]string, n)
	seen := make([]bool, n)
	for _, r := range rows {
		if r.Ord < 1 || r.Ord > int64(n) {
			return nil, fmt.Errorf("lexemes: row %d out of range", r.Ord)
		}
		if seen[r.Ord-1] {
			return nil, fmt.Errorf("lexemes: row %d twice", r.Ord)
		}
		seen[r.Ord-1] = true
		out[r.Ord-1] = r.Lexemes
	}
	return out, nil
}

// sealedMessage is the sealed form of a message row: its sealed values
// and its tokens and tags, under one content key.
type sealedMessage struct {
	keyID         *int16
	meta, body    []byte
	tokens        []string
	idTag         *string
	inReplyToTag  *string
	referenceTags []string
	threadTag     *string
}

// sealMessage seals c and body for the row (store, sha) and computes its
// tokens (from lexemes, ContentLexemes of subject, From and body) and
// tags, under the current content key of keys (x is its indexer).
func sealMessage(keys *contentcrypt.Keys, x *contentcrypt.Indexer, store int64, sha string, c messageContent, body string, lexemes []string) (sealedMessage, error) {
	if x.KeyID() != keys.Current() {
		return sealedMessage{}, fmt.Errorf("message %s: the indexer is not of the current content key", sha)
	}
	metaB, err := contentcrypt.MessageBinding("sealed_meta", store, sha)
	if err != nil {
		return sealedMessage{}, err
	}
	out := sealedMessage{keyID: keyID(x), referenceTags: []string{}}
	if out.meta, err = keys.Seal(metaB, c.encode()); err != nil {
		return sealedMessage{}, err
	}
	if body != "" {
		bodyB, err := contentcrypt.MessageBinding("sealed_body", store, sha)
		if err != nil {
			return sealedMessage{}, err
		}
		if out.body, err = keys.Seal(bodyB, []byte(body)); err != nil {
			return sealedMessage{}, err
		}
	}
	t := newTokenSet(x)
	t.lexemes(lexemes)
	t.words(fieldSubject, c.Subject)
	t.words(fieldFrom, c.From)
	t.words(fieldRecipients, c.To)
	t.words(fieldRecipients, c.Cc)
	for _, a := range c.AttachmentNames {
		t.words(fieldAttachment, a)
	}
	out.tokens = t.list()
	tag := func(id string) *string {
		if id == "" {
			return nil
		}
		v := x.Tag(id)
		return &v
	}
	out.idTag, out.inReplyToTag, out.threadTag = tag(c.MessageID), tag(c.InReplyTo), tag(c.ThreadID)
	for _, r := range c.ReferenceIDs {
		out.referenceTags = append(out.referenceTags, x.Tag(r))
	}
	return out, nil
}

// openMessageContent opens the sealed_meta of the row (store, sha).
func openMessageContent(keys *contentcrypt.Keys, store int64, sha string, sealed []byte) (messageContent, error) {
	b, err := contentcrypt.MessageBinding("sealed_meta", store, sha)
	if err != nil {
		return messageContent{}, err
	}
	plain, err := keys.Open(b, sealed)
	if err != nil {
		return messageContent{}, err
	}
	c, err := decodeMessageContent(plain)
	if err != nil {
		return messageContent{}, fmt.Errorf("%s: %w", b, err)
	}
	return c, nil
}

// messageWriter inserts the message rows of one save, each in the form
// the rule gives it (sealsInto), with the sealed forms prepared in one
// pass: one statement for the lexemes of the whole batch.
type messageWriter struct {
	g      accountGroup
	sealed map[MessageKey]sealedMessage
}

// newMessageWriter prepares the sealed forms of the messages of a batch
// that go into rows[i] sealed, leaving out those skip names. It runs
// under lockAccountGroup (g). Without the content keys, a batch with a
// sealed row fails and stores nothing.
func (s *Store) newMessageWriter(ctx context.Context, q *db.Queries, g accountGroup, metas []MessageMeta, rows []int64, skip map[string]bool) (*messageWriter, error) {
	w := &messageWriter{g: g, sealed: map[MessageKey]sealedMessage{}}
	var (
		idx []int
		in  []lexemeInput
	)
	for i := range metas {
		if skip[metas[i].SHA256] || !g.sealsInto(rows[i]) {
			continue
		}
		if _, dup := w.sealed[MessageKey{Store: rows[i], SHA256: metas[i].SHA256}]; dup {
			continue
		}
		w.sealed[MessageKey{Store: rows[i], SHA256: metas[i].SHA256}] = sealedMessage{}
		idx = append(idx, i)
		in = append(in, lexemeInput{metas[i].Subject, metas[i].From, metas[i].BodyText})
	}
	if len(idx) == 0 {
		return w, nil
	}
	keys, x, err := s.indexer(fmt.Sprintf("a message of account %d", g.Account))
	if err != nil {
		return nil, err
	}
	lex, err := contentLexemes(ctx, q, in)
	if err != nil {
		return nil, err
	}
	for j, i := range idx {
		m := &metas[i]
		sm, err := sealMessage(keys, x, rows[i], m.SHA256, contentOf(m), m.BodyText, lex[j])
		if err != nil {
			return nil, err
		}
		w.sealed[MessageKey{Store: rows[i], SHA256: m.SHA256}] = sm
	}
	return w, nil
}

// sealedParams returns the insert of m's sealed row into the store row,
// or nil when the row goes in plaintext (InsertMessage). The caller runs
// the insert in its inWriteTx function (the attestation fence) and checks
// the count with insertedCopy.
func (w *messageWriter) sealedParams(m *MessageMeta, row int64) (*db.InsertSealedMessageParams, error) {
	if !w.g.sealsInto(row) {
		return nil, nil
	}
	sm, ok := w.sealed[MessageKey{Store: row, SHA256: m.SHA256}]
	if !ok || sm.meta == nil {
		return nil, fmt.Errorf("message %s in store %d: its sealed form was not prepared", m.SHA256, row)
	}
	return &db.InsertSealedMessageParams{
		StoreID: row, Sha256: m.SHA256, Size: m.Size, SentAt: m.SentAt, StoredPath: m.StoredPath,
		HasAttachment: m.HasAttachment, IndexVersion: IndexVersion,
		CryptKeyID: sm.keyID, SealedMeta: sm.meta, SealedBody: sm.body, Tokens: sm.tokens,
		IDTag: sm.idTag, InReplyToTag: sm.inReplyToTag, ReferenceTags: sm.referenceTags, ThreadTag: sm.threadTag,
	}, nil
}

// lockStoreAccounts locks the accounts of the account stores among stores
// FOR KEY SHARE, before any row of them (see the form rule above).
func lockStoreAccounts(ctx context.Context, q *db.Queries, stores ...int64) error {
	if _, err := q.LockStoreAccounts(ctx, stores); err != nil {
		return fmt.Errorf("lock accounts: %w", err)
	}
	return nil
}

// sealedAttachment is the sealed form of one attachment text.
type sealedAttachment struct {
	keyID  *int16
	sealed []byte
	tokens []string
}

// sealAttachments seals the texts of the sealed row k, with their tokens:
// the lexemes of each text ("t", one statement for all) and the words of
// its file name ("a").
func (s *Store) sealAttachments(ctx context.Context, q *db.Queries, k MessageKey, texts []AttachmentText) ([]sealedAttachment, error) {
	keys, x, err := s.indexer("the attachment texts of message " + k.SHA256)
	if err != nil {
		return nil, err
	}
	in := make([]lexemeInput, len(texts))
	has := make([]bool, len(texts))
	for i, t := range texts {
		has[i] = t.Status == "ok" || t.Status == "truncated"
		if has[i] {
			in[i].body = t.Text
		}
	}
	lex, err := contentLexemes(ctx, q, in)
	if err != nil {
		return nil, err
	}
	out := make([]sealedAttachment, len(texts))
	for i, t := range texts {
		b, err := contentcrypt.AttachmentBinding("sealed", k.Store, k.SHA256, t.Part)
		if err != nil {
			return nil, err
		}
		c := attachmentContent{Filename: t.Filename, HasText: has[i]}
		if has[i] {
			c.Text = t.Text
		}
		sealed, err := keys.Seal(b, c.encode())
		if err != nil {
			return nil, err
		}
		ts := newTokenSet(x)
		ts.lexemes(lex[i])
		ts.words(fieldAttachment, t.Filename)
		out[i] = sealedAttachment{keyID: keyID(x), sealed: sealed, tokens: ts.list()}
	}
	return out, nil
}

// lockLocationRow locks, in this order, the account of the location's
// store, the location and the message row it is on, and returns the
// row's crypt_version, the form the location's envelope takes.
func lockLocationRow(ctx context.Context, q *db.Queries, store, location int64) (int16, error) {
	if err := lockStoreAccounts(ctx, q, store); err != nil {
		return 0, err
	}
	v, err := q.LockLocationRow(ctx, location)
	if err != nil {
		return 0, fmt.Errorf("lock location %d: %w", location, err)
	}
	return v, nil
}

// writeEnvelope writes the envelope of a new location in the form of the
// row it is on (crypt_version v, from lockLocationRow), with its address
// keys in that form (pklnx/archivum#128); p.AddrKeys is set here.
func (s *Store) writeEnvelope(ctx context.Context, q *db.Queries, v int16, p db.InsertEnvelopeParams) error {
	if v == 0 {
		p.AddrKeys = EnvelopeAddressKeys(p.MailFrom, p.RcptTo)
		return q.InsertEnvelope(ctx, p)
	}
	keys, x, err := s.indexer(fmt.Sprintf("the envelope of location %d", p.LocationID))
	if err != nil {
		return err
	}
	e, err := sealEnvelope(keys, x, p.LocationID, envelopeContent{MailFrom: p.MailFrom, RcptTo: p.RcptTo, HELO: p.Helo})
	if err != nil {
		return err
	}
	return q.InsertSealedEnvelope(ctx, db.InsertSealedEnvelopeParams{
		LocationID: p.LocationID, ReceivedAt: p.ReceivedAt, ClientIp: p.ClientIp,
		CryptKeyID: keyID(x), Sealed: e.sealed, RcptTokens: e.tokens, AddrKeys: e.addrKeys,
	})
}

// sealedEnvelope is the sealed form of an envelope's content.
type sealedEnvelope struct {
	sealed []byte
	// tokens of the recipients ("e").
	tokens []string
	// addrKeys are the tags of its addresses (envelopeAddressTags).
	addrKeys []string
}

// sealEnvelope seals c for the location, with the tokens of its
// recipients ("e") and the tags of its addresses, all under x.
func sealEnvelope(keys *contentcrypt.Keys, x *contentcrypt.Indexer, location int64, c envelopeContent) (sealedEnvelope, error) {
	b, err := contentcrypt.EnvelopeBinding("sealed", location)
	if err != nil {
		return sealedEnvelope{}, err
	}
	sealed, err := keys.Seal(b, c.encode())
	if err != nil {
		return sealedEnvelope{}, err
	}
	t := newTokenSet(x)
	for _, r := range c.RcptTo {
		t.words(fieldEnvelope, r)
	}
	return sealedEnvelope{sealed: sealed, tokens: t.list(), addrKeys: envelopeAddressTags(x, c.MailFrom, c.RcptTo)}, nil
}

// mergeRecipients adds rcpts to the envelope of the location of an SMTP
// retry, in the form of the row it is on: a sealed envelope is opened,
// merged and sealed again. It returns how many recipients were new. The
// caller holds the locations of lockLocationRow. The envelope keeps its
// first MAIL FROM and received_at; its address keys are those of that
// MAIL FROM and the merged recipients, so an envelope written before
// 00058 gets them here too (pklnx/archivum#128).
func (s *Store) mergeRecipients(ctx context.Context, q *db.Queries, location int64, rowForm int16, rcpts []string) (int, error) {
	e, err := q.GetEnvelopeForUpdate(ctx, location)
	if err != nil {
		return 0, fmt.Errorf("envelope of location %d: %w", location, err)
	}
	c := envelopeContent{RcptTo: e.RcptTo, HELO: e.Helo}
	if e.MailFrom != nil {
		c.MailFrom = *e.MailFrom
	}
	if e.CryptVersion > 0 {
		b, err := contentcrypt.EnvelopeBinding("sealed", location)
		if err != nil {
			return 0, err
		}
		plain, err := s.keysFor(e.Sealed).Open(b, e.Sealed)
		if err != nil {
			return 0, err
		}
		if c, err = decodeEnvelopeContent(plain); err != nil {
			return 0, fmt.Errorf("%s: %w", b, err)
		}
	}
	merged := uniqueRecipients(c.RcptTo, rcpts)
	added := len(merged) - len(c.RcptTo)
	if added == 0 {
		return 0, nil
	}
	c.RcptTo = merged
	switch {
	case rowForm > 0:
		keys, x, err := s.indexer(fmt.Sprintf("the envelope of location %d", location))
		if err != nil {
			return 0, err
		}
		se, err := sealEnvelope(keys, x, location, c)
		if err != nil {
			return 0, err
		}
		err = q.SetSealedEnvelope(ctx, db.SetSealedEnvelopeParams{
			LocationID: location, CryptKeyID: keyID(x), Sealed: se.sealed, RcptTokens: se.tokens, AddrKeys: se.addrKeys,
		})
		return added, err
	case e.CryptVersion > 0:
		err = q.SetPlainEnvelope(ctx, db.SetPlainEnvelopeParams{
			LocationID: location, MailFrom: c.MailFrom, RcptTo: merged, RcptText: strings.Join(merged, "\n"), Helo: c.HELO,
			AddrKeys: EnvelopeAddressKeys(c.MailFrom, merged),
		})
		return added, err
	default:
		err = q.SetEnvelopeRecipients(ctx, db.SetEnvelopeRecipientsParams{
			LocationID: location, RcptTo: merged, RcptText: strings.Join(merged, "\n"), AddrKeys: EnvelopeAddressKeys(c.MailFrom, merged),
		})
		return added, err
	}
}
