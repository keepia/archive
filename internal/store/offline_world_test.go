package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/crypto"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// The test world of the offline feed (#245, part 1): an archive, its
// feed, and a client that keeps an offline copy as a device does.

type offlineWorld struct {
	t    *testing.T
	ctx  context.Context
	st   *store.Store
	url  string
	c    *pgx.Conn
	feed *store.OfflineFeed
	key  []byte
	log  *bytes.Buffer // the feed's log lines
	uid  uint32

	// What each text tag stood for, per message, and what each envelope
	// value of a location stood for: one tag, one state.
	tagState, stateTag, envState map[string]string
}

func newOfflineWorld(t *testing.T) *offlineWorld {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	w := &offlineWorld{t: t, ctx: context.Background(), st: st, url: url, c: connect(t, url), log: &bytes.Buffer{},
		key: bytes.Repeat([]byte{7}, crypto.KeySize), tagState: map[string]string{}, stateTag: map[string]string{}, envState: map[string]string{}}
	w.feed = w.newFeed()
	return w
}

// newFeed is the feed of another process with the same secret key.
func (w *offlineWorld) newFeed() *store.OfflineFeed { w.t.Helper(); return w.feedOf(w.st) }

func (w *offlineWorld) feedOf(st *store.Store) *store.OfflineFeed {
	w.t.Helper()
	sealer, err := crypto.NewSealer(w.key)
	if err != nil {
		w.t.Fatal(err)
	}
	return st.OfflineFeed(sealer, slog.New(slog.NewTextHandler(w.log, nil)))
}

