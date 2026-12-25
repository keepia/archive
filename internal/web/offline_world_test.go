package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/testwait"
)

// The test client of the offline copy (#245, part 3): a device that signs
// in through the confirm page's request and keeps its copy over HTTP
// alone, as the app does.

// offlineWorld is alice's archive with her browser logged in.
type offlineWorld struct {
	*authFixture
	logs  *syncWriter
	c     *pgx.Conn
	alice *store.User
	uid   uint32
}

func newOfflineWorld(t *testing.T) *offlineWorld {
	t.Helper()
	f, logs := newDeviceFixture(t)
	ctx := context.Background()
	c, err := pgx.Connect(ctx, f.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(ctx) })
	alice, err := f.st.GetUserByName(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	w := &offlineWorld{authFixture: f, logs: logs, c: c, alice: alice}
	// The tests delete locations with SQL; what may be deleted, and when,
	// is tested in internal/store.
	w.sql(`ALTER TABLE message_locations DISABLE TRIGGER message_locations_retention_guard`)
	return w
}

func (w *offlineWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *offlineWorld) sql(q string, args ...any) {
	w.t.Helper()
	if _, err := w.c.Exec(context.Background(), q, args...); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
}

// folder creates a folder at UIDVALIDITY 1.
func (w *offlineWorld) folder(account int64, name string) *store.Folder {
	w.t.Helper()
	fo, err := w.st.GetOrCreateFolder(context.Background(), account, name)
	w.must(err)
	w.must(w.st.ResetFolder(context.Background(), fo.ID, 1))
	fo.UIDValidity = 1
	return fo
}

var offlineDate = time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)

// save stores message n in a folder at the next UID and returns the
// location's ID.
func (w *offlineWorld) save(fo *store.Folder, n int, flags ...string) int64 {
	w.t.Helper()
	return w.saveAt(fo, n, offlineDate, flags...)
}

// saveAt is save with the time the message was sent and received.
func (w *offlineWorld) saveAt(fo *store.Folder, n int, at time.Time, flags ...string) int64 {
	w.t.Helper()
	ctx := context.Background()
	w.uid++
	m := store.MessageMeta{SHA256: fmt.Sprintf("0f%062x", n), Size: int64(n), StoredPath: fmt.Sprintf("p%d", n), SentAt: &at,
		Subject: fmt.Sprintf("subject %d", n), IndexData: store.IndexData{BodyText: fmt.Sprintf("body %d", n), HasAttachment: true, AttachmentNames: []string{"a.pdf"}}}
	lk, ok, err := w.st.NewLookup(fo.AccountID).Find(ctx, m.SHA256)
	if err != nil || !ok {
		w.t.Fatalf("lookup: %v %v", ok, err)
	}
	m.Known, m.Lookup = lk.Known, &lk
	_, err = w.st.SaveBatch(ctx, fo.ID, w.uid, []store.MessageMeta{m},
		[]store.Location{{FolderID: fo.ID, UIDValidity: fo.UIDValidity, UID: w.uid, Flags: flags, InternalDate: at}})
	w.must(err)
	var id int64
	w.must(w.c.QueryRow(ctx, `SELECT id FROM message_locations WHERE folder_id = $1 AND uid = $2`, fo.ID, int64(w.uid)).Scan(&id))
	return id
}

// receive delivers message n into a journal account.
func (w *offlineWorld) receive(account int64, n int, rcpts ...string) {
	w.t.Helper()
	m := store.MessageMeta{SHA256: fmt.Sprintf("0f%062x", n), Size: int64(n), StoredPath: fmt.Sprintf("p%d", n), SentAt: &offlineDate,
		IndexData: store.IndexData{BodyText: fmt.Sprintf("body %d", n)}}
	lk, _, err := w.st.NewLookup(account).Find(context.Background(), m.SHA256)
	w.must(err)
	m.Known, m.Lookup = lk.Known, &lk
	_, err = w.st.ReceiveMessage(context.Background(), account, m,
		store.Envelope{MailFrom: "sender@example.com", RcptTo: rcpts, ReceivedAt: offlineDate, HELO: "mx.example.com"}, func() bool { return true })
	w.must(err)
}

