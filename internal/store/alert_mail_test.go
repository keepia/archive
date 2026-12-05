package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// downAlertMailMigration rolls back the migrations down to and including
// 00045_alert_mail.
func downAlertMailMigration(t *testing.T, st *store.Store) {
	t.Helper()
	downAttestationPQMigration(t, st)
	if m, err := st.MigrateDown(context.Background()); err != nil || !strings.Contains(m, "00045_alert_mail") {
		t.Fatalf("down: %q %v", m, err)
	}
}

// confirmAddress gives a user a confirmed notification address.
func confirmAddress(t *testing.T, st *store.Store, userID int64, email string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	if err := st.SetNotifyEmail(ctx, userID, store.NotifyCodeRequest{Email: email, CodeHash: store.NotifyCodeHash(userID, "ABCDEF"), Now: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmNotifyEmail(ctx, userID, store.NotifyCodeHash(userID, "ABCDEF"), now); err != nil {
		t.Fatal(err)
	}
}

// TestAlertMailMigration: Up adds the columns; Down drops them with the
// queued alert mail; Up again works.
func TestAlertMailMigration(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	admin, err := st.CreateUser(ctx, "admin", "h", true)
	if err != nil {
		t.Fatal(err)
	}
	confirmAddress(t, st, admin.ID, "admin@example.com")
	if _, err := st.EnqueueJobs(ctx, []store.NewJob{{Kind: store.JobNotifyMail, Key: "e:1", MaxAttempts: 1}}, false); err != nil {
		t.Fatal(err)
	}
	downAlertMailMigration(t, st)
	var cols, jobs int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'user_notify_emails' OR (column_name = 'mail_enqueued_event' AND table_name <> 'storage_states')
			OR column_name IN ('mailed_state', 'mailed_seq')`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE kind = 'notify_mail'").Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if cols != 0 || jobs != 0 {
		t.Fatalf("after down: %d columns, %d jobs", cols, jobs)
	}
	var idxDown int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM pg_indexes WHERE indexname = 'loss_alerts_created_at_idx'").Scan(&idxDown); err != nil || idxDown != 0 {
		t.Fatalf("after down: loss_alerts_created_at_idx %d: %v", idxDown, err)
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if s, err := st.NotifyEmail(ctx, admin.ID); err != nil || s.Email != "" {
		t.Fatalf("after re-up: %+v %v", s, err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE column_name IN ('mailed_state', 'mailed_seq')`).Scan(&cols); err != nil || cols != 4 {
		t.Fatalf("after re-up: %d mail state columns, want 4 (with storage_states.mailed_state of 00051): %v", cols, err)
	}
	var idx int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM pg_indexes WHERE indexname = 'loss_alerts_created_at_idx'").Scan(&idx); err != nil || idx != 1 {
		t.Fatalf("after re-up: loss_alerts_created_at_idx %d: %v", idx, err)
	}
	if _, err := conn.Exec(ctx, "INSERT INTO user_notify_emails (user_id, notify_email_confirmed_at) VALUES ($1, now())", admin.ID); err == nil {
		t.Fatal("a confirmed time without an address was accepted")
	}
	// The users rows keep their columns: commands that read them work
	// while the migration is pending (TestStartUpgrade).
	var userCols int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM information_schema.columns WHERE table_name = 'users' AND column_name LIKE 'notify%'").Scan(&userCols); err != nil || userCols != 0 {
		t.Fatalf("users has %d notify columns: %v", userCols, err)
	}
}

