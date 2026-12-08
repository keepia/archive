package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/keepia/archive/internal/contentcrypt"
	"github.com/keepia/archive/internal/store/db"
)

// Search on the keyed tokens of content encryption (#22, part 2,
// docs/development/architecture.md, "Content encryption"). Every search
// predicate on a content column has a plaintext arm, guarded by
// crypt_version = 0, and a token arm with crypt_version > 0, which
// matches the tokens a writer stored (content_write.go):
//
//   - The full text q: PostgreSQL turns the query into a tsquery per
//     configuration (websearch_to_tsquery, as the plaintext arm), Go
//     parses each, maps every lexeme to its "t" token and turns a phrase
//     into all its words: tokens have no positions. One query per open
//     content key; a row is matched by the query of its own key, so a
//     negation under another key never matches it.
//   - The substring arm of q and the filters from:, to: (envelopes
//     included) and attachment: match words and word prefixes: every word
//     of the value, lower-cased, split as the writers split, and cut to
//     its first maxPrefixRunes characters, must be a word or a word prefix
//     of the field. Infixes are not found.
//
// Legal holds use the same parser with phrases widened instead
// (holdMode; content_holds.go). Nothing here is stored or logged: the
// lexemes go to PostgreSQL as the query does today, and come back as
// tokens.

// tsNode is a node of a parsed tsquery: a lexeme, a negation, an AND, an
// OR, a phrase (<-> and <N>, both as phrase), or, after a hold's
// widening, true.
type tsNode struct {
	op   tsOp
	lex  string
	a, b *tsNode
}

type tsOp byte

const (
	tsLexeme tsOp = iota
	tsNot
	tsAnd
	tsOr
	tsPhrase
	tsTrue
)

// errTSQuery: PostgreSQL returned a tsquery this parser does not know
// (weights, prefix matches: websearch_to_tsquery writes neither).
var errTSQuery = errors.New("unexpected tsquery")

// parseTSQuery parses the text form of a tsquery as websearch_to_tsquery
// writes it: quoted lexemes, !, &, |, <-> and <N>, and parentheses, with
// PostgreSQL's precedence (! before <->, before &, before |). The empty
// query is nil.
func parseTSQuery(s string) (*tsNode, error) {
	p := &tsParser{s: s}
	p.skip()
	if p.i == len(p.s) {
		return nil, nil
	}
	n, err := p.or()
	if err != nil {
		return nil, err
	}
	p.skip()
	if p.i != len(p.s) {
		return nil, fmt.Errorf("%w at %d", errTSQuery, p.i)
	}
	return n, nil
}

type tsParser struct {
	s string
	i int
}

func (p *tsParser) skip() {
	for p.i < len(p.s) && p.s[p.i] == ' ' {
		p.i++
	}
}

func (p *tsParser) peek(op string) bool {
	p.skip()
	return strings.HasPrefix(p.s[p.i:], op)
}

func (p *tsParser) or() (*tsNode, error) {
	n, err := p.and()
	for err == nil && p.peek("|") {
		p.i++
		var b *tsNode
		if b, err = p.and(); err == nil {
			n = &tsNode{op: tsOr, a: n, b: b}
		}
	}
	return n, err
}

func (p *tsParser) and() (*tsNode, error) {
	n, err := p.phrase()
	for err == nil && p.peek("&") {
		p.i++
		var b *tsNode
		if b, err = p.phrase(); err == nil {
			n = &tsNode{op: tsAnd, a: n, b: b}
		}
	}
	return n, err
}

func (p *tsParser) phrase() (*tsNode, error) {
	n, err := p.not()
	for err == nil && p.peek("<") {
		end := strings.IndexByte(p.s[p.i:], '>')
		if end < 0 {
			return nil, fmt.Errorf("%w at %d", errTSQuery, p.i)
		}
		if d := p.s[p.i+1 : p.i+end]; d != "-" {
			if _, err := strconv.Atoi(d); err != nil {
				return nil, fmt.Errorf("%w at %d", errTSQuery, p.i)
			}
		}
		p.i += end + 1
		var b *tsNode
		if b, err = p.not(); err == nil {
			n = &tsNode{op: tsPhrase, a: n, b: b}
		}
	}
	return n, err
}