func (w *offlineWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *offlineWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.c.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

func (w *offlineWorld) str(sql string, args ...any) string {
	w.t.Helper()
	var s string
	if err := w.c.QueryRow(w.ctx, "SELECT ("+sql+")::text", args...).Scan(&s); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

func (w *offlineWorld) epoch() string { w.t.Helper(); return w.str(`SELECT epoch FROM offline_feed`) }

func (w *offlineWorld) user(name string) *store.User {
	w.t.Helper()
	g, err := w.st.GetGroupByName(w.ctx, "Default")
	w.must(err)
	return w.userIn(name, g.ID)
}

func (w *offlineWorld) userIn(name string, group int64) *store.User {
	w.t.Helper()
	u, err := w.st.CreateUserInGroup(w.ctx, store.NewUser{Name: name, PasswordHash: "h", GroupID: group})
	w.must(err)
	return u
}

func (w *offlineWorld) device(user int64) int64 {
	w.t.Helper()
	var id int64
	w.must(w.c.QueryRow(w.ctx, `INSERT INTO devices (user_id, client, name, scopes, offline_copy, access_hash, access_expires_at, refresh_expires_at)
		VALUES ($1, 'archivum-mac', 'Mac', '{read}', true, $2, now() + interval '15 minutes', now() + interval '60 days') RETURNING id`,
		user, randomHash(w.t)).Scan(&id))
	return id
}

// imap creates an IMAP account of owner with an INBOX at UIDVALIDITY 1.
func (w *offlineWorld) imap(owner *store.User, name string) (*store.Account, *store.Folder) {
	w.t.Helper()
	a := &store.Account{Kind: store.KindIMAP, Name: name, OwnerID: &owner.ID, Host: "h", Port: 993,
		TLSMode: store.TLSModeTLS, Username: "u", PasswordEnc: []byte{1}}
	w.must(w.st.CreateAccount(w.ctx, a))
	return a, w.folder(a.ID, "INBOX")
}

func (w *offlineWorld) folder(account int64, name string) *store.Folder {
	w.t.Helper()
	fo, err := w.st.GetOrCreateFolder(w.ctx, account, name)
	w.must(err)
	w.must(w.st.ResetFolder(w.ctx, fo.ID, 1))
	fo.UIDValidity = 1
	return fo
}

func (w *offlineWorld) journal(owner *store.User, name string) *store.Account {
	w.t.Helper()
	return createSMTPAccount(w.t, w.st, &owner.ID, name, name+"@archive.test")
}

// account reads an account again: its version and owner may have changed.
func (w *offlineWorld) account(id int64) *store.Account {
	w.t.Helper()
	a, err := w.st.GetAccount(w.ctx, id)
	w.must(err)
	return a
}

// offlineMeta is message n; it has an attachment, every third message has
// no date, and every second one answers another.
func offlineMeta(n int) store.MessageMeta {
	m := store.MessageMeta{SHA256: fmt.Sprintf("0f%062x", n), Size: int64(n), StoredPath: fmt.Sprintf("p%d", n),
		Subject: fmt.Sprintf("subject %d", n), IndexData: store.IndexData{BodyText: fmt.Sprintf("body %d", n),
			HasAttachment: true, AttachmentNames: []string{"a.pdf"}}}
	if n%3 != 0 {
		m.SentAt = old
	}
	m.MessageID, m.From, m.To, m.Cc = fmt.Sprintf("m%d@example.com", n), "Ada <ada@example.com>", "Bob <bob@example.com>", "cc@example.com"
	if n%2 == 1 {
		m.InReplyTo, m.ReferenceIDs, m.ThreadID = "first@example.com", []string{"first@example.com", "second@example.com"}, "first@example.com"
	}
	return m
}

// save stores message n in a folder at the next UID, as a sync does with
// its store lookup, and returns the location.
func (w *offlineWorld) save(fo *store.Folder, n int, flags ...string) int64 {
	w.t.Helper()
	id, err := w.trySave(fo, n, flags...)
	w.must(err)
	return id
}

func (w *offlineWorld) trySave(fo *store.Folder, n int, flags ...string) (int64, error) {
	w.t.Helper()
	w.uid++
	m := offlineMeta(n)
	lk, ok, err := w.st.NewLookup(fo.AccountID).Find(w.ctx, m.SHA256)
	if err != nil || !ok {
		return 0, fmt.Errorf("lookup: %v %w", ok, err)
	}
	m.Known, m.Lookup = lk.Known, &lk
	loc := store.Location{FolderID: fo.ID, UIDValidity: fo.UIDValidity, UID: w.uid, Flags: flags, InternalDate: *old}
	if _, err := w.st.SaveBatch(w.ctx, fo.ID, w.uid, []store.MessageMeta{m}, []store.Location{loc}); err != nil {
		return 0, err
	}
	var id int64
	err = w.c.QueryRow(w.ctx, `SELECT id FROM message_locations WHERE folder_id = $1 AND uid = $2 AND uidvalidity = $3`,
		fo.ID, int64(w.uid), int64(fo.UIDValidity)).Scan(&id)
	return id, err
}

func (w *offlineWorld) receive(account int64, n int, rcpts ...string) (int64, error) {
	m := offlineMeta(n)
	env := store.Envelope{MailFrom: "sender@example.com", RcptTo: rcpts, ReceivedAt: *old, HELO: "mx.example.com"}
	lk, _, err := w.st.NewLookup(account).Find(w.ctx, m.SHA256)
	if err != nil {
		return 0, err
	}
	m.Known, m.Lookup = lk.Known, &lk
	if _, err := w.st.ReceiveMessage(w.ctx, account, m, env, present); err != nil {
		return 0, err
	}
	var id int64
	err = w.c.QueryRow(w.ctx, `SELECT l.id FROM message_locations l JOIN folders f ON f.id = l.folder_id
		WHERE f.account_id = $1 AND l.message_sha256 = $2 ORDER BY l.id DESC LIMIT 1`, account, m.SHA256).Scan(&id)
	return id, err
}

// copyOf is the copy a location shows.
func (w *offlineWorld) copyOf(location int64) store.MessageKey {
	w.t.Helper()
	var k store.MessageKey
	w.must(w.c.QueryRow(w.ctx, `SELECT store_id, message_sha256::text FROM message_locations WHERE id = $1`, location).Scan(&k.Store, &k.SHA256))
	return k
}

// extract stores attachment texts for a copy as the extraction job does,
// for the locations that need them.
func (w *offlineWorld) extract(k store.MessageKey, texts ...store.AttachmentText) error {
	needed, err := w.st.AttachmentTextNeeded(w.ctx, k)
	if err != nil {
		return err
	}
	v, err := w.st.AttachmentIndexState(w.ctx, k)
	if err != nil {
		return err
	}
	_, err = w.st.SaveAttachmentTexts(w.ctx, k, texts, needed, v)
	return err
}

// reindex extracts a copy's index data again, as after an upgrade: the
// same version makes the same text of a message.
func (w *offlineWorld) reindex(k store.MessageKey) error {
	if _, err := w.c.Exec(w.ctx, `UPDATE messages SET index_version = 1 WHERE store_id = $1 AND sha256 = $2`, k.Store, k.SHA256); err != nil {
		return err
	}
	var n int
	if _, err := fmt.Sscanf(k.SHA256, "0f%x", &n); err != nil {
		return err
	}
	_, err := w.st.SetIndexData(w.ctx, []store.Indexed{{SHA256: k.SHA256, Store: k.Store, IndexData: offlineMeta(n).IndexData}})
	return err
}

// settled returns once every transaction so far has ended: the feed stops
// before the oldest open one, and other tests share the server.
func (w *offlineWorld) settled() {
	w.t.Helper()
	xid := w.str(`SELECT pg_current_xact_id()`)
	waitForRow(w.t, w.c, make(chan error), "the open transactions of the server to end",
		`SELECT count(*) FROM (SELECT 1) x WHERE pg_snapshot_xmin(pg_current_snapshot()) > $1::text::xid8`, xid)
}

// offlineClient keeps the offline copy of a user's device.
type offlineClient struct {
	w            *offlineWorld
	user, device int64
	cursor       string
	accounts     map[int64]bool
	locs         map[int64]store.OfflineLocation
	resyncs      int
	pages        int // of the last sync
	annotates    bool

	offlineContents
}

func (w *offlineWorld) client(user int64) *offlineClient {
	w.t.Helper()
	c := &offlineClient{w: w, user: user, device: w.device(user), offlineContents: newOfflineContents()}
	c.sync()
	c.resyncs = 0
	return c
}

// walk is a fresh walk of an account.
func (c *offlineClient) walk(account int64) map[int64]store.OfflineLocation {
	c.w.t.Helper()
	out := map[int64]store.OfflineLocation{}
	for after := ""; ; {
		p, err := c.w.feed.Walk(c.w.ctx, c.user, c.device, account, after)
		c.w.must(err)
		for _, l := range p.Locations {
			if _, twice := out[l.ID]; twice {
				c.w.t.Fatalf("location %d twice in a walk", l.ID)
			}
			out[l.ID] = l
		}
		if p.After == "" {
			return out
		}
		after = p.After
	}
}

// take applies a page: accounts that left go with their locations, new
// ones are walked.
func (c *offlineClient) take(p store.OfflinePage) {
	c.w.t.Helper()
	for _, l := range p.Locations {
		c.locs[l.ID] = l
	}
	for _, id := range p.Removed {
		delete(c.locs, id)
	}
	now := map[int64]bool{}
	for _, a := range p.Scope.Accounts {
		now[a.ID] = true
		if !c.accounts[a.ID] {
			maps.Copy(c.locs, c.walk(a.ID))
		}
	}
	for id, l := range c.locs {
		if !now[l.AccountID] {
			delete(c.locs, id)
		}
	}
	c.accounts, c.cursor = now, p.Cursor
	c.fill()
}

// sync follows the feed to its end, or starts again where it must.
func (c *offlineClient) sync() {
	c.w.t.Helper()
	c.w.settled()
	for c.pages = 1; ; c.pages++ {
		if c.cursor == "" {
			c.resyncs++
			c.accounts, c.locs = map[int64]bool{}, map[int64]store.OfflineLocation{}
		}
		p, err := c.w.feed.Changes(c.w.ctx, c.user, c.device, c.cursor)
		if errors.Is(err, store.ErrResyncRequired) {
			c.cursor = ""
			continue
		}
		c.w.must(err)
		c.take(p)
		if !p.More {
			return
		}
		if c.pages > 10_000 {
			c.w.t.Fatal("the feed does not end")
		}
	}
}

// next reads one page and applies it.
func (c *offlineClient) next() store.OfflinePage {
	c.w.t.Helper()
	c.w.settled()
	p, err := c.w.feed.Changes(c.w.ctx, c.user, c.device, c.cursor)
	c.w.must(err)
	c.take(p)
	return p
}

// changed reads one page, which must hold these locations, changed or
// removed, and no others, and leaves the copy complete.
func (c *offlineClient) changed(ids ...int64) store.OfflinePage {
	c.w.t.Helper()
	p := c.next()
	got := slices.Clone(p.Removed)
	for _, l := range p.Locations {
		got = append(got, l.ID)
	}
	slices.Sort(got)
	slices.Sort(ids)
	if !slices.Equal(got, ids) {
		c.w.t.Fatalf("entries of locations %v, want %v", got, ids)
	}
	c.check()
	return p
}

// check compares the copy with a fresh walk and with the database, read
// without the code under test: the locations of the user's own accounts
// but the blocked ones, what their text is made of, and their envelopes.
func (c *offlineClient) check() {
	c.w.t.Helper()
	w := c.w
	fresh := map[int64]store.OfflineLocation{}
	for id := range c.accounts {
		maps.Copy(fresh, c.walk(id))
	}
	for id, l := range fresh {
		if !reflect.DeepEqual(l, c.locs[id]) {
			w.t.Fatalf("location %d: the copy has %+v, a fresh walk %+v", id, c.locs[id], l)
		}
	}
	if len(fresh) != len(c.locs) {
		w.t.Fatalf("the copy has %d locations, a fresh walk %d", len(c.locs), len(fresh))
	}
	rows, err := w.c.Query(w.ctx, `
		SELECT l.id, f.account_id, l.folder_id, l.message_sha256::text, l.uidvalidity, l.uid, l.flags, l.gone_at, l.internal_date,
		       concat_ws(' ', 'v' || m.index_version, CASE WHEN m.sent_at IS NULL THEN m.created_at::text END,
		           CASE WHEN l.attachment_text_ok THEN (
		               SELECT max(s.version) || ':' || string_agg(x.part_index || x.status || x.ocr_version, ',' ORDER BY x.part_index)
		               FROM attachment_texts x JOIN attachment_index_state s USING (store_id, message_sha256)
		               WHERE x.store_id = l.store_id AND x.message_sha256 = l.message_sha256) END),
		       coalesce((SELECT md5(row(e.mail_from, e.rcpt_to, e.received_at, e.client_ip, e.helo, e.sealed)::text)
		                 FROM envelopes e WHERE e.location_id = l.id), ''), l.store_id,
		       CASE WHEN $2 THEN coalesce((SELECT n.version::text FROM message_annotations n WHERE n.user_id = $1 AND n.sha256 = l.message_sha256), '') END
		FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN accounts a ON a.id = f.account_id
		JOIN users u ON u.id = a.owner_id JOIN customer_groups g ON g.id = u.group_id
		JOIN messages m ON m.store_id = l.store_id AND m.sha256 = l.message_sha256
		WHERE a.owner_id = $1 AND (a.content_encryption = 'off' OR NOT g.no_offline_copies)`, c.user, c.annotates)
	w.must(err)
	stores, err := w.st.OfflineStores(w.ctx, slices.Collect(maps.Keys(c.accounts)))
	w.must(err)
	n := 0
	for rows.Next() {
		n++
		var (
			id, account, folder, uidv, uid, storeID int64
			sha, state, env                         string
			flags                                   []string
			gone, internal                          *time.Time
			annotation                              *string
		)
		w.must(rows.Scan(&id, &account, &folder, &sha, &uidv, &uid, &flags, &gone, &internal, &state, &env, &storeID, &annotation))
		l, ok := c.locs[id]
		if !ok {
			w.t.Fatalf("location %d (%s) is not in the copy", id, sha)
		}
		if l.AccountID != account || l.FolderID != folder || l.SHA256 != sha || int64(l.UIDValidity) != uidv || int64(l.UID) != uid ||
			!slices.Equal(l.Flags, flags) || !sameTime(l.GoneAt, gone) || !sameTime(l.InternalDate, internal) || (l.Envelope == "") != (env == "") {
			w.t.Fatalf("location %d: the copy has %+v; the database %d %d %s %d %d %v %v", id, l, account, folder, sha, uidv, uid, flags, gone)
		}
		if !reflect.DeepEqual(l.Annotation, annotation) {
			w.t.Fatalf("location %d: tags and notes %v, the database has %v", id, l.Annotation, annotation)
		}
		one := func(m map[string]string, key, val, what string) {
			if was, ok := m[key]; ok && was != val {
				w.t.Fatalf("location %d: %s: %q and %q", id, what, was, val)
			}
			m[key] = val
		}
		one(w.tagState, sha+l.Text, state, "one text tag for two states")
		one(w.stateTag, sha+state, l.Text, "two text tags for one state")
		if env != "" {
			one(w.envState, fmt.Sprint(id, l.Envelope), env, "one envelope value for two envelopes")
		}
		if !slices.Contains(stores, storeID) {
			w.t.Fatalf("location %d is in store %d; the feed reads %v", id, storeID, stores)
		}
	}
	w.must(rows.Err())
	if n != len(c.locs) {
		w.t.Fatalf("the copy has %d locations, the database %d", len(c.locs), n)
	}
	c.checkContents()
}

func sameTime(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }

// unchanged syncs and expects that nothing arrived and nothing was synced
// again.
func (c *offlineClient) unchanged() {
	c.w.t.Helper()
	was := c.resyncs
	c.changed()
	if c.resyncs != was {
		c.w.t.Fatal("synced again")
	}
}
