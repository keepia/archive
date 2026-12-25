package web

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	gomime "mime"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// The offline copy over HTTP (#245, part 3). internal/store tests every
// event of the feed; these tests cover the routes: who may call them, what
// they answer, and that a client which follows them has a complete copy.

const (
	batchEntries = `SELECT count(*) FROM audit_log WHERE action = 'device.sync_batch'`
	startEntries = `SELECT count(*) FROM audit_log WHERE action = 'device.sync_start'`
	resyncBody   = `{"error":"the offline copy must be synced again","code":"resync_required"}`
)

// TestOfflineSync: a first sync over several pages, then changes, a
// removal, a new account and the shape of every answer. Counter-proofs:
// hand out no after value (the walk ends after 1,000 locations); send the
// removals without "removed" (the client keeps the location).
func TestOfflineSync(t *testing.T) {
	w := newOfflineWorld(t)
	mail := w.imapAccount("mail", w.alice)
	inbox, big := w.folder(mail.ID, "INBOX"), w.folder(mail.ID, "Lists/big")
	jour := w.journal(w.alice, "journal")
	w.receive(jour.ID, 7, "someone@example.com")
	gone, kept := w.save(inbox, 1), w.save(inbox, 2, `\Seen`)
	// More than two pages in one folder.
	w.sql(`INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid)
		SELECT l.store_id, l.message_sha256, $2, 1, n FROM message_locations l, generate_series(1, 2100) n WHERE l.id = $1`, kept, big.ID)

	c := w.copyOf(w.offlineDevice())
	c.sync()
	c.check(w.alice.ID)
	if len(c.entries) != 2103 || c.resyncs != 1 {
		t.Fatalf("%d entries after %d first syncs", len(c.entries), c.resyncs)
	}
	var p offlinePage
	if st, _ := w.get(c.access, walkPath(mail.ID, ""), &p); st != 200 || len(p.Locations) != 1000 || p.After == nil {
		t.Fatalf("the first page: %d, %d locations", st, len(p.Locations))
	}

	// The shape: exactly the documented keys.
	keys := func(raw string) string {
		var m map[string]any
		w.must(json.Unmarshal([]byte(raw), &m))
		var k []string
		for name := range m {
			k = append(k, name)
		}
		slices.Sort(k)
		return strings.Join(k, " ")
	}
	_, body := w.get(c.access, changesPath(c.cursor), nil)
	if keys(body) != "accounts changes cursor leaseDays more" || !strings.Contains(body, `"leaseDays":30`) || !strings.Contains(body, `"changes":[]`) {
		t.Fatalf("changes: %s", body)
	}
	if got := keys(c.entries[kept].raw); got != "account envelope flags folder goneAt id internalDate sentAt sha256 size sortAt text uid uidValidity" {
		t.Fatalf("a location has %s", got)
	}
	if want := fmt.Sprintf(`"flags":["\\Seen"],"internalDate":%q`, "2026-03-02T10:00:00Z"); !strings.Contains(c.entries[kept].raw, want) || !strings.Contains(c.entries[kept].raw, `"envelope":null`) {
		t.Fatalf("location %s", c.entries[kept].raw)
	}
	if !strings.Contains(c.accounts[mail.ID], `"name":"mail","kind":"imap","removed":false,"offline":true,"folders":[{`) {
		t.Fatalf("account %s", c.accounts[mail.ID])
	}

	// Without a change the feed is empty.
	c.sync()
	pages := c.pages
	w.sql(`UPDATE message_locations SET flags = '{x}' WHERE id = $1`, kept)
	w.sql(`DELETE FROM message_locations WHERE id = $1`, gone)
	w.settled()
	_, body = w.get(c.access, changesPath(c.cursor), nil)
	if !strings.Contains(body, fmt.Sprintf(`{"id":%d,"removed":true}`, gone)) || strings.Count(body, `"id":`) != 4 {
		t.Fatalf("a change and a removal: %s", body)
	}
	c.sync()
	c.check(w.alice.ID)
	if c.pages != pages+1 {
		t.Fatalf("%d pages for two changes", c.pages-pages)
	}
	// More changes than a page holds.
	w.sql(`UPDATE message_locations SET flags = '{y}' WHERE folder_id = $1`, big.ID)
	second := w.imapAccount("second", w.alice)
	w.save(w.folder(second.ID, "INBOX"), 3)
	pages = c.pages
	c.sync()
	c.check(w.alice.ID)
	if c.pages != pages+3 || c.resyncs != 1 {
		t.Fatalf("%d pages for 2,101 changes, %d first syncs", c.pages-pages, c.resyncs)
	}
}