func (p *tsParser) not() (*tsNode, error) {
	if p.peek("!") {
		p.i++
		a, err := p.not()
		if err != nil {
			return nil, err
		}
		return &tsNode{op: tsNot, a: a}, nil
	}
	if p.peek("(") {
		p.i++
		n, err := p.or()
		if err != nil {
			return nil, err
		}
		if !p.peek(")") {
			return nil, fmt.Errorf("%w at %d", errTSQuery, p.i)
		}
		p.i++
		return n, nil
	}
	return p.lexeme()
}

// lexeme reads a quoted lexeme: ” is a quote and a backslash escapes the
// next character, as tsquery's output writes them.
func (p *tsParser) lexeme() (*tsNode, error) {
	if p.i >= len(p.s) || p.s[p.i] != '\'' {
		return nil, fmt.Errorf("%w at %d", errTSQuery, p.i)
	}
	var b strings.Builder
	for j := p.i + 1; j < len(p.s); j++ {
		switch c := p.s[j]; {
		case c == '\\' && j+1 < len(p.s):
			j++
			b.WriteByte(p.s[j])
		case c == '\'' && j+1 < len(p.s) && p.s[j+1] == '\'':
			j++
			b.WriteByte('\'')
		case c == '\'':
			p.i = j + 1
			if p.i < len(p.s) && p.s[p.i] == ':' {
				return nil, fmt.Errorf("%w: weight or prefix at %d", errTSQuery, p.i)
			}
			return &tsNode{op: tsLexeme, lex: b.String()}, nil
		default:
			b.WriteByte(c)
		}
	}
	return nil, fmt.Errorf("%w: unterminated lexeme", errTSQuery)
}

// hasNot reports whether the query negates anything.
func (n *tsNode) hasNot() bool {
	if n == nil {
		return false
	}
	return n.op == tsNot || n.a.hasNot() || n.b.hasNot()
}

// tokenMode says how a query becomes a query over tokens, which have no
// positions.
type tokenMode int

const (
	// searchMode: a phrase means all its words, also under a negation
	// (the documented difference of search on sealed rows).
	searchMode tokenMode = iota
	// holdMode: a phrase means all its words, which only widens, and a
	// negated phrase is true, since "not all its words" would narrow.
	// websearch_to_tsquery never nests a negation, so a hold over a
	// sealed row is never narrower than over its plaintext.
	holdMode
)

// tokenTree turns a parsed query into one over words: phrases become ANDs
// and, in holdMode, a negation of anything but a lexeme becomes true; true
// is then folded away (an AND with true is its other side, an OR with
// true is true).
func tokenTree(n *tsNode, mode tokenMode) *tsNode {
	if n == nil {
		return nil
	}
	switch n.op {
	case tsLexeme, tsTrue:
		return n
	case tsNot:
		if mode == holdMode && n.a.op != tsLexeme {
			return &tsNode{op: tsTrue}
		}
		// A lexeme, or in searchMode a phrase as all its words: never
		// true, since true comes only from a negation, which
		// websearch_to_tsquery never nests.
		return &tsNode{op: tsNot, a: tokenTree(n.a, mode)}
	}
	a, b := tokenTree(n.a, mode), tokenTree(n.b, mode)
	op := n.op
	if op == tsPhrase {
		op = tsAnd
	}
	switch {
	case op == tsAnd && a.op == tsTrue:
		return b
	case op == tsAnd && b.op == tsTrue:
		return a
	case op == tsOr && (a.op == tsTrue || b.op == tsTrue):
		return &tsNode{op: tsTrue}
	}
	return &tsNode{op: op, a: a, b: b}
}

// orNodes joins the non-nil queries by OR; nil if there are none.
func orNodes(nodes ...*tsNode) *tsNode {
	var out *tsNode
	for _, n := range nodes {
		switch {
		case n == nil:
		case out == nil:
			out = n
		case out.op == tsTrue || n.op == tsTrue:
			out = &tsNode{op: tsTrue}
		default:
			out = &tsNode{op: tsOr, a: out, b: n}
		}
	}
	return out
}

