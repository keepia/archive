package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/db"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// holdFixture is one plaintext import account with one folder, for the
// hold matching tests of pklnx/archivum#95.
type holdFixture struct {
	ctx context.Context
	st  *store.Store
	url string
	acc *store.Account
	fo  *store.Folder
	sid int64
}

func newHoldFixture(t *testing.T) *holdFixture {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	ctx := context.Background()
	u, err := st.CreateUser(ctx, "owner", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	a := &store.Account{Kind: store.KindImport, Name: "mail", OwnerID: &u.ID}
	if err := st.CreateAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	fo, err := st.GetOrCreateFolder(ctx, a.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ResetFolder(ctx, fo.ID, 1); err != nil {
		t.Fatal(err)
	}
	sid, err := st.AccountStoreID(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	return &holdFixture{ctx: ctx, st: st, url: url, acc: a, fo: fo, sid: sid}
}

// holdMsg is a message with the given hash number, subject and body.
func holdMsg(i int, subject, body string) store.MessageMeta {
	return store.MessageMeta{
		SHA256: fmt.Sprintf("%064x", i), Size: 100, StoredPath: fmt.Sprintf("p%d", i),
		MessageID: fmt.Sprintf("<%d@hold.example>", i), Subject: subject,
		From: fmt.Sprintf("sender%d@firma.example", i), BodyText: body,
	}
}

// save stores the messages in one batch (one transaction, so the rows
// without SentAt share created_at and so sort_at).
func (f *holdFixture) save(t *testing.T, metas ...store.MessageMeta) {
	t.Helper()
	locs := make([]store.Location, len(metas))
	for i := range metas {
		locs[i] = store.Location{FolderID: f.fo.ID, UIDValidity: 1, UID: uint32(i + 1)} //nolint:gosec // small
	}
	if _, err := f.st.SaveBatch(f.ctx, f.fo.ID, uint32(len(metas)), metas, locs); err != nil { //nolint:gosec // small
		t.Fatal(err)
	}
}

// hold adds an account hold with the query and matches it through st,
// returning what MatchLegalHold added and the held hashes, sorted.
func (f *holdFixture) hold(t *testing.T, st *store.Store, name, query string) (int64, int64, []string) {
	t.Helper()
	id, err := f.st.AddLegalHold(f.ctx, store.NewLegalHold{Name: name, Reason: "r", AccountID: &f.acc.ID, Filter: &store.HoldFilter{Query: query}})
	if err != nil {
		t.Fatal(err)
	}
	added, err := st.MatchLegalHold(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return id, added, f.held(t, id)
}

func (f *holdFixture) held(t *testing.T, id int64) []string {
	t.Helper()
	rows, err := connect(t, f.url).Query(f.ctx, `SELECT message_sha256::text FROM legal_hold_messages WHERE hold_id = $1`, id)
	if err != nil {
		t.Fatal(err)
	}
	shas, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for i := range shas {
		shas[i] = strings.TrimSpace(shas[i])
	}
	slices.Sort(shas)
	return shas
}

// TestSearchNoSummaryPlan: with no_summary the plan of SearchMessages
// computes no snippet (ts_headline), no text_match (the @@ of its query
// arm) and fetches no sealed_body; without it, it does all three, which is
// the control that the check sees them. Only the Output lines count: the
// Filter lines keep their @@. Counter-proofs: drop the no_summary branch
// of the snippet CASE, the text_match guard, or "AND NOT no_summary" in
// sealed_body (queries/search.sql, then make generate): each puts
// ts_headline, @@ or sealed_body back into the true plan's Output.
func TestSearchNoSummaryPlan(t *testing.T) {
	f := newHoldFixture(t)
	conn := connect(t, f.url)
	query, pattern := "Zahlungsziel", "%Zahlungsziel%"
	output := func(noSummary bool) string {
		t.Helper()
		p := db.SearchMessagesParams{
			Query: &query, Pattern: &pattern, AttShas: []string{}, NoSummary: noSummary,
			Accounts: []int64{f.acc.ID}, EnvelopeAccounts: []int64{}, ScopeAllFolderAccounts: []int64{f.acc.ID},
			ScopeFolderAccounts: []int64{}, ScopeFolders: []int64{}, RowLimit: 51,
		}
		var rec explainer
		if _, err := db.New(&rec).SearchMessages(f.ctx, p); !errors.Is(err, errRecorded) {
			t.Fatalf("record: %v", err)
		}
		rows, err := conn.Query(f.ctx, "EXPLAIN (VERBOSE) "+rec.sql, rec.args...)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, l := range lines {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "Output:") {
				out = append(out, l)
			}
		}
		return strings.Join(out, "\n")
	}
	terms := []string{"ts_headline", "@@", "sealed_body"}
	with := output(false)
	for _, term := range terms {
		if !strings.Contains(with, term) {
			t.Errorf("without no_summary, the Output lines lack %q:\n%s", term, with)
		}
	}
	without := output(true)
	for _, term := range terms {
		if strings.Contains(without, term) {
			t.Errorf("with no_summary, the Output lines contain %q:\n%s", term, without)
		}
	}
}

// TestHoldMatchSendsNoSnippetQueries: hold matching holds the same rows
// (A by its body, B by its attachment text only) and sends no snippet
// statement: no AttachmentSnippets and no Headlines. The hook sees the
// hold's SearchMessages and AttachmentMatches (the control). Regression
// proof and counter-proof: the base matchHold (s.SearchMessages without
// noSummary) sends AttachmentSnippets for B, whose text_match is false.
// The Headlines check is a guard only: this plaintext fixture has no
// sealed row that could send it. Every SearchMessages the hold sends
// carries no_summary = true (its second argument, $2): counter-proofs,
// drop sf.noSummary = true in matchHold, or NoSummary: f.noSummary in
// searchParams, and the hold's statements carry false.
func TestHoldMatchSendsNoSnippetQueries(t *testing.T) {
	f := newHoldFixture(t)
	a := holdMsg(1, "Mahnung", "Dies ist eine Zahlungserinnerung zu Ihrer Rechnung")
	b := holdMsg(2, "Unterlagen", "Siehe Anhang")
	b.AttachmentNames, b.HasAttachment = []string{"brief.pdf"}, true
	f.save(t, a, b)
	k := store.MessageKey{Store: f.sid, SHA256: b.SHA256}
	needed, err := f.st.AttachmentTextNeeded(f.ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.SaveAttachmentTexts(f.ctx, k, []store.AttachmentText{{Part: 1, Filename: "brief.pdf", Status: "ok",
		Text: "Zahlungserinnerung Kundennummer"}}, needed, 0); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var sent []string
	var noSummary []any // the no_summary argument of each SearchMessages
	traced, err := store.Open(f.ctx, f.url, store.WithQueryStartArgsHook(func(sql string, args []any) {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, sql)
		if strings.Contains(sql, "-- name: SearchMessages ") && len(args) > 1 {
			noSummary = append(noSummary, args[1])
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)

	for _, c := range []struct {
		query string
		want  []string
	}{
		{"Zahlungserinnerung", []string{a.SHA256, b.SHA256}},
		{"Kundennummer", []string{b.SHA256}},
	} {
		id, added, held := f.hold(t, traced, "h-"+c.query, c.query)
		if !slices.Equal(held, c.want) || added != int64(len(c.want)) {
			t.Errorf("%s: added %d, held %v, want %v", c.query, added, held, c.want)
		}
		if n, err := f.st.LegalHoldMatched(f.ctx, id); err != nil || n != int64(len(c.want)) {
			t.Errorf("%s: LegalHoldMatched = %d, %v", c.query, n, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	has := func(name string) bool {
		return slices.ContainsFunc(sent, func(sql string) bool { return strings.Contains(sql, "-- name: "+name+" ") })
	}
	for _, name := range []string{"SearchMessages", "AttachmentMatches"} {
		if !has(name) {
			t.Errorf("the hook saw no %s", name)
		}
	}
	for _, name := range []string{"AttachmentSnippets", "Headlines"} {
		if has(name) {
			t.Errorf("hold matching sent %s", name)
		}
	}
	if len(noSummary) == 0 {
		t.Error("the hook saw no SearchMessages arguments")
	}
	for i, v := range noSummary {
		if v != true {
			t.Errorf("SearchMessages %d: no_summary = %v, want true", i, v)
		}
	}
}

// TestHoldMatchPages: at two rows a page, a hold pages through seven
// matches, five of them with the same sort_at (no SentAt, so created_at of
// one batch), where the cursor's hash breaks the tie, and holds exactly
// those seven; matching again adds nothing. Counter-proofs: in holdPage,
// take SortAt from r.SentAt (the rows that end pages 1 and 2 have none, so
// the cursor becomes the zero time after page 1: 2 rows held); in
// matchHold, end the loop on len(page) <= holdMatchPage (2 rows held).
func TestHoldMatchPages(t *testing.T) {
	restore := store.SetHoldMatchPage(2)
	t.Cleanup(restore)
	f := newHoldFixture(t)
	var metas []store.MessageMeta
	var want []string
	for i := 1; i <= 7; i++ {
		m := holdMsg(i, fmt.Sprintf("Brief %d", i), "Eine Lieferscheinnummer steht hier")
		if i > 5 {
			// Older than the rows without SentAt: the last page.
			s := time.Date(2020, 1, i, 0, 0, 0, 0, time.UTC)
			m.SentAt = &s
		}
		metas = append(metas, m)
		want = append(want, m.SHA256)
	}
	metas = append(metas, holdMsg(8, "Anderes", "Nichts davon"))
	f.save(t, metas...)
	slices.Sort(want)

	id, added, held := f.hold(t, f.st, "pages", "Lieferscheinnummer")
	if added != 7 || !slices.Equal(held, want) {
		t.Fatalf("added %d, held %v, want %v", added, held, want)
	}
	again, err := f.st.MatchLegalHold(f.ctx, id)
	if err != nil || again != 0 {
		t.Errorf("matching again added %d, %v", again, err)
	}
}
