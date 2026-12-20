package store_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/db"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// thread builds the index data of a message with the given links; the
// thread ID follows archive.threadID.
func thread(inReplyTo string, refs ...string) store.IndexData {
	d := store.IndexData{InReplyTo: inReplyTo, ReferenceIDs: refs}
	switch {
	case len(refs) > 0:
		d.ThreadID = refs[0]
	case inReplyTo != "":
		d.ThreadID = inReplyTo
	}
	return d
}

// conversationFixture: an offer (a), the reply from Sent (b), the answer
// (c), a list copy of c with the same Message-ID but other bytes (dup), a
// reply to b with only In-Reply-To (d), a message that references itself
// (self) and an unrelated one (other).
func conversationFixture(t *testing.T) *searchFixture {
	f := newSearchFixture(t)
	own := func(id string) store.IndexData { return store.IndexData{ThreadID: id} }
	f.add("privat/INBOX", searchMsg{sha: "a", id: "a@x", subject: "Angebot Küche", from: "Studio <info@kueche.example>", sent: "2024-01-01T10:00:00Z", data: own("a@x")})
	f.add("privat/Sent", searchMsg{sha: "b", id: "b@x", subject: "Re: Angebot Küche", from: "Alice <alice@example.com>", sent: "2024-01-02T10:00:00Z", data: thread("a@x", "a@x")})
	f.add("privat/INBOX", searchMsg{sha: "c", id: "c@x", subject: "Re: Angebot Küche", from: "Studio <info@kueche.example>", sent: "2024-01-03T10:00:00Z", data: thread("b@x", "a@x", "b@x")})
	f.add("arbeit/INBOX", searchMsg{sha: "dup", id: "c@x", subject: "Re: Angebot Küche", from: "Studio <info@kueche.example>", sent: "2024-01-03T11:00:00Z", data: thread("b@x", "a@x", "b@x")})
	f.add("privat/INBOX", searchMsg{sha: "d", id: "d@x", subject: "Re: Angebot Küche", from: "Bob <bob@example.com>", sent: "2024-01-04T10:00:00Z", data: thread("b@x")})
	self := thread("s@x", "s@x")
	f.add("privat/INBOX", searchMsg{sha: "self", id: "s@x", subject: "Kaputt", from: "x@example.com", sent: "2024-01-05T10:00:00Z", data: self})
	f.add("privat/INBOX", searchMsg{sha: "other", id: "o@x", subject: "Newsletter", from: "news@example.com", sent: "2024-01-06T10:00:00Z", data: own("o@x")})
	return f
}

func (f *searchFixture) conversation(sha string) (*store.Conversation, []string) {
	f.t.Helper()
	c, err := f.st.GetConversation(f.ctx, storetest.Viewer(f.t, f.st, f.owner), sha)
	if err != nil {
		f.t.Fatal(err)
	}
	var got []string
	for _, m := range c.Messages {
		got = append(got, strings.TrimSpace(m.SHA256)+":"+m.Relation)
	}
	return c, got
}

func TestConversation(t *testing.T) {
	f := conversationFixture(t)
	cases := map[string][]string{
		// Oldest first. The list copy shares the Message-ID and is listed too.
		"b": {"a:parent", "b:self", "c:reply", "dup:reply", "d:reply"},
		"a": {"a:self", "b:reply", "c:reply", "dup:reply"},
		"c": {"a:thread", "b:parent", "c:self", "dup:thread"},
		// d has its own thread ID (In-Reply-To only), but links to b.
		"d":     {"b:parent", "d:self"},
		"self":  {"self:self"},
		"other": {"other:self"},
	}
	for sha, want := range cases {
		c, got := f.conversation(sha)
		if !slices.Equal(got, want) || c.Total != int64(len(want)) || c.Truncated {
			t.Errorf("conversation(%s) = %v (total %d, truncated %v), want %v", sha, got, c.Total, c.Truncated, want)
		}
	}
	if _, err := f.st.GetConversation(f.ctx, storetest.Viewer(t, f.st, f.owner), strings.Repeat("0", 64)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown message: %v", err)
	}
}

