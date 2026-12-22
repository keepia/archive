package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Access by address (pklnx/archivum#128, part 2). The world of plan
// section 7: group G1 with the owner o (journal J, plaintext; journal K,
// content encryption on; import account mine), the readers alice, ann
// (alice's entries and an own empty account), bob, carol and dave, the
// admin root and the auditor aud; group G2 with zed.
type addrWorld struct {
	st   *store.Store
	url  string
	c    *pgx.Conn
	keys *contentcrypt.Keys
	ctx  context.Context

	g1, g2                                          *store.Group
	o, alice, ann, bob, carol, dave, zed, root, aud *store.User
	j, k, mine, annAcc                              *store.Account
	// sha names the messages: m1 … m9, b1 … b4.
	sha map[string]string
	n   int
}

func day(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func newAddrWorld(t *testing.T) *addrWorld {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	w := &addrWorld{st: st, url: url, c: connect(t, url), keys: storetest.ContentKeys(t), ctx: context.Background(), sha: map[string]string{}}
	st.SetContentKeys(w.keys)
	var err error
	if w.g1, err = st.CreateGroupWith(w.ctx, "G1", false); err != nil {
		t.Fatal(err)
	}
	if w.g2, err = st.CreateGroupWith(w.ctx, "G2", false); err != nil {
		t.Fatal(err)
	}
	user := func(name string, g *store.Group, admin, auditor bool) *store.User {
		u, err := st.CreateUserInGroup(w.ctx, store.NewUser{Name: name, PasswordHash: "h", GroupID: g.ID, Admin: admin, Auditor: auditor})
		if err != nil {
			t.Fatalf("user %s: %v", name, err)
		}
		return u
	}
	w.root = user("root", w.g1, true, false)
	w.o = user("o", w.g1, false, false)
	w.alice = user("alice", w.g1, false, false)
	w.ann = user("ann", w.g1, false, false)
	w.bob = user("bob", w.g1, false, false)
	w.carol = user("carol", w.g1, false, false)
	w.dave = user("dave", w.g1, false, false)
	w.aud = user("aud", w.g1, false, true)
	w.zed = user("zed", w.g2, false, false)
	smtp := func(name string) *store.Account {
		a := &store.Account{Name: name, Enabled: true, OwnerID: &w.o.ID}
		if err := st.CreateSMTPAccount(w.ctx, a, []string{name + "@archive.test"}); err != nil {
			t.Fatal(err)
		}
		return a
	}
	w.j, w.k = smtp("j"), smtp("k")
	storetest.SetContentState(t, url, w.k.ID, store.ContentOn)
	w.mine = &store.Account{Kind: store.KindImport, Name: "mine", OwnerID: &w.o.ID}
	w.annAcc = &store.Account{Kind: store.KindImport, Name: "ann-imap", OwnerID: &w.ann.ID}
	for _, a := range []*store.Account{w.mine, w.annAcc} {
		if err := st.CreateAccount(w.ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// msg is a message of the world: its envelope and headers.
type msg struct {
	name, from string
	rcpt       []string
	received   string // RFC 3339
	sent       string // the Date header; received if empty
	to         string // the To header
	body       string
	attachment string // the text of an attachment, if any
	messageID  string
	inReplyTo  string
	thread     string
}

func (w *addrWorld) meta(m msg) store.MessageMeta {
	w.n++
	sent := day(m.received)
	if m.sent != "" {
		sent = day(m.sent)
	}
	meta := store.MessageMeta{
		SHA256: fmt.Sprintf("ad%062x", w.n), Size: 100, StoredPath: fmt.Sprintf("p%d", w.n), SentAt: &sent,
		MessageID: m.messageID, Subject: "subject " + m.name, From: m.from,
		IndexData: store.IndexData{BodyText: "body " + m.name + " " + m.body, To: m.to, InReplyTo: m.inReplyTo, ThreadID: m.thread, ReferenceIDs: []string{}},
	}
	if m.inReplyTo != "" {
		meta.ReferenceIDs = []string{m.inReplyTo}
	}
	if m.attachment != "" {
		meta.HasAttachment = true
		meta.AttachmentNames = []string{"file.pdf"}
	}
	w.sha[m.name] = meta.SHA256
	return meta
}

// receive delivers m into the smtp account a.
func (w *addrWorld) receive(t *testing.T, a *store.Account, m msg) {
	t.Helper()
	meta := w.meta(m)
	env := store.Envelope{MailFrom: m.from, RcptTo: m.rcpt, ReceivedAt: day(m.received), HELO: "mx.example.com"}
	if _, err := w.st.ReceiveMessage(w.ctx, a.ID, meta, env, func() bool { return true }); err != nil {
		t.Fatalf("receive %s: %v", m.name, err)
	}
	if m.attachment != "" {
		w.attachment(t, meta.SHA256, m.attachment)
	}
}

func (w *addrWorld) attachment(t *testing.T, sha, text string) {
	t.Helper()
	k := storetest.KeyOf(t, w.st, sha)
	needed, err := w.st.AttachmentTextNeeded(w.ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := w.st.SaveAttachmentTexts(w.ctx, k, []store.AttachmentText{{Part: 1, Filename: "file.pdf", Status: "ok", Text: text}}, needed, 0)
	if err != nil || !saved.Stored {
		t.Fatalf("attachment of %s: %v, %v", sha, saved.Stored, err)
	}
}

// fill stores m in a fill folder of a, without an envelope.
func (w *addrWorld) fill(t *testing.T, a *store.Account, folder string, m msg) {
	t.Helper()
	fo, err := w.st.GetOrCreateFolder(w.ctx, a.ID, folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.st.ResetFolder(w.ctx, fo.ID, 1); err != nil {
		t.Fatal(err)
	}
	meta := w.meta(m)
	if _, err := w.st.SaveBatch(w.ctx, fo.ID, 2, []store.MessageMeta{meta}, []store.Location{{FolderID: fo.ID, UIDValidity: 1, UID: 1}}); err != nil {
		t.Fatal(err)
	}
}

// grant adds an entry as the owner o.
func (w *addrWorld) grant(t *testing.T, a *store.Account, u *store.User, address, from, until string) store.AddressAccess {
	t.Helper()
	e, err := w.st.AddAddressAccess(w.ctx, w.ref(t, a), u.ID, address, from, until)
	if err != nil {
		t.Fatalf("grant %s to %s: %v", address, u.Name, err)
	}
	return e
}

// ref is the current reference of an account.
func (w *addrWorld) ref(t *testing.T, a *store.Account) store.AccountRef {
	t.Helper()
	got, err := w.st.GetAccount(w.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got.Ref()
}

// seed delivers the messages and entries of plan section 7.
func (w *addrWorld) seed(t *testing.T) {
	t.Helper()
	w.receive(t, w.j, msg{name: "m1", from: "alice@ex.com", rcpt: []string{"bob@ex.com"}, received: "2026-02-01T10:00:00Z",
		to: "bob@ex.com", attachment: "quartz offer", messageID: "m1@ex.com", thread: "m1@ex.com"})
	w.receive(t, w.j, msg{name: "m2", from: "ext@other.example", rcpt: []string{"carol@ex.com", "alice@ex.com"}, received: "2026-03-01T10:00:00Z",
		to: "carol@ex.com"})
	w.receive(t, w.j, msg{name: "m3", from: "ext@other.example", rcpt: []string{"info@ex.com"}, received: "2026-04-01T10:00:00Z",
		to: "info@ex.com", body: "quartz", attachment: "quartz price list"})
	w.receive(t, w.j, msg{name: "m4", from: "ext@other.example", rcpt: []string{"ALICE@EX.COM"}, received: "2026-05-01T10:00:00Z"})
	w.receive(t, w.j, msg{name: "m5", from: "ext@other.example", rcpt: []string{"alice+news@ex.com"}, received: "2026-05-02T10:00:00Z"})
	w.fill(t, w.j, "alice@ex.com/INBOX", msg{name: "m6", from: "ext@other.example", received: "2026-05-03T10:00:00Z", to: "alice@ex.com"})
	w.receive(t, w.k, msg{name: "m7", from: "ext@other.example", rcpt: []string{"alice@ex.com"}, received: "2026-05-04T10:00:00Z"})
	w.receive(t, w.j, msg{name: "m8", from: "ext@other.example", rcpt: []string{"bob@ex.com"}, received: "2026-04-02T10:00:00Z", sent: "2025-01-01T10:00:00Z"})
	w.receive(t, w.j, msg{name: "m9", from: "ext@other.example", rcpt: []string{"bob@ex.com"}, received: "2026-02-02T10:00:00Z",
		messageID: "m9@ex.com", inReplyTo: "m1@ex.com", thread: "m1@ex.com"})
	w.receive(t, w.j, msg{name: "b1", from: "ext@other.example", rcpt: []string{"info@ex.com"}, received: "2026-03-14T23:59:59Z"})
	w.receive(t, w.j, msg{name: "b2", from: "ext@other.example", rcpt: []string{"info@ex.com"}, received: "2026-03-15T00:00:00Z"})
	w.receive(t, w.j, msg{name: "b3", from: "ext@other.example", rcpt: []string{"bob@ex.com"}, received: "2026-02-28T23:59:59Z"})
	w.receive(t, w.j, msg{name: "b4", from: "ext@other.example", rcpt: []string{"bob@ex.com"}, received: "2026-03-01T00:00:00Z"})

	for _, u := range []*store.User{w.alice, w.ann} {
		w.grant(t, w.j, u, "alice@ex.com", "2026-01-01", "")
		w.grant(t, w.k, u, "alice@ex.com", "2026-01-01", "")
	}
	w.grant(t, w.j, w.bob, "bob@ex.com", "2026-03-01", "")
	w.grant(t, w.j, w.carol, "info@ex.com", "2026-01-01", "2026-03-14")
	w.grant(t, w.j, w.dave, "info@ex.com", "2026-03-15", "")
}

func (w *addrWorld) scope(t *testing.T, u *store.User) store.Scope {
	t.Helper()
	sc, err := w.st.ViewerScope(w.ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

// names maps hashes back to the world's message names, sorted.
func (w *addrWorld) names(shas []string) []string {
	out := []string{}
	for _, s := range shas {
		for n, h := range w.sha {
			if h == strings.TrimRight(s, " ") {
				out = append(out, n)
			}
		}
	}
	slices.Sort(out)
	return out
}

// visible returns which of the named messages u can open (detail lookups).
func (w *addrWorld) visible(t *testing.T, u *store.User, names ...string) []string {
	t.Helper()
	sc := w.scope(t, u)
	out := []string{}
	for _, n := range names {
		_, err := w.st.GetMessageDetail(w.ctx, sc, w.sha[n])
		switch {
		case err == nil:
			out = append(out, n)
		case !errors.Is(err, store.ErrNotFound):
			t.Fatalf("detail %s for %s: %v", n, u.Name, err)
		}
	}
	slices.Sort(out)
	return out
}

var allMessages = []string{"m1", "m2", "m3", "m4", "m5", "m6", "m7", "m8", "m9", "b1", "b2", "b3", "b4"}

// TestAddressScopeExact: alice sees m1 (sender), m2 (Bcc only), m4 (case),
// m7 (sealed, in K); not m3 (info@), m5 (+ part), m6 (fill, no envelope;
// its header names alice), m8, m9 (bob's). bob never sees alice-only mail
// (m2, m4). Counter-proofs: drop the MAIL FROM from EnvelopeAddressKeys:
// m1 missing; drop the recipients from it: m2 missing; strip the + part
// in NormalizeAddress: m5 present; load every reader's entries in
// ListUserAddressAccess (no "x.user_id = user_id"): bob sees m2 and m4.
func TestAddressScopeExact(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	if got, want := w.visible(t, w.alice, allMessages...), []string{"m1", "m2", "m4", "m7"}; !slices.Equal(got, want) {
		t.Errorf("alice sees %v, want %v", got, want)
	}
	if got := w.visible(t, w.bob, "m2", "m4"); len(got) != 0 {
		t.Errorf("bob sees alice-only mail %v", got)
	}
}

// TestAddressPeriod: bob sees m8 (received in his period despite its old
// Date) but not m1 (received before his first day); carol does not see m3
// (after her last day), dave does. Counter-proofs: remove
// "e.received_at >= g.valid_from" from scope_address_granted: bob sees m1;
// remove the valid_until check: carol sees m3; compare sort_at instead of
// received_at: bob misses m8.
func TestAddressPeriod(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	if got, want := w.visible(t, w.bob, "m1", "m8"), []string{"m8"}; !slices.Equal(got, want) {
		t.Errorf("bob sees %v, want %v", got, want)
	}
	if got := w.visible(t, w.carol, "m3"); len(got) != 0 {
		t.Errorf("carol sees %v after her last day", got)
	}
	if got, want := w.visible(t, w.dave, "m3"), []string{"m3"}; !slices.Equal(got, want) {
		t.Errorf("dave sees %v, want %v", got, want)
	}
}

// TestAddressPeriodBoundary: carol (until 2026-03-14) sees b1
// (23:59:59Z on her last day), not b2 (00:00Z the next day); dave (from
// 2026-03-15) the reverse; bob (from 2026-03-01) b4, not b3. An entry
// with from = until = 2026-03-14 covers exactly that day. The parsers
// refuse instants, short forms and until before from. Counter-proofs:
// load until_at without "+ 1" in ListUserAddressAccess: carol misses b1;
// "e.received_at <= g.valid_until" in scope_address_granted: carol sees
// b2; turn the days into instants in Europe/Berlin instead of UTC: b1
// and b2 move to the other reader.
func TestAddressPeriodBoundary(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	for _, c := range []struct {
		u    *store.User
		want []string
	}{{w.carol, []string{"b1"}}, {w.dave, []string{"b2"}}, {w.bob, []string{"b4"}}} {
		if got := w.visible(t, c.u, "b1", "b2", "b3", "b4"); !slices.Equal(got, c.want) {
			t.Errorf("%s sees %v, want %v", c.u.Name, got, c.want)
		}
	}
	// One day: a reader of info@ on 2026-03-14 only.
	w.grant(t, w.j, w.ann, "info@ex.com", "2026-03-14", "2026-03-14")
	if got, want := w.visible(t, w.ann, "b1", "b2", "m3"), []string{"b1"}; !slices.Equal(got, want) {
		t.Errorf("one day: %v, want %v", got, want)
	}
	for _, bad := range [][2]string{{"2026-03-01T00:00:00Z", ""}, {"2026-3-1", ""}, {"2026-02-30", ""}, {"2026-03-02", "2026-03-01"}, {"", ""}, {"2026-03-01", "2026-03-01T00:00:00Z"}} {
		if _, _, err := store.ParseAccessPeriod(bad[0], bad[1]); err == nil {
			t.Errorf("period %q accepted", bad)
		}
		if _, err := w.st.AddAddressAccess(w.ctx, w.ref(t, w.j), w.bob.ID, "x@ex.com", bad[0], bad[1]); err == nil {
			t.Errorf("entry with period %q accepted", bad)
		}
	}
}

// pathRun records the path of each search of a scope with address
// accounts (SetAddressPathHook).
type pathRun struct{ paths []bool }

func (p *pathRun) hook(narrowed bool) { p.paths = append(p.paths, narrowed) }

// TestAddressSearchPaths (plan section 7, B1): SearchMessages,
// SearchThreads and CountThreadMatches give the same visible sets on
// every path: alice (only address accounts: narrowed), ann (the same
// entries and an own account: walk) and alice with SetMaxAddressMatches(1)
// (over the limit: walk). Variants and their expected sets: no filter
// {m1,m2,m4,m7}; quartz {m1}; account o/j {m1,m2,m4} (ann's scope then
// holds only address accounts too: narrowed); has:attachment {m1}; pages
// of one. Grouped, m1's thread shows m1 with a count of 1 although the
// invisible m9 is newer.
//
// Counter-proofs: replace the address arm of the main location filter of
// SearchMessages by "f.account_id = ANY (scope_address_accounts)": ann and
// over-limit alice see m3 (narrowed alice does not; hence all three
// paths); the same in SearchThreads' main filter, and in its newer-match
// check (n): m1's thread is listed with m9 (or a count of 2); the same in
// CountThreadMatches: the count is 2; make addressNarrow ignore
// maxAddressMatches: over-limit alice reports narrowed and the path check
// fails.
func TestAddressSearchPaths(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	run := &pathRun{}
	defer store.SetAddressPathHook(run.hook)()

	type variant struct {
		name   string
		filter func(store.Scope) store.SearchFilter
		want   []string
		// annNarrowed: ann's scope narrowed by the variant holds only
		// address accounts, so she takes the narrowed path.
		annNarrowed bool
	}
	variants := []variant{
		{"none", func(sc store.Scope) store.SearchFilter { return store.SearchFilter{Scope: sc} }, []string{"m1", "m2", "m4", "m7"}, false},
		{"quartz", func(sc store.Scope) store.SearchFilter { return store.SearchFilter{Scope: sc, Query: "quartz"} }, []string{"m1"}, false},
		{"account", func(sc store.Scope) store.SearchFilter { return store.SearchFilter{Scope: sc.Named("o/j")} }, []string{"m1", "m2", "m4"}, true},
		{"has:attachment", func(sc store.Scope) store.SearchFilter { return store.SearchFilter{Scope: sc, HasAttachment: true} }, []string{"m1"}, false},
	}
	readers := []struct {
		name     string
		u        *store.User
		narrowed bool
		limit    int
	}{{"alice", w.alice, true, 0}, {"ann", w.ann, false, 0}, {"alice over the limit", w.alice, false, 1}}
	for _, r := range readers {
		if r.limit > 0 {
			restore := store.SetMaxAddressMatches(r.limit)
			defer restore()
		}
		sc := w.scope(t, r.u)
		for _, v := range variants {
			wantPath := r.narrowed || v.annNarrowed && r.limit == 0
			for _, pageSize := range []int{100, 1} {
				f := v.filter(sc)
				run.paths = nil
				got := w.searchAll(t, f, pageSize, false)
				if !slices.Equal(got, v.want) {
					t.Errorf("%s, %s, pages of %d, messages: %v, want %v", r.name, v.name, pageSize, got, v.want)
				}
				w.checkPaths(t, run, wantPath, r.name+", "+v.name+", messages")
				run.paths = nil
				got = w.searchAll(t, f, pageSize, true)
				if !slices.Equal(got, w.threadsOf(v.want)) {
					t.Errorf("%s, %s, pages of %d, threads: %v, want %v", r.name, v.name, pageSize, got, w.threadsOf(v.want))
				}
				w.checkPaths(t, run, wantPath, r.name+", "+v.name+", threads")
			}
		}
		// m1's thread: listed once, as m1, with a count of 1.
		rows, err := w.st.SearchThreads(w.ctx, store.SearchFilter{Scope: sc, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.SHA256 == w.sha["m9"] {
				t.Errorf("%s: the invisible m9 stands for its thread", r.name)
			}
			if row.SHA256 == w.sha["m1"] && row.Count != 1 {
				t.Errorf("%s: m1's thread counts %d, want 1", r.name, row.Count)
			}
		}
		if r.limit > 0 {
			store.SetMaxAddressMatches(20000)
		}
	}
}

// threadsOf: every message of the world but m9 is alone in its thread, and
// m9 is never visible, so the thread rows are the messages themselves.
func (w *addrWorld) threadsOf(names []string) []string { return names }

// searchAll pages through a search with the given page size.
func (w *addrWorld) searchAll(t *testing.T, f store.SearchFilter, pageSize int, threads bool) []string {
	t.Helper()
	var shas []string
	f.Limit = pageSize
	for range 50 {
		var rows []store.MessageSummary
		var err error
		if threads {
			rows, err = w.st.SearchThreads(w.ctx, f)
		} else {
			rows, err = w.st.SearchMessages(w.ctx, f)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			shas = append(shas, r.SHA256)
		}
		if len(rows) < pageSize {
			return w.names(shas)
		}
		last := rows[len(rows)-1]
		f.CursorAt, f.CursorSHA = &last.SortAt, last.SHA256
	}
	t.Fatal("too many pages")
	return nil
}

func (w *addrWorld) checkPaths(t *testing.T, run *pathRun, narrowed bool, what string) {
	t.Helper()
	if len(run.paths) == 0 {
		t.Errorf("%s: no path reported", what)
	}
	for _, p := range run.paths {
		if p != narrowed {
			t.Errorf("%s: narrowed %v, want %v", what, p, narrowed)
		}
	}
}

// TestAddressAttachmentQueries: AttachmentMatches and AttachmentSnippets,
// called directly with alice's scope, find m1's attachment (quartz) and
// never m3's. Counter-proof: replace the address arm in attachments.sql
// (either query) by "f.account_id = ANY (scope_address_accounts)": m3 is
// found.
func TestAddressAttachmentQueries(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	matches, snippets, err := w.st.AttachmentQueriesForTest(w.ctx, w.scope(t, w.alice), "quartz", []string{w.sha["m1"], w.sha["m3"]})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.names(matches); !slices.Equal(got, []string{"m1"}) {
		t.Errorf("matches %v, want [m1]", got)
	}
	if got := w.names(snippets); !slices.Equal(got, []string{"m1"}) {
		t.Errorf("snippets %v, want [m1]", got)
	}
}

// TestAddressEveryReadPath: for alice, the conversation of m1 lists no m9
// and its total leaves it out; the folder counts list only JOURNAL on J
// (m1, m2, m4: 3; not m11, received before her first day) and K (m7: 1),
// without sync times, and no fill folder;
// ListShareOnlyLocations and AuditSubjects see m1, not m3. Counter-proofs:
// replace the address arm by "f.account_id = ANY (scope_address_accounts)"
// in ListConversation or CountConversation: m9 is listed or counted; in
// AddressFolderCounts drop scope_address_granted: J counts m11 too; in
// ListShareOnlyLocations or AuditSubjects: m3 appears.
func TestAddressEveryReadPath(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	// m11 names alice but arrived before her first day: the folder count
	// leaves it out although the GIN lookup finds it.
	w.receive(t, w.j, msg{name: "m11", from: "alice@ex.com", rcpt: []string{"x@partner.test"}, received: "2025-12-31T10:00:00Z"})
	sc := w.scope(t, w.alice)
	c, err := w.st.GetConversation(w.ctx, sc, w.sha["m1"])
	if err != nil {
		t.Fatal(err)
	}
	var members []string
	for _, m := range c.Messages {
		members = append(members, m.SHA256)
	}
	if got := w.names(members); !slices.Equal(got, []string{"m1"}) || c.Total != 1 {
		t.Errorf("conversation %v, total %d, want [m1] and 1", got, c.Total)
	}
	folders, err := w.st.ListAccountFolders(w.ctx, sc)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]string{}
	for _, a := range folders {
		for _, f := range a.Folders {
			counts[a.Name] += fmt.Sprintf("%s=%d ", f.Name, f.Messages)
			if f.LastSyncedAt != nil || f.LastReconciledAt != nil {
				t.Errorf("%s/%s has sync times", a.Name, f.Name)
			}
		}
	}
	if counts["j"] != "JOURNAL=3 " || counts["k"] != "JOURNAL=1 " || len(counts) != 2 {
		t.Errorf("folder counts %v", counts)
	}
	locs, err := w.st.ListShareOnlyLocations(w.ctx, sc, sc, []string{w.sha["m1"], w.sha["m3"]})
	if err != nil {
		t.Fatal(err)
	}
	if len(locs) != 1 || locs[0].SHA256 != w.sha["m1"] || locs[0].OwnerID != w.o.ID {
		t.Errorf("share-only locations %+v", locs)
	}
	subjects, err := w.st.AuditSubjectsForTest(w.ctx, w.alice.ID, []string{w.sha["m1"], w.sha["m3"]})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := subjects[w.sha["m1"]]; !ok || len(subjects) != 1 {
		t.Errorf("audit subjects %v", subjects)
	}
}

// TestAddressRepeatedDelivery: m10 arrives on 2026-03-14 for x@ex.com and
// again, with the same content, on 2026-03-20 for info@ex.com: one
// envelope, received 2026-03-14 (plan 2.3, documented). carol (until
// 2026-03-14) sees it, dave (from 2026-03-15) does not. Counter-proof:
// keep the later delivery's received_at on the merge: carol misses m10
// and dave sees it.
func TestAddressRepeatedDelivery(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	m := msg{name: "m10", from: "ext@other.example", rcpt: []string{"x@ex.com"}, received: "2026-03-14T10:00:00Z"}
	meta := w.meta(m)
	for _, d := range []struct{ rcpt, at string }{{"x@ex.com", "2026-03-14T10:00:00Z"}, {"info@ex.com", "2026-03-20T10:00:00Z"}} {
		env := store.Envelope{MailFrom: m.from, RcptTo: []string{d.rcpt}, ReceivedAt: day(d.at), HELO: "mx.example.com"}
		if _, err := w.st.ReceiveMessage(w.ctx, w.j.ID, meta, env, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	if got := w.visible(t, w.carol, "m10"); !slices.Equal(got, []string{"m10"}) {
		t.Errorf("carol sees %v, want [m10]", got)
	}
	if got := w.visible(t, w.dave, "m10"); len(got) != 0 {
		t.Errorf("dave sees %v", got)
	}
}

// TestNoAddressSeesNothing: a user without entries sees nothing of J and
// K; OwnerScope(alice) has no J (holds, retention and export never reach
// it); o sees everything as before. Counter-proof: pass include_shared =
// true for OwnerScope's address arm (ListScopeAccounts' third arm without
// the include_shared condition): OwnerScope(alice) holds J.
func TestNoAddressSeesNothing(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	if got := w.visible(t, w.root, allMessages...); len(got) != 0 {
		t.Errorf("root sees %v", got)
	}
	own, err := w.st.OwnerScope(w.ctx, w.alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := own.Account(w.j.ID); ok {
		t.Error("OwnerScope(alice) holds J")
	}
	if got := w.visible(t, w.o, allMessages...); len(got) != len(allMessages) {
		t.Errorf("o sees %v", got)
	}
}

// TestAddressRemovedNextRead: removing an entry ends the access on the next
// ViewerScope; narrowing until hides later mail at once. Counter-proof:
// cache scopes per user in ViewerScope: the second read still sees m1.
func TestAddressRemovedNextRead(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	if got := w.visible(t, w.dave, "m3", "b2"); len(got) != 2 {
		t.Fatalf("dave sees %v", got)
	}
	rows, err := w.st.ReaderAddressAccess(w.ctx, w.dave.ID)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if _, err := w.st.ChangeAddressAccess(w.ctx, rows[0].ID, w.o.ID, "2026-03-15", "2026-03-31"); err != nil {
		t.Fatal(err)
	}
	if got := w.visible(t, w.dave, "m3", "b2"); !slices.Equal(got, []string{"b2"}) {
		t.Errorf("narrowed: dave sees %v", got)
	}
	if _, err := w.st.RemoveAddressAccess(w.ctx, rows[0].ID, &w.o.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	if got := w.visible(t, w.dave, "b2"); len(got) != 0 {
		t.Errorf("removed: dave sees %v", got)
	}
}

// TestAddressGroups: an entry for zed (G2) fails like one for a user of
// another group (ErrShareOtherGroup, which the API answers like an unknown
// name); a raw INSERT across groups is refused by the trigger; moving
// alice to G2 ends her entries in the same transaction and the audit
// entry lists them; moving J to an owner of G2 ends every entry of J.
// Counter-proofs: drop the group check from address_access_check: the raw
// insert succeeds; drop the users_address_access_end trigger: the move
// fails on users_address_access_same_group at commit.
func TestAddressGroups(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	if _, err := w.st.AddAddressAccess(w.ctx, w.ref(t, w.j), w.zed.ID, "zed@ex.com", "2026-01-01", ""); !errors.Is(err, store.ErrShareOtherGroup) {
		t.Errorf("entry for zed: %v", err)
	}
	if _, err := w.c.Exec(w.ctx, `INSERT INTO address_access (account_id, user_id, address, valid_from) VALUES ($1, $2, 'zed@ex.com', '2026-01-01')`,
		w.j.ID, w.zed.ID); sqlStateOf(err) != "23514" {
		t.Errorf("raw insert across groups: %v", err)
	}

	e := store.TargetedEntry("cli", "user.group_change")
	e.TargetType, e.TargetID = store.TargetUser, fmt.Sprint(w.alice.ID)
	ctx := store.WithAudit(w.ctx, e)
	c, err := w.st.SetUserGroup(ctx, w.alice.ID, w.g2.ID)
	if err != nil || !c.Changed {
		t.Fatalf("move alice: %+v %v", c, err)
	}
	ended := store.AddressAccessEnded(e)
	if len(ended) != 2 || ended[0].User != "alice" || ended[0].Owner != "o" || ended[0].Address != "alice@ex.com" {
		t.Errorf("ended %+v", ended)
	}
	if rows, err := w.st.ReaderAddressAccess(w.ctx, w.alice.ID); err != nil || len(rows) != 0 {
		t.Errorf("alice keeps %v %v", rows, err)
	}
	if got := w.visible(t, w.alice, "m1"); len(got) != 0 {
		t.Errorf("alice in G2 sees %v", got)
	}

	// The account to zed (G2): every entry of J ends.
	e = store.TargetedEntry("cli", "account.move")
	e.TargetType, e.TargetID = store.TargetAccount, fmt.Sprint(w.j.ID)
	if err := w.st.SetAccountOwner(store.WithAudit(w.ctx, e), w.ref(t, w.j), w.zed.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := store.AddressAccessEnded(e); len(got) != 4 { // ann, bob, carol, dave on J
		t.Errorf("account move ended %+v", got)
	}
	if got, err := w.st.AccountAddressAccess(w.ctx, []int64{w.j.ID}); err != nil || len(got[w.j.ID]) != 0 {
		t.Errorf("J keeps %v %v", got, err)
	}
}

// TestAddressRoles: the owner and an auditor cannot be readers (store and
// trigger); an admin can; the owner's and the admin's views of the other
// messages stay as they were. Counter-proof: drop the auditor check from
// AddAddressAccess and from address_access_check: the auditor's entry is
// stored.
func TestAddressRoles(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	before := w.visible(t, w.o, allMessages...)
	if _, err := w.st.AddAddressAccess(w.ctx, w.ref(t, w.j), w.o.ID, "o@ex.com", "2026-01-01", ""); !errors.Is(err, store.ErrAccessOwner) {
		t.Errorf("owner: %v", err)
	}
	if _, err := w.st.AddAddressAccess(w.ctx, w.ref(t, w.j), w.aud.ID, "aud@ex.com", "2026-01-01", ""); !errors.Is(err, store.ErrAccessAuditor) {
		t.Errorf("auditor: %v", err)
	}
	for _, u := range []*store.User{w.aud, w.o} {
		if _, err := w.c.Exec(w.ctx, `INSERT INTO address_access (account_id, user_id, address, valid_from) VALUES ($1, $2, 'x@ex.com', '2026-01-01')`,
			w.j.ID, u.ID); sqlStateOf(err) != "23514" {
			t.Errorf("raw insert for %s: %v", u.Name, err)
		}
	}
	w.grant(t, w.j, w.root, "info@ex.com", "2026-04-01", "")
	if got := w.visible(t, w.root, "m3", "m1"); !slices.Equal(got, []string{"m3"}) {
		t.Errorf("admin reader sees %v", got)
	}
	if after := w.visible(t, w.o, allMessages...); !slices.Equal(before, after) {
		t.Errorf("owner's view changed: %v → %v", before, after)
	}
}

// TestAddressValidation: the address form (also at the database level),
// overlaps, limits, the account kind, removed accounts (add refused,
// narrowing only), the journal's own addresses and generated journal
// addresses. Counter-proofs: each check removed lets its case through;
// drop "address !~ '@.*@'" from the CHECK of 00059: the raw two-@ insert
// succeeds.
func TestAddressValidation(t *testing.T) {
	w := newAddrWorld(t)
	add := func(a *store.Account, u *store.User, address, from, until string) error {
		_, err := w.st.AddAddressAccess(w.ctx, w.ref(t, a), u.ID, address, from, until)
		return err
	}
	for _, bad := range []string{"a b@ex.com", "<a@ex.com>", "a@b@ex.com", "ä@ex.com", strings.Repeat("a", 65) + "@ex.com", "a@" + strings.Repeat("b", 254), "a@ex.com,b@ex.com", "noat", "@ex.com", `a\b@ex.com`} {
		if err := add(w.j, w.bob, bad, "2026-01-01", ""); !errors.Is(err, store.ErrAccessAddress) {
			t.Errorf("address %q: %v", bad, err)
		}
	}
	for _, raw := range []string{"a@b@ex.com", "A@ex.com", "a b@ex.com", "a<@ex.com", "ä@ex.com"} {
		if _, err := w.c.Exec(w.ctx, `INSERT INTO address_access (account_id, user_id, address, valid_from) VALUES ($1, $2, $3, '2026-01-01')`,
			w.j.ID, w.bob.ID, raw); sqlStateOf(err) != "23514" {
			t.Errorf("raw address %q: %v", raw, err)
		}
	}
	if _, err := w.c.Exec(w.ctx, `INSERT INTO address_access (account_id, user_id, address, valid_from, valid_until) VALUES ($1, $2, 'a@ex.com', '2026-02-01', '2026-01-31')`,
		w.j.ID, w.bob.ID); sqlStateOf(err) != "23514" {
		t.Errorf("raw until before from: %v", err)
	}
	if err := add(w.j, w.bob, " Bob@Ex.com ", "2026-01-01", "2026-01-31"); err != nil {
		t.Fatal(err)
	}
	if err := add(w.j, w.bob, "bob@ex.com", "2026-01-31", ""); !errors.Is(err, store.ErrAccessOverlap) {
		t.Errorf("overlap, same reader: %v", err)
	}
	if err := add(w.j, w.bob, "bob@ex.com", "2026-02-01", ""); err != nil {
		t.Errorf("adjacent period: %v", err)
	}
	if err := add(w.j, w.carol, "bob@ex.com", "2026-01-15", ""); err != nil {
		t.Errorf("overlap, other reader: %v", err)
	}
	if err := add(w.mine, w.bob, "bob@ex.com", "2026-01-01", ""); !errors.Is(err, store.ErrAccessNotSMTP) {
		t.Errorf("not smtp: %v", err)
	}
	if _, err := w.c.Exec(w.ctx, `INSERT INTO address_access (account_id, user_id, address, valid_from) VALUES ($1, $2, 'x@ex.com', '2026-01-01')`,
		w.mine.ID, w.bob.ID); sqlStateOf(err) != "23514" {
		t.Errorf("raw insert on an import account: %v", err)
	}
	for _, a := range []string{"j@archive.test", "k@archive.test", "journal-" + strings.Repeat("a", 52) + "@anything.example"} {
		if err := add(w.j, w.bob, a, "2026-01-01", ""); !errors.Is(err, store.ErrAccessReceiving) {
			t.Errorf("receiving %s: %v", a, err)
		}
	}
	if err := add(w.j, w.bob, "journal-team@ex.com", "2026-01-01", ""); err != nil {
		t.Errorf("journal-team: %v", err)
	}
	// Limits: 100 per reader and account.
	for i := range store.MaxAddressAccessPerUser - 3 { // bob holds 3 on J
		if err := add(w.j, w.bob, fmt.Sprintf("l%d@ex.com", i), "2026-01-01", ""); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := add(w.j, w.bob, "one-more@ex.com", "2026-01-01", ""); !errors.Is(err, store.ErrAccessLimit) {
		t.Errorf("101st entry: %v", err)
	}
	// 10,000 per account: filled in directly.
	if _, err := w.c.Exec(w.ctx, `INSERT INTO address_access (account_id, user_id, address, valid_from)
		SELECT $1, $2, 'fill' || g || '@ex.com', '2026-01-01' FROM generate_series(1, $3::int) g`,
		w.k.ID, w.dave.ID, store.MaxAddressAccessPerAccount); err != nil {
		t.Fatal(err)
	}
	if err := add(w.k, w.carol, "carol@ex.com", "2026-01-01", ""); !errors.Is(err, store.ErrAccessLimit) {
		t.Errorf("10,001st entry: %v", err)
	}

	// A removed account: no new entry; narrowing only; removal allowed.
	e := w.grant(t, w.j, w.dave, "dave@ex.com", "2026-02-01", "2026-02-28")
	open := w.grant(t, w.j, w.dave, "dave2@ex.com", "2026-02-01", "")
	// With mail in it, the account is removed, not deleted.
	w.receive(t, w.j, msg{name: "m1", from: "a@ex.com", rcpt: []string{"b@ex.com"}, received: "2026-02-01T10:00:00Z"})
	if res, err := w.st.DeleteOrRemoveAccount(w.ctx, w.ref(t, w.j)); err != nil || res != store.AccountRemoved {
		t.Fatal(res, err)
	}
	if err := add(w.j, w.dave, "dave3@ex.com", "2026-01-01", ""); !errors.Is(err, store.ErrAccessRemoved) {
		t.Errorf("add on a removed account: %v", err)
	}
	for _, p := range [][2]string{{"2026-01-31", "2026-02-28"}, {"2026-02-01", "2026-03-01"}, {"2026-02-01", ""}} {
		if _, err := w.st.ChangeAddressAccess(w.ctx, e.ID, w.o.ID, p[0], p[1]); !errors.Is(err, store.ErrAccessWiden) {
			t.Errorf("widen to %v: %v", p, err)
		}
	}
	if _, err := w.st.ChangeAddressAccess(w.ctx, e.ID, w.o.ID, "2026-02-02", "2026-02-27"); err != nil {
		t.Errorf("narrow: %v", err)
	}
	if _, err := w.st.ChangeAddressAccess(w.ctx, open.ID, w.o.ID, "2026-02-01", "2026-12-31"); err != nil {
		t.Errorf("close an open end: %v", err)
	}
	if _, err := w.st.ChangeAddressAccess(w.ctx, e.ID, w.bob.ID, "2026-02-03", "2026-02-27"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("change by another user: %v", err)
	}
	if _, err := w.st.RemoveAddressAccess(w.ctx, e.ID, &w.o.ID, "owner"); err != nil {
		t.Errorf("remove on a removed account: %v", err)
	}
}

// TestAddressSealedKeysNotOpen: with K in the scope and no content key
// open, a read fails with contentcrypt.ErrKeysNotOpen instead of a partial
// list; narrowed to J it works. Counter-proof: let addressParams skip the
// tags when no key is open: the read succeeds without m7.
func TestAddressSealedKeysNotOpen(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	w.st.SetContentKeys(nil)
	sc := w.scope(t, w.alice)
	if _, err := w.st.SearchMessages(w.ctx, store.SearchFilter{Scope: sc, Limit: 10}); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		t.Errorf("search: %v", err)
	}
	if _, err := w.st.GetMessageDetail(w.ctx, sc, w.sha["m1"]); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		t.Errorf("detail: %v", err)
	}
	if _, err := w.st.GetMessageDetail(w.ctx, sc.Named("o/j"), w.sha["m1"]); err != nil {
		t.Errorf("detail through J alone: %v", err)
	}
}

// TestAddressNormalisation: one function normalises entries and envelope
// keys, and they agree on odd input: ASCII white space is trimmed, other
// white space (no-break space, line separator) and non-ASCII letters are
// kept as they are (the Kelvin sign does not turn into k), so such an
// envelope address never equals an ASCII entry, and such an entry is
// refused. Counter-proofs: strings.TrimSpace in NormalizeAddress: the
// no-break space is trimmed and the envelope key equals the entry;
// strings.ToLower: the Kelvin sign becomes k.
func TestAddressNormalisation(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"  Anna@Example.COM\t", "anna@example.com"},
		{"\u00a0anna@example.com", "\u00a0anna@example.com"},
		{"anna@example.com\u2028", "anna@example.com\u2028"},
		{"\u212aim@example.com", "\u212aim@example.com"},
		{"ÄRGER@Example.com", "Ärger@example.com"},
	} {
		if got := store.NormalizeAddress(c.in); got != c.want {
			t.Errorf("NormalizeAddress(%q) = %q, want %q", c.in, got, c.want)
		}
		keys := store.EnvelopeAddressKeys("", []string{c.in})
		if len(keys) != 1 || keys[0] != c.want {
			t.Errorf("envelope key of %q = %q, want %q", c.in, keys, c.want)
		}
		entry, err := store.ValidateAccessAddress(c.in)
		ascii := c.want == strings.ToValidUTF8(c.want, "") && !strings.ContainsFunc(c.want, func(r rune) bool { return r > '~' })
		switch {
		case ascii && (err != nil || entry != c.want):
			t.Errorf("entry %q: %q, %v; want %q", c.in, entry, err, c.want)
		case !ascii && err == nil:
			t.Errorf("entry %q accepted as %q", c.in, entry)
		}
	}
}

// TestAddressMigrationDownUp: 00059 rolls back and applies again with
// entries present; Down drops the table, the triggers and the function.
// Counter-proof: leave scope_address_granted in Down: the second Up fails
// ("function already exists").
func TestAddressMigrationDownUp(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	storetest.DownAbove(t, w.st, 59)
	if m, err := w.st.MigrateDown(w.ctx); err != nil || !strings.Contains(m, "00059_address_access") {
		t.Fatalf("down: %q %v", m, err)
	}
	var n int
	if err := w.c.QueryRow(w.ctx, `SELECT count(*) FROM pg_proc WHERE proname IN ('scope_address_granted', 'address_access_check', 'address_access_end_crossing')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("functions left after Down: %d %v", n, err)
	}
	if _, err := w.st.Migrate(w.ctx); err != nil {
		t.Fatalf("up again: %v", err)
	}
	w.grant(t, w.j, w.bob, "bob@ex.com", "2026-03-01", "")
	if got := w.visible(t, w.bob, "m8"); !slices.Equal(got, []string{"m8"}) {
		t.Errorf("after Up: %v", got)
	}
}

// TestAddressEntryOwnAccount (plan 2.1, per journal account): bob holds
// bob@ex.com on J (owner o) and lb@ex.com on L, a plaintext journal of
// another owner (p). Mail to bob@ex.com delivered on L stays hidden from
// him (detail, list, counts), while his mail on J (m8) stays visible.
// Counter-proof: replace "AND g.account_id = account" in
// scope_address_granted by "AND true": bob sees ml.
func TestAddressEntryOwnAccount(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	p, err := w.st.CreateUserInGroup(w.ctx, store.NewUser{Name: "p", PasswordHash: "h", GroupID: w.g1.ID})
	if err != nil {
		t.Fatal(err)
	}
	l := &store.Account{Name: "l", Enabled: true, OwnerID: &p.ID}
	if err := w.st.CreateSMTPAccount(w.ctx, l, []string{"l@archive.test"}); err != nil {
		t.Fatal(err)
	}
	w.grant(t, l, w.bob, "lb@ex.com", "2026-01-01", "")
	w.receive(t, l, msg{name: "ml", from: "ext@partner.test", rcpt: []string{"bob@ex.com"}, received: "2026-04-05T10:00:00Z"})
	if got := w.visible(t, w.bob, "ml", "m8"); !slices.Equal(got, []string{"m8"}) {
		t.Errorf("bob sees %v, want [m8]", got)
	}
	if got := w.searchAll(t, store.SearchFilter{Scope: w.scope(t, w.bob)}, 100, false); slices.Contains(got, "ml") || !slices.Contains(got, "m8") {
		t.Errorf("bob lists %v", got)
	}
	folders, err := w.st.ListAccountFolders(w.ctx, w.scope(t, w.bob))
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range folders {
		for _, f := range a.Folders {
			if a.Name == "l" && f.Messages != 0 {
				t.Errorf("l/%s counts %d for bob", f.Name, f.Messages)
			}
		}
	}
}

// TestAddressMoveToReader: an account moved inside the group to a user
// who reads it by address ends that user's entries on it (they now own
// it) and keeps the others. Counter-proof: drop "OR x.user_id =
// a.owner_id" from address_access_end_crossing: the move fails at commit.
func TestAddressMoveToReader(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	e := store.TargetedEntry("cli", "account.move")
	e.TargetType, e.TargetID = store.TargetAccount, fmt.Sprint(w.j.ID)
	if err := w.st.SetAccountOwner(store.WithAudit(w.ctx, e), w.ref(t, w.j), w.bob.ID, true); err != nil {
		t.Fatalf("move to bob: %v", err)
	}
	ended := store.AddressAccessEnded(e)
	if len(ended) != 1 || ended[0].User != "bob" || ended[0].Address != "bob@ex.com" || ended[0].Owner != "bob" {
		t.Errorf("ended %+v", ended)
	}
	got, err := w.st.AccountAddressAccess(w.ctx, []int64{w.j.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range got[w.j.ID] {
		if x.User == "bob" {
			t.Errorf("bob keeps %+v", x)
		}
	}
	if len(got[w.j.ID]) != 4 { // alice, ann, carol, dave
		t.Errorf("J keeps %d entries, want 4", len(got[w.j.ID]))
	}
}

// TestAddressChangeVsGroupChange: a period change (account, then entry
// locked, then the UPDATE) and a group change of the reader (the user
// row, then the trigger deletes the entry) run at the same time; both end
// without a deadlock, the group change after the period change. Counter-
// proof: fire address_access_check on every UPDATE again (not only on
// account_id, user_id): the UPDATE takes the reader's row FOR SHARE and
// one side fails with 40P01.
func TestAddressChangeVsGroupChange(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	var entry int64
	if err := w.c.QueryRow(w.ctx, `SELECT id FROM address_access WHERE account_id = $1 AND user_id = $2`, w.j.ID, w.alice.ID).Scan(&entry); err != nil {
		t.Fatal(err)
	}
	tx, err := w.c.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(w.ctx) }()
	// As lockAccessEntry: the account, then the entry.
	for _, q := range []string{`SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, `SELECT 1 FROM address_access WHERE id = $1 FOR UPDATE`} {
		arg := w.j.ID
		if strings.Contains(q, "address_access") {
			arg = entry
		}
		if _, err := tx.Exec(w.ctx, q, arg); err != nil {
			t.Fatal(err)
		}
	}
	watch := connect(t, w.url)
	group := race(func() error {
		e := store.TargetedEntry("cli", "user.group_change")
		e.TargetType, e.TargetID = store.TargetUser, fmt.Sprint(w.alice.ID)
		_, err := w.st.SetUserGroup(store.WithAudit(w.ctx, e), w.alice.ID, w.g2.ID)
		return err
	})
	waitForLockWaits(t, watch, group, 1)
	if _, err := tx.Exec(w.ctx, `UPDATE address_access SET valid_until = '2026-12-31', changed_at = now() WHERE id = $1`, entry); err != nil {
		t.Fatalf("period change: %v", err)
	}
	if err := tx.Commit(w.ctx); err != nil {
		t.Fatalf("period change commit: %v", err)
	}
	if err := waitDone(t, group); err != nil {
		t.Fatalf("group change: %v", err)
	}
	var left int64
	if err := w.c.QueryRow(w.ctx, `SELECT count(*) FROM address_access WHERE user_id = $1`, w.alice.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("alice keeps %d entries %v", left, err)
	}
}

// TestAddressAuditDetailsOnlyWhenAny: the removal of a user with entries
// counts them (address_access_removed), the removal of one without has no
// such detail; a group change that ends none has no address_access_ended.
// Counter-proofs: emit address_access_removed always: zed's entry has it
// as 0; emit address_access_ended always: root's entry has an empty list.
func TestAddressAuditDetailsOnlyWhenAny(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	e := store.TargetedEntry(store.ActorCLI, "user.remove")
	if err := w.st.DeleteUser(store.WithAudit(w.ctx, e), w.alice.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.Details["address_access_removed"]; got != int64(2) {
		t.Errorf("alice's removal: address_access_removed %v, want 2", got)
	}
	e = store.TargetedEntry(store.ActorCLI, "user.remove")
	if err := w.st.DeleteUser(store.WithAudit(w.ctx, e), w.zed.ID); err != nil {
		t.Fatal(err)
	}
	if got, ok := e.Details["address_access_removed"]; ok {
		t.Errorf("zed's removal: address_access_removed %v, want no detail", got)
	}
	e = store.TargetedEntry(store.ActorCLI, "user.group_change")
	e.TargetType, e.TargetID = store.TargetUser, fmt.Sprint(w.root.ID)
	if _, err := w.st.SetUserGroup(store.WithAudit(w.ctx, e), w.root.ID, w.g2.ID); err != nil {
		t.Fatal(err)
	}
	if got, ok := e.Details[store.DetailAddressAccessEnded]; ok {
		t.Errorf("root's group change: address_access_ended %v, want no detail", got)
	}
}

// TestAddressTriggerOnUpdate: address_access_check also guards an UPDATE
// of user_id or account_id: a reader of another group, an auditor, the
// owner, or an account that is not smtp each answer 23514. Counter-proof:
// fire the trigger BEFORE INSERT only: the UPDATEs succeed.
func TestAddressTriggerOnUpdate(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	var entry int64
	if err := w.c.QueryRow(w.ctx, `SELECT id FROM address_access WHERE account_id = $1 AND user_id = $2`, w.j.ID, w.bob.ID).Scan(&entry); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what, set string
		arg       int64
	}{
		{"reader of another group", "user_id", w.zed.ID},
		{"auditor", "user_id", w.aud.ID},
		{"owner", "user_id", w.o.ID},
		{"import account", "account_id", w.mine.ID},
	} {
		_, err := w.c.Exec(w.ctx, `UPDATE address_access SET `+c.set+` = $1 WHERE id = $2`, c.arg, entry)
		if sqlStateOf(err) != "23514" {
			t.Errorf("%s: %v, want 23514", c.what, err)
		}
	}
}

// TestAddressLocationsOnlyGranted: a reader is shown only the locations
// their entry opens (ListLocations), not the message's other locations.
// (1) One message twice in J: delivered (the envelope names alice) and
// copied by a fill into a mailbox folder: alice sees the journal location
// only, the owner both. (2) One message in J and in j2 (owner o2), alice
// holds alice@ex.com on both, only J's envelope names her: one location
// (J), no envelope; a reply held only by j2 is hidden and not in the
// conversation; account=o2/j2 lists nothing; j2 counts 0. Counter-proof:
// replace scope_address_granted in ListLocations by an always-true
// condition: alice sees the fill folder and j2's location.
func TestAddressLocationsOnlyGranted(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	deliverMeta := func(a int64, m msg, meta store.MessageMeta, rcpt ...string) {
		t.Helper()
		if _, err := w.st.ReceiveMessage(w.ctx, a, meta, store.Envelope{MailFrom: m.from, RcptTo: rcpt, ReceivedAt: day(m.received)}, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	deliver := func(a int64, m msg, rcpt ...string) store.MessageMeta {
		t.Helper()
		meta := w.meta(m)
		if _, err := w.st.ReceiveMessage(w.ctx, a, meta, store.Envelope{MailFrom: m.from, RcptTo: rcpt, ReceivedAt: day(m.received)}, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
		return meta
	}

	// (1) The journal location and a fill copy in the same journal.
	y := deliver(w.j.ID, msg{name: "y", from: "ext@other.example", received: "2026-06-01T10:00:00Z"}, "alice@ex.com", "bob@ex.com")
	fo, err := w.st.GetOrCreateFolder(w.ctx, w.j.ID, "bob@ex.com/INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.st.ResetFolder(w.ctx, fo.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.SaveBatch(w.ctx, fo.ID, 2, []store.MessageMeta{y}, []store.Location{{FolderID: fo.ID, UIDValidity: 1, UID: 1}}); err != nil {
		t.Fatal(err)
	}
	if od, err := w.st.GetMessageDetail(w.ctx, w.scope(t, w.o), w.sha["y"]); err != nil || len(od.Locations) != 2 {
		t.Fatalf("owner: %v", err)
	}
	d, err := w.st.GetMessageDetail(w.ctx, w.scope(t, w.alice), w.sha["y"])
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Locations) != 1 || d.Locations[0].Folder != store.SMTPFolder {
		t.Errorf("fill case: alice sees %+v, want the journal location only", d.Locations)
	}

	// (2) Two journals of two owners.
	o2, err := w.st.CreateUserInGroup(w.ctx, store.NewUser{Name: "o2", PasswordHash: "h", GroupID: w.g1.ID})
	if err != nil {
		t.Fatal(err)
	}
	j2 := &store.Account{Name: "j2", Enabled: true, OwnerID: &o2.ID}
	if err := w.st.CreateSMTPAccount(w.ctx, j2, []string{"j2@archive.test"}); err != nil {
		t.Fatal(err)
	}
	x := msg{name: "x", from: "ext@other.example", received: "2026-06-01T10:00:00Z", to: "carol@ex.com", messageID: "x@ex.com", thread: "x@ex.com"}
	xm := deliver(w.j.ID, x, "alice@ex.com")
	deliverMeta(j2.ID, x, xm, "secret-bcc@ex.com") // the same message
	deliver(j2.ID, msg{name: "xr", from: "ext@other.example", received: "2026-06-02T10:00:00Z", messageID: "xr@ex.com", inReplyTo: "x@ex.com", thread: "x@ex.com"}, "secret-bcc@ex.com")
	w.grant(t, j2, w.alice, "alice@ex.com", "2026-01-01", "")
	sc := w.scope(t, w.alice)
	d, err = w.st.GetMessageDetail(w.ctx, sc, w.sha["x"])
	if err != nil {
		t.Fatalf("x: %v", err)
	}
	if len(d.Locations) != 1 || d.Locations[0].AccountID != w.j.ID || d.Locations[0].Envelope != nil {
		for _, l := range d.Locations {
			t.Errorf("two journals: alice sees location %s/%s (envelope %v)", l.Owner, l.Account, l.Envelope != nil)
		}
	}
	if _, err := w.st.GetMessageDetail(w.ctx, sc, w.sha["xr"]); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("xr: %v", err)
	}
	c, err := w.st.GetConversation(w.ctx, sc, w.sha["x"])
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Messages) != 1 || c.Total != 1 {
		t.Errorf("conversation %d messages, total %d, want 1", len(c.Messages), c.Total)
	}
	for _, threads := range []bool{false, true} {
		if got := w.searchAll(t, store.SearchFilter{Scope: sc.Named("o2/j2")}, 100, threads); len(got) != 0 {
			t.Errorf("account=o2/j2 (threads %v) lists %v", threads, got)
		}
	}
	fs, err := w.st.ListAccountFolders(w.ctx, sc)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		if f.ID == j2.ID && (len(f.Folders) != 1 || f.Folders[0].Messages != 0) {
			t.Errorf("j2 folders %+v", f.Folders)
		}
	}
}

// TestAddressEntryReadUnlocked: GetAddressAccessEntry only names an entry
// and takes no lock, so a request with a guessed ID does not wait on (or
// block) a change in progress. Counter-proof: read the entry with
// GetAddressAccess (FOR UPDATE) again: the read waits for the holder and
// fails at the wait limit.
func TestAddressEntryReadUnlocked(t *testing.T) {
	w := newAddrWorld(t)
	w.seed(t)
	rows, err := w.st.ReaderAddressAccess(w.ctx, w.bob.ID)
	if err != nil || len(rows) == 0 {
		t.Fatalf("bob's entries %v %v", rows, err)
	}
	tx, err := w.c.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(w.ctx) }()
	if _, err := tx.Exec(w.ctx, `SELECT 1 FROM address_access WHERE id = $1 FOR UPDATE`, rows[0].ID); err != nil {
		t.Fatal(err)
	}
	read := race(func() error {
		e, err := w.st.GetAddressAccessEntry(w.ctx, rows[0].ID)
		if err == nil && e.User != "bob" {
			err = fmt.Errorf("entry %+v", e)
		}
		return err
	})
	if err := waitDone(t, read); err != nil {
		t.Fatalf("read while the entry is locked: %v", err)
	}
}