// TestOfflineAnnotation: a location has annotation only for a device with
// the scope annotate, in the walk and in the feed: null without tags and
// note, else the version of the entry. The answers of another device are
// the same, byte for byte, with and without entries. Counter-proofs: leave
// omitempty out of the field; send an empty string instead of null.
func TestOfflineAnnotation(t *testing.T) {
	w := newOfflineWorld(t)
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	loc, other := w.save(inbox, 1), w.save(inbox, 2)
	device := func(scope string) *offlineCopy {
		return w.copyOf(w.grant(codeForm(w.confirmDevice(func(b map[string]any) { b["scope"], b["offlineCopy"] = scope, true }))))
	}
	with, plain := device("read annotate"), device("read sync")
	with.sync()
	plain.sync()
	before := plain.entries[loc].raw
	has := func(what string, c *offlineCopy, id int64, want string) {
		t.Helper()
		var m map[string]json.RawMessage
		w.must(json.Unmarshal([]byte(c.entries[id].raw), &m))
		if got := string(m["annotation"]); got != want {
			t.Errorf("%s: annotation %q, want %q", what, got, want)
		}
		c.check(w.alice.ID)
	}
	change := func(c store.AnnotationChange) *store.Annotation {
		t.Helper()
		c.SHA256 = fmt.Sprintf("0f%062x", 1)
		r, err := w.st.ChangeAnnotations(context.Background(), w.alice.ID, []store.AnnotationChange{c})
		w.must(err)
		return r[0].Current
	}
	has("no entry", with, loc, "null")
	has("without the scope", plain, loc, "")

	a := change(store.AnnotationChange{AddTags: []string{"tag"}, Note: &store.NoteChange{Text: "note"}})
	with.sync()
	has("the feed", with, loc, `"`+a.Version.String()+`"`)
	has("another message", with, other, "null")
	w.settled()
	if _, body := w.get(plain.access, changesPath(plain.cursor), nil); !strings.Contains(body, `"more":false`) || !strings.Contains(body, `"changes":[]`) {
		t.Errorf("the feed without the scope: %s", body)
	}
	plain.sync()
	if got := plain.walk(inbox.AccountID)[loc].raw; got != before || plain.entries[loc].raw != before {
		t.Errorf("without the scope %s, before %s", got, before)
	}
	change(store.AnnotationChange{RemoveTags: []string{"tag"}, Note: &store.NoteChange{Base: a.NoteVersion}})
	with.sync()
	has("deleted", with, loc, "null")
}

// TestOfflineLease: the feed gives a device the configured period.
// TestOfflineSync has the default. Counter-proof: answer the default in
// handleOfflineChanges.
func TestOfflineLease(t *testing.T) {
	f := newAuthFixtureOpts(t, Options{Syncer: &archive.Syncer{}, Runner: &archive.Runner{}, DeviceOfflineDays: 7})
	f.addUser("alice", keyPassword, false)
	f.loginOK("alice", keyPassword)
	if st, body := f.get(f.offlineDevice().access, "/api/offline/changes", nil); st != 200 || !strings.Contains(body, `"leaseDays":7,`) {
		t.Fatalf("%d %s", st, body)
	}
}

// TestOfflineRandomSync: changes in random order; after each the client
// that follows the routes has what a fresh walk and the database have.
// Counter-proofs: leave "removed" out of the account's tag (its object in
// the copy is old); drop the entries of the feed (nothing changes).
func TestOfflineRandomSync(t *testing.T) {
	seed := rand.Uint64()
	if s := os.Getenv("OFFLINE_SEED"); s != "" {
		var err error
		if seed, err = strconv.ParseUint(s, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		if t.Failed() {
			t.Logf("run again with OFFLINE_SEED=%d", seed)
		}
	}()
	rnd := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // a test's order
	w := newOfflineWorld(t)
	// The steps can take more requests than a device has in a minute
	// (TestDeviceRequestLimit has that limit).
	w.server.apiKeyRate = auth.NewRate(1<<30, time.Hour)
	storetest.Deduplicate(t, w.st)
	bob := w.addUser("bob", keyPassword, false)
	users := []*store.User{w.alice, bob}
	var folders []*store.Folder
	var accounts []int64
	for i, u := range []*store.User{w.alice, w.alice, bob} {
		a := w.imapAccount(fmt.Sprintf("a%d", i), u)
		accounts = append(accounts, a.ID)
		folders = append(folders, w.folder(a.ID, "INBOX"), w.folder(a.ID, "Sent"))
	}
	jour := w.journal(w.alice, "journal")
	browser := w.as()
	browser.loginOK("bob", keyPassword)
	copies := []*offlineCopy{w.copyOf(w.offlineDevice()), w.copyOf(browser.offlineDevice())}

	n := 100
	location := `(SELECT id FROM message_locations ORDER BY md5(id::text || $1::text) LIMIT 1)`
	steps := []struct {
		name string
		do   func()
	}{
		{"save", func() { w.save(folders[rnd.IntN(len(folders))], rnd.IntN(20)+1) }},
		{"receive", func() { n++; w.receive(jour.ID, n, "a@example.com") }},
		{"flags", func() {
			w.sql(`UPDATE message_locations SET flags = ARRAY[$1::text] WHERE id = `+location, itoa(rnd.Int64N(1000)))
		}},
		{"gone", func() {
			w.sql(`UPDATE message_locations SET gone_at = now() WHERE id = `+location, itoa(rnd.Int64N(1000)))
		}},
		{"back", func() {
			w.sql(`UPDATE message_locations SET gone_at = NULL WHERE id = `+location, itoa(rnd.Int64N(1000)))
		}},
		{"delete", func() { w.sql(`DELETE FROM message_locations WHERE id = `+location, itoa(rnd.Int64N(1000))) }},
		{"text", func() {
			w.sql(`UPDATE messages SET index_version = index_version + 1 WHERE (store_id, sha256) =
				(SELECT store_id, message_sha256 FROM message_locations ORDER BY md5(id::text || $1::text) LIMIT 1)`, itoa(rnd.Int64N(1000)))
		}},
		{"renumber", func() {
			w.sql(`UPDATE folders SET uidvalidity = uidvalidity + 1 WHERE id = $1`, folders[rnd.IntN(len(folders))].ID)
		}},
		{"folder", func() { n++; w.folder(accounts[rnd.IntN(len(accounts))], fmt.Sprintf("f%d", n)) }},
		{"owner", func() {
			w.sql(`UPDATE accounts SET owner_id = $1 WHERE id = $2`, users[rnd.IntN(2)].ID, accounts[rnd.IntN(len(accounts))])
		}},
		{"removed", func() {
			id := accounts[rnd.IntN(len(accounts))]
			w.sql(`UPDATE accounts SET removed_at = CASE WHEN removed_at IS NULL THEN now() END WHERE id = $1`, id)
		}},
		{"account", func() {
			n++
			a := w.imapAccount(fmt.Sprintf("n%d", n), users[rnd.IntN(2)])
			accounts, folders = append(accounts, a.ID), append(folders, w.folder(a.ID, "INBOX"))
		}},
		{"setting", func() { w.sql(`UPDATE customer_groups SET no_offline_copies = NOT no_offline_copies`) }},
		{"epoch", func() { w.sql(`UPDATE offline_feed SET epoch = gen_random_uuid()`) }},
	}
	storetest.SetContentState(t, w.dbURL, accounts[1], "enabling")
	for i := range 60 {
		s := steps[rnd.IntN(len(steps))]
		s.do()
		for k, c := range copies {
			c.sync()
			c.check(users[k].ID)
		}
		if t.Failed() {
			t.Fatalf("after step %d, %s", i, s.name)
		}
	}
}

// TestOfflineTimeRange: every time of a location is kept within the years
// 1 to 9999 in UTC, the same in the walk and in the feed; a time inside
// stays as it is. Counter-proofs: json.Marshal instead of encodeJSON;
// leave out one side of timerange.In; compare the years before the
// conversion to UTC.
func TestOfflineTimeRange(t *testing.T) {
	w := newOfflineWorld(t)
	mail := w.imapAccount("mail", w.alice)
	inbox := w.folder(mail.ID, "INBOX")
	c := w.copyOf(w.offlineDevice())
	c.sync()
	keys := []string{"internalDate", "sentAt", "sortAt", "goneAt"}
	// Within the range in their own zone, outside it in UTC.
	zonedFirst := time.Date(1, 1, 1, 0, 0, 0, 0, time.FixedZone("", 14*3600))
	zonedLast := time.Date(9999, 12, 31, 23, 59, 59, 0, time.FixedZone("", -12*3600))
	for i, tt := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(-1, 6, 1, 0, 0, 0, 0, time.UTC), firstTime},
		{time.Date(0, 12, 31, 23, 59, 59, 0, time.UTC), firstTime},
		{time.Date(1, 1, 1, 0, 0, 1, 0, time.UTC), "0001-01-01T00:00:01Z"},
		{time.Date(9999, 12, 31, 23, 59, 58, 0, time.UTC), "9999-12-31T23:59:58Z"},
		{time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), lastTime},
		{time.Date(20000, 1, 1, 0, 0, 0, 0, time.UTC), lastTime},
		{zonedFirst, firstTime},
		{zonedLast, lastTime},
	} {
		id := w.saveAt(inbox, i+1, tt.at)
		w.sql(`UPDATE message_locations SET gone_at = $1 WHERE id = $2`, tt.at, id)
		// By the feed, for the device has the account already.
		c.sync()
		feed, walk := c.entries[id].raw, c.walk(mail.ID)[id].raw
		if feed == "" || feed != walk {
			t.Fatalf("%v: the feed has %q, the walk %q", tt.at, feed, walk)
		}
		var got map[string]any
		w.must(json.Unmarshal([]byte(feed), &got))
		for _, k := range keys {
			if got[k] != tt.want {
				t.Errorf("%v: %s is %v, want %s", tt.at, k, got[k], tt.want)
			}
		}
	}
	// The database's times come in the machine's zone, which can be UTC: the
	// same location with the zone kept.
	for want, at := range map[string]*time.Time{firstTime: &zonedFirst, lastTime: &zonedLast} {
		raw, err := encodeJSON(offlineLocation(store.OfflineLocation{InternalDate: at, SentAt: at, SortAt: at, GoneAt: at}))
		w.must(err)
		var got map[string]any
		w.must(json.Unmarshal(raw, &got))
		for _, k := range keys {
			if got[k] != want {
				t.Errorf("%v with its zone: %s is %v, want %s", at, k, got[k], want)
			}
		}
	}
	if c.resyncs != 1 {
		t.Errorf("%d first syncs", c.resyncs)
	}
}