// TestNotifyEmailCode: set, wrong code, expiry, the tries per code, the
// codes per hour, and only admins.
func TestNotifyEmailCode(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	admin, err := st.CreateUser(ctx, "admin", "h", true)
	if err != nil {
		t.Fatal(err)
	}
	member, err := st.CreateUser(ctx, "member", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	code := func(c string) []byte { return store.NotifyCodeHash(admin.ID, c) }
	set := func(at time.Time, c string) error {
		return st.SetNotifyEmail(ctx, admin.ID, store.NotifyCodeRequest{Email: "admin@example.com", CodeHash: code(c), Language: "de", Now: at})
	}

	if err := st.SetNotifyEmail(ctx, member.ID, store.NotifyCodeRequest{Email: "m@example.com", CodeHash: code("X"), Now: now}); !errors.Is(err, store.ErrNotifyAdminOnly) {
		t.Fatalf("member: %v", err)
	}
	if err := set(now, "AAAAAA"); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmNotifyEmail(ctx, admin.ID, code("BBBBBB"), now); !errors.Is(err, store.ErrNotifyWrongCode) {
		t.Fatalf("wrong code: %v", err)
	}
	if err := st.ConfirmNotifyEmail(ctx, admin.ID, code("AAAAAA"), now.Add(store.NotifyCodeTTL)); !errors.Is(err, store.ErrNotifyNoCode) {
		t.Fatalf("expired: %v", err)
	}
	// The code of another user does not match.
	if err := st.ConfirmNotifyEmail(ctx, admin.ID, store.NotifyCodeHash(member.ID, "AAAAAA"), now); !errors.Is(err, store.ErrNotifyWrongCode) {
		t.Fatalf("another user's hash: %v", err)
	}
	// Two wrong tries counted so far (and one expired): two more wrong,
	// the fifth spends the code, and the right one no longer counts.
	for i, want := range []error{store.ErrNotifyWrongCode, store.ErrNotifyCodeTries, store.ErrNotifyCodeTries} {
		if err := st.ConfirmNotifyEmail(ctx, admin.ID, code("CCCCCC"), now); !errors.Is(err, want) {
			t.Fatalf("try %d: %v, want %v", i+4, err, want)
		}
	}
	if err := st.ConfirmNotifyEmail(ctx, admin.ID, code("AAAAAA"), now); !errors.Is(err, store.ErrNotifyCodeTries) {
		t.Fatalf("right code after the tries: %v", err)
	}
	if s, _ := st.NotifyEmail(ctx, admin.ID); s.ConfirmedAt != nil || s.CodeTries != store.NotifyCodeMaxTries {
		t.Fatalf("state %+v", s)
	}

	// Three codes per hour: the second and third within the hour pass,
	// the fourth is refused until the hour of the first is over.
	if err := set(now.Add(10*time.Minute), "DDDDDD"); err != nil {
		t.Fatal(err)
	}
	if err := set(now.Add(20*time.Minute), "EEEEEE"); err != nil {
		t.Fatal(err)
	}
	var limit *store.NotifyCodeLimitError
	if err := set(now.Add(30*time.Minute), "FFFFFF"); !errors.As(err, &limit) || !limit.RetryAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("fourth code: %v", err)
	}
	// The refused request changed nothing: the third code still works.
	if err := st.ConfirmNotifyEmail(ctx, admin.ID, code("EEEEEE"), now.Add(30*time.Minute)); err != nil {
		t.Fatalf("third code: %v", err)
	}
	s, err := st.NotifyEmail(ctx, admin.ID)
	if err != nil || s.Email != "admin@example.com" || s.ConfirmedAt == nil || s.CodeExpiresAt != nil {
		t.Fatalf("confirmed: %+v %v", s, err)
	}
	r, err := st.AlertMailRecipient(ctx, admin.ID)
	if err != nil || r.Email != "admin@example.com" || r.NotifyLanguage != "de" {
		t.Fatalf("recipient %+v %v", r, err)
	}
	if err := set(now.Add(61*time.Minute), "GGGGGG"); err != nil {
		t.Fatalf("a new hour: %v", err)
	}
	// A new code waits beside the confirmed address, which keeps getting
	// alert mail (keepia/archive#15).
	if r, err := st.AlertMailRecipient(ctx, admin.ID); err != nil || r.Email != "admin@example.com" {
		t.Fatalf("a new code unconfirmed the address: %+v %v", r, err)
	}
	if err := st.RemoveNotifyEmail(ctx, admin.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveNotifyEmail(ctx, admin.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second remove: %v", err)
	}
}

// TestAlertMailEnqueue: the mail pass enqueues one job per recipient
// (admins with a confirmed address who are not locked), once per event:
// another pass enqueues nothing, a done job is not queued again even when
// the row's mail state is reset, and a new event enqueues again.
func TestAlertMailEnqueue(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	var ids []int64
	for _, u := range []struct {
		name          string
		admin, locked bool
		confirmed     bool
	}{{"a1", true, false, true}, {"a2", true, false, true}, {"a3", true, true, true}, {"a4", true, false, false}, {"m1", false, false, true}} {
		usr, err := st.CreateUser(ctx, u.name, "h", u.admin)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, usr.ID)
		if u.confirmed && u.admin {
			confirmAddress(t, st, usr.ID, u.name+"@example.com")
		}
		if u.confirmed && !u.admin {
			// A member never gets an address through the store; a row
			// set by hand still gets no mail.
			if _, err := conn.Exec(ctx, "INSERT INTO user_notify_emails (user_id, notify_email, notify_email_confirmed_at) VALUES ($1, 'm1@example.com', now())", usr.ID); err != nil {
				t.Fatal(err)
			}
		}
		if u.locked {
			if _, err := conn.Exec(ctx, "UPDATE users SET locked_at = now() WHERE id = $1", usr.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := st.SetNotifyEmail(ctx, ids[3], store.NotifyCodeRequest{Email: "a4@example.com", CodeHash: store.NotifyCodeHash(ids[3], "X"), Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	mail := func(seq *int64) store.AlertMail[store.PendingStorageNotification] {
		return func(p store.PendingStorageNotification) *store.AlertMailEvent {
			*seq = p.EventSeq
			return &store.AlertMailEvent{ID: "storage:instance:" + itoa(p.EventSeq), Payload: store.AlertMailPayload{Kind: store.AlertMailStorage, Level: p.State}}
		}
	}
	transition := func(state string) {
		if _, err := conn.Exec(ctx, "UPDATE storage_states SET state = $1, event_seq = event_seq + 1 WHERE group_id IS NULL", state); err != nil {
			t.Fatal(err)
		}
	}
	jobs := func() map[string]string {
		rows, err := conn.Query(ctx, "SELECT key, state, payload::text FROM jobs WHERE kind = 'notify_mail' ORDER BY key")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var k, s, p string
			if err := rows.Scan(&k, &s, &p); err != nil {
				t.Fatal(err)
			}
			var pl store.AlertMailPayload
			if err := json.Unmarshal([]byte(p), &pl); err != nil || pl.Event+":"+itoa(pl.User) != k {
				t.Fatalf("payload %s of %s: %v", p, k, err)
			}
			out[k] = s
		}
		return out
	}
	pass := func(seq *int64) int {
		t.Helper()
		n, err := st.EnqueueDueStorageMail(ctx, 10, mail(seq))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	var seq int64
	transition("warn")
	for i, want := range []int{1, 0, 0} {
		if n := pass(&seq); n != want {
			t.Fatalf("pass %d handled %d, want %d", i+1, n, want)
		}
	}
	want := map[string]string{"storage:instance:1:" + itoa(ids[0]): "queued", "storage:instance:1:" + itoa(ids[1]): "queued"}
	if got := jobs(); !sameJobs(got, want) {
		t.Fatalf("jobs after three passes %v, want %v", got, want)
	}
	// A done job is not queued again by the event, also when the outbox
	// forgot that it was mailed.
	if _, err := conn.Exec(ctx, "UPDATE jobs SET state = 'done', finished_at = now() WHERE kind = 'notify_mail'"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "UPDATE storage_states SET mail_enqueued_event = NULL, mailed_seq = 0, mailed_state = NULL"); err != nil {
		t.Fatal(err)
	}
	if n := pass(&seq); n != 1 {
		t.Fatalf("a forgotten event: %d due", n)
	}
	for k, s := range jobs() {
		if s != "done" {
			t.Fatalf("job %s %s after the event was handled again", k, s)
		}
	}
	transition("ok")
	pass(&seq)
	transition("warn")
	pass(&seq)
	if got := jobs(); len(got) != 6 || got["storage:instance:3:"+itoa(ids[1])] != "queued" {
		t.Fatalf("warn, ok, warn: %v", got)
	}
	// Without mail, nothing is enqueued.
	transition("full")
	if n, err := st.EnqueueDueStorageMail(ctx, 10, nil); err != nil || n != 0 {
		t.Fatalf("a pass without mail: %d %v", n, err)
	}
	// The webhook's claim enqueues no mail.
	if _, err := st.ClaimStorageNotifications(ctx, []byte("lease-y"), time.Minute, 10); err != nil {
		t.Fatal(err)
	}
	if got := jobs(); len(got) != 6 {
		t.Fatalf("a pass without mail or a claim enqueued: %v", got)
	}
}

func sameJobs(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestAlertMailDueByOwnState: the mail that is due is decided by the
// mail's own state, not the webhook's: a transition the webhook never
// claimed is due as mail, once; a scope back at ok is due only after an
// earlier mail of it.
func TestAlertMailDueByOwnState(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	admin, err := st.CreateUser(ctx, "admin", "h", true)
	if err != nil {
		t.Fatal(err)
	}
	confirmAddress(t, st, admin.ID, "admin@example.com")
	var seen []string
	mail := func(p store.PendingStorageNotification) *store.AlertMailEvent {
		seen = append(seen, p.State)
		return &store.AlertMailEvent{ID: "storage:instance:" + itoa(p.EventSeq), Payload: store.AlertMailPayload{Kind: store.AlertMailStorage, Level: p.State}}
	}
	set := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	due := func() int {
		t.Helper()
		n, err := st.EnqueueDueStorageMail(ctx, 10, mail)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	// A transition back to ok that was never mailed is no news.
	set("UPDATE storage_states SET state = 'ok', event_seq = 2 WHERE group_id IS NULL")
	if n := due(); n != 0 {
		t.Fatalf("ok without an earlier mail: %d due", n)
	}
	// The webhook waits for its retry an hour from now, and holds a lease.
	set(`UPDATE storage_states SET state = 'warn', event_seq = 3, notify_next_at = now() + interval '1 hour',
		notify_lease = 'x', notify_lease_until = now() + interval '1 hour' WHERE group_id IS NULL`)
	if n := due(); n != 1 {
		t.Fatalf("warn during the webhook's backoff: %d due", n)
	}
	if n := due(); n != 0 {
		t.Fatalf("warn again: %d due", n)
	}
	set("UPDATE storage_states SET state = 'ok', event_seq = 4 WHERE group_id IS NULL")
	if n := due(); n != 1 {
		t.Fatalf("ok after a mail: %d due", n)
	}
	var keys []string
	rows, err := conn.Query(ctx, "SELECT key FROM jobs WHERE kind = 'notify_mail' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	want := "storage:instance:3:" + itoa(admin.ID) + " storage:instance:4:" + itoa(admin.ID)
	if strings.Join(keys, " ") != want || strings.Join(seen, " ") != "warn ok" {
		t.Fatalf("jobs %v (states %v), want %s", keys, seen, want)
	}
}

// TestAlertMailFollowupsMigration (keepia/archive#13, keepia/archive#15):
// Up backfills storage_states.mailed_state only where the last mail
// covered the last transition, and moves an address waiting for its code
// to the pending columns, keeping confirmed and bounced ones active; the
// CHECK on the code holds after the backfill. Down returns to one address
// per user: a confirmed one stays and loses the pending one with its code;
// otherwise (none, or a bounced one) the pending one takes its place with
// its code.
func TestAlertMailFollowupsMigration(t *testing.T) {
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	var users []int64
	for _, name := range []string{"confirmed", "waiting", "bounced"} {
		u, err := st.CreateUser(ctx, name, "h", true)
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, u.ID)
	}
	var groups []int64
	for _, name := range []string{"G1", "G2"} {
		g, err := st.CreateGroup(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		groups = append(groups, g.ID)
	}
	storetest.DownAbove(t, st, 51)
	if m, err := st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00051_alert_mail_followups") {
		t.Fatalf("down: %q %v", m, err)
	}

	// The old model: one address per user, the code beside it.
	hash := store.NotifyCodeHash(users[1], "ABCDEF")
	exec(`INSERT INTO user_notify_emails (user_id, notify_email, notify_email_confirmed_at, notify_email_language) VALUES ($1, 'a@example.com', now(), 'de')`, users[0])
	exec(`INSERT INTO user_notify_emails (user_id, notify_email, notify_email_code_hash, notify_email_code_expires_at, notify_email_code_attempts,
		notify_email_codes_window_start, notify_email_codes_sent, notify_email_language)
		VALUES ($1, 'b@example.com', $2, now() + interval '10 minutes', 1, now(), 1, 'en')`, users[1], hash)
	exec(`INSERT INTO user_notify_emails (user_id, notify_email, notify_email_bounced_at) VALUES ($1, 'c@example.com', now())`, users[2])
	// The instance: the last mail said warn, the current state. G1: a
	// transition to ok after a mail, not mailed yet. G2: at warn, never
	// mailed.
	exec(`UPDATE storage_states SET state = 'warn', event_seq = 3, mailed_seq = 3 WHERE group_id IS NULL`)
	for _, r := range []struct {
		group     int64
		state     string
		seq, sent int
	}{{groups[0], "ok", 5, 4}, {groups[1], "warn", 1, 0}} {
		exec(`INSERT INTO storage_states (group_id, state, event_seq, mailed_seq) VALUES ($1, $2, $3, $4)
			ON CONFLICT (group_id) DO UPDATE SET state = EXCLUDED.state, event_seq = EXCLUDED.event_seq, mailed_seq = EXCLUDED.mailed_seq`,
			r.group, r.state, r.seq, r.sent)
	}

	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	mailed := func() map[string]string {
		t.Helper()
		rows, err := conn.Query(ctx, "SELECT coalesce(group_id::text, 'instance'), coalesce(mailed_state, '-') FROM storage_states")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				t.Fatal(err)
			}
			out[k] = v
		}
		return out
	}
	if got := mailed(); got["instance"] != "warn" || got[itoa(groups[0])] != "-" || got[itoa(groups[1])] != "-" {
		t.Fatalf("mailed_state after up: %v", got)
	}
	// Due as before the upgrade: G1's ok (after a mail) and G2's warn; the
	// instance's warn was mailed.
	var due []int64
	if _, err := st.EnqueueDueStorageMail(ctx, 10, func(p store.PendingStorageNotification) *store.AlertMailEvent {
		if p.GroupID != nil {
			due = append(due, *p.GroupID)
		} else {
			due = append(due, 0)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(due) != 2 || due[0] == 0 || due[1] == 0 {
		t.Fatalf("due after up: %v, want G1 and G2", due)
	}

	type addr struct{ email, pending, lang, pendingLang string }
	state := func(user int64) (addr, bool, bool, bool) {
		t.Helper()
		var a addr
		var confirmed, bounced, code bool
		if err := conn.QueryRow(ctx, `SELECT coalesce(notify_email, ''), coalesce(notify_email_pending, ''), coalesce(notify_email_language, ''),
			coalesce(notify_email_pending_language, ''), notify_email_confirmed_at IS NOT NULL, notify_email_bounced_at IS NOT NULL,
			notify_email_code_hash IS NOT NULL FROM user_notify_emails WHERE user_id = $1`, user).
			Scan(&a.email, &a.pending, &a.lang, &a.pendingLang, &confirmed, &bounced, &code); err != nil {
			t.Fatal(err)
		}
		return a, confirmed, bounced, code
	}
	for i, want := range []struct {
		a                        addr
		confirmed, bounced, code bool
	}{
		{addr{"a@example.com", "", "de", ""}, true, false, false},
		{addr{"", "b@example.com", "", "en"}, false, false, true},
		{addr{"c@example.com", "", "", ""}, false, true, false},
	} {
		if a, c, b, code := state(users[i]); a != want.a || c != want.confirmed || b != want.bounced || code != want.code {
			t.Errorf("user %d after up: %+v confirmed %v bounced %v code %v, want %+v", i, a, c, b, code, want)
		}
	}
	// The waiting address is confirmed with the code mailed before the
	// upgrade.
	if s, err := st.NotifyEmail(ctx, users[1]); err != nil || s.PendingEmail != "b@example.com" || s.Email != "" || s.CodeExpiresAt == nil || s.CodeTries != 1 {
		t.Fatalf("waiting after up: %+v %v", s, err)
	}
	if _, err := conn.Exec(ctx, "UPDATE user_notify_emails SET notify_email_code_hash = $2 WHERE user_id = $1", users[0], hash); err == nil {
		t.Fatal("a code without a pending address was accepted")
	}

	// New pending addresses beside the confirmed and the bounced one.
	for i, email := range map[int]string{0: "a2@example.com", 2: "c2@example.com"} {
		if err := st.SetNotifyEmail(ctx, users[i], store.NotifyCodeRequest{Email: email, CodeHash: store.NotifyCodeHash(users[i], "ABCDEF"), Language: "en", Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	storetest.DownAbove(t, st, 51)
	if m, err := st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00051_alert_mail_followups") {
		t.Fatalf("down: %q %v", m, err)
	}
	old := func(user int64) (email, lang string, confirmed, bounced, code bool) {
		t.Helper()
		if err := conn.QueryRow(ctx, `SELECT coalesce(notify_email, ''), coalesce(notify_email_language, ''), notify_email_confirmed_at IS NOT NULL,
			notify_email_bounced_at IS NOT NULL, notify_email_code_hash IS NOT NULL FROM user_notify_emails WHERE user_id = $1`, user).
			Scan(&email, &lang, &confirmed, &bounced, &code); err != nil {
			t.Fatal(err)
		}
		return
	}
	for i, want := range []struct {
		email, lang              string
		confirmed, bounced, code bool
	}{
		{"a@example.com", "de", true, false, false},
		{"b@example.com", "en", false, false, true},
		{"c2@example.com", "en", false, false, true},
	} {
		if e, l, c, b, code := old(users[i]); e != want.email || l != want.lang || c != want.confirmed || b != want.bounced || code != want.code {
			t.Errorf("user %d after down: %q %q confirmed %v bounced %v code %v, want %+v", i, e, l, c, b, code, want)
		}
	}
	var cols int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE (table_name = 'storage_states' AND column_name = 'mailed_state') OR column_name LIKE 'notify_email_pending%'`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("after down: %d columns: %v", cols, err)
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatalf("up again: %v", err)
	}
}

// TestNotifyEmailPending (keepia/archive#15): a new address waits beside
// the confirmed one, which stays the recipient of alert mail while the
// code is never entered (a typo); confirming swaps them, language
// included; cancel drops the pending address and keeps the active one and
// the codes counted in the hour; remove drops both.
func TestNotifyEmailPending(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	admin, err := st.CreateUser(ctx, "admin", "h", true)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	code := func(c string) []byte { return store.NotifyCodeHash(admin.ID, c) }
	set := func(at time.Time, email, c, lang string) error {
		return st.SetNotifyEmail(ctx, admin.ID, store.NotifyCodeRequest{Email: email, CodeHash: code(c), Language: lang, Now: at})
	}
	if err := st.ConfirmNotifyEmail(ctx, admin.ID, code("AAAAAA"), now); !errors.Is(err, store.ErrNotifyNoCode) {
		t.Fatalf("confirm without a pending address: %v", err)
	}
	if err := st.CancelNotifyEmailPending(ctx, admin.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cancel without a pending address: %v", err)
	}
	if err := set(now, "a@example.com", "AAAAAA", "de"); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmNotifyEmail(ctx, admin.ID, code("AAAAAA"), now); err != nil {
		t.Fatal(err)
	}
	// A typo: the new address never gets its code entered.
	if err := set(now.Add(time.Minute), "typo@exmaple.com", "BBBBBB", "en"); err != nil {
		t.Fatal(err)
	}
	s, err := st.NotifyEmail(ctx, admin.ID)
	if err != nil || s.Email != "a@example.com" || s.ConfirmedAt == nil || s.PendingEmail != "typo@exmaple.com" || s.CodeExpiresAt == nil {
		t.Fatalf("pending beside the confirmed one: %+v %v", s, err)
	}
	r, err := st.AlertMailRecipient(ctx, admin.ID)
	if err != nil || r.Email != "a@example.com" || r.NotifyLanguage != "de" {
		t.Fatalf("recipient while a new address waits: %+v %v", r, err)
	}
	if err := st.CancelNotifyEmailPending(ctx, admin.ID); err != nil {
		t.Fatal(err)
	}
	if s, err := st.NotifyEmail(ctx, admin.ID); err != nil || s.Email != "a@example.com" || s.ConfirmedAt == nil || s.PendingEmail != "" || s.CodeExpiresAt != nil {
		t.Fatalf("after cancel: %+v %v", s, err)
	}
	if err := st.ConfirmNotifyEmail(ctx, admin.ID, code("BBBBBB"), now.Add(time.Minute)); !errors.Is(err, store.ErrNotifyNoCode) {
		t.Fatalf("the cancelled code: %v", err)
	}
	// The third code of the hour (set, cancel, set): cancel does not give
	// a code back.
	if err := set(now.Add(2*time.Minute), "b@example.com", "CCCCCC", "en"); err != nil {
		t.Fatal(err)
	}
	var limit *store.NotifyCodeLimitError
	if err := set(now.Add(3*time.Minute), "b@example.com", "DDDDDD", "en"); !errors.As(err, &limit) {
		t.Fatalf("a fourth code: %v", err)
	}
	if err := st.ConfirmNotifyEmail(ctx, admin.ID, code("CCCCCC"), now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	r, err = st.AlertMailRecipient(ctx, admin.ID)
	if err != nil || r.Email != "b@example.com" || r.NotifyLanguage != "en" {
		t.Fatalf("recipient after the swap: %+v %v", r, err)
	}
	if s, err := st.NotifyEmail(ctx, admin.ID); err != nil || s.PendingEmail != "" || s.CodeExpiresAt != nil {
		t.Fatalf("after the swap: %+v %v", s, err)
	}
	// Remove drops a pending address too, and both together.
	if err := set(now.Add(61*time.Minute), "c@example.com", "EEEEEE", "de"); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveNotifyEmail(ctx, admin.ID); err != nil {
		t.Fatal(err)
	}
	if s, err := st.NotifyEmail(ctx, admin.ID); err != nil || s.Email != "" || s.PendingEmail != "" || s.ConfirmedAt != nil || s.CodeExpiresAt != nil {
		t.Fatalf("after remove: %+v %v", s, err)
	}
	if err := set(now.Add(62*time.Minute), "d@example.com", "FFFFFF", "de"); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveNotifyEmail(ctx, admin.ID); err != nil {
		t.Fatalf("remove of a lone pending address: %v", err)
	}
	if err := st.RemoveNotifyEmail(ctx, admin.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("remove of nothing: %v", err)
	}
}
