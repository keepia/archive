package store_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/db"
	"github.com/pklnx/archivum/internal/store/storetest"
)

type searchMsg struct {
	sha     string
	id      string // Message-ID
	subject string
	from    string
	sent    string // RFC 3339
	body    string
	data    store.IndexData
}

// searchFixture stores messages in two accounts of one user: "privat"
// (INBOX, Sent) and "arbeit" (INBOX).
type searchFixture struct {
	t       *testing.T
	ctx     context.Context
	st      *store.Store
	owner   int64
	folders map[string]int64 // "account/folder"
	uid     uint32
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	f := &searchFixture{t: t, ctx: context.Background(), st: storetest.New(t), folders: map[string]int64{}}
	u, err := f.st.CreateUser(f.ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	f.owner = u.ID
	accounts := map[string]int64{}
	for _, path := range []string{"privat/INBOX", "privat/Sent", "arbeit/INBOX"} {
		account, folder, _ := strings.Cut(path, "/")
		if _, ok := accounts[account]; !ok {
			acc := &store.Account{Name: account, Host: "h", Port: 993, TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}, OwnerID: &u.ID}
			if err := f.st.CreateAccount(f.ctx, acc); err != nil {
				t.Fatal(err)
			}
			accounts[account] = acc.ID
		}
		fo, err := f.st.GetOrCreateFolder(f.ctx, accounts[account], folder)
		if err != nil {
			t.Fatal(err)
		}
		f.folders[path] = fo.ID
	}
	return f
}