// TestOfflineAccountTag: everything the accounts route says about an
// account is in its tag, by a change of each field in the database and by
// reflection over the objects. Counter-proofs: leave Removed, or the
// folders' UIDVALIDITY, out of the hashed object.
func TestOfflineAccountTag(t *testing.T) {
	w := newOfflineWorld(t)
	mail := w.imapAccount("mail", w.alice)
	inbox := w.folder(mail.ID, "INBOX")
	c := w.copyOf(w.offlineDevice())
	c.sync()
	for _, s := range []struct{ field, sql string }{
		{"name", `UPDATE accounts SET name = 'renamed' WHERE id = $1`},
		{"folder", `INSERT INTO folders (account_id, name, uidvalidity) VALUES ($1, 'New', 1)`},
		{"folder name", `UPDATE folders SET name = 'Newer' WHERE account_id = $1 AND name = 'New'`},
		{"folder delimiter", `UPDATE folders SET delimiter = '/' WHERE account_id = $1`},
		{"folder uidValidity", `UPDATE folders SET uidvalidity = 2 WHERE account_id = $1 AND name = 'INBOX'`},
		{"removed", `UPDATE accounts SET removed_at = now() WHERE id = $1`},
	} {
		tag, object := c.tags[mail.ID], c.accounts[mail.ID]
		w.sql(s.sql, mail.ID)
		c.sync()
		c.check(w.alice.ID)
		if c.tags[mail.ID] == tag || c.accounts[mail.ID] == object {
			t.Errorf("%s: tag %s then %s, object %s", s.field, tag, c.tags[mail.ID], c.accounts[mail.ID])
		}
	}
	tag := c.tags[mail.ID]
	w.save(inbox, 1)
	c.sync()
	if c.tags[mail.ID] != tag {
		t.Error("new mail changed the account's tag")
	}

	// Each field of the objects, those of a later version too.
	slash := "/"
	full := offlineAccountJSON{ID: 1, Name: "a", Kind: "imap", Offline: true, Folders: []offlineFolderJSON{{ID: 1, Name: "f", Delimiter: &slash, UIDValidity: 1}}}
	of := func(a offlineAccountJSON) string {
		s, err := offlineAccountTag(a)
		w.must(err)
		return s
	}
	other := func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Int64:
			v.SetInt(v.Int() + 1)
		case reflect.Uint32:
			v.SetUint(v.Uint() + 1)
		case reflect.String:
			v.SetString(v.String() + "x")
		case reflect.Bool:
			v.SetBool(!v.Bool())
		case reflect.Pointer, reflect.Slice:
			v.SetZero()
		default:
			t.Fatalf("a field of kind %s: say here how it changes", v.Kind())
		}
	}
	for i := range reflect.TypeFor[offlineAccountJSON]().NumField() {
		a := full
		other(reflect.ValueOf(&a).Elem().Field(i))
		if of(a) == of(full) {
			t.Errorf("%s is not in the tag", reflect.TypeFor[offlineAccountJSON]().Field(i).Name)
		}
	}
	for i := range reflect.TypeFor[offlineFolderJSON]().NumField() {
		a := full
		a.Folders = slices.Clone(full.Folders)
		other(reflect.ValueOf(&a.Folders[0]).Elem().Field(i))
		if of(a) == of(full) {
			t.Errorf("a folder's %s is not in the tag", reflect.TypeFor[offlineFolderJSON]().Field(i).Name)
		}
	}
}

