package storetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
)

// Content encryption (#22) in tests: content keys made at run time, the
// account state set directly (nothing switches an account before part 3),
// the sealed rows opened by a decoder of their own (the record format of
// docs/development/architecture.md, "Content encryption", written again
// here so the tests check it), and the marker scan of the database.

// ContentKeys returns open content keys with one random key, id 1.
func ContentKeys(t testing.TB) *contentcrypt.Keys {
	t.Helper()
	key := make([]byte, contentcrypt.KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	k := contentcrypt.NewKeys()
	if err := k.Add(1, key); err != nil {
		t.Fatal(err)
	}
	return k
}

// SetContentState sets the account's content encryption state.
func SetContentState(t testing.TB, dbURL string, account int64, state string) {
	t.Helper()
	execOn(t, dbURL, `UPDATE accounts SET content_encryption = $2 WHERE id = $1`, account, state)
}

func execOn(t testing.TB, dbURL, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	if _, err := c.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// MessageContent is the content of a message row, from its plaintext
// columns or opened from its sealed values.
type MessageContent struct {
	Subject, From, To, Cc string
	AttachmentNames       []string
	MessageID, InReplyTo  string
	ReferenceIDs          []string
	ThreadID, Preview     string
	Body                  string
}

// MessageRow is one row of messages with its form.
type MessageRow struct {
	Store         int64
	SHA256        string
	CryptVersion  int
	KeyID         int
	HasAttachment bool
	Content       MessageContent
	// Plain holds the plaintext columns as they are, for a sealed row
	// all empty.
	Plain         MessageContent
	Tokens        []string // the lexemes of the tokens column
	IDTag         string
	InReplyToTag  string
	ReferenceTags []string
	ThreadTag     string
}

// AttachmentRow is one attachment text.
type AttachmentRow struct {
	Part         int
	Status       string
	CryptVersion int
	Filename     string
	HasText      bool
	Text         string
	Tokens       []string
}

// EnvelopeRow is one envelope.
type EnvelopeRow struct {
	Location     int64
	CryptVersion int
	MailFrom     string
	RcptTo       []string
	HELO         string
	Tokens       []string
	// AddrKeys are the address keys as stored (pklnx/archivum#128):
	// addresses, or tags of a sealed envelope; nil while NULL.
	AddrKeys []string
}

// Messages reads every row of the store, opening sealed rows with keys.
func Messages(t testing.TB, dbURL string, keys *contentcrypt.Keys, store int64) []MessageRow {
	t.Helper()
	ctx := context.Background()
	c := connectTo(t, dbURL)
	defer func() { _ = c.Close(ctx) }()
	rows, err := c.Query(ctx, `SELECT store_id, sha256, crypt_version, coalesce(crypt_key_id, 0), has_attachment,
		coalesce(subject, ''), coalesce(from_addr, ''), coalesce(to_addr, ''), coalesce(cc_addr, ''), coalesce(attachment_names, ''),
		coalesce(message_id, ''), coalesce(in_reply_to, ''), reference_ids, coalesce(thread_id, ''), coalesce(body_text, ''),
		sealed_meta, sealed_body, coalesce(tsvector_to_array(tokens), '{}'), coalesce(id_tag, ''), coalesce(in_reply_to_tag, ''),
		coalesce(reference_tags, '{}'), coalesce(thread_tag, '')
		FROM messages WHERE store_id = $1 ORDER BY sha256`, store)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []MessageRow
	for rows.Next() {
		var (
			r          MessageRow
			names      string
			meta, body []byte
		)
		p := &r.Plain
		if err := rows.Scan(&r.Store, &r.SHA256, &r.CryptVersion, &r.KeyID, &r.HasAttachment,
			&p.Subject, &p.From, &p.To, &p.Cc, &names, &p.MessageID, &p.InReplyTo, &p.ReferenceIDs, &p.ThreadID, &p.Body,
			&meta, &body, &r.Tokens, &r.IDTag, &r.InReplyToTag, &r.ReferenceTags, &r.ThreadTag); err != nil {
			t.Fatal(err)
		}
		if names != "" {
			p.AttachmentNames = strings.Split(names, "\n")
		}
		if r.CryptVersion == 0 {
			r.Content = *p
			r.Content.Preview = ""
		} else {
			r.Content = openMessage(t, keys, r.Store, r.SHA256, meta, body)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func openMessage(t testing.TB, keys *contentcrypt.Keys, store int64, sha string, meta, body []byte) MessageContent {
	t.Helper()
	mb, err := contentcrypt.MessageBinding("sealed_meta", store, sha)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := keys.Open(mb, meta)
	if err != nil {
		t.Fatalf("sealed_meta of %s: %v", sha, err)
	}
	r := &reader{b: plain}
	if r.byte() != 1 {
		t.Fatalf("sealed_meta of %s: record version", sha)
	}
	c := MessageContent{Subject: r.str(), From: r.str(), To: r.str(), Cc: r.str(), AttachmentNames: r.list(),
		MessageID: r.str(), InReplyTo: r.str(), ReferenceIDs: r.list(), ThreadID: r.str(), Preview: r.str()}
	if r.err != nil || len(r.b) != 0 {
		t.Fatalf("sealed_meta of %s does not decode", sha)
	}
	if body != nil {
		bb, err := contentcrypt.MessageBinding("sealed_body", store, sha)
		if err != nil {
			t.Fatal(err)
		}
		b, err := keys.Open(bb, body)
		if err != nil {
			t.Fatalf("sealed_body of %s: %v", sha, err)
		}
		c.Body = string(b)
	}
	return c
}

// AttachmentTexts reads the attachment texts of the row, opening sealed
// ones with keys.
func AttachmentTexts(t testing.TB, dbURL string, keys *contentcrypt.Keys, store int64, sha string) []AttachmentRow {
	t.Helper()
	ctx := context.Background()
	c := connectTo(t, dbURL)
	defer func() { _ = c.Close(ctx) }()
	rows, err := c.Query(ctx, `SELECT part_index, status, crypt_version, filename, body_text, sealed, coalesce(tsvector_to_array(tokens), '{}')
		FROM attachment_texts WHERE store_id = $1 AND message_sha256 = $2 ORDER BY part_index`, store, sha)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []AttachmentRow
	for rows.Next() {
		var (
			a      AttachmentRow
			text   *string
			sealed []byte
		)
		if err := rows.Scan(&a.Part, &a.Status, &a.CryptVersion, &a.Filename, &text, &sealed, &a.Tokens); err != nil {
			t.Fatal(err)
		}
		if text != nil {
			a.HasText, a.Text = true, *text
		}
		if a.CryptVersion > 0 {
			if a.Filename != "" || text != nil {
				t.Errorf("sealed attachment text %s part %d has plaintext", sha, a.Part)
			}
			b, err := contentcrypt.AttachmentBinding("sealed", store, sha, a.Part)
			if err != nil {
				t.Fatal(err)
			}
			plain, err := keys.Open(b, sealed)
			if err != nil {
				t.Fatalf("attachment text %s part %d: %v", sha, a.Part, err)
			}
			r := &reader{b: plain}
			if r.byte() != 1 {
				t.Fatal("attachment record version")
			}
			a.Filename, a.HasText, a.Text = r.str(), r.byte() == 1, r.str()
			if r.err != nil || len(r.b) != 0 {
				t.Fatalf("attachment text %s part %d does not decode", sha, a.Part)
			}
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Envelope reads the envelope of the location, opening a sealed one with
// keys; ok is false without one.
func Envelope(t testing.TB, dbURL string, keys *contentcrypt.Keys, location int64) (e EnvelopeRow, ok bool) {
	t.Helper()
	ctx := context.Background()
	c := connectTo(t, dbURL)
	defer func() { _ = c.Close(ctx) }()
	var (
		from   *string
		sealed []byte
	)
	e.Location = location
	err := c.QueryRow(ctx, `SELECT crypt_version, mail_from, coalesce(rcpt_to, '{}'), helo, sealed, coalesce(tsvector_to_array(rcpt_tokens), '{}'), addr_keys
		FROM envelopes WHERE location_id = $1`, location).Scan(&e.CryptVersion, &from, &e.RcptTo, &e.HELO, &sealed, &e.Tokens, &e.AddrKeys)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, false
	}
	if err != nil {
		t.Fatal(err)
	}
	if from != nil {
		e.MailFrom = *from
	}
	if e.CryptVersion > 0 {
		if from != nil || len(e.RcptTo) > 0 || e.HELO != "" {
			t.Errorf("sealed envelope of location %d has plaintext", location)
		}
		b, err := contentcrypt.EnvelopeBinding("sealed", location)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := keys.Open(b, sealed)
		if err != nil {
			t.Fatalf("envelope of location %d: %v", location, err)
		}
		r := &reader{b: plain}
		if r.byte() != 1 {
			t.Fatal("envelope record version")
		}
		e.MailFrom, e.RcptTo, e.HELO = r.str(), r.list(), r.str()
		if r.err != nil || len(r.b) != 0 {
			t.Fatalf("envelope of location %d does not decode", location)
		}
	}
	return e, true
}

func connectTo(t testing.TB, dbURL string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(context.Background(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// reader decodes the records of sealed values.
type reader struct {
	b   []byte
	err error
}

func (r *reader) byte() byte {
	if r.err != nil || len(r.b) == 0 {
		r.err = fmt.Errorf("short record")
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

func (r *reader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	n, k := binary.Uvarint(r.b)
	if k <= 0 {
		r.err = fmt.Errorf("bad length")
		return 0
	}
	r.b = r.b[k:]
	return n
}

func (r *reader) str() string {
	n := r.uvarint()
	if r.err != nil || n > uint64(len(r.b)) {
		r.err = fmt.Errorf("bad string")
		return ""
	}
	s := string(r.b[:n])
	r.b = r.b[n:]
	return s
}

func (r *reader) list() []string {
	n := r.uvarint()
	if r.err != nil || n > uint64(len(r.b)) {
		r.err = fmt.Errorf("bad list")
		return nil
	}
	var out []string
	for range n {
		out = append(out, r.str())
	}
	return out
}

// MarkerHit is a place where a seeded marker was found.
type MarkerHit struct {
	Where  string // table, "table.column (decoded)", or the name of an extra text
	Marker string
	Form   string // "marker", "hex", "lexeme", "prefix"
}

func (h MarkerHit) String() string { return fmt.Sprintf("%s: %s of %q", h.Where, h.Form, h.Marker) }

// FindMarkers searches the database of dbURL for each marker (#22, the
// marker test): every table as COPY … TO STDOUT writes it (the data of a
// plain pg_dump), for the marker, its hex encoding (bytea is written
// \x…), its lexemes (to_tsvector in simple, german and english) and its
// first three characters; and every bytea value decoded, for the marker,
// its lexemes and its prefix. extra are further texts to search (logs,
// errors), by name. Markers carry a non-ASCII letter in their first three
// characters, so no hex, base32 or base64 output can hold one.
func FindMarkers(t testing.TB, dbURL string, markers []string, extra map[string]string) []MarkerHit {
	t.Helper()
	ctx := context.Background()
	c := connectTo(t, dbURL)
	defer func() { _ = c.Close(ctx) }()
	type needle struct {
		marker, form string
		b            []byte
	}
	var plainNeedles, hexNeedles []needle
	for _, m := range markers {
		if r := []rune(m); len(r) < 3 || r[0] < 0x80 && r[1] < 0x80 && r[2] < 0x80 {
			t.Fatalf("marker %q needs a non-ASCII letter in its first three characters", m)
		}
		var lexemes []string
		if err := c.QueryRow(ctx, `SELECT tsvector_to_array(to_tsvector('simple', $1) || to_tsvector('german', $1) || to_tsvector('english', $1))`, m).Scan(&lexemes); err != nil {
			t.Fatal(err)
		}
		plainNeedles = append(plainNeedles, needle{m, "marker", []byte(m)}, needle{m, "prefix", []byte(string([]rune(m)[:3]))})
		hexNeedles = append(hexNeedles, needle{m, "hex", []byte(hex.EncodeToString([]byte(m)))})
		for _, l := range lexemes {
			plainNeedles = append(plainNeedles, needle{m, "lexeme", []byte(l)})
			hexNeedles = append(hexNeedles, needle{m, "hex", []byte(hex.EncodeToString([]byte(l)))})
		}
	}
	var hits []MarkerHit
	search := func(where string, data []byte, needles ...[]needle) {
		seen := map[MarkerHit]bool{}
		for _, ns := range needles {
			for _, n := range ns {
				h := MarkerHit{Where: where, Marker: n.marker, Form: n.form}
				if !seen[h] && bytes.Contains(data, n.b) {
					seen[h] = true
					hits = append(hits, h)
				}
			}
		}
	}
	var tables []string
	rows, err := c.Query(ctx, `SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind = 'r' AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range tables {
		var buf bytes.Buffer
		if _, err := c.PgConn().CopyTo(ctx, &buf, "COPY "+tbl+" TO STDOUT"); err != nil {
			t.Fatalf("copy %s: %v", tbl, err)
		}
		search(tbl, buf.Bytes(), plainNeedles, hexNeedles)
	}
	type col struct{ table, column string }
	var cols []col
	rows, err = c.Query(ctx, `SELECT quote_ident(table_schema) || '.' || quote_ident(table_name), quote_ident(column_name) FROM information_schema.columns
		WHERE data_type = 'bytea' AND table_schema NOT IN ('pg_catalog', 'information_schema') ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var cl col
		if err := rows.Scan(&cl.table, &cl.column); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, cl)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, cl := range cols {
		vals, err := c.Query(ctx, "SELECT "+cl.column+" FROM "+cl.table+" WHERE "+cl.column+" IS NOT NULL")
		if err != nil {
			t.Fatal(err)
		}
		for vals.Next() {
			var v []byte
			if err := vals.Scan(&v); err != nil {
				t.Fatal(err)
			}
			search(cl.table+"."+cl.column+" (decoded)", v, plainNeedles)
		}
		if err := vals.Err(); err != nil {
			t.Fatal(err)
		}
	}
	for name, text := range extra {
		search(name, []byte(text), plainNeedles, hexNeedles)
	}
	return hits
}

// SealMessage seals c for the row (store, sha) under the current key of
// keys, as a conversion of the row would: sealed_meta and, with a body,
// sealed_body (nil without).
func SealMessage(t testing.TB, keys *contentcrypt.Keys, store int64, sha string, c MessageContent) (meta, body []byte) {
	t.Helper()
	rec := []byte{1}
	str := func(s string) { rec = append(binary.AppendUvarint(rec, uint64(len(s))), s...) }
	list := func(l []string) {
		rec = binary.AppendUvarint(rec, uint64(len(l)))
		for _, s := range l {
			str(s)
		}
	}
	str(c.Subject)
	str(c.From)
	str(c.To)
	str(c.Cc)
	list(c.AttachmentNames)
	str(c.MessageID)
	str(c.InReplyTo)
	list(c.ReferenceIDs)
	str(c.ThreadID)
	str(c.Preview)
	mb, err := contentcrypt.MessageBinding("sealed_meta", store, sha)
	if err != nil {
		t.Fatal(err)
	}
	if meta, err = keys.Seal(mb, rec); err != nil {
		t.Fatal(err)
	}
	if c.Body != "" {
		bb, err := contentcrypt.MessageBinding("sealed_body", store, sha)
		if err != nil {
			t.Fatal(err)
		}
		if body, err = keys.Seal(bb, []byte(c.Body)); err != nil {
			t.Fatal(err)
		}
	}
	return meta, body
}

// SealEnvelope seals an envelope of the location, as a conversion would.
func SealEnvelope(t testing.TB, keys *contentcrypt.Keys, location int64, mailFrom string, rcptTo []string, helo string) []byte {
	t.Helper()
	rec := []byte{1}
	str := func(s string) { rec = append(binary.AppendUvarint(rec, uint64(len(s))), s...) }
	str(mailFrom)
	rec = binary.AppendUvarint(rec, uint64(len(rcptTo)))
	for _, r := range rcptTo {
		str(r)
	}
	str(helo)
	b, err := contentcrypt.EnvelopeBinding("sealed", location)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := keys.Seal(b, rec)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// AddressTags returns the tags of addresses (whole, lower case) under the
// current key of keys, sorted: the addr_keys of a sealed envelope that
// names them (pklnx/archivum#128).
func AddressTags(t testing.TB, keys *contentcrypt.Keys, addresses ...string) []string {
	t.Helper()
	x, err := keys.Indexer(keys.Current())
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(addresses))
	for _, a := range addresses {
		out = append(out, x.AddressTag(a))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// SealAttachment seals an attachment text of the row (store, sha) under
// the current key of keys, as a conversion of the row would: file name,
// whether it has text, and the text.
func SealAttachment(t testing.TB, keys *contentcrypt.Keys, store int64, sha string, part int, filename string, hasText bool, text string) []byte {
	t.Helper()
	rec := []byte{1}
	str := func(s string) { rec = append(binary.AppendUvarint(rec, uint64(len(s))), s...) }
	str(filename)
	if hasText {
		rec = append(rec, 1)
	} else {
		rec = append(rec, 0)
	}
	str(text)
	b, err := contentcrypt.AttachmentBinding("sealed", store, sha, part)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := keys.Seal(b, rec)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}