// render writes the query over tokens as tsquery text, every lexeme
// replaced by tok(lexeme), every AND and OR in parentheses. A tree with
// true in it is not rendered (tokenTree folds true to the root).
func (n *tsNode) render(b *strings.Builder, tok func(string) string) {
	switch n.op {
	case tsLexeme:
		b.WriteByte('\'')
		b.WriteString(tok(n.lex))
		b.WriteByte('\'')
	case tsNot:
		b.WriteString("!")
		n.a.render(b, tok)
	case tsAnd, tsOr:
		b.WriteByte('(')
		n.a.render(b, tok)
		if n.op == tsAnd {
			b.WriteString(" & ")
		} else {
			b.WriteString(" | ")
		}
		n.b.render(b, tok)
		b.WriteByte(')')
	default:
		panic("tsquery: unrendered node")
	}
}

// fullTextQuery parses the queries of the three configurations
// (SearchTokenInput, in the order simple, german, english) and joins them
// by OR, as the plaintext arm joins them, in mode. nil: the query has no
// lexemes in any configuration and matches nothing, as on plaintext.
func fullTextQuery(configs []string, mode tokenMode) (*tsNode, error) {
	nodes := make([]*tsNode, 0, len(configs))
	for _, c := range configs {
		n, err := parseTSQuery(c)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, tokenTree(n, mode))
	}
	return orNodes(nodes...), nil
}