func (f *searchFixture) add(path string, m searchMsg) {
	f.t.Helper()
	sent, err := time.Parse(time.RFC3339, m.sent)
	if err != nil {
		f.t.Fatal(err)
	}
	m.data.BodyText = m.body
	meta := store.MessageMeta{
		SHA256: m.sha, Size: 1, StoredPath: m.sha, MessageID: m.id, Subject: m.subject, From: m.from, SentAt: &sent, IndexData: m.data,
	}
	f.uid++
	folder := f.folders[path]
	loc := store.Location{FolderID: folder, UIDValidity: 1, UID: f.uid}
	if _, err := f.st.SaveBatch(f.ctx, folder, f.uid, []store.MessageMeta{meta}, []store.Location{loc}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *searchFixture) search(filter store.SearchFilter) []string {
	f.t.Helper()
	if filter.Scope.Viewer == 0 {
		filter.Scope = storetest.Viewer(f.t, f.st, f.owner)
	}
	if filter.Limit == 0 {
		filter.Limit = 50
	}
	rows, err := f.st.SearchMessages(f.ctx, filter)
	if err != nil {
		f.t.Fatal(err)
	}
	out := []string{}
	for _, r := range rows {
		out = append(out, strings.TrimSpace(r.SHA256)) // CHAR(64) pads short test hashes
	}
	return out
}

func date(s string) *time.Time {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return &t
}

func TestSearchFilters(t *testing.T) {
	f := newSearchFixture(t)
	f.add("privat/Sent", searchMsg{
		sha: "steuer", subject: "Einspruch Steuerbescheid", from: "Alice <alice@example.com>", sent: "2024-03-10T09:00:00Z",
		body: "Sehr geehrte Damen und Herren, anbei der Einspruch.",
		data: store.IndexData{
			To: "Finanzamt Köln <poststelle@fa-koeln.example>", Cc: "Steuerberater Weber <weber@kanzlei.example>",
			AttachmentNames: []string{"Einspruch.pdf", "Belege 2023.zip"}, HasAttachment: true,
		},
	})
	f.add("privat/INBOX", searchMsg{
		sha: "bescheid", subject: "Ihr Bescheid", from: "Finanzamt Köln <poststelle@fa-koeln.example>", sent: "2024-01-15T09:00:00Z",
		body: "Den Bescheid finden Sie im Anhang.",
		data: store.IndexData{To: "alice@example.com", AttachmentNames: []string{"Bescheid_2023.pdf"}, HasAttachment: true},
	})
	f.add("privat/INBOX", searchMsg{
		sha: "rabatt", subject: "100% Rabatt", from: "shop@example.com", sent: "2023-06-01T09:00:00Z",
		body: "Nur heute.",
		data: store.IndexData{To: "alice+100%@example.com"},
	})
	f.add("arbeit/INBOX", searchMsg{
		sha: "meeting", subject: "Termin", from: "Bob <bob@firma.example>", sent: "2023-01-20T09:00:00Z",
		body: "Termin mit dem Finanzamt am Montag.",
		data: store.IndexData{To: "alice@firma.example", Cc: "team_lead@firma.example", HasAttachment: true}, // unnamed attachment
	})

	cases := []struct {
		name   string
		filter store.SearchFilter
		want   []string
	}{
		{"all", store.SearchFilter{}, []string{"steuer", "bescheid", "rabatt", "meeting"}},
		{"to name", store.SearchFilter{To: "finanzamt"}, []string{"steuer"}},
		{"to address", store.SearchFilter{To: "poststelle@FA-koeln"}, []string{"steuer"}},
		{"to matches cc", store.SearchFilter{To: "weber"}, []string{"steuer"}},
		{"to escapes %", store.SearchFilter{To: "+100%@"}, []string{"rabatt"}},
		{"to escapes _", store.SearchFilter{To: "team_lead"}, []string{"meeting"}},
		{"to _ is literal", store.SearchFilter{To: "team_"}, []string{"meeting"}},
		{"to % is literal", store.SearchFilter{To: "alice%"}, []string{}},
		{"from", store.SearchFilter{From: "Finanzamt"}, []string{"bescheid"}},
		{"from address", store.SearchFilter{From: "bob@"}, []string{"meeting"}},
		{"attachment", store.SearchFilter{Attachment: "einspruch"}, []string{"steuer"}},
		{"attachment second name", store.SearchFilter{Attachment: "belege"}, []string{"steuer"}},
		{"has attachment", store.SearchFilter{HasAttachment: true}, []string{"steuer", "bescheid", "meeting"}},
		{"after inclusive", store.SearchFilter{After: date("2024-01-15")}, []string{"steuer", "bescheid"}},
		{"before exclusive", store.SearchFilter{Before: date("2024-01-15")}, []string{"rabatt", "meeting"}},
		{"date range", store.SearchFilter{After: date("2023-06-01"), Before: date("2024-03-10")}, []string{"bescheid", "rabatt"}},
		{"to and query", store.SearchFilter{To: "finanzamt", Query: "Einspruch"}, []string{"steuer"}},
		{"to and other query", store.SearchFilter{To: "finanzamt", Query: "Termin"}, []string{}},
		{"account", store.SearchFilter{HasAttachment: true, Scope: f.own("privat")}, []string{"steuer", "bescheid"}},
		{"folder", store.SearchFilter{HasAttachment: true, Scope: f.own("privat"), Folder: "Sent"}, []string{"steuer"}},
		{"to and dates", store.SearchFilter{To: "alice", After: date("2023-01-01"), Before: date("2024-01-01")}, []string{"rabatt", "meeting"}},
		{"from and attachment", store.SearchFilter{From: "finanzamt", Attachment: "bescheid"}, []string{"bescheid"}},
		// Free text stays on subject, sender and body.
		{"query skips recipients", store.SearchFilter{Query: "Weber"}, []string{}},
		{"query skips recipient address", store.SearchFilter{Query: "poststelle@fa-koeln.example"}, []string{"bescheid"}},
		{"query skips attachment names", store.SearchFilter{Query: "Belege"}, []string{}},
		{"query body", store.SearchFilter{Query: "Finanzamt"}, []string{"bescheid", "meeting"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := f.search(c.filter); !slices.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}

	// The cursor continues a filtered listing.
	rows, err := f.st.SearchMessages(f.ctx, store.SearchFilter{Scope: storetest.Viewer(t, f.st, f.owner), HasAttachment: true, Limit: 1})
	if err != nil || len(rows) != 1 || !rows[0].HasAttachment {
		t.Fatalf("first page = %+v, %v", rows, err)
	}
	next := f.search(store.SearchFilter{HasAttachment: true, CursorAt: &rows[0].SortAt, CursorSHA: strings.TrimSpace(rows[0].SHA256)})
	if !slices.Equal(next, []string{"bescheid", "meeting"}) {
		t.Errorf("second page = %v", next)
	}
	all, err := f.st.SearchMessages(f.ctx, store.SearchFilter{Scope: storetest.Viewer(t, f.st, f.owner), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range all {
		if r.HasAttachment != (strings.TrimSpace(r.SHA256) != "rabatt") {
			t.Errorf("%s: HasAttachment = %v", r.SHA256, r.HasAttachment)
		}
	}
}

// explainer is a db.DBTX that records the query instead of running it.
type explainer struct {
	sql  string
	args []any
}

var errRecorded = errors.New("recorded")

func (e *explainer) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errRecorded
}

func (e *explainer) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	e.sql, e.args = sql, args
	return nil, errRecorded
}

// QueryRow records a :one query; its row fails with errRecorded.
func (e *explainer) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	e.sql, e.args = sql, args
	return recordedRow{}
}

type recordedRow struct{}

func (recordedRow) Scan(...any) error { return errRecorded }

// byHash is a lookup of messages by their hash through an index: the
// primary key or the covering index messages_sha_size_idx (00041), which
// the planner treats alike.
const byHash = "Index Cond: (sha256 = ANY ("

// The filters and reindex use their indexes on an archive of 50,000
// messages, a quarter of them with attachments. The plans
// are those of the generated query with the given parameters.
// sealedIndex stands for a partial index of the sealed rows of messages
// (#22): messages_tokens_idx or messages_crypt_key_idx.
const sealedIndex = "a partial index of sealed rows"

func TestSearchFilterPlans(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	seed := `
INSERT INTO users (name, password_hash, group_id) SELECT 'plan', 'x', min(id) FROM customer_groups;
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
VALUES ('a', 'h', 993, 'tls', 'u', '\x00', (SELECT id FROM users));
INSERT INTO folders (account_id, name, uidvalidity) SELECT id, 'INBOX', 1 FROM accounts;
INSERT INTO messages (sha256, size, stored_path, subject, from_addr, sent_at, to_addr, cc_addr,
                      attachment_names, has_attachment, index_version)
SELECT encode(sha256(i::text::bytea), 'hex'), 1000, 'x', 'Betreff ' || i, 'sender' || (i % 500) || '@example.com',
       timestamptz '2020-01-01' + i * interval '1 hour',
       CASE WHEN i % 5000 = 0 THEN 'Finanzamt <poststelle@finanzamt.example>' ELSE 'kunde' || i || '@example.com' END,
       CASE WHEN i % 3 = 0 THEN 'kopie' || (i % 100) || '@example.com' END,
       CASE WHEN i % 4 = 0 THEN 'rechnung-' || i || '.pdf' END,
       i % 4 = 0, 2
FROM generate_series(1, 50000) i;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid)
SELECT encode(sha256(i::text::bytea), 'hex'), (SELECT id FROM folders), 1, i FROM generate_series(1, 50000) i;
UPDATE message_locations SET gone_at = now() WHERE uid % 1000 = 0;
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id, kind)
VALUES ('j', '', 0, 'none', '', '\x00', (SELECT id FROM users), 'smtp');
INSERT INTO folders (account_id, name, uidvalidity) SELECT id, 'INBOX', 1 FROM accounts WHERE kind = 'smtp';
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid)
SELECT encode(sha256(i::text::bytea), 'hex'), (SELECT f.id FROM folders f JOIN accounts a ON a.id = f.account_id WHERE a.kind = 'smtp'), 1, i
FROM generate_series(1, 50000) i;
INSERT INTO envelopes (location_id, mail_from, rcpt_to, rcpt_text, addr_keys)
SELECT l.id, 'sender@example.com', ARRAY['bcc' || l.uid || '@example.com', 'kunde' || l.uid || '@example.com'],
       'bcc' || l.uid || E'@example.com\nkunde' || l.uid || '@example.com',
       ARRAY['bcc' || l.uid || '@example.com', 'kunde' || l.uid || '@example.com', 'sender@example.com']
FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN accounts a ON a.id = f.account_id WHERE a.kind = 'smtp';
-- A second user with an empty account of their own, who has the first
-- user's imap account shared (#389).
INSERT INTO users (name, password_hash, group_id) SELECT 'reader', 'x', min(id) FROM customer_groups;
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
VALUES ('own', 'h', 993, 'tls', 'u', '\x00', (SELECT id FROM users WHERE name = 'reader'));
INSERT INTO folders (account_id, name, uidvalidity)
SELECT id, 'INBOX', 1 FROM accounts WHERE owner_id = (SELECT id FROM users WHERE name = 'reader');
INSERT INTO account_shares (account_id, user_id)
SELECT a.id, u.id FROM accounts a, users u WHERE a.name = 'a' AND u.name = 'reader';
-- Attachment text of every message with an attachment; half of them are
-- done (#390).
INSERT INTO attachment_texts (message_sha256, part_index, filename, status, body_text)
SELECT sha256, 1, 'rechnung.pdf', 'ok', 'Rechnung Betrag ' || substr(sha256, 1, 12) FROM messages WHERE has_attachment;
INSERT INTO attachment_index_state (message_sha256, version)
SELECT sha256, {done} FROM messages WHERE has_attachment AND sort_at < timestamptz '2022-11-01';
INSERT INTO jobs (kind, key, message_sha256, priority, max_attempts, state, finished_at)
SELECT 'attachment_text', message_sha256, message_sha256, 100, 3, 'done', now() FROM attachment_index_state;
ANALYZE;`
	// Done: at the current version (store.AttachmentIndexVersion).
	seed = strings.ReplaceAll(seed, "{done}", strconv.Itoa(store.AttachmentIndexVersion))
	if _, err := conn.Exec(ctx, legacySeed(seed)); err != nil {
		t.Fatal(err)
	}
	// Merge the GIN pending lists, as autovacuum does on a live archive.
	if _, err := conn.Exec(ctx, "VACUUM ANALYZE envelopes, attachment_texts"); err != nil {
		t.Fatal(err)
	}
	var owner, reader int64
	if err := conn.QueryRow(ctx, `SELECT id FROM users WHERE name = 'plan'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `SELECT id FROM users WHERE name = 'reader'`).Scan(&reader); err != nil {
		t.Fatal(err)
	}
	// Every case runs with the owner's scope and with the reader's, as the
	// web server builds them.
	scopes := []struct {
		name string
		sc   store.Scope
	}{
		{"owner", storetest.Viewer(t, st, owner)},
		{"shared user", storetest.Viewer(t, st, reader)},
	}
	if len(scopes[0].sc.Accounts) != 2 || len(scopes[1].sc.Accounts) != 2 || !scopes[1].sc.HasShared() {
		t.Fatalf("scopes %+v", scopes)
	}
	// And with the reader's shared account restricted to its folder, as
	// an auditor's scope is (#393).
	var folder int64
	if err := conn.QueryRow(ctx, `SELECT f.id FROM folders f JOIN accounts a ON a.id = f.account_id WHERE a.name = 'a'`).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	shared := scopes[1].sc.Shared()
	scopes = append(scopes, struct {
		name string
		sc   store.Scope
	}{"restricted", shared.Restrict(map[int64][]int64{shared.Accounts[0].ID: {folder}}, nil, nil)})
	str := func(s string) *string { return &s }

	cases := []struct {
		name  string
		p     db.SearchMessagesParams
		index string
		also  []string
		// threads explains SearchThreads instead of SearchMessages.
		threads bool
		// noSeqScan explains with sequential and plain index scans off: on
		// this small seed the planner reads a query's OR with a Seq Scan or
		// walks messages_sort_idx (as before #390), so the case shows that
		// every arm of the OR can use an index (a BitmapOr).
		noSeqScan bool
	}{
		// The main lists: the per-row gone flag looks up each row's
		// locations instead of reading them all (#310).
		{name: "list", index: "message_locations_sha_idx"},
		{name: "threads", index: "message_locations_sha_idx", threads: true},
		// to: on To and Cc, or on the envelope matches found first by
		// EnvelopeMatches: both arms through an index of messages.
		{"to", db.SearchMessagesParams{ToPattern: str("%finanzamt%"), ToShas: []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}},
			"messages_rcpt_trgm_idx", []string{byHash}, false, false},
		// With too many envelope matches it checks the envelopes of each
		// message it walks, through their keys.
		{"to walk", db.SearchMessagesParams{ToPattern: str("%example.com%"), ToWalk: true}, "messages_sort_idx",
			[]string{"message_locations_sha_idx", "envelopes_pkey"}, false, false},
		{"attachment", db.SearchMessagesParams{AttachmentPattern: str("%rechnung-4200%"), HasAttachment: true}, "messages_attachment_trgm_idx", nil, false, false},
		{"has attachment", db.SearchMessagesParams{HasAttachment: true}, "messages_attachment_sort_idx", nil, false, false},
		// A query: the full-text index, and the attachment matches found
		// first by AttachmentMatches through the primary key (#390).
		{"query", db.SearchMessagesParams{Query: str("Zahlungsziel"), Pattern: str("%Zahlungsziel%"), AttShas: []string{}},
			"messages_search_idx", []string{"BitmapOr"}, false, true},
		{"query with attachment matches", db.SearchMessagesParams{Query: str("Zahlungsziel"), Pattern: str("%Zahlungsziel%"),
			AttShas: []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}}, "messages_search_idx", []string{"BitmapOr", byHash}, false, true},
		// With too many attachment matches it checks the attachments of each
		// message it walks, through their key.
		{"attachment walk", db.SearchMessagesParams{Query: str("Rechnung"), Pattern: str("%Rechnung%"), AttWalk: true}, "messages_sort_idx",
			[]string{"attachment_texts_pkey"}, false, false},
		// Only in the archive: starts from the few gone locations instead of
		// checking every message.
		{"gone", db.SearchMessagesParams{Gone: true}, "message_locations_gone_idx", nil, false, false},
		// With the token arms of an encrypted account in the scope (#22):
		// each arm of the OR still uses an index, the token arms a partial
		// index of the sealed rows (sealedIndex: this seed has none, so
		// the planner may read the smallest of them).
		{"query with tokens", db.SearchMessagesParams{Query: str("Zahlungsziel"), Pattern: str("%Zahlungsziel%"), AttShas: []string{},
			QueryTokens: str("'aaaaaaaaaaaaa'"), QueryKeyTokens: []string{"'aaaaaaaaaaaaa'"}, TokenKeys: []int16{1},
			PatternTokens: str("('bbbbbbbbbbbbb' | 'ccccccccccccc')")},
			"messages_search_idx", []string{"BitmapOr", sealedIndex}, false, true},
		{"from with tokens", db.SearchMessagesParams{FromPattern: str("%sender42@%"), FromTokens: str("('aaaaaaaaaaaaa' & 'bbbbbbbbbbbbb')")},
			"messages_from_trgm_idx", []string{sealedIndex}, false, true},
		{"attachment with tokens", db.SearchMessagesParams{AttachmentPattern: str("%rechnung-4200%"), HasAttachment: true,
			AttachmentTokens: str("'aaaaaaaaaaaaa'")}, "messages_attachment_trgm_idx", []string{sealedIndex}, false, true},
		{"to with tokens", db.SearchMessagesParams{ToPattern: str("%finanzamt%"), ToTokens: str("'aaaaaaaaaaaaa'"), ToShas: []string{strings.Repeat("a", 64)}},
			"messages_rcpt_trgm_idx", []string{sealedIndex, byHash}, false, true},
	}
	explain := func(t *testing.T, rec *explainer) string {
		t.Helper()
		rows, err := conn.Query(ctx, "EXPLAIN "+rec.sql, rec.args...)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	for _, scope := range scopes {
		for _, c := range cases {
			t.Run(scope.name+"/"+c.name, func(t *testing.T) {
				c.p.Accounts, c.p.EnvelopeAccounts, c.p.RowLimit = store.ScopeIDs(scope.sc), store.ScopeEnvelopeIDs(scope.sc), 51
				c.p.ScopeAllFolderAccounts, c.p.ScopeFolderAccounts, c.p.ScopeFolders = store.ScopeFolderParams(scope.sc)
				var rec explainer
				var err error
				if c.threads {
					_, err = db.New(&rec).SearchThreads(ctx, db.SearchThreadsParams(c.p))
				} else {
					_, err = db.New(&rec).SearchMessages(ctx, c.p)
				}
				if !errors.Is(err, errRecorded) {
					t.Fatalf("record: %v", err)
				}
				if c.noSeqScan {
					if _, err := conn.Exec(ctx, "SET enable_seqscan = off; SET enable_indexscan = off"); err != nil {
						t.Fatal(err)
					}
					defer func() { _, _ = conn.Exec(ctx, "RESET enable_seqscan; RESET enable_indexscan") }()
				}
				plan := explain(t, &rec)
				if !strings.Contains(plan, c.index) {
					t.Errorf("plan does not use %s:\n%s", c.index, plan)
				}
				if strings.Contains(plan, "Seq Scan on message_locations") || strings.Contains(plan, "Seq Scan on messages") {
					t.Errorf("plan reads every location or message:\n%s", plan)
				}
				for _, index := range c.also {
					if index == sealedIndex && (strings.Contains(plan, "messages_tokens_idx") || strings.Contains(plan, "messages_crypt_key_idx")) {
						continue
					}
					if !strings.Contains(plan, index) {
						t.Errorf("plan does not use %s:\n%s", index, plan)
					}
				}
				if strings.Contains(plan, "Seq Scan on attachment_texts") {
					t.Errorf("plan reads every attachment text:\n%s", plan)
				}
				if strings.HasPrefix(c.name, "to") && strings.Contains(plan, "Seq Scan on envelopes") {
					t.Errorf("plan reads every envelope:\n%s", plan)
				}
			})
		}
	}

	// Finding the envelope matches of a to: filter uses their trigram index,
	// and with the tokens of sealed envelopes (#22) a partial index of
	// those (this seed has none).
	t.Run("envelope matches", func(t *testing.T) {
		for _, tokens := range []*string{nil, str("'aaaaaaaaaaaaa'")} {
			var rec explainer
			p := db.EnvelopeMatchesParams{Pattern: "%bcc4200@%", Tokens: tokens, EnvelopeAccounts: store.ScopeEnvelopeIDs(scopes[0].sc), RowLimit: 5001}
			if _, err := db.New(&rec).EnvelopeMatches(ctx, p); !errors.Is(err, errRecorded) {
				t.Fatalf("record: %v", err)
			}
			plan := explain(t, &rec)
			if !strings.Contains(plan, "envelopes_rcpt_trgm_idx") || strings.Contains(plan, "Seq Scan on envelopes") ||
				tokens != nil && !strings.Contains(plan, "envelopes_rcpt_tokens_idx") && !strings.Contains(plan, "envelopes_crypt_key_idx") {
				t.Errorf("plan does not use envelopes_rcpt_trgm_idx (and a partial index of sealed envelopes):\n%s", plan)
			}
		}
	})

	// Finding the attachment matches of a query uses their full-text index.
	t.Run("attachment matches", func(t *testing.T) {
		var rec explainer
		var word string
		if err := conn.QueryRow(ctx, `SELECT substr(message_sha256, 1, 12) FROM attachment_texts LIMIT 1`).Scan(&word); err != nil {
			t.Fatal(err)
		}
		for _, tokens := range []*string{nil, str("'aaaaaaaaaaaaa'")} {
			p := db.AttachmentMatchesParams{Query: word, Accounts: store.ScopeIDs(scopes[0].sc), RowLimit: 5001}
			if tokens != nil {
				// With the tokens of sealed texts (#22): a partial index of
				// those too (this seed has none).
				p.QueryTokens, p.QueryKeyTokens, p.TokenKeys = tokens, []string{*tokens}, []int16{1}
			}
			p.ScopeAllFolderAccounts, p.ScopeFolderAccounts, p.ScopeFolders = store.ScopeFolderParams(scopes[0].sc)
			if _, err := db.New(&rec).AttachmentMatches(ctx, p); !errors.Is(err, errRecorded) {
				t.Fatalf("record: %v", err)
			}
			plan := explain(t, &rec)
			if !strings.Contains(plan, "attachment_texts_search_idx") || strings.Contains(plan, "Seq Scan on attachment_texts") ||
				tokens != nil && !strings.Contains(plan, "attachment_texts_tokens_idx") && !strings.Contains(plan, "attachment_texts_crypt_key_idx") {
				t.Errorf("plan does not use attachment_texts_search_idx (and a partial index of sealed texts):\n%s", plan)
			}
		}
	})

	// The backfill walks the messages with attachments newest first and
	// looks up each one's state by key. The jobs that are not done are
	// read once per batch (the queue holds about one batch of them).
	t.Run("attachment pending", func(t *testing.T) {
		var rec explainer
		at := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
		after := strings.Repeat("8", 64)
		for _, p := range []db.ListAttachmentPendingParams{
			{Version: store.AttachmentIndexVersion, RowLimit: 1000},
			{Version: store.AttachmentIndexVersion, RowLimit: 1000, AfterSortAt: &at, AfterSha: &after},
		} {
			if _, err := db.New(&rec).ListAttachmentPending(ctx, p); !errors.Is(err, errRecorded) {
				t.Fatalf("record: %v", err)
			}
			plan := explain(t, &rec)
			for _, index := range []string{"messages_attachment_sort_idx", "attachment_index_state_pkey"} {
				if !strings.Contains(plan, index) {
					t.Errorf("plan does not use %s:\n%s", index, plan)
				}
			}
			if strings.Contains(strings.ReplaceAll(plan, "Seq Scan on jobs", ""), "Seq Scan") {
				t.Errorf("plan has a Seq Scan:\n%s", plan)
			}
		}
	})

	// Counting the lost messages of a run starts from the gone locations.
	t.Run("lost messages", func(t *testing.T) {
		var rec explainer
		p := db.LostMessagesParams{AccountID: 1, RunID: 1, Baseline: []int64{}}
		if _, err := db.New(&rec).LostMessages(ctx, p); !errors.Is(err, errRecorded) {
			t.Fatalf("record: %v", err)
		}
		plan := explain(t, &rec)
		if !strings.Contains(plan, "message_locations_gone_idx") || strings.Contains(plan, "Seq Scan on message_locations") {
			t.Errorf("plan does not start from the gone locations:\n%s", plan)
		}
	})

	// Each reindex batch seeks to its start in the primary key instead of
	// reading from the first row again. Right after the upgrade, every row
	// is pending.
	t.Run("reindex batch", func(t *testing.T) {
		if _, err := conn.Exec(ctx, `UPDATE messages SET index_version = 0; ANALYZE messages`); err != nil {
			t.Fatal(err)
		}
		var rec explainer
		p := db.ListUnindexedParams{IndexVersion: store.IndexVersion, After: strings.Repeat("8", 64), RowLimit: 200}
		if _, err := db.New(&rec).ListUnindexed(ctx, p); !errors.Is(err, errRecorded) {
			t.Fatalf("record: %v", err)
		}
		// The cursor is the whole key (#35), the primary key's order.
		if plan := explain(t, &rec); !strings.Contains(plan, "Index Cond: (ROW(sha256, store_id) >") {
			t.Errorf("plan does not seek in the primary key:\n%s", plan)
		}
	})
}

// own is the fixture owner's scope narrowed to their account of this name.
func (f *searchFixture) own(name string) store.Scope {
	f.t.Helper()
	return storetest.OwnAccount(f.t, f.st, f.owner, name)
}
