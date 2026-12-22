package store_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Content encryption, part 1c (#22, pklnx/archivum#71): every reader
// except search shows a sealed row as its plaintext form, and fails
// without the content keys instead of showing a field empty. Each test
// builds two worlds, one database each, with the same mail written the
// same way: in one the accounts' content encryption is on, so every row,
// attachment text and envelope is sealed; in the other it is off. Ids and
// dates agree between the two, so every reader's output must be equal.

// readWorld: erika (group Aus, no deduplication) owns the import account
// imp and the smtp account mail. imp holds a thread of three messages
// (1 to 3) from 2010 under a one-year rule, with attachment texts on 1;
// mail received message 4 over SMTP, then a retry with a second recipient,
// and a fill wrote message 5. Audit entries name message 1. A deletion run
// lists 1 to 3. ada owns nothing.
type readWorld struct {
	encrypted  bool
	st         *store.Store
	url        string
	c          *pgx.Conn
	keys       *contentcrypt.Keys
	ctx        context.Context
	group      *store.Group
	erika, ada *store.User
	imp, mail  *store.Account
	fill       *store.Fill
	run        int64
}

var (
	readSent     = time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)
	readReceived = time.Date(2010, 3, 6, 9, 0, 0, 0, time.UTC)
	// readMarkers are words of the content; no error may quote them.
	readMarkers = []string{"zäq", "zøq", "Zöe", "Grüße", "Bürö", "zæq", "zýq", "zçq"}
)

// readMeta is message n; 1 to 3 form a thread.
func readMeta(n int) store.MessageMeta {
	sent := readSent.Add(time.Duration(n) * time.Hour)
	m := store.MessageMeta{
		SHA256: fmt.Sprintf("e1%062x", n), Size: 1000 + int64(n), StoredPath: fmt.Sprintf("p%d", n), SentAt: &sent,
		MessageID: fmt.Sprintf("zøq%d@example.com", n), Subject: fmt.Sprintf("Angebot zäq %d", n), From: "Zöe Ünal <zoe@example.com>",
		IndexData: store.IndexData{
			// Longer than the preview of 240 characters, with letters of
			// two bytes: the preview counts characters, as left() does.
			BodyText: strings.Repeat("Grüße aus Köln ", 30) + fmt.Sprint(n), To: "Bürö <b@example.com>", Cc: "c@example.com",
			AttachmentNames: []string{"zæq.pdf", "zwei.txt"}, HasAttachment: true, ThreadID: "zøq1@example.com",
		},
	}
	switch {
	case n == 2 || n == 3:
		m.InReplyTo = fmt.Sprintf("zøq%d@example.com", n-1)
		m.ReferenceIDs = []string{"zøq1@example.com", m.InReplyTo}
	case n > 3:
		m.ThreadID = m.MessageID
	}
	return m
}

