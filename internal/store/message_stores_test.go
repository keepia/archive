package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Message stores (#35, part 1). These tests start from an archive as an
// upgrade from 1.8.0 leaves it, every row in store 0 (storetest.Upgraded);
// storetest.SplitToStore makes the second copies they need, as the split
// of part 3 will.

// downStorePerAccountMigration rolls back 00048_store_per_account, after
// it put every row into store 0 (storetest.IntoLegacyStore): its Down refuses
// rows outside store 0.
func downStorePerAccountMigration(t *testing.T, st *store.Store) {
	t.Helper()
	if err := storetest.IntoLegacyStore(context.Background(), storetest.BeginFunc(st.BeginForTest)); err != nil {
		t.Fatal(err)
	}
	storetest.DownStoreSplit(t, st)
	if m, err := st.MigrateDown(context.Background()); err != nil || !strings.Contains(m, "00048_store_per_account") {
		t.Fatalf("down: %q %v", m, err)
	}
}

// downMessageStoresMigration rolls back 00048_store_per_account and
// 00047_message_stores.
func downMessageStoresMigration(t *testing.T, st *store.Store) {
	t.Helper()
	downStorePerAccountMigration(t, st)
	if m, err := st.MigrateDown(context.Background()); err != nil || !strings.Contains(m, "00047_message_stores") {
		t.Fatalf("down: %q %v", m, err)
	}
}

// constraintDef returns a constraint's definition, "" without it.
func constraintDef(t *testing.T, c *pgx.Conn, name string) string {
	t.Helper()
	var def string
	err := c.QueryRow(context.Background(), `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = $1`, name).Scan(&def)
	if err != nil && err != pgx.ErrNoRows { //nolint:errorlint // pgx returns it unwrapped
		t.Fatal(err)
	}
	return def
}

// TestMessageStoresMigration: Up puts every row into store 0 and keys it
// by (store, hash), keeping the keys of queued jobs; Down restores the keys
// by hash with the data, and refuses while a row is outside store 0.
func TestMessageStoresMigration(t *testing.T) {
	f := newRetentionFixture(t)
	c := connect(t, f.url)
	inbox := f.folder(f.alice, "work", "INBOX")
	f.rule(inbox, "", 1)
	for _, h := range []string{hashOf('a'), hashOf('b')} {
		f.save(inbox, h, h[:1], old, old)
	}
	// A queued job of a message, a candidate of a proposed run and a
	// scheduled file removal.
	ka := storetest.KeyOf(t, f.st, hashOf('a'))
	if _, err := f.st.EnqueueJobs(f.ctx, []store.NewJob{{Kind: store.JobAttachmentText, Key: store.MessageJobKey(ka), MessageSHA256: ka.SHA256, StoreID: ka.Store, MaxAttempts: 3}}, false); err != nil {
		t.Fatal(err)
	}
	run := f.propose()
	if err := f.st.ScheduleBlobRemoval(f.ctx, store.LegacyKey(hashOf('c')), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	downMessageStoresMigration(t, f.st)
	if def := constraintDef(t, c, "messages_pkey"); def != "PRIMARY KEY (sha256)" {
		t.Errorf("down: messages_pkey %q", def)
	}
	for _, fk := range []string{"message_locations_message_sha256_fkey", "attachment_texts_message_sha256_fkey",
		"attachment_index_state_message_sha256_fkey", "jobs_message_sha256_fkey"} {
		if constraintDef(t, c, fk) == "" {
			t.Errorf("down: %s missing", fk)
		}
	}
	if n := countOf(t, c, `SELECT count(*) FROM information_schema.columns WHERE column_name = 'store_id'`); n != 0 {
		t.Errorf("down: %d store_id columns left", n)
	}
	if n := countOf(t, c, `SELECT count(*) FROM pg_class WHERE relname = 'message_stores'`); n != 0 {
		t.Error("down: message_stores left")
	}

	if _, err := f.st.Migrate(f.ctx); err != nil {
		t.Fatal(err)
	}
	if def := constraintDef(t, c, "messages_pkey"); def != "PRIMARY KEY (sha256, store_id)" {
		t.Errorf("up: messages_pkey %q", def)
	}
	for fk, want := range map[string]string{
		"message_locations_message_fkey":      "FOREIGN KEY (store_id, message_sha256) REFERENCES messages(store_id, sha256) ON UPDATE CASCADE ON DELETE RESTRICT",
		"attachment_texts_message_fkey":       "FOREIGN KEY (store_id, message_sha256) REFERENCES messages(store_id, sha256) ON UPDATE CASCADE ON DELETE CASCADE",
		"attachment_index_state_message_fkey": "FOREIGN KEY (store_id, message_sha256) REFERENCES messages(store_id, sha256) ON UPDATE CASCADE ON DELETE CASCADE",
		"jobs_message_fkey":                   "FOREIGN KEY (store_id, message_sha256) REFERENCES messages(store_id, sha256) ON UPDATE CASCADE ON DELETE CASCADE",
	} {
		if def := constraintDef(t, c, fk); def != want {
			t.Errorf("up: %s = %q", fk, def)
		}
	}
	for _, table := range []string{"messages", "message_locations", "jobs", "deletion_candidates", "blob_removals"} {
		if n := countOf(t, c, `SELECT count(*) FROM `+table+` WHERE store_id <> 0`); n != 0 {
			t.Errorf("up: %d rows of %s outside store 0", n, table)
		}
	}
	// The queued job keeps its key (the hash), which message_job_key gives
	// for store 0, so the backfill does not queue it twice.
	if n := countOf(t, c, `SELECT count(*) FROM jobs WHERE kind = 'attachment_text' AND key = $1 AND state = 'queued'
		AND key = message_job_key(store_id, message_sha256)`, hashOf('a')); n != 1 {
		t.Errorf("up: queued job by key: %d", n)
	}
	if got := f.candidates(run.ID); !slices.Equal(got, []store.MessageKey{store.LegacyKey(hashOf('a')), store.LegacyKey(hashOf('b'))}) {
		t.Errorf("up: candidates %v", got)
	}

	// A copy outside store 0 (an account of a group made after the
	// upgrade writes into a store of its own): Down refuses and changes
	// nothing.
	g, err := f.st.CreateGroup(f.ctx, "after the upgrade")
	if err != nil {
		t.Fatal(err)
	}
	kim, err := f.st.CreateUserInGroup(f.ctx, store.NewUser{Name: "kim", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	f.save(f.folder(kim, "home", "INBOX"), hashOf('a'), "a", old, old)
	storetest.DownStoreSplit(t, f.st)
	if _, err := f.st.MigrateDown(f.ctx); err == nil || !strings.Contains(err.Error(), "outside the legacy store 0") {
		t.Fatalf("down with a copy outside store 0: %v", err)
	}
	if def := constraintDef(t, c, "messages_pkey"); def != "PRIMARY KEY (sha256, store_id)" {
		t.Errorf("refused down changed messages_pkey: %q", def)
	}
	if n := countOf(t, c, `SELECT count(*) FROM messages WHERE sha256 = $1`, hashOf('a')); n != 2 {
		t.Errorf("refused down: %d copies", n)
	}
}

// TestMessageStoreGuards: the guards of message rows and locations work per
// copy. Deleting a location of one copy while the hash has another runs the
// retention guard (it reads its own copy's row); deleting a copy's row
// needs that copy's tombstone (its seq), not the other's; a row moves only
// from a group's store to a store of an account of that group.
func TestMessageStoreGuards(t *testing.T) {
	f := newRetentionFixtureStores(t, false)
	c := connect(t, f.url)
	exec := func(sql string, args ...any) error {
		_, err := c.Exec(f.ctx, sql, args...)
		return err
	}
	work := f.folder(f.alice, "work", "INBOX")
	home := f.folder(f.bob, "home", "INBOX")
	f.rule(work, "", 1)
	f.rule(home, "", 1)
	h := hashOf('a')
	f.save(work, h, "a", old, old)
	f.save(home, h, "a", old, old)
	storetest.Upgraded(t, f.url)
	s := storetest.SplitToStore(t, f.url, home.AccountID, h)

	if err := exec(`DELETE FROM message_locations WHERE folder_id = $1`, home.ID); err != nil {
		t.Fatalf("delete the location of the copy in store %d: %v", s, err)
	}
	// A tombstone for store 0's copy does not let store s's row go.
	var runID int64
	if err := c.QueryRow(f.ctx, `INSERT INTO deletion_runs (state, confirmed_at, finished_at) VALUES ('done', now(), now()) RETURNING id`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err := exec(`INSERT INTO deleted_messages (sha256, store_id, size, message_seq, archived_at, retain_until, locations, run_id)
		SELECT m.sha256, 0, m.size, m.seq, m.created_at, now(), 1, $2 FROM messages m WHERE m.sha256 = $1 AND m.store_id = 0`, h, runID); err != nil {
		t.Fatal(err)
	}
	if err := exec(`DELETE FROM messages WHERE sha256 = $1 AND store_id = $2`, h, s); err == nil || !strings.Contains(err.Error(), "has no deletion record") {
		t.Errorf("copy deleted with the other copy's tombstone: %v", err)
	}
	if err := exec(`INSERT INTO deleted_messages (sha256, store_id, size, message_seq, archived_at, retain_until, locations, run_id)
		SELECT m.sha256, m.store_id, m.size, m.seq, m.created_at, now(), 1, $3 FROM messages m WHERE m.sha256 = $1 AND m.store_id = $2`, h, s, runID); err != nil {
		t.Fatal(err)
	}
	if err := exec(`DELETE FROM messages WHERE sha256 = $1 AND store_id = $2`, h, s); err != nil {
		t.Errorf("copy with its tombstone: %v", err)
	}
	if n := countOf(t, c, `SELECT count(*) FROM messages WHERE sha256 = $1`, h); n != 1 {
		t.Errorf("%d rows left, want store 0's", n)
	}
	// Store 0 to an account's store: refused.
	if err := exec(`UPDATE messages SET store_id = $2 WHERE sha256 = $1`, h, s); err == nil || !strings.Contains(err.Error(), "cannot move") {
		t.Errorf("move out of store 0: %v", err)
	}
}

// TestMessageJobKey: the Go key of a message job is the SQL function's,
// and ParseMessageJobKey reverses it.
func TestMessageJobKey(t *testing.T) {
	_, url := storetest.NewWithURL(t)
	c := connect(t, url)
	for _, k := range []store.MessageKey{store.LegacyKey(hashOf('a')), {Store: 7, SHA256: hashOf('b')}, {Store: 1234567890123, SHA256: hashOf('c')}} {
		var sql string
		if err := c.QueryRow(context.Background(), `SELECT message_job_key($1, $2)`, k.Store, k.SHA256).Scan(&sql); err != nil {
			t.Fatal(err)
		}
		if got := store.MessageJobKey(k); got != sql {
			t.Errorf("%+v: Go %q, SQL %q", k, got, sql)
		}
		if back, ok := store.ParseMessageJobKey(sql); !ok || back != k {
			t.Errorf("parse %q: %+v %v", sql, back, ok)
		}
	}
	for _, bad := range []string{"", "s0/" + hashOf('a'), "s07/" + hashOf('a'), "s/" + hashOf('a'), "s1/abc", "v1", "s-1/" + hashOf('a')} {
		if k, ok := store.ParseMessageJobKey(bad); ok {
			t.Errorf("parse %q: %+v", bad, k)
		}
	}
}

// copiesView is what every read family returns to one viewer.
type copiesView struct {
	List, Search, Attachment, Gone, Threads []store.MessageSummary
	Detail                                  *store.MessageDetail
	Conversation                            *store.Conversation
	Folders                                 []store.AccountFolders
	Unique                                  int64
	Stats                                   []int64 // messages per account
}

// copiesFixture: alice has the accounts "work" and "home", bob "bob"; the
// message m (with an attachment whose text is extracted, gone from the
// server in "home" and "bob") is in all three, and r, a reply to m, in
// "work". Every account has a 1-year rule, and the mail is from 2010.
type copiesFixture struct {
	*retentionFixture
	work, home, bobs *store.Folder
	m, r             string
}

func newCopiesFixture(t *testing.T) *copiesFixture {
	t.Helper()
	f := &copiesFixture{retentionFixture: newRetentionFixtureStores(t, false), m: hashOf('m'), r: hashOf('r')}
	f.work = f.folder(f.alice, "work", "INBOX")
	f.home = f.folder(f.alice, "home", "INBOX")
	f.bobs = f.folder(f.bob, "bob", "INBOX")
	for _, fo := range []*store.Folder{f.work, f.home, f.bobs} {
		f.rule(fo, "", 1)
		f.saveMeta(fo, store.MessageMeta{
			SHA256: f.m, Size: 10, StoredPath: "messages/mm/mm/" + f.m + ".eml", Subject: "quarterly report", From: "carol@example.com",
			SentAt: old, MessageID: "m@example.com",
			IndexData: store.IndexData{BodyText: "numbers inside", HasAttachment: true, AttachmentNames: []string{"q.pdf"}},
		})
	}
	f.saveMeta(f.work, store.MessageMeta{
		SHA256: f.r, Size: 5, StoredPath: "messages/rr/rr/" + f.r + ".eml", Subject: "Re: quarterly report", From: "alice@example.com",
		SentAt: ts("2010-03-20T10:00:00Z"), MessageID: "r@example.com", IndexData: store.IndexData{BodyText: "thanks", InReplyTo: "m@example.com"},
	})
	// As after the upgrade: one row of each in store 0.
	storetest.Upgraded(t, f.url)
	needed, err := f.st.AttachmentTextNeeded(f.ctx, store.LegacyKey(f.m))
	if err != nil {
		t.Fatal(err)
	}
	if saved, err := f.st.SaveAttachmentTexts(f.ctx, store.LegacyKey(f.m), []store.AttachmentText{{Part: 1, Filename: "q.pdf", Status: "ok", Text: "revenue table"}}, needed, 0); err != nil || !saved.Stored {
		t.Fatalf("attachment text: %v %v", saved.Stored, err)
	}
	c := connect(t, f.url)
	if _, err := c.Exec(f.ctx, `UPDATE message_locations SET gone_at = now() WHERE folder_id IN ($1, $2)`, f.home.ID, f.bobs.ID); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *copiesFixture) saveMeta(fo *store.Folder, meta store.MessageMeta) {
	f.t.Helper()
	f.uid++
	loc := store.Location{FolderID: fo.ID, UIDValidity: 1, UID: f.uid, InternalDate: *meta.SentAt}
	if _, err := f.st.SaveBatch(f.ctx, fo.ID, f.uid, []store.MessageMeta{meta}, []store.Location{loc}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *copiesFixture) view(u *store.User) copiesView {
	f.t.Helper()
	sc := storetest.Viewer(f.t, f.st, u.ID)
	search := func(filter store.SearchFilter, threads bool) []store.MessageSummary {
		filter.Scope, filter.Limit = sc, 50
		get := f.st.SearchMessages
		if threads {
			get = f.st.SearchThreads
		}
		rows, err := get(f.ctx, filter)
		if err != nil {
			f.t.Fatal(err)
		}
		return rows
	}
	v := copiesView{
		List:       search(store.SearchFilter{}, false),
		Search:     search(store.SearchFilter{Query: "numbers"}, false),
		Attachment: search(store.SearchFilter{Query: "revenue"}, false),
		Gone:       search(store.SearchFilter{Gone: true}, false),
		Threads:    search(store.SearchFilter{}, true),
	}
	var err error
	if v.Detail, err = f.st.GetMessageDetail(f.ctx, sc, f.m); err != nil {
		f.t.Fatal(err)
	}
	// The detail names the copy whose file the handlers open: one in a
	// store the user's scope reaches, with the path of that store's tree.
	// Which copy it is may change with a split; the rest may not.
	if want := blobstore.RelPathIn(v.Detail.Store, f.m); v.Detail.StoredPath != want {
		f.t.Errorf("detail opens store %d at %s, want %s", v.Detail.Store, v.Detail.StoredPath, want)
	}
	v.Detail.Store, v.Detail.StoredPath = 0, ""
	if v.Conversation, err = f.st.GetConversation(f.ctx, sc, f.m); err != nil {
		f.t.Fatal(err)
	}
	if v.Folders, err = f.st.ListAccountFolders(f.ctx, sc); err != nil {
		f.t.Fatal(err)
	}
	stats, unique, err := f.st.Stats(f.ctx, &u.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	v.Unique = unique
	for _, s := range stats {
		v.Stats = append(v.Stats, s.Messages)
	}
	return v
}

// admin is what the administration sees: the retention preview, the
// matches of a hold and the archive's unique messages.
type adminView struct {
	Candidates, Bytes int
	Summary           []store.DeletionGroup
	Details           []store.DeletionCandidate
	HoldMatches       int64
	Unique            int64
}

func (f *copiesFixture) admin(hold int64) adminView {
	f.t.Helper()
	run, err := f.st.ProposeDeletion(f.ctx, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() {
		if err := f.st.CancelDeletionRun(f.ctx, run.ID); err != nil {
			f.t.Fatal(err)
		}
	}()
	v := adminView{Candidates: run.Candidates, Bytes: int(run.Bytes)}
	if v.Summary, err = f.st.DeletionRunSummary(f.ctx, run.ID); err != nil {
		f.t.Fatal(err)
	}
	if v.Details, err = f.st.DeletionCandidates(f.ctx, run.ID); err != nil {
		f.t.Fatal(err)
	}
	// Matching again (as a filter hold is) adds nothing; the matches
	// are per message.
	if n, err := f.st.MatchLegalHold(f.ctx, hold); (err != nil && !errors.Is(err, store.ErrNotFound)) || n != 0 {
		f.t.Fatalf("match the hold again: %d new, %v", n, err)
	}
	if v.HoldMatches, err = f.st.LegalHoldMatched(f.ctx, hold); err != nil {
		f.t.Fatal(err)
	}
	if _, v.Unique, err = f.st.Stats(f.ctx, nil); err != nil {
		f.t.Fatal(err)
	}
	return v
}

// TestReadsWithCopies: every read family gives the same result after the
// message got a second copy in another store, with the copy outside the
// viewer's scope (bob's) and then with both copies inside it (alice's two
// accounts): no duplicate, and no location outside the scope. Counter-
// proof: drop the condition that collapses the copies of a hash (the NOT
// EXISTS on a scope location in a lower store) from the list's filters in
// search.sql, and List has m twice.
func TestReadsWithCopies(t *testing.T) {
	f := newCopiesFixture(t)
	// The hold matches m in every account, and its period keeps m from the
	// preview, which has r alone.
	hold := f.hold(store.NewLegalHold{PeriodEnd: ts("2010-03-10T00:00:00Z"), Filter: &store.HoldFilter{Query: "numbers"}})
	wantAlice, wantBob, wantAdmin := f.view(f.alice), f.view(f.bob), f.admin(hold)
	// Gone: m is gone for bob, not for alice (it is still on the server in
	// "work"), whichever copy holds which location.
	if len(wantAlice.List) != 2 || wantAlice.Detail == nil || len(wantAlice.Detail.Locations) != 2 || len(wantBob.Detail.Locations) != 1 ||
		len(wantAlice.Attachment) != 1 || len(wantAlice.Gone) != 0 || len(wantBob.Gone) != 1 || wantAdmin.HoldMatches != 1 || wantAdmin.Candidates != 1 {
		t.Fatalf("fixture: list %d, locations %d/%d, attachment %d, gone %d/%d, admin %s",
			len(wantAlice.List), len(wantAlice.Detail.Locations), len(wantBob.Detail.Locations), len(wantAlice.Attachment),
			len(wantAlice.Gone), len(wantBob.Gone), dump(wantAdmin))
	}
	check := func(stage string) {
		t.Helper()
		diffFields(t, stage+", alice", f.view(f.alice), wantAlice)
		diffFields(t, stage+", bob", f.view(f.bob), wantBob)
		diffFields(t, stage+", admin", f.admin(hold), wantAdmin)
	}
	s := storetest.SplitToStore(t, f.url, f.bobs.AccountID, f.m)
	check(fmt.Sprintf("bob's copy in store %d", s))
	s = storetest.SplitToStore(t, f.url, f.home.AccountID, f.m)
	check(fmt.Sprintf("alice's home copy in store %d too", s))

	// With the hold released, m is a candidate in every store; the preview
	// still counts it once.
	if err := f.st.ReleaseLegalHold(f.ctx, hold, nil, "done"); err != nil {
		t.Fatal(err)
	}
	got := f.admin(hold)
	if got.Candidates != 2 || len(got.Details) != 2 || got.Bytes != 15 {
		t.Errorf("preview of three copies of m and r: %s", dump(got))
	}
}

// diffFields reports each field of two structs that differs.
func diffFields(t *testing.T, what string, got, want any) {
	t.Helper()
	g, w := reflect.ValueOf(got), reflect.ValueOf(want)
	for i := range g.NumField() {
		if !reflect.DeepEqual(g.Field(i).Interface(), w.Field(i).Interface()) {
			t.Errorf("%s: %s is\n%s\nwant\n%s", what, g.Type().Field(i).Name, dump(g.Field(i).Interface()), dump(w.Field(i).Interface()))
		}
	}
}

func dump(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("%+v", v)
	}
	return string(b)
}