func TestConversationLimit(t *testing.T) {
	f := newSearchFixture(t)
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	n := store.MaxConversation + 10
	for i := range n {
		id := fmt.Sprintf("m%03d@x", i)
		d := thread("m000@x", "m000@x")
		if i == 0 {
			d = store.IndexData{ThreadID: id}
		}
		f.add("privat/INBOX", searchMsg{sha: fmt.Sprintf("m%03d", i), id: id, subject: "s", sent: start.Add(time.Duration(i) * time.Hour).Format(time.RFC3339), data: d})
	}
	c, got := f.conversation("m000")
	if c.Total != int64(n) || !c.Truncated || len(got) != store.MaxConversation {
		t.Fatalf("total %d, truncated %v, %d listed", c.Total, c.Truncated, len(got))
	}
	// The newest messages, oldest first: the requested first message is
	// among the ones left out.
	if got[0] != "m010:reply" || got[len(got)-1] != fmt.Sprintf("m%03d:reply", n-1) {
		t.Errorf("listed %s … %s", got[0], got[len(got)-1])
	}
}

func TestSearchThreads(t *testing.T) {
	f := conversationFixture(t)
	threads := func(filter store.SearchFilter) []string {
		t.Helper()
		if filter.Scope.Viewer == 0 {
			filter.Scope = storetest.Viewer(t, f.st, f.owner)
		}
		filter.Limit = 50
		rows, err := f.st.SearchThreads(f.ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, fmt.Sprintf("%s:%d", strings.TrimSpace(r.SHA256), r.Count))
		}
		return out
	}
	cases := []struct {
		name   string
		filter store.SearchFilter
		want   []string
	}{
		{"all", store.SearchFilter{}, []string{"other:1", "self:1", "d:1", "dup:4"}},
		{"account and folder", store.SearchFilter{Scope: f.own("privat"), Folder: "INBOX"}, []string{"other:1", "self:1", "d:1", "c:2"}},
		{"query", store.SearchFilter{Query: "Angebot", Before: date("2024-01-03")}, []string{"b:2"}},
		{"from", store.SearchFilter{From: "studio"}, []string{"dup:3"}},
		{"thread", store.SearchFilter{Thread: "a@x"}, []string{"dup:4"}},
		{"guessed thread", store.SearchFilter{Thread: "nobody@x"}, nil},
	}
	for _, c := range cases {
		if got := threads(c.filter); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Grouping and expanding agree with the plain listing for every filter: a
// grouped row is the newest match of its thread, its count is the number of
// matches, expanding it lists exactly those, and the counts add up to the
// plain listing.
func TestSearchThreadsParity(t *testing.T) {
	f := conversationFixture(t)
	f.add("privat/INBOX", searchMsg{sha: "att", id: "att@x", subject: "Re: Angebot Küche", from: "Studio <info@kueche.example>", sent: "2024-01-07T10:00:00Z",
		data: store.IndexData{InReplyTo: "c@x", ReferenceIDs: []string{"a@x", "c@x"}, ThreadID: "a@x", To: "alice@example.com", HasAttachment: true, AttachmentNames: []string{"plan.pdf"}}})
	filters := []store.SearchFilter{
		{}, {Query: "Angebot"}, {Query: "kueche"}, {Scope: f.own("privat")}, {Scope: f.own("privat"), Folder: "Sent"},
		{From: "studio"}, {To: "alice"}, {Attachment: "plan"}, {HasAttachment: true},
		{After: date("2024-01-02"), Before: date("2024-01-05")}, {Thread: "a@x"},
	}
	for _, filter := range filters {
		if filter.Scope.Viewer == 0 {
			filter.Scope = storetest.Viewer(t, f.st, f.owner)
		}
		filter.Limit = 100
		plain, err := f.st.SearchMessages(f.ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		grouped, err := f.st.SearchThreads(f.ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for _, g := range grouped {
			sum += g.Count
			sub := filter
			sub.Thread = g.Thread
			members, err := f.st.SearchMessages(f.ctx, sub)
			if err != nil {
				t.Fatal(err)
			}
			if int64(len(members)) != g.Count || len(members) == 0 || members[0].SHA256 != g.SHA256 {
				t.Errorf("%+v: thread %s has count %d, expands to %d", filter, g.Thread, g.Count, len(members))
			}
		}
		if sum != int64(len(plain)) {
			t.Errorf("%+v: counts add up to %d, plain listing has %d", filter, sum, len(plain))
		}
	}
}

func TestSearchThreadsPaging(t *testing.T) {
	f := newSearchFixture(t)
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	// 30 threads of 1 to 3 messages, interleaved in time.
	for i := range 60 {
		th := fmt.Sprintf("t%02d@x", i%30)
		f.add("privat/INBOX", searchMsg{sha: fmt.Sprintf("m%02d", i), id: fmt.Sprintf("m%02d@x", i), subject: "s",
			sent: start.Add(time.Duration(i) * time.Hour).Format(time.RFC3339), data: thread(th, th)})
	}
	all, err := f.st.SearchThreads(f.ctx, store.SearchFilter{Scope: storetest.Viewer(t, f.st, f.owner), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var paged []store.MessageSummary
	filter := store.SearchFilter{Scope: storetest.Viewer(t, f.st, f.owner), Limit: 7}
	for range 20 {
		page, err := f.st.SearchThreads(f.ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		paged = append(paged, page...)
		if len(page) < filter.Limit {
			break
		}
		last := page[len(page)-1]
		filter.CursorAt, filter.CursorSHA = &last.SortAt, strings.TrimSpace(last.SHA256)
	}
	if len(all) != 30 || len(paged) != len(all) {
		t.Fatalf("%d threads, %d paged", len(all), len(paged))
	}
	for i := range all {
		if all[i].SHA256 != paged[i].SHA256 || all[i].Count != 2 {
			t.Errorf("row %d: %s (count %d), paged %s", i, all[i].SHA256, all[i].Count, paged[i].SHA256)
		}
	}
}

// sqlc has no fragments, so the filter predicate of the listings exists
// once per query and alias. The copies must stay equal.
func TestSearchFilterCopies(t *testing.T) {
	src, err := os.ReadFile("queries/search.sql")
	if err != nil {
		t.Fatal(err)
	}
	alias := regexp.MustCompile(`\b[mnt]\.`)
	var copies []string
	for _, part := range strings.Split(string(src), "-- filters:begin")[1:] {
		body, _, ok := strings.Cut(part, "-- filters:end")
		if !ok {
			t.Fatal("filters:begin without filters:end")
		}
		var lines []string
		for _, l := range strings.Split(body, "\n") {
			lines = append(lines, strings.TrimSpace(l))
		}
		copies = append(copies, alias.ReplaceAllString(strings.Join(lines, "\n"), "x."))
	}
	if len(copies) != 4 {
		t.Fatalf("found %d copies, want 4 (SearchMessages, SearchThreads twice, CountThreadMatches)", len(copies))
	}
	for i, c := range copies[1:] {
		if c != copies[0] {
			t.Errorf("copy %d differs from the first:\n%s\n---\n%s", i+2, c, copies[0])
		}
	}

	// The gone flag of each row (SearchMessages, SearchThreads) has the
	// gone filter's account scope: the same predicates on the gone (g) and
	// present (p) locations, so a row is flagged exactly when the filter
	// would list it (#389).
	scopeLines := func(block string) []string {
		var out []string
		for _, l := range strings.Split(block, "\n") {
			l = strings.TrimRight(strings.TrimSpace(l), ")")
			if !strings.HasPrefix(l, "JOIN ") && (strings.Contains(l, "account_id") || strings.Contains(l, ".kind") || strings.Contains(l, ".owner_id")) {
				out = append(out, l)
			}
		}
		return out
	}
	_, filter, _ := strings.Cut(copies[0], "AND (NOT sqlc.arg(gone)::boolean")
	want := scopeLines(filter)
	// The account and the folder predicate (#393) of the gone and of the
	// present locations.
	if len(want) != 4 {
		t.Fatalf("gone filter scope %q, want four predicates", want)
	}
	flags := 0
	for _, part := range strings.Split(string(src), "(EXISTS (\n")[1:] {
		flag, _, ok := strings.Cut(part, "AS gone")
		if !ok {
			continue
		}
		flags++
		if got := scopeLines(flag); !slices.Equal(got, want) {
			t.Errorf("gone flag %d scope %q, gone filter %q", flags, got, want)
		}
	}
	if flags != 2 {
		t.Fatalf("found %d gone flags, want 2 (SearchMessages, SearchThreads)", flags)
	}
}

// The grouped listing and the conversation use the thread index on 10,000
// messages in threads of 5.
func TestConversationPlans(t *testing.T) {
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
INSERT INTO messages (sha256, size, stored_path, subject, from_addr, sent_at, message_id, in_reply_to,
                      reference_ids, thread_id, index_version)
SELECT encode(sha256(i::text::bytea), 'hex'), 1000, 'x', 'Betreff ' || (i / 5), 'sender@example.com',
       timestamptz '2020-01-01' + i * interval '1 hour', 'm' || i || '@x',
       CASE WHEN i % 5 <> 0 THEN 'm' || (i - 1) || '@x' END,
       CASE WHEN i % 5 <> 0 THEN ARRAY['m' || (i - i % 5) || '@x'] ELSE '{}' END,
       'm' || (i - i % 5) || '@x', 3
FROM generate_series(0, 9999) i;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid)
SELECT encode(sha256(i::text::bytea), 'hex'), (SELECT id FROM folders), 1, i FROM generate_series(0, 9999) i;
-- A second user with an empty account of their own, who has the first
-- user's account shared (#389).
INSERT INTO users (name, password_hash, group_id) SELECT 'reader', 'x', min(id) FROM customer_groups;
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
VALUES ('own', 'h', 993, 'tls', 'u', '\x00', (SELECT id FROM users WHERE name = 'reader'));
INSERT INTO folders (account_id, name, uidvalidity) SELECT id, 'INBOX', 1 FROM accounts WHERE name = 'own';
INSERT INTO account_shares (account_id, user_id)
SELECT a.id, u.id FROM accounts a, users u WHERE a.name = 'a' AND u.name = 'reader';
ANALYZE;`
	if _, err := conn.Exec(ctx, legacySeed(seed)); err != nil {
		t.Fatal(err)
	}
	var owner, reader int64
	if err := conn.QueryRow(ctx, `SELECT id FROM users WHERE name = 'plan'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `SELECT id FROM users WHERE name = 'reader'`).Scan(&reader); err != nil {
		t.Fatal(err)
	}
	// Every case runs with the owner's scope and with the reader's.
	scopes := map[string]store.Scope{"owner": storetest.Viewer(t, st, owner), "shared user": storetest.Viewer(t, st, reader)}
	if len(scopes["owner"].Accounts) != 1 || len(scopes["shared user"].Accounts) != 2 || !scopes["shared user"].HasShared() {
		t.Fatalf("scopes %+v", scopes)
	}
	sha := fmt.Sprintf("%x", sha256.Sum256([]byte("4242")))
	msgID, inReplyTo := "m4242@x", "m4241@x"
	explain := func(t *testing.T, record func(q *db.Queries) error) string {
		t.Helper()
		return explainPlan(t, ctx, conn, record)
	}
	// A scope restricted to the folder and a period (#393), as an auditor's.
	var folder int64
	if err := conn.QueryRow(ctx, `SELECT f.id FROM folders f JOIN accounts a ON a.id = f.account_id WHERE a.name = 'a'`).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	from, until := time.Date(2020, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2020, 6, 1, 0, 0, 0, 0, time.UTC)
	shared := scopes["shared user"].Shared()
	scopes["restricted"] = shared.Restrict(map[int64][]int64{shared.Accounts[0].ID: {folder}}, &from, &until)
	for scopeName, sc := range scopes {
		ids := store.ScopeIDs(sc)
		all, folderAccounts, folders := store.ScopeFolderParams(sc)
		after, before := sc.Period()
		cases := map[string]func(q *db.Queries) error{
			"grouped list": func(q *db.Queries) error {
				_, err := q.SearchThreads(ctx, db.SearchThreadsParams{
					Accounts: ids, EnvelopeAccounts: store.ScopeEnvelopeIDs(sc), RowLimit: 51,
					ScopeAllFolderAccounts: all, ScopeFolderAccounts: folderAccounts, ScopeFolders: folders, After: after, Before: before,
				})
				return err
			},
			// Message 4242's keys as GetConversation passes them, with the
			// tags of two content keys (#22).
			"conversation": func(q *db.Queries) error {
				_, err := q.ListConversation(ctx, db.ListConversationParams{
					Accounts: ids, Sha256: sha, RowLimit: store.MaxConversation,
					ThreadKeys: []string{"m4240@x", strings.Repeat("a", 32), strings.Repeat("b", 32)},
					MessageID:  &msgID, InReplyTo: &inReplyTo,
					MessageIDTags: []string{strings.Repeat("c", 32), strings.Repeat("d", 32)}, InReplyToTags: []string{strings.Repeat("e", 32), strings.Repeat("f", 32)},
					ScopeAllFolderAccounts: all, ScopeFolderAccounts: folderAccounts, ScopeFolders: folders, ScopeAfter: after, ScopeBefore: before,
				})
				return err
			},
		}
		for name, record := range cases {
			t.Run(scopeName+"/"+name, func(t *testing.T) {
				plan := explain(t, record)
				if !strings.Contains(plan, "messages_thread_idx") {
					t.Errorf("plan does not use messages_thread_idx:\n%s", plan)
				}
				if strings.Contains(plan, "Seq Scan on messages") || strings.Contains(plan, "Seq Scan on message_locations") {
					t.Errorf("plan reads every message or location:\n%s", plan)
				}
			})
		}
	}
}

// shareOnlyFolders is the number of folders of the shared account in
// TestShareOnlyLocationsPlan.
const shareOnlyFolders = 30

// explainPlan returns the plan of the one query record sends.
func explainPlan(t *testing.T, ctx context.Context, conn *pgx.Conn, record func(q *db.Queries) error) string {
	t.Helper()
	var rec explainer
	if err := record(db.New(&rec)); !errors.Is(err, errRecorded) {
		t.Fatalf("record: %v", err)
	}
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

// Which rows of a page the reader sees only through the share: driven by
// the page's hashes, not by the shared account's locations. The shared
// account has many folders, as a real mailbox has: with one folder the
// planner may legitimately look each hash up by (folder, hash), which is
// cheaper on a vacuumed table. The table is vacuumed, as autovacuum leaves
// it, so the state does not depend on whether autovacuum has run yet (#151).
func TestShareOnlyLocationsPlan(t *testing.T) {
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
INSERT INTO folders (account_id, name, uidvalidity)
SELECT id, CASE WHEN i = 0 THEN 'INBOX' ELSE 'Folder ' || i END, 1 FROM accounts, generate_series(0, ` + strconv.Itoa(shareOnlyFolders-1) + `) i;
INSERT INTO messages (sha256, size, stored_path, subject, from_addr, sent_at, message_id, index_version)
SELECT encode(sha256(i::text::bytea), 'hex'), 1000, 'x', 'Betreff', 'sender@example.com',
       timestamptz '2020-01-01' + i * interval '1 hour', 'm' || i || '@x', 3
FROM generate_series(0, 9999) i;
INSERT INTO message_locations (message_sha256, folder_id, uidvalidity, uid)
SELECT encode(sha256(i::text::bytea), 'hex'), (SELECT id FROM folders WHERE name = 'INBOX'), 1, i FROM generate_series(0, 9999) i;
INSERT INTO users (name, password_hash, group_id) SELECT 'reader', 'x', min(id) FROM customer_groups;
INSERT INTO accounts (name, host, port, tls_mode, username, password_enc, owner_id)
VALUES ('own', 'h', 993, 'tls', 'u', '\x00', (SELECT id FROM users WHERE name = 'reader'));
INSERT INTO folders (account_id, name, uidvalidity) SELECT id, 'INBOX', 1 FROM accounts WHERE name = 'own';
INSERT INTO account_shares (account_id, user_id)
SELECT a.id, u.id FROM accounts a, users u WHERE a.name = 'a' AND u.name = 'reader';
ANALYZE;`
	if _, err := conn.Exec(ctx, legacySeed(seed)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "VACUUM ANALYZE"); err != nil {
		t.Fatal(err)
	}
	var reader int64
	if err := conn.QueryRow(ctx, `SELECT id FROM users WHERE name = 'reader'`).Scan(&reader); err != nil {
		t.Fatal(err)
	}
	sc := storetest.Viewer(t, st, reader)
	if len(sc.Accounts) != 2 || !sc.HasShared() {
		t.Fatalf("scope %+v", sc)
	}
	// A page of a listing: the hashes ListShareOnlyLocations gets.
	var page []string
	for i := range 200 {
		page = append(page, fmt.Sprintf("%x", sha256.Sum256([]byte(strconv.Itoa(4000+i)))))
	}
	all, folderAccounts, folders := store.ScopeFolderParams(sc.Shared())
	plan := explainPlan(t, ctx, conn, func(q *db.Queries) error {
		_, err := q.ListShareOnlyLocations(ctx, db.ListShareOnlyLocationsParams{
			Shas: page, SharedAccounts: store.ScopeIDs(sc.Shared()), OwnAccounts: store.ScopeIDs(sc.Own()),
			ScopeAllFolderAccounts: all, ScopeFolderAccounts: folderAccounts, ScopeFolders: folders,
		})
		return err
	})
	if !strings.Contains(plan, "message_locations_sha_idx") {
		t.Errorf("plan does not use message_locations_sha_idx:\n%s", plan)
	}
	if strings.Contains(plan, "Seq Scan on messages") || strings.Contains(plan, "Seq Scan on message_locations") {
		t.Errorf("plan reads every message or location:\n%s", plan)
	}
}