// TestOfflineResync: the four cases of 410 over HTTP, each with the same
// answer, and the resync after it. Counter-proofs: answer
// ErrResyncRequired with 500; accept another device's cursor in
// checkCursor.
func TestOfflineResync(t *testing.T) {
	w := newOfflineWorld(t)
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	w.save(inbox, 1)
	c, other := w.copyOf(w.offlineDevice()), w.copyOf(w.offlineDevice())
	refused := func(name, cursor string) {
		t.Helper()
		if st, body := w.get(c.access, changesPath(cursor), nil); st != http.StatusGone || strings.TrimSpace(body) != resyncBody {
			t.Errorf("%s: %d %s", name, st, body)
		}
	}
	epoch := func() (s string) {
		w.must(w.c.QueryRow(context.Background(), `SELECT epoch::text FROM offline_feed`).Scan(&s))
		return s
	}
	c.sync()
	other.sync()
	before := epoch()
	refused("invented", "AAAA")
	refused("no base64url", "%%%")
	refused("cut", c.cursor[:len(c.cursor)-4])
	refused("another device's", other.cursor)
	var p offlinePage
	w.sql(`INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid)
		SELECT store_id, message_sha256, folder_id, 1, 1000 + n FROM message_locations, generate_series(1, 1001) n`)
	w.get(c.access, walkPath(inbox.AccountID, ""), &p)
	refused("an after value", *p.After)
	if epoch() != before {
		t.Fatal("a cursor that does not open set a new epoch")
	}
	// The horizon passed the cursor.
	w.sql(`UPDATE offline_feed SET horizon = pg_snapshot_xmax(pg_current_snapshot())`)
	refused("pruned", c.cursor)
	w.sql(`UPDATE offline_feed SET horizon = '0'`)
	// The database was set back: also a new epoch.
	w.sql(`UPDATE devices SET feed_xid = '3' WHERE id = $1`, c.id)
	refused("ahead of the database", c.cursor)
	if epoch() == before {
		t.Fatal("no new epoch for a database that was set back")
	}
	refused("the old epoch", c.cursor)
	c.sync()
	c.check(w.alice.ID)
	if c.resyncs != 2 {
		t.Fatalf("%d first syncs", c.resyncs)
	}
}

// TestOfflineWalkStart: a walk begins only without an after value, and
// then with device.sync_start before its page: an invented value, one of
// another device, account or epoch, and an audit log that cannot be
// written give no page. Counter-proofs: write the entry after the answer
// (the failing log sends the page); leave the epoch out of the check of
// after; accept another device's.
func TestOfflineWalkStart(t *testing.T) {
	w := newOfflineWorld(t)
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	second := w.folder(w.imapAccount("second", w.alice).ID, "INBOX")
	for i, fo := range []*store.Folder{inbox, second} {
		id := w.save(fo, i+1)
		w.sql(`INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid)
			SELECT store_id, message_sha256, folder_id, 1, 1000 + n FROM message_locations, generate_series(1, 1100) n WHERE id = $1`, id)
	}
	a, b := w.offlineDevice(), w.offlineDevice()
	start := func(tok tokens, account int64) string {
		t.Helper()
		var p offlinePage
		if st, body := w.get(tok.access, walkPath(account, ""), &p); st != 200 || p.After == nil {
			t.Fatalf("start: %d %s", st, body)
		}
		return *p.After
	}
	mine, others, elsewhere := start(a, inbox.AccountID), start(b, inbox.AccountID), start(a, second.AccountID)
	if n := w.count(startEntries + ` AND actor = 'device' AND user_name = 'alice' AND device_id = ` + itoa(a.id) + `
		AND device_name = 'Office Mac' AND target_type = 'account' AND target_id = '` + itoa(inbox.AccountID) + `' AND target_name = 'mail'
		AND group_id = (SELECT group_id FROM users WHERE name = 'alice')`); n != 1 {
		t.Fatalf("%d entries of the first walk", n)
	}
	var p offlinePage
	if st, body := w.get(a.access, walkPath(inbox.AccountID, mine), &p); st != 200 || len(p.Locations) != 101 || p.After != nil {
		t.Fatalf("the second page: %d %s", st, body)
	}
	if n := w.count(startEntries); n != 3 {
		t.Fatalf("%d entries, want one per started walk", n)
	}
	w.settled()
	var changes offlinePage
	w.get(a.access, changesPath(""), &changes)
	refused := func(name, after string) {
		t.Helper()
		if st, body := w.get(a.access, walkPath(inbox.AccountID, after), nil); st != http.StatusGone || strings.TrimSpace(body) != resyncBody {
			t.Errorf("%s: %d %s", name, st, body)
		}
	}
	refused("invented", "AAAA")
	refused("another device's", others)
	refused("another account's", elsewhere)
	refused("a cursor", changes.Cursor)
	w.sql(`UPDATE offline_feed SET epoch = gen_random_uuid()`)
	refused("the old epoch", mine)
	if n := w.count(startEntries); n != 3 {
		t.Fatalf("a refused value started a walk: %d entries", n)
	}

	mine = start(a, inbox.AccountID)
	breakAudit(t, w.dbURL)
	st, body := w.get(a.access, walkPath(inbox.AccountID, ""), nil)
	if st != http.StatusServiceUnavailable || strings.TrimSpace(body) != `{"error":"`+errAuditUnavailable+`"}` {
		t.Fatalf("without the audit log: %d %.200s", st, body)
	}
	// A further page and the feed write no entry.
	if st, body := w.get(a.access, walkPath(inbox.AccountID, mine), nil); st != 200 {
		t.Errorf("a further page without the audit log: %d %.200s", st, body)
	}
	if st, body := w.get(a.access, changesPath(""), nil); st != 200 {
		t.Errorf("the feed without the audit log: %d %.200s", st, body)
	}
}