// journal creates a journal account of owner.
func (w *offlineWorld) journal(owner *store.User, name string) *store.Account {
	w.t.Helper()
	a := &store.Account{Name: name, Enabled: true, OwnerID: &owner.ID}
	w.must(w.st.CreateSMTPAccount(context.Background(), a, []string{name + "@archive.test"}))
	return a
}

// settled returns once every transaction so far has ended: the feed stops
// before the oldest open one, and other tests share the server.
func (w *offlineWorld) settled() {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Limit(w.t))
	defer cancel()
	var xid string
	w.must(w.c.QueryRow(ctx, `SELECT pg_current_xact_id()::text`).Scan(&xid))
	for done := false; !done; {
		if err := w.c.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot()) > $1::text::xid8`, xid).Scan(&done); err != nil {
			w.t.Fatalf("waiting for the open transactions of the server to end: %v", err)
		}
	}
}

// offlineCopy is a device and its copy. An entry is kept as the server
// sent it, so that a field this client does not know is compared too.
type offlineCopy struct {
	w *offlineWorld
	tokens
	cursor   string
	tags     map[int64]string // the accounts by ID
	accounts map[int64]string // their objects
	entries  map[int64]offlineEntry
	resyncs  int
	pages    int // of all feed answers
	// The texts by SHA-256 and tag, and the envelopes by location, as the
	// server sent them.
	texts     map[offlineTextKey]string
	envelopes map[int64]string
}

type offlineTextKey struct{ sha, tag string }

type offlineEntry struct {
	account int64
	raw     string
}

// offlineDevice signs in a device whose confirm carries the page's
// offlineCopy field, in the browser of f's user.
func (f *authFixture) offlineDevice() tokens {
	f.t.Helper()
	return f.grant(codeForm(f.confirmDevice(func(b map[string]any) { b["offlineCopy"] = true })))
}

func (w *offlineWorld) copyOf(tok tokens) *offlineCopy {
	return &offlineCopy{w: w, tokens: tok, texts: map[offlineTextKey]string{}, envelopes: map[int64]string{}}
}

// get calls a route with a token and decodes a 200 into out. It returns
// the status and the body.
func (f *authFixture) get(token, path string, out any) (int, string) {
	f.t.Helper()
	resp, body := f.getRaw(path, map[string]string{"Authorization": "Bearer " + token})
	if resp.StatusCode == http.StatusOK && out != nil {
		if err := json.Unmarshal([]byte(body), out); err != nil {
			f.t.Fatalf("%s: %v in %s", path, err, body)
		}
	}
	return resp.StatusCode, body
}

func changesPath(cursor string) string {
	return "/api/offline/changes?cursor=" + url.QueryEscape(cursor)
}

func walkPath(account int64, after string) string {
	p := fmt.Sprintf("/api/offline/accounts/%d/locations", account)
	if after != "" {
		p += "?after=" + url.QueryEscape(after)
	}
	return p
}

// offlinePage is an answer of the feed or the walk.
type offlinePage struct {
	Cursor    string
	More      bool
	LeaseDays int
	Accounts  []struct {
		ID  int64
		Tag string
	}
	Changes   []json.RawMessage
	Locations []json.RawMessage
	After     *string
}

func (c *offlineCopy) entry(raw json.RawMessage) (id int64, e offlineEntry, removed bool) {
	c.w.t.Helper()
	var l struct {
		ID, Account int64
		Removed     bool
	}
	c.w.must(json.Unmarshal(raw, &l))
	return l.ID, offlineEntry{l.Account, string(raw)}, l.Removed
}

// walk is a fresh walk of an account.
func (c *offlineCopy) walk(account int64) map[int64]offlineEntry {
	c.w.t.Helper()
	out := map[int64]offlineEntry{}
	for after := ""; ; {
		var p offlinePage
		if st, body := c.w.get(c.access, walkPath(account, after), &p); st != 200 {
			c.w.t.Fatalf("walk of account %d: %d %s", account, st, body)
		}
		for _, raw := range p.Locations {
			id, e, _ := c.entry(raw)
			if _, twice := out[id]; twice {
				c.w.t.Fatalf("location %d twice in a walk", id)
			}
			out[id] = e
		}
		if p.After == nil {
			return out
		}
		after = *p.After
	}
}

// readAccounts returns the objects of GET /api/offline/accounts by ID,
// without those that have no offline copy.
func (c *offlineCopy) readAccounts() map[int64]string {
	c.w.t.Helper()
	var list struct{ Accounts []json.RawMessage }
	if st, body := c.w.get(c.access, "/api/offline/accounts", &list); st != 200 {
		c.w.t.Fatalf("accounts: %d %s", st, body)
	}
	out := map[int64]string{}
	for _, raw := range list.Accounts {
		var a struct {
			ID      int64
			Offline bool
		}
		c.w.must(json.Unmarshal(raw, &a))
		if a.Offline {
			out[a.ID] = string(raw)
		}
	}
	return out
}

// sync follows the feed to its end, or starts again where it must. It
// reads the accounts only when their tags or their set changed.
func (c *offlineCopy) sync() {
	c.w.t.Helper()
	c.w.settled()
	for range 10_000 {
		if c.cursor == "" {
			c.resyncs++
			c.tags, c.accounts, c.entries = map[int64]string{}, map[int64]string{}, map[int64]offlineEntry{}
		}
		var p offlinePage
		st, body := c.w.get(c.access, changesPath(c.cursor), &p)
		if st == http.StatusGone {
			c.cursor = ""
			continue
		}
		if st != 200 {
			c.w.t.Fatalf("changes: %d %s", st, body)
		}
		c.pages++
		for _, raw := range p.Changes {
			id, e, removed := c.entry(raw)
			if removed {
				delete(c.entries, id)
			} else {
				c.entries[id] = e
			}
		}
		tags := map[int64]string{}
		for _, a := range p.Accounts {
			tags[a.ID] = a.Tag
			if _, had := c.tags[a.ID]; !had {
				maps.Copy(c.entries, c.walk(a.ID))
			}
		}
		maps.DeleteFunc(c.entries, func(_ int64, e offlineEntry) bool { _, ok := tags[e.account]; return !ok })
		if !maps.Equal(tags, c.tags) {
			c.accounts = c.readAccounts()
		}
		c.tags, c.cursor = tags, p.Cursor
		c.fill()
		if !p.More {
			return
		}
	}
	c.w.t.Fatal("the feed does not end")
}

// check compares the copy with a fresh walk, with the accounts as they
// are now, and with the database, read without the code under test.
func (c *offlineCopy) check(user int64) {
	c.w.t.Helper()
	if now := c.readAccounts(); !maps.Equal(now, c.accounts) {
		c.w.t.Fatalf("the copy has the accounts %v, the server %v", c.accounts, now)
	}
	if got, want := slices.Sorted(maps.Keys(c.tags)), slices.Sorted(maps.Keys(c.accounts)); !slices.Equal(got, want) {
		c.w.t.Fatalf("the feed lists the accounts %v, the accounts route %v", got, want)
	}
	fresh := map[int64]offlineEntry{}
	for id := range c.tags {
		maps.Copy(fresh, c.walk(id))
	}
	if !maps.Equal(fresh, c.entries) {
		c.w.t.Fatalf("the copy has %v,\na fresh walk %v", c.entries, fresh)
	}
	rows, err := c.w.c.Query(context.Background(), `
		SELECT l.id, f.account_id, l.folder_id, l.message_sha256::text, m.size, l.uidvalidity, l.uid, l.flags, l.gone_at, l.internal_date,
		       m.sent_at, m.sort_at, EXISTS (SELECT 1 FROM envelopes e WHERE e.location_id = l.id)
		FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN accounts a ON a.id = f.account_id
		JOIN users u ON u.id = a.owner_id JOIN customer_groups g ON g.id = u.group_id
		JOIN messages m ON m.store_id = l.store_id AND m.sha256 = l.message_sha256
		WHERE a.owner_id = $1 AND (a.content_encryption = 'off' OR NOT g.no_offline_copies)`, user)
	c.w.must(err)
	n := 0
	for rows.Next() {
		n++
		var want, got offlineLocationJSON
		var envelope bool
		c.w.must(rows.Scan(&want.ID, &want.Account, &want.Folder, &want.SHA256, &want.Size, &want.UIDValidity, &want.UID, &want.Flags,
			&want.GoneAt, &want.InternalDate, &want.SentAt, &want.SortAt, &envelope))
		c.w.must(json.Unmarshal([]byte(c.entries[want.ID].raw), &got))
		if got.Text == "" || (got.Envelope != nil) != envelope {
			c.w.t.Fatalf("location %d: text %q, envelope %v, want one: %v", want.ID, got.Text, got.Envelope, envelope)
		}
		got.Text, got.Envelope, got.Annotation = "", nil, nil
		for _, p := range []**time.Time{&want.GoneAt, &want.InternalDate, &want.SentAt, &want.SortAt} {
			*p = utcPtr(*p)
		}
		g, _ := json.Marshal(got)
		d, _ := json.Marshal(want)
		if string(g) != string(d) {
			c.w.t.Fatalf("the copy has %s, the database %s", g, d)
		}
	}
	c.w.must(rows.Err())
	if n != len(c.entries) {
		c.w.t.Fatalf("the copy has %d locations, the database %d", len(c.entries), n)
	}
	c.checkContents()
}

// post sends a JSON body with a token and returns the answer whole. The
// error is that of reading it: an answer that was cut off.
func (f *authFixture) post(token, path string, body any) (*http.Response, string, error) {
	f.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", f.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	return resp, string(out), err
}

// contentAnswer is an answer of POST /api/offline/content. raw is each
// record without its location.
type contentAnswer struct {
	texts, envelopes []contentRecord
	end              offlineContentEndJSON
	lines            []string
}

type contentRecord struct {
	Type, SHA256, Tag, Value string
	Location                 int64
	raw                      string
}

func (f *authFixture) content(token string, body any) contentAnswer {
	f.t.Helper()
	resp, out, err := f.post(token, "/api/offline/content", body)
	if err != nil || resp.StatusCode != 200 {
		f.t.Fatalf("content %v: %d %v %s", body, resp.StatusCode, err, out)
	}
	a := contentAnswer{lines: strings.Split(strings.TrimSuffix(out, "\n"), "\n")}
	for i, line := range a.lines {
		var r contentRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			f.t.Fatalf("record %d: %v in %s", i, err, line)
		}
		r.raw = strings.Replace(line, fmt.Sprintf(`"location":%d,`, r.Location), "", 1)
		switch {
		case r.Type == "end" && i == len(a.lines)-1:
			if err := json.Unmarshal([]byte(line), &a.end); err != nil {
				f.t.Fatal(err)
			}
		case r.Type == "text":
			a.texts = append(a.texts, r)
		case r.Type == "envelope":
			a.envelopes = append(a.envelopes, r)
		default:
			f.t.Fatalf("record %d of %d: %s", i, len(a.lines), line)
		}
	}
	if a.end.Type != "end" {
		f.t.Fatalf("no last record: %s", out)
	}
	return a
}

func (c *offlineCopy) location(id int64) (l offlineLocationJSON) {
	c.w.t.Helper()
	if e, ok := c.entries[id]; ok {
		c.w.must(json.Unmarshal([]byte(e.raw), &l))
	}
	return l
}

// fill drops the texts and envelopes that no entry names, and asks for
// those that are missing, 200 at a time and as often as the answers leave
// something over. A record of another state than the entry's is not kept.
func (c *offlineCopy) fill() {
	c.w.t.Helper()
	named, missing := map[offlineTextKey]bool{}, map[string][]int64{}
	for _, id := range slices.Sorted(maps.Keys(c.entries)) {
		l := c.location(id)
		k := offlineTextKey{l.SHA256, l.Text}
		if _, ok := c.texts[k]; !ok && !named[k] {
			missing["text"] = append(missing["text"], id)
		}
		named[k] = true
		if l.Envelope != nil && !strings.Contains(c.envelopes[id], fmt.Sprintf(`"sha256":%q,"value":%q`, l.SHA256, *l.Envelope)) {
			delete(c.envelopes, id)
			missing["envelopes"] = append(missing["envelopes"], id)
		}
	}
	maps.DeleteFunc(c.texts, func(k offlineTextKey, _ string) bool { return !named[k] })
	maps.DeleteFunc(c.envelopes, func(id int64, _ string) bool { return c.location(id).Envelope == nil })
	for kind, ids := range missing {
		for len(ids) > 0 {
			n := min(len(ids), offlineContentIDs)
			a := c.w.content(c.access, map[string]any{kind: ids[:n]})
			for _, r := range a.texts {
				if l := c.location(r.Location); l.SHA256 == r.SHA256 && l.Text == r.Tag {
					c.texts[offlineTextKey{r.SHA256, r.Tag}] = r.raw
				}
			}
			for _, r := range a.envelopes {
				if l := c.location(r.Location); l.SHA256 == r.SHA256 && l.Envelope != nil && *l.Envelope == r.Value {
					c.envelopes[r.Location] = r.raw
				}
			}
			ids = append(append(a.end.OverLimit.Text, a.end.OverLimit.Envelopes...), ids[n:]...)
		}
	}
}

// checkContents compares the texts and envelopes with a fresh fetch of
// those of every location, and their plain fields with the database.
func (c *offlineCopy) checkContents() {
	c.w.t.Helper()
	texts, envelopes := map[offlineTextKey]string{}, map[int64]string{}
	for ids := range slices.Chunk(slices.Sorted(maps.Keys(c.entries)), offlineContentIDs/2) {
		a := c.w.content(c.access, map[string]any{"text": ids, "envelopes": ids})
		if len(a.texts) != len(ids) || len(a.end.NotAvailable.Text) != 0 {
			c.w.t.Fatalf("%d texts of %d locations: %+v", len(a.texts), len(ids), a.end)
		}
		for _, r := range a.texts {
			texts[offlineTextKey{r.SHA256, r.Tag}] = r.raw
		}
		for _, r := range a.envelopes {
			envelopes[r.Location] = r.raw
		}
	}
	if !maps.Equal(texts, c.texts) {
		c.w.t.Fatalf("the copy has the texts %v,\na fresh fetch %v", c.texts, texts)
	}
	if !maps.Equal(envelopes, c.envelopes) {
		c.w.t.Fatalf("the copy has the envelopes %v,\na fresh fetch %v", c.envelopes, envelopes)
	}
	for k, raw := range texts {
		var n int
		var got offlineTextJSON
		c.w.must(json.Unmarshal([]byte(raw), &got))
		if _, err := fmt.Sscanf(k.sha, "0f%x", &n); err != nil {
			c.w.t.Fatal(err)
		}
		if got.Body != fmt.Sprintf("body %d", n) || got.Thread != k.sha || got.Size != int64(n) {
			c.w.t.Fatalf("the text of message %d: %s", n, raw)
		}
	}
}