// shortWords splits text into the words of a short field, as the writers
// split it (tokenSet.words): lower-cased, at every character that is not a
// letter or a digit.
func shortWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// queryWords are the words of a filter value for a short field: each cut
// to its first maxPrefixRunes characters, since the writers store prefix
// tokens up to that length, without repeats.
func queryWords(text string) []string {
	var out []string
	for _, w := range shortWords(text) {
		if utf8.RuneCountInString(w) > maxPrefixRunes {
			w = string([]rune(w)[:maxPrefixRunes])
		}
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// wordsQuery is the tsquery of words in one field: all of them, as
// tokens of x. "" without words.
func wordsQuery(x *contentcrypt.Indexer, field string, words []string) string {
	if len(words) == 0 {
		return ""
	}
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = "'" + x.Token(field, w) + "'"
	}
	return "(" + strings.Join(parts, " & ") + ")"
}

// joinOr joins the non-empty tsqueries by OR; nil if all are empty.
func joinOr(qs []string) *string {
	var parts []string
	for _, q := range qs {
		if q != "" {
			parts = append(parts, q)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	s := strings.Join(parts, " | ")
	return &s
}

// openIndexers returns the indexers of every open content key, for a
// matcher that must find rows under any of them; ErrKeysNotOpen without
// keys. what names the matcher.
func (s *Store) openIndexers(what string) ([]*contentcrypt.Indexer, error) {
	keys := s.contentKeys.Load()
	ids := keys.IDs()
	if len(ids) == 0 {
		return nil, fmt.Errorf("%s: %w", what, contentcrypt.ErrKeysNotOpen)
	}
	out := make([]*contentcrypt.Indexer, len(ids))
	for i, id := range ids {
		x, err := keys.Indexer(id)
		if err != nil {
			return nil, err
		}
		out[i] = x
	}
	return out, nil
}

// searchTokens sets the token arms of p (#22) from the filter's query and
// field filters: only when the scope holds an account with content
// encryption, which costs one round trip (SearchTokenInput); otherwise
// they stay NULL and only the plaintext arms match. Without the content
// keys, a search over such an account fails rather than missing its
// sealed rows.
func (s *Store) searchTokens(ctx context.Context, p *db.SearchMessagesParams, f SearchFilter) error {
	if p.Query == nil && p.FromPattern == nil && p.ToPattern == nil && p.AttachmentPattern == nil || len(p.Accounts) == 0 {
		return nil
	}
	in, err := s.q.SearchTokenInput(ctx, db.SearchTokenInputParams{AccountIds: p.Accounts, Query: p.Query})
	if err != nil {
		return fmt.Errorf("search tokens: %w", err)
	}
	if !in.Sealed {
		return nil
	}
	xs, err := s.openIndexers("searching accounts with content encryption")
	if err != nil {
		return err
	}
	full, err := fullTextQuery([]string{in.Simple, in.German, in.English}, searchMode)
	if err != nil {
		return fmt.Errorf("search tokens: %w", err)
	}
	// The substring arm takes the query's words as ILIKE takes the query,
	// as a literal. A negated query has no substring arm on sealed rows:
	// "-foo" would otherwise list the rows with foo in the subject.
	var patternWords []string
	if p.Query != nil && !full.hasNot() {
		patternWords = queryWords(*p.Query)
	}
	fromWords, toWords, attWords := queryWords(f.From), queryWords(f.To), queryWords(f.Attachment)
	var queries, patterns, froms, tos, envs, atts []string
	for _, x := range xs {
		p.TokenKeys = append(p.TokenKeys, *keyID(x))
		if full != nil {
			var b strings.Builder
			full.render(&b, func(l string) string { return x.Token(fieldText, l) })
			queries = append(queries, b.String())
		}
		if len(patternWords) > 0 {
			patterns = append(patterns, "("+wordsQuery(x, fieldSubject, patternWords)+" | "+wordsQuery(x, fieldFrom, patternWords)+")")
		}
		froms = append(froms, wordsQuery(x, fieldFrom, fromWords))
		tos = append(tos, wordsQuery(x, fieldRecipients, toWords))
		envs = append(envs, wordsQuery(x, fieldEnvelope, toWords))
		atts = append(atts, wordsQuery(x, fieldAttachment, attWords))
	}
	if full != nil {
		p.QueryKeyTokens, p.QueryTokens = queries, joinOr(queries)
	}
	p.PatternTokens = joinOr(patterns)
	if p.FromPattern != nil {
		p.FromTokens = joinOr(froms)
	}
	if p.ToPattern != nil {
		p.ToTokens, p.EnvelopeTokens = joinOr(tos), joinOr(envs)
	}
	if p.AttachmentPattern != nil {
		p.AttachmentTokens = joinOr(atts)
	}
	return nil
}

// headlines makes the snippets of a query on decrypted texts (#22) in one
// statement, marked as the plaintext snippets are; one per text, in order.
func (s *Store) headlines(ctx context.Context, query string, texts []string) ([]string, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	rows, err := s.q.Headlines(ctx, db.HeadlinesParams{Query: query, Bodies: texts})
	if err != nil {
		return nil, fmt.Errorf("snippets: %w", err)
	}
	if len(rows) != len(texts) {
		return nil, fmt.Errorf("snippets: %d for %d texts", len(rows), len(texts))
	}
	out := make([]string, len(texts))
	for _, r := range rows {
		if r.Ord < 1 || r.Ord > int64(len(texts)) {
			return nil, fmt.Errorf("snippets: row %d out of range", r.Ord)
		}
		out[r.Ord-1] = r.Snippet
	}
	return out, nil
}

// openBody opens the sealed_body of the row (store, sha): "" for a row
// without one (an empty body is not sealed).
func (s *Store) openBody(store int64, sha string, sealed []byte) (string, error) {
	if sealed == nil {
		return "", nil
	}
	b, err := contentcrypt.MessageBinding("sealed_body", store, strings.TrimRight(sha, " "))
	if err != nil {
		return "", err
	}
	plain, err := s.contentKeys.Load().Open(b, sealed)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// openAttachment opens a sealed attachment text of the row (store, sha).
func (s *Store) openAttachment(store int64, sha string, part int, sealed []byte) (attachmentContent, error) {
	b, err := contentcrypt.AttachmentBinding("sealed", store, strings.TrimRight(sha, " "), part)
	if err != nil {
		return attachmentContent{}, err
	}
	if sealed == nil {
		return attachmentContent{}, fmt.Errorf("%s: sealed attachment text without its value", b)
	}
	plain, err := s.contentKeys.Load().Open(b, sealed)
	if err != nil {
		return attachmentContent{}, err
	}
	c, err := decodeAttachmentContent(plain)
	if err != nil {
		return attachmentContent{}, fmt.Errorf("%s: %w", b, err)
	}
	return c, nil
}

// sealedSnippets collects the decrypted texts of a page whose snippets
// are made in one statement (#22): the bodies of sealed rows, and the
// texts of sealed attachments of rows that matched by an attachment only.
// A row that matched by an attachment keeps its body as the text unless
// attachmentSnippets finds the attachment, as a plaintext row keeps the
// start of its body.
type sealedSnippets struct {
	query *string
	texts map[int]string // by index of the page
}

func newSealedSnippets(query *string) *sealedSnippets {
	return &sealedSnippets{query: query, texts: map[int]string{}}
}

func (b *sealedSnippets) add(row int, text string) { b.texts[row] = text }

// sealedBody adds the body of the sealed row at index row of the page,
// when the page has a query; a plaintext row has its snippet already.
func (s *Store) sealedBody(b *sealedSnippets, row int, version int16, store int64, sha string, sealed []byte) error {
	if b.query == nil || version == 0 {
		return nil
	}
	body, err := s.openBody(store, sha, sealed)
	if err != nil {
		return err
	}
	b.add(row, body)
	return nil
}

// apply sets the snippets of the collected rows.
func (b *sealedSnippets) apply(ctx context.Context, s *Store, out []MessageSummary) error {
	if b.query == nil || len(b.texts) == 0 {
		return nil
	}
	rows := make([]int, 0, len(b.texts))
	for row := range b.texts {
		rows = append(rows, row)
	}
	slices.Sort(rows)
	texts := make([]string, len(rows))
	for i, row := range rows {
		texts[i] = b.texts[row]
	}
	snippets, err := s.headlines(ctx, *b.query, texts)
	if err != nil {
		return err
	}
	for i, row := range rows {
		out[row].Snippet = snippets[i]
	}
	return nil
}

// conversationKeys are the values a conversation is found by (#22):
// the opened message's thread key on plaintext rows and its tags on sealed
// rows, and its Message-ID and In-Reply-To with their tags, under every
// open content key (ListConversation).
type conversationKeys struct {
	threadKeys                   []string
	messageID, inReplyTo         *string
	messageIDTags, inReplyToTags []string
}

// conversationKeys reads them from the message the conversation is shown
// for, opened if sealed: so a conversation is found across both forms and
// across content keys. Without the content keys, a scope that may hold
// sealed rows fails instead of leaving their members out.
func (s *Store) conversationKeys(ctx context.Context, accounts []int64, me db.GetMessageSummaryRow) (conversationKeys, error) {
	msgID, inReplyTo, thread := deref(me.MessageID), deref(me.InReplyTo), deref(me.ThreadID)
	c, err := s.rowContent(me.CryptVersion, me.StoreID, me.Sha256, me.SealedMeta)
	if err != nil {
		return conversationKeys{}, err
	}
	if c != nil {
		msgID, inReplyTo, thread = c.MessageID, c.InReplyTo, c.ThreadID
	}
	k := conversationKeys{
		threadKeys: []string{me.ThreadKey}, messageID: nonEmpty(msgID), inReplyTo: nonEmpty(inReplyTo),
		messageIDTags: []string{}, inReplyToTags: []string{},
	}
	if thread != "" {
		k.threadKeys = []string{thread}
	}
	if len(s.contentKeys.Load().IDs()) == 0 {
		in, err := s.q.SearchTokenInput(ctx, db.SearchTokenInputParams{AccountIds: accounts})
		if err != nil {
			return conversationKeys{}, err
		}
		if in.Sealed {
			return conversationKeys{}, fmt.Errorf("conversation in accounts with content encryption: %w", contentcrypt.ErrKeysNotOpen)
		}
		return k, nil
	}
	xs, err := s.openIndexers("conversation")
	if err != nil {
		return conversationKeys{}, err
	}
	for _, x := range xs {
		if thread != "" {
			k.threadKeys = append(k.threadKeys, x.Tag(thread))
		}
		if msgID != "" {
			k.messageIDTags = append(k.messageIDTags, x.Tag(msgID))
		}
		if inReplyTo != "" {
			k.inReplyToTags = append(k.inReplyToTags, x.Tag(inReplyTo))
		}
	}
	return k, nil
}