// offlineRequest is a call of a route of accessOffline; body is nil for a
// GET.
type offlineRequest struct {
	method, path string
	body         any
}

// offlineRoutes are the routes of accessOffline, for account.
func offlineRoutes(account int64) []offlineRequest {
	return []offlineRequest{
		{"GET", "/api/offline/accounts", nil}, {"GET", "/api/offline/changes", nil}, {"GET", walkPath(account, ""), nil},
		{"POST", "/api/offline/content", map[string]any{"text": []int64{1}, "envelopes": []int64{1}}},
		{"POST", "/api/offline/raw", map[string]any{"sha256": []string{strings.Repeat("a", 64)}}},
	}
}

// call sends a request with a token.
func (f *authFixture) call(token string, q offlineRequest) (int, string) {
	f.t.Helper()
	if q.method == "GET" {
		return f.get(token, q.path, nil)
	}
	resp, body, err := f.post(token, q.path, q.body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp.StatusCode, body
}

// TestOfflineRouteAccess: who opens the routes. Only a device with "read"
// whose sign-in was confirmed with the offline copy; a session (an admin's
// too), API keys of each scope, an auditor, and every other device get
// 403. Counter-proofs: drop deviceOnly from authenticateToken (an API key
// with "read" gets in), from authenticate (a session does), or the check
// of login.offline.
func TestOfflineRouteAccess(t *testing.T) {
	w := newOfflineWorld(t)
	mail := w.imapAccount("mail", w.alice)
	device := func(scope string, offline any) string {
		return w.grant(codeForm(w.confirmDevice(func(b map[string]any) {
			b["scope"] = scope
			if offline != nil {
				b["offlineCopy"] = offline
			}
		}))).access
	}
	const notKey = `{"error":"not available with an API key"}`
	const notRead = `{"error":"this device lacks the read scope","scope":"read"}`
	const notConfirmed = `{"error":"this device was signed in without the offline copy; sign it in again","code":"offline_not_confirmed"}`
	for _, c := range []struct {
		name, token string
		want        int
		body        string
	}{
		{"device", device("read", true), 200, ""},
		{"device with every scope", device("read sync annotate", true), 200, ""},
		{"device without the field", device("read", nil), 403, notConfirmed},
		{"device with the field off", device("read sync", false), 403, notConfirmed},
		{"device with sync", device("sync", true), 403, notRead},
		{"device with annotate", device("annotate", true), 403, notRead},
		{"key with read", w.createKey("r", []string{"read"}, ""), 403, notKey},
		{"key with sync", w.createKey("s", []string{"sync"}, ""), 403, notKey},
		{"key with both", w.createKey("b", []string{"read", "sync"}, ""), 403, notKey},
	} {
		for _, q := range offlineRoutes(mail.ID) {
			if st, body := w.call(c.token, q); st != c.want || c.body != "" && strings.TrimSpace(body) != c.body {
				t.Errorf("%s: %s: %d %s", c.name, q.path, st, body)
			}
		}
		// Every other route works as before: the reads of a device without
		// the offline copy too.
		if strings.HasPrefix(c.name, "device w") && !strings.Contains(c.body, "lacks") {
			if st := w.keyStatus(c.token, "GET", "/api/messages"); st != 200 {
				t.Errorf("%s: messages: %d", c.name, st)
			}
		}
	}
	admin := w.adminFixture()
	for _, q := range offlineRoutes(mail.ID) {
		for name, f := range map[string]*authFixture{"session": w.authFixture, "admin": admin} {
			if resp, out := f.do(q.method, q.path, q.body); resp.StatusCode != 403 || out["error"] != errDeviceOnly {
				t.Errorf("%s: %s: %d %v", name, q.path, resp.StatusCode, out)
			}
		}
		if resp, _ := w.as().do(q.method, q.path, q.body); resp.StatusCode != 401 {
			t.Errorf("no login: %s: %d", q.path, resp.StatusCode)
		}
	}
	if n := w.count(batchEntries); n != 4 {
		t.Errorf("%d bulk fetches recorded, want those of the two devices", n)
	}
	if n := w.count(startEntries); n != 2 {
		t.Errorf("%d walks started, want those of the two devices", n)
	}
}

// TestOfflineAuditor: an auditor's session gets 403 and auditor.denied,
// and a device moved to an auditor past the store opens nothing.
// Counter-proof: register the routes with au.
func TestOfflineAuditor(t *testing.T) {
	w := newAuditorWorld(t)
	for _, q := range offlineRoutes(1) {
		if code, body := w.sendJSON(w.creds["auda"], q.method, q.path, q.body); code != 403 || !strings.Contains(string(body), errNotForAuditors) {
			t.Errorf("%s: %d %s", q.path, code, body)
		}
	}
	var n int
	w.queryRow(&n, `SELECT count(*) FROM audit_log WHERE action = 'auditor.denied' AND details->>'route' LIKE '% /api/offline/%'`)
	if n != 5 {
		t.Fatalf("auditor.denied entries: %d", n)
	}

	o := newOfflineWorld(t)
	tok := o.offlineDevice()
	o.sql(`UPDATE devices SET user_id = $1 WHERE id = $2`, o.auditorUser(), tok.id)
	for _, q := range offlineRoutes(1) {
		if st, body := o.call(tok.access, q); st != 403 {
			t.Errorf("an auditor's device: %s: %d %s", q.path, st, body)
		}
	}
}

// TestOfflineAccountLimits: only the user's own accounts, never one of
// another user, shared with them, read by address, or ruled out by the
// customer group; each answers a walk like an unknown one, also for an
// admin, and nothing of it is in any answer. Counter-proof: read the
// ViewerScope in offlineScopes (IncludeShared true).
func TestOfflineAccountLimits(t *testing.T) {
	w := newOfflineWorld(t)
	ctx := context.Background()
	bob := w.addUser("bob", keyPassword, false)
	own := w.imapAccount("own", w.alice)
	kept := w.save(w.folder(own.ID, "INBOX"), 1)
	locked := w.imapAccount("locked", w.alice)
	w.save(w.folder(locked.ID, "SecretFolder"), 2)
	storetest.SetContentState(t, w.dbURL, locked.ID, "on")
	private, shared := w.imapAccount("bobs-private", bob), w.imapAccount("bobs-shared", bob)
	w.save(w.folder(private.ID, "INBOX"), 3)
	w.save(w.folder(shared.ID, "INBOX"), 4)
	jour := w.journal(bob, "bobs-journal")
	w.receive(jour.ID, 5, "alice@example.com")
	ref := func(a *store.Account) store.AccountRef {
		got, err := w.st.GetAccount(ctx, a.ID)
		w.must(err)
		return got.Ref()
	}
	if _, err := w.st.ShareAccount(ctx, ref(shared), w.alice.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.AddAddressAccess(ctx, ref(jour), w.alice.ID, "alice@example.com", "2000-01-01", ""); err != nil {
		t.Fatal(err)
	}
	w.sql(`UPDATE customer_groups SET no_offline_copies = true`)

	c := w.copyOf(w.offlineDevice())
	c.sync()
	c.check(w.alice.ID)
	if len(c.entries) != 1 || c.entries[kept].account != own.ID || len(c.accounts) != 1 {
		t.Fatalf("the copy has %v of %v", c.entries, c.accounts)
	}
	_, list := w.get(c.access, "/api/offline/accounts", nil)
	if !strings.Contains(list, fmt.Sprintf(`{"id":%d,"name":"locked","kind":"imap","removed":false,"offline":false,"reason":"group_setting","folders":[]}`, locked.ID)) {
		t.Errorf("the blocked account: %s", list)
	}
	if strings.Contains(list, "bobs") || strings.Contains(list, "SecretFolder") || strings.Count(list, `"kind"`) != 2 {
		t.Errorf("the accounts: %s", list)
	}
	// The app still reads them online.
	var page struct{ Messages []json.RawMessage }
	if st, body := w.get(c.access, "/api/messages", &page); st != 200 || len(page.Messages) != 4 {
		t.Errorf("online: %d %s", st, body)
	}
	entries := w.count(startEntries)
	_, unknown := w.get(c.access, walkPath(999999, ""), nil)
	for name, id := range map[string]int64{"blocked": locked.ID, "another user's": private.ID, "shared": shared.ID, "by address": jour.ID} {
		if st, body := w.get(c.access, walkPath(id, ""), nil); st != 404 || body != unknown {
			t.Errorf("%s: %d %s, an unknown one %s", name, st, body, unknown)
		}
	}
	for _, id := range []string{"0", "-1", "x", "99999999999999999999"} {
		if st, body := w.get(c.access, "/api/offline/accounts/"+id+"/locations", nil); st != 404 || body != unknown {
			t.Errorf("account %s: %d %s", id, st, body)
		}
	}
	if n := w.count(startEntries); n != entries {
		t.Error("a refused walk was recorded as started")
	}
	// An admin's device copies the admin's own accounts, not everyone's.
	w.sql(`UPDATE users SET is_admin = true, two_factor_enabled = true, two_factor_secret = '\x01' WHERE id = $1`, w.alice.ID)
	if st, _ := w.get(c.access, walkPath(private.ID, ""), nil); st != 404 {
		t.Errorf("an admin's device, another user's account: %d", st)
	}
	c.sync()
	c.check(w.alice.ID)

	// A hold on the user's mail is not in the copy.
	before := c.entries[kept]
	w.sql(`INSERT INTO legal_holds (name, reason, account_id) VALUES ('case', 'court', $1)`, own.ID)
	w.settled()
	_, body := w.get(c.access, changesPath(c.cursor), nil)
	c.sync()
	if !strings.Contains(body, `"changes":[]`) || c.entries[kept] != before || strings.Contains(strings.ToLower(body+before.raw), "hold") {
		t.Errorf("a legal hold reached the copy: %s", body)
	}
}

// TestOfflineGroupSetting: an admin switches "no offline copies" on in the
// API, and the three routes follow at the device's next check: the
// encrypted account is named without a copy, its locations are gone from
// the feed and the walk, and the open account stays. Switched off, the
// account comes back whole. Counter-proofs: leave the setting out of
// offlineScopes; map "noOfflineCopies" to the lock in decodeGroupChange.
func TestOfflineGroupSetting(t *testing.T) {
	w := newOfflineWorld(t)
	w.addUser("adam", keyPassword, true)
	adam := w.as()
	adam.loginOK("adam", keyPassword)
	var group int64
	w.must(w.c.QueryRow(context.Background(), `SELECT group_id FROM users WHERE id = $1`, w.alice.ID).Scan(&group))
	set := func(on bool) {
		t.Helper()
		adam.expect("PATCH", fmt.Sprintf("/api/groups/%d", group), map[string]any{"noOfflineCopies": on}, 204)
	}
	open, secret := w.imapAccount("open", w.alice), w.imapAccount("secret", w.alice)
	kept := w.save(w.folder(open.ID, "INBOX"), 1)
	first := w.save(w.folder(secret.ID, "INBOX"), 2)
	storetest.SetContentState(t, w.dbURL, secret.ID, "on")
	c := w.copyOf(w.offlineDevice())
	has := func(when string, ids ...int64) {
		t.Helper()
		c.sync()
		c.check(w.alice.ID)
		got := slices.Sorted(maps.Keys(c.entries))
		slices.Sort(ids)
		if !slices.Equal(got, ids) || c.resyncs != 1 {
			t.Fatalf("%s: the copy has %v, want %v; %d first syncs", when, got, ids, c.resyncs)
		}
	}
	has("before", kept, first)

	set(true)
	// Meanwhile the account changes: a flag, and the message once more.
	w.sql(`UPDATE message_locations SET flags = '{x}' WHERE id = $1`, first)
	var second int64
	w.must(w.c.QueryRow(context.Background(), `INSERT INTO message_locations (store_id, message_sha256, folder_id, uidvalidity, uid)
		SELECT store_id, message_sha256, folder_id, uidvalidity, 999 FROM message_locations WHERE id = $1 RETURNING id`, first).Scan(&second))
	w.settled()
	var p offlinePage
	st, body := w.get(c.access, changesPath(c.cursor), &p)
	if st != 200 || len(p.Accounts) != 1 || p.Accounts[0].ID != open.ID || strings.Contains(body, fmt.Sprintf(`"account":%d,`, secret.ID)) {
		t.Fatalf("the feed with the setting: %d %s", st, body)
	}
	if _, list := w.get(c.access, "/api/offline/accounts", nil); !strings.Contains(list, fmt.Sprintf(`{"id":%d,"name":"secret","kind":"imap","removed":false,"offline":false,"reason":"group_setting","folders":[]}`, secret.ID)) {
		t.Fatalf("the accounts with the setting: %s", list)
	}
	if st, body := w.get(c.access, walkPath(secret.ID, ""), nil); st != 404 {
		t.Fatalf("the walk with the setting: %d %s", st, body)
	}
	has("with the setting", kept)

	set(false)
	has("without it again", kept, first, second)
	if a := c.accounts[secret.ID]; !strings.Contains(a, `"offline":true`) || strings.Contains(a, "reason") {
		t.Fatalf("the account without the setting: %s", a)
	}
}

// TestOfflineConfirmField: only the page's own field, together with the
// scope read, lets a device keep a copy; it stays with the device over a
// refresh. The app's request cannot carry it: its schema has no such
// field, and the redirect and the preview do not name it. Counter-proofs:
// set OfflineCopy from the scope alone; drop the scope from
// CreateDeviceAuthorization; do not carry it to the device.
func TestOfflineConfirmField(t *testing.T) {
	w := newOfflineWorld(t)
	flag := func(id int64) bool {
		return w.count(`SELECT count(*) FROM devices WHERE id = $1 AND offline_copy`, id) == 1
	}
	if tok := w.newDevice(); flag(tok.id) {
		t.Error("a confirm with read but without the field allows the offline copy")
	}
	for _, v := range []any{false, nil} {
		if tok := w.grant(codeForm(w.confirmDevice(func(b map[string]any) { b["offlineCopy"] = v }))); flag(tok.id) {
			t.Errorf("the field %v allows it", v)
		}
	}
	if tok := w.grant(codeForm(w.confirmDevice(func(b map[string]any) { b["offlineCopy"], b["scope"] = true, "sync" }))); flag(tok.id) {
		t.Error("the field without the scope read allows it")
	}
	for _, v := range []any{"true", 1} {
		body := deviceRequest()
		body["currentPassword"], body["offlineCopy"] = keyPassword, v
		w.expect("POST", "/api/device/authorize", body, 400)
	}
	tok := w.offlineDevice()
	if !flag(tok.id) {
		t.Fatal("the page's field does not allow the offline copy")
	}
	if tok = w.grant(refreshForm(tok.refresh)); !flag(tok.id) || w.keyStatus(tok.access, "GET", "/api/offline/accounts") != 200 {
		t.Error("the refreshed device lost its offline copy")
	}
	for f := range reflect.TypeFor[deviceAuthRequestJSON]().Fields() {
		if strings.Contains(strings.ToLower(f.Name), "offline") {
			t.Errorf("the app's request has the field %s", f.Name)
		}
	}
}

// opaque are the sealed values and nothing else.
var opaque = regexp.MustCompile(`"(cursor|after)":"[^"]*"`)

// TestOfflineNoSignal: the same requests get the same answers, but for the
// sealed values, whether or not another user of the same group store gets
// mail, gives it other flags and has its texts read again, the text of an
// attachment of a shared copy that the device's user does not see
// included. Counter-proofs: join the entries of kind 3 to every location;
// return the removals of all entries of the stores; leave
// the accounts out of OfflineFiles.
func TestOfflineNoSignal(t *testing.T) {
	run := func(others bool) []string {
		w := newOfflineWorld(t)
		storetest.Deduplicate(t, w.st)
		bob := w.addUser("bob", keyPassword, false)
		inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
		bobBox := w.folder(w.imapAccount("bobs", bob).ID, "INBOX")
		mine, both := w.save(inbox, 1), w.save(inbox, 2)
		w.sql(`UPDATE message_locations SET attachment_text_ok = false WHERE id = $1`, both)
		tok := w.offlineDevice()
		var answers []string
		cursor := ""
		step := func() {
			t.Helper()
			w.settled()
			var p offlinePage
			for _, path := range []string{changesPath(cursor), "/api/offline/accounts", walkPath(inbox.AccountID, "")} {
				st, body := w.get(tok.access, path, nil)
				if st != 200 {
					t.Fatalf("%s: %d %s", path, st, body)
				}
				if p.Cursor == "" {
					w.must(json.Unmarshal([]byte(body), &p))
				}
				answers = append(answers, opaque.ReplaceAllString(body, `"$1"`))
			}
			// The bulk fetch: the own locations and messages, and what
			// belongs to the other user or to nobody.
			ids := make([]int64, 40)
			for i := range ids {
				ids[i] = int64(i + 1)
			}
			var shas []string
			for n := 3; n <= 6; n++ {
				shas = append(shas, fmt.Sprintf("0f%062x", n))
			}
			_, content, err := w.post(tok.access, "/api/offline/content", map[string]any{"text": ids, "envelopes": ids})
			w.must(err)
			resp, raw, err := w.post(tok.access, "/api/offline/raw", map[string]any{"sha256": shas})
			w.must(err)
			_, params, err := gomime.ParseMediaType(resp.Header.Get("Content-Type"))
			w.must(err)
			answers = append(answers, content, strings.ReplaceAll(raw, params["boundary"], "boundary"))
			cursor = p.Cursor
		}
		step()
		if others {
			w.save(bobBox, 2)
			w.save(bobBox, 3)
			w.sql(`UPDATE message_locations SET attachment_text_ok = true WHERE folder_id = $1`, bobBox.ID)
			w.sql(`INSERT INTO attachment_index_state (store_id, message_sha256, version) SELECT store_id, message_sha256, 1 FROM message_locations WHERE folder_id = $1`, bobBox.ID)
			w.sql(`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text)
				SELECT store_id, message_sha256, 1, 'a.pdf', 'ok', 'text' FROM message_locations WHERE folder_id = $1`, bobBox.ID)
			w.sql(`UPDATE messages SET index_version = index_version + 1 WHERE sha256 = '0f' || lpad('3', 62, '0')`)
			w.sql(`UPDATE message_locations SET flags = '{x}' WHERE folder_id = $1`, bobBox.ID)
		}
		step()
		w.sql(`UPDATE message_locations SET flags = '{mine}' WHERE id = $1`, mine)
		if others {
			w.sql(`DELETE FROM message_locations WHERE folder_id = $1`, bobBox.ID)
		}
		step()
		step()
		return answers
	}
	without, with := run(false), run(true)
	for i := range without {
		if without[i] != with[i] {
			t.Errorf("answer %d: without others' mail %s, with it %s", i, without[i], with[i])
		}
	}
	if !strings.Contains(without[10], `"flags":["mine"]`) || strings.Contains(without[5], `"flags"`) || !strings.Contains(with[8], `"body":"body 2"`) {
		t.Errorf("the own change is not where it belongs: %v", without)
	}
}

// TestOfflineLastFeed: the device lists show the last successful check, to
// the owner and to an admin; a refused one, a walk and an online request
// do not count. Counter-proof: list last_used_at as lastFeedAt.
func TestOfflineLastFeed(t *testing.T) {
	w := newOfflineWorld(t)
	mail := w.imapAccount("mail", w.alice)
	admin := w.adminFixture()
	tok := w.offlineDevice()
	shown := func() any {
		t.Helper()
		own := devicesOf(t, w.expect("GET", "/api/profile/devices", nil, 200))[0]
		seen := devicesOf(t, admin.expect("GET", "/api/users/alice/devices", nil, 200))[0]
		if v, ok := own["lastFeedAt"]; !ok || v != seen["lastFeedAt"] {
			t.Fatalf("the owner sees %v, an admin %v", own, seen)
		}
		return own["lastFeedAt"]
	}
	w.get(tok.access, "/api/messages", nil)
	w.get(tok.access, walkPath(mail.ID, ""), nil)
	w.get(tok.access, changesPath("AAAA"), nil)
	if v := shown(); v != nil {
		t.Fatalf("lastFeedAt %v before the first check", v)
	}
	c := w.copyOf(tok)
	c.sync()
	first, ok := shown().(string)
	if !ok || !strings.HasSuffix(first, "Z") {
		t.Fatalf("lastFeedAt %q after a check", first)
	}
	w.sql(`UPDATE devices SET feed_at = feed_at - interval '1 day'`)
	yesterday := shown()
	w.get(tok.access, changesPath("AAAA"), nil)
	if shown() != yesterday {
		t.Error("a refused check counts")
	}
	c.sync()
	if shown() == yesterday {
		t.Error("a further check does not count")
	}
}

// TestOfflineWithoutKey: a server without the secret key cannot seal
// cursors: 503, never an open cursor or a panic.
func TestOfflineWithoutKey(t *testing.T) {
	w := newOfflineWorld(t)
	mail := w.imapAccount("mail", w.alice)
	tok := w.offlineDevice()
	w.server.sealer = nil
	for _, q := range offlineRoutes(mail.ID)[1:3] {
		if st, body := w.call(tok.access, q); st != 503 || !strings.Contains(body, "ARCHIVUM_SECRET_KEY") {
			t.Errorf("%s: %d %s", q.path, st, body)
		}
	}
	if n := w.count(startEntries); n != 0 {
		t.Errorf("%d walks started", n)
	}
}