func newReadWorld(t *testing.T, encrypted bool) *readWorld {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	w := &readWorld{encrypted: encrypted, st: st, url: url, c: connect(t, url), keys: storetest.ContentKeys(t), ctx: context.Background()}
	st.SetContentKeys(w.keys)
	var err error
	if w.group, err = st.CreateGroupWith(w.ctx, "Aus", false); err != nil {
		t.Fatal(err)
	}
	for _, u := range []struct {
		p    **store.User
		name string
	}{{&w.erika, "erika"}, {&w.ada, "ada"}} {
		if *u.p, err = st.CreateUserInGroup(w.ctx, store.NewUser{Name: u.name, PasswordHash: "h", GroupID: w.group.ID}); err != nil {
			t.Fatal(err)
		}
	}
	w.imp = &store.Account{Kind: store.KindImport, Name: "imp", OwnerID: &w.erika.ID}
	if err := st.CreateAccount(w.ctx, w.imp); err != nil {
		t.Fatal(err)
	}
	w.mail = &store.Account{Name: "mail", Enabled: true, OwnerID: &w.erika.ID}
	if err := st.CreateSMTPAccount(w.ctx, w.mail, []string{"mail@archive.test"}); err != nil {
		t.Fatal(err)
	}
	if encrypted {
		storetest.SetContentState(t, url, w.imp.ID, store.ContentOn)
		storetest.SetContentState(t, url, w.mail.ID, store.ContentOn)
	}
	// The thread in imp, with its attachment texts.
	inbox, err := st.GetOrCreateFolder(w.ctx, w.imp.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ResetFolder(w.ctx, inbox.ID, 1); err != nil {
		t.Fatal(err)
	}
	metas := []store.MessageMeta{readMeta(1), readMeta(2), readMeta(3)}
	locs := make([]store.Location, len(metas))
	for i, m := range metas {
		locs[i] = store.Location{FolderID: inbox.ID, UIDValidity: 1, UID: uint32(i + 1), InternalDate: *m.SentAt} //nolint:gosec // small
	}
	if _, err := st.SaveBatch(w.ctx, inbox.ID, 3, metas, locs); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveAttachmentTexts(w.ctx, w.key(t, w.imp, 1), []store.AttachmentText{
		{Part: 1, Filename: "zæq.pdf", Status: "ok", Text: "Zahlungserinnerung zîqtext"},
		{Part: 2, Filename: "zwei.txt", Status: "failed"},
	}, nil, 0); err != nil {
		t.Fatal(err)
	}
	// SMTP: message 4, then a retry that adds a recipient (the merge).
	for _, rcpts := range [][]string{{"zýqrcpt@example.com"}, {"ZÝQRCPT@example.com", "zweite@example.com"}} {
		env := store.Envelope{MailFrom: "zûqfrom@example.com", RcptTo: rcpts, ReceivedAt: readReceived, HELO: "zçqhelo.example"}
		if _, err := st.ReceiveMessage(w.ctx, w.mail.ID, readMeta(4), env, present); err != nil {
			t.Fatal(err)
		}
	}
	// A fill writes message 5.
	w.fill = newRecurringFill(w.mail, "erika@example.com")
	if err := st.CreateFill(w.ctx, w.fill, seal); err != nil {
		t.Fatal(err)
	}
	ff, err := st.FillFolder(w.ctx, w.fill, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	saveFilled(t, st, ff, readMeta(5))
	// Audit entries about message 1: erika's own, and one of a grant on
	// her accounts.
	for _, d := range []map[string]any{nil, {"via_owners": []int64{w.erika.ID}, "auditor_grant": 9}} {
		e := *store.SelfEntry(store.ActorSession, "message.open")
		e.UserID, e.UserName, e.TargetType, e.TargetID, e.Details = &w.erika.ID, "erika", store.TargetMessage, readMeta(1).SHA256, d
		if err := st.Audit(w.ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	// A deletion run over the thread.
	if _, err := st.AddRetentionRule(w.ctx, store.NewRetentionRule{AccountID: w.imp.ID, Years: 1}); err != nil {
		t.Fatal(err)
	}
	run, err := st.ProposeDeletion(w.ctx, nil)
	if err != nil || run.Candidates != 3 {
		t.Fatalf("deletion run: %+v %v", run, err)
	}
	w.run = run.ID
	// Every content row of the encrypted world is sealed, none of the
	// other's.
	want := map[bool]int{true: 1, false: 0}[encrypted]
	for _, table := range []string{"messages", "attachment_texts", "envelopes"} {
		var all, other int64
		if err := w.c.QueryRow(w.ctx, `SELECT count(*), count(*) FILTER (WHERE crypt_version <> $1) FROM `+table, want).Scan(&all, &other); err != nil {
			t.Fatal(err)
		}
		if all == 0 || other != 0 {
			t.Fatalf("world encrypted=%v: %s has %d rows, %d of the other form", encrypted, table, all, other)
		}
	}
	return w
}

// key is message n's row in the account's store.
func (w *readWorld) key(t *testing.T, a *store.Account, n int) store.MessageKey {
	t.Helper()
	id, _ := accountStore(t, w.c, a.ID)
	return store.MessageKey{Store: id, SHA256: readMeta(n).SHA256}
}

// scope is erika's scope.
func (w *readWorld) scope(t *testing.T) store.Scope { return storetest.Viewer(t, w.st, w.erika.ID) }

// thread maps a thread key of this world back to the thread ID: a sealed
// row's thread key is the tag of its thread ID.
func (w *readWorld) thread(t *testing.T, key string) string {
	t.Helper()
	if !w.encrypted || key == "" {
		return key
	}
	x, err := w.keys.Indexer(w.keys.Current())
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 5; n++ {
		if id := readMeta(n).ThreadID; x.Tag(id) == key {
			return id
		}
	}
	return "unknown thread key " + key
}

// contentReader reads one reader's output in a world, with the fields
// that depend on the wall clock cleared and thread keys mapped back.
type contentReader struct {
	name string
	// opens: the reader opens sealed values, so without the content keys
	// it fails on the encrypted world.
	opens bool
	read  func(t *testing.T, w *readWorld) (any, error)
}

func contentReaders() []contentReader {
	detail := func(n int) func(t *testing.T, w *readWorld) (any, error) {
		return func(t *testing.T, w *readWorld) (any, error) {
			d, err := w.st.GetMessageDetail(w.ctx, w.scope(t), readMeta(n).SHA256)
			if err != nil {
				return nil, err
			}
			d.Thread = w.thread(t, d.Thread)
			for i := range d.Locations {
				d.Locations[i].LastSeenAt = time.Time{}
			}
			return d, nil
		}
	}
	// The four queries' subjects come from their lateral join: the scope
	// the entries are read with is ada's, without message 1, so the
	// fallback (auditSubjects) adds none.
	audit := func(page func(w *readWorld) store.AuditPage) func(t *testing.T, w *readWorld) (any, error) {
		return func(t *testing.T, w *readWorld) (any, error) {
			p := page(w)
			if p.Scope == nil {
				ada := storetest.Viewer(t, w.st, w.ada.ID)
				p.Scope = &ada
			}
			p.Since, p.Until, p.Limit = time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 50
			recs, err := w.st.ListAudit(w.ctx, p)
			for i := range recs {
				recs[i].At = time.Time{}
			}
			return recs, err
		}
	}
	return []contentReader{
		{"message view and its locations", true, detail(1)},
		{"message view with an envelope (SMTP retry merge)", true, detail(4)},
		{"list rows", true, func(t *testing.T, w *readWorld) (any, error) {
			return w.st.SearchMessages(w.ctx, store.SearchFilter{Scope: w.scope(t), Limit: 50})
		}},
		{"thread rows", true, func(t *testing.T, w *readWorld) (any, error) {
			rows, err := w.st.SearchThreads(w.ctx, store.SearchFilter{Scope: w.scope(t), Limit: 50})
			for i := range rows {
				rows[i].Thread = w.thread(t, rows[i].Thread)
			}
			return rows, err
		}},
		{"conversation rows", true, func(t *testing.T, w *readWorld) (any, error) {
			return w.st.GetConversation(w.ctx, w.scope(t), readMeta(2).SHA256)
		}},
		{"audit: ListAuditEntriesForUser", true, audit(func(w *readWorld) store.AuditPage { return store.AuditPage{Viewer: w.erika.ID} })},
		{"audit: ListAuditEntries", true, audit(func(w *readWorld) store.AuditPage { return store.AuditPage{Viewer: w.erika.ID, All: true} })},
		{"audit: ListAuditEntriesForGroup", true, audit(func(w *readWorld) store.AuditPage {
			return store.AuditPage{Viewer: w.erika.ID, All: true, GroupID: &w.group.ID}
		})},
		{"audit: ListAuditEntriesForGrant", true, audit(func(w *readWorld) store.AuditPage {
			g := int64(9)
			return store.AuditPage{Viewer: w.erika.ID, All: true, GrantID: &g, GrantOwner: w.erika.ID}
		})},
		// ada has no location of message 1: the subject comes from the
		// scope she is given, through AuditSubjects.
		{"audit: AuditSubjects", true, func(t *testing.T, w *readWorld) (any, error) {
			sc := w.scope(t)
			return audit(func(w *readWorld) store.AuditPage { return store.AuditPage{Viewer: w.ada.ID, All: true, Scope: &sc} })(t, w)
		}},
		{"GoBD export", true, func(t *testing.T, w *readWorld) (any, error) {
			conn, err := w.st.GoBDConn(w.ctx)
			if err != nil {
				return nil, err
			}
			defer conn.Close()
			var msgs []store.GoBDMessage
			var locs []store.GoBDLocation
			f := store.GoBDFilter{Scope: w.scope(t), MaxLocationID: math.MaxInt64}
			err = conn.Snapshot(w.ctx, func(g *store.GoBDSnapshot) error {
				if err := g.Messages(w.ctx, f, 0, func(m *store.GoBDMessage) error {
					m.ArchivedAt = time.Time{}
					msgs = append(msgs, *m)
					return nil
				}); err != nil {
					return err
				}
				return g.Locations(w.ctx, f, false, func(l *store.GoBDLocation) error {
					// The journal folder's UIDVALIDITY comes from the clock.
					l.FirstSeen, l.LastSeen, l.UIDValidity = time.Time{}, time.Time{}, 0
					locs = append(locs, *l)
					return nil
				})
			})
			return []any{msgs, locs}, err
		}},
		// The locations alone: Messages above fails first without the
		// keys, so the envelopes' own path needs a reader of its own.
		{"GoBD export: locations alone", true, func(t *testing.T, w *readWorld) (any, error) {
			conn, err := w.st.GoBDConn(w.ctx)
			if err != nil {
				return nil, err
			}
			defer conn.Close()
			var locs []store.GoBDLocation
			f := store.GoBDFilter{Scope: w.scope(t), MaxLocationID: math.MaxInt64}
			err = conn.Snapshot(w.ctx, func(g *store.GoBDSnapshot) error {
				return g.Locations(w.ctx, f, false, func(l *store.GoBDLocation) error {
					l.FirstSeen, l.LastSeen, l.UIDValidity = time.Time{}, time.Time{}, 0
					locs = append(locs, *l)
					return nil
				})
			})
			return locs, err
		}},
		{"deletion review", true, func(t *testing.T, w *readWorld) (any, error) {
			return w.st.DeletionCandidates(w.ctx, w.run)
		}},
		{"fill matching: JournaledCandidates", true, func(t *testing.T, w *readWorld) (any, error) {
			m := readMeta(4)
			return w.st.JournaledCandidates(w.ctx, w.mail.ID, []string{"other@example.com", m.MessageID}, []time.Time{m.SentAt.Truncate(time.Second)}, 10)
		}},
		{"fill matching: FirstReceived", true, func(t *testing.T, w *readWorld) (any, error) {
			return w.st.FirstReceived(w.ctx, w.mail.ID)
		}},
		{"fill matching: FillImported", true, func(t *testing.T, w *readWorld) (any, error) {
			return w.st.FillImported(w.ctx, w.fill.ID, []string{readMeta(4).MessageID, readMeta(5).MessageID})
		}},
		{"GetMessage", true, func(t *testing.T, w *readWorld) (any, error) {
			return w.st.GetMessage(w.ctx, w.key(t, w.imp, 2))
		}},
		// Opens nothing: it reads the form and status only.
		{"AttachmentTextSearchable", false, func(t *testing.T, w *readWorld) (any, error) {
			err := w.st.AttachmentTextUnreadable(w.ctx, w.key(t, w.imp, 1), nil)
			return errors.Is(err, store.ErrAttachmentTextUnreadable), nil
		}},
	}
}

// TestContentReadersSameOutput (#71, Done-when 1): every reader gives the
// same output for the encrypted and the plaintext world, and the output
// holds the content (so two empty fields cannot pass). Counter-proofs, each
// applied and run: skip opening sealed_meta in GetMessageDetail ("message
// view": empty subject); skip the envelope in ListLocations ("message
// view with an envelope": empty MAIL FROM); skip openSummary ("list rows",
// "thread rows"); skip the opening in the GoBD reader ("GoBD export");
// keep `body_text IS NOT NULL` alone in AttachmentTextSearchable
// ("AttachmentTextSearchable": false for the sealed text); drop the tag
// arm of JournaledMatchCandidates ("JournaledCandidates": no candidate);
// drop the tag comparison of the conversation's relation ("conversation
// rows": parent and reply become thread).
func TestContentReadersSameOutput(t *testing.T) {
	enc, plain := newReadWorld(t, true), newReadWorld(t, false)
	for _, r := range contentReaders() {
		t.Run(r.name, func(t *testing.T) {
			got, err := r.read(t, enc)
			if err != nil {
				t.Fatalf("encrypted: %v", err)
			}
			want, err := r.read(t, plain)
			if err != nil {
				t.Fatalf("plaintext: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("encrypted:\n%s\nplaintext:\n%s", readDump(got), readDump(want))
			}
			if s := readDump(want); !strings.Contains(s, "zäq") && !strings.Contains(s, "zøq") && !strings.Contains(s, "zýq") && !strings.Contains(s, "true") {
				t.Fatalf("the output holds no content: %s", s)
			}
		})
	}
	// What the outputs hold, beyond being equal: the preview cut at 240
	// characters, the merged recipients, the relations.
	rows, err := enc.st.SearchMessages(enc.ctx, store.SearchFilter{Scope: enc.scope(t), Limit: 50})
	if err != nil || len(rows) != 5 {
		t.Fatalf("list: %d %v", len(rows), err)
	}
	for _, r := range rows {
		if n := len([]rune(r.Snippet)); n != 240 || r.Subject == "" || r.From != "Zöe Ünal <zoe@example.com>" {
			t.Errorf("row %s: snippet of %d characters, subject %q, from %q", r.SHA256, n, r.Subject, r.From)
		}
	}
	d, err := enc.st.GetMessageDetail(enc.ctx, enc.scope(t), readMeta(4).SHA256)
	if err != nil || len(d.Locations) != 1 || d.Locations[0].Envelope == nil {
		t.Fatalf("detail: %+v %v", d, err)
	}
	if e := d.Locations[0].Envelope; e.MailFrom != "zûqfrom@example.com" || e.HELO != "zçqhelo.example" ||
		!slices.Equal(e.RcptTo, []string{"zýqrcpt@example.com", "zweite@example.com"}) {
		t.Errorf("envelope %+v", e)
	}
	c, err := enc.st.GetConversation(enc.ctx, enc.scope(t), readMeta(2).SHA256)
	if err != nil || len(c.Messages) != 3 || c.Messages[0].Relation != store.RelationParent || c.Messages[2].Relation != store.RelationReply {
		t.Errorf("conversation %+v %v", c, err)
	}
}

func readDump(v any) string {
	var b strings.Builder
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			b.WriteString(readDump(e))
		}
		return b.String()
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice {
		for i := range rv.Len() {
			fmt.Fprintf(&b, "  %+v\n", deepValue(rv.Index(i)))
		}
		return b.String()
	}
	return fmt.Sprintf("  %+v\n", deepValue(rv))
}

// deepValue follows pointers, so the dump shows values.
func deepValue(v reflect.Value) any {
	for v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	if !v.IsValid() {
		return nil
	}
	return v.Interface()
}

// TestContentReadersWithoutKeys (#71, Done-when 1): without the content
// keys every reader that meets a sealed value fails with
// ErrKeysNotOpen, naming no content, and shows nothing; on the plaintext
// world each still works. The SMTP retry merge into a sealed envelope
// fails too and changes nothing. Counter-proof, applied and run: let
// rowContent return an empty record when the keys are not open (a skip):
// every reader but the envelope's and the merge passes without an error,
// and the test fails for each of them; let messageIDTags return no tags
// without keys: "JournaledCandidates" and "FillImported" succeed with no
// candidate, and the test fails for both; let GoBDSnapshot.Locations skip
// a sealed envelope it cannot open (ignore ErrKeysNotOpen there): "GoBD
// export: locations alone" succeeds without the keys (#50).
func TestContentReadersWithoutKeys(t *testing.T) {
	enc, plain := newReadWorld(t, true), newReadWorld(t, false)
	enc.st.SetContentKeys(nil)
	plain.st.SetContentKeys(nil)
	for _, r := range contentReaders() {
		t.Run(r.name, func(t *testing.T) {
			got, err := r.read(t, enc)
			switch {
			case !r.opens:
				if err != nil || got != true {
					t.Fatalf("%v %v", got, err)
				}
			case !errors.Is(err, contentcrypt.ErrKeysNotOpen):
				t.Fatalf("encrypted world without keys: %v, output %s", err, readDump(got))
			default:
				for _, m := range readMarkers {
					if strings.Contains(err.Error(), m) {
						t.Fatalf("the error quotes %q: %v", m, err)
					}
				}
			}
			if _, err := r.read(t, plain); err != nil {
				t.Fatalf("plaintext world without keys: %v", err)
			}
		})
	}
	t.Run("SMTP retry merge", func(t *testing.T) {
		env := store.Envelope{MailFrom: "zûqfrom@example.com", RcptTo: []string{"dritte@example.com"}, ReceivedAt: readReceived, HELO: "x"}
		_, err := enc.st.ReceiveMessage(enc.ctx, enc.mail.ID, readMeta(4), env, present)
		if !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
			t.Fatalf("retry without keys: %v", err)
		}
		enc.st.SetContentKeys(enc.keys)
		defer enc.st.SetContentKeys(nil)
		d, err := enc.st.GetMessageDetail(enc.ctx, enc.scope(t), readMeta(4).SHA256)
		if err != nil || !slices.Equal(d.Locations[0].Envelope.RcptTo, []string{"zýqrcpt@example.com", "zweite@example.com"}) {
			t.Fatalf("recipients after the refused retry: %+v %v", d, err)
		}
	})
}
