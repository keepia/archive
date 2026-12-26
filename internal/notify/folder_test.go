package notify_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/pklnx/archivum/internal/alertmail/mailtest"
	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/store"
)

// Folders that keep failing while the login and the other folders work:
// real syncs against an in-memory server, with a trigger that refuses the
// mail of the folders in refused_folders, and the alert as it arrives.

type folderEnv struct {
	*env
	user    *imapmemserver.User
	acc     *store.Account
	folders []string
	n       int
}

func newFolderEnv(t *testing.T, folders ...string) *folderEnv {
	user := imapmemserver.NewUser("alice", "right")
	imaptest.CreateMailboxes(t, user, folders...)
	e := newEnv(t, user)
	e.exec(`CREATE TABLE refused_folders (name text, uid bigint)`)
	e.exec(`CREATE FUNCTION refuse_folder() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF EXISTS (SELECT 1 FROM refused_folders r JOIN folders f ON f.name = r.name WHERE f.id = NEW.folder_id AND coalesce(r.uid, NEW.uid) = NEW.uid) THEN
				RAISE EXCEPTION 'refused by the test';
			END IF;
			RETURN NEW;
		END $$`)
	e.exec(`CREATE TRIGGER refuse_folder BEFORE INSERT ON message_locations FOR EACH ROW EXECUTE FUNCTION refuse_folder()`)
	return &folderEnv{env: e, user: user, acc: e.addAccount("work", "alice", "right"), folders: folders}
}

// run delivers one new mail to every folder and syncs while the named
// folders refuse theirs.
func (e *folderEnv) run(refused ...string) archive.AccountResult {
	e.t.Helper()
	e.n++
	for _, f := range e.folders {
		imaptest.Append(e.t, e.user, f, fmt.Appendf(nil, "Message-ID: <%d-%s@example.com>\r\nSubject: %d %s\r\n\r\ntext\r\n", e.n, f, e.n, f))
	}
	e.exec(`TRUNCATE refused_folders`)
	e.exec(`INSERT INTO refused_folders (name) SELECT unnest($1::text[])`, refused)
	r := e.sync(e.acc)
	if (r.Err != nil) != (len(refused) > 0) {
		e.t.Fatalf("run %d: %v", e.n, r.Err)
	}
	return r
}

func (e *folderEnv) state() (streak int, state string) {
	e.t.Helper()
	all, err := e.store.SyncHealth(e.ctx, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	h := all[e.acc.ID]
	return h.FailureStreak, h.State(3, 0, nil, h.CreatedAt)
}

// One folder fails in every sync, the others work: one alert at the
// threshold, by webhook and by mail, that names the folder; no second one;
// one recovery after the folder syncs. Each step uses a new notifier, as
// after a restart.
// Counter-proof: with HealthSuccess for a partial run no alert comes.
func TestFailingFolderAlerts(t *testing.T) {
	e := newFolderEnv(t, "INBOX", "Sent", "Work")
	e.admin("boss", "boss@example.com")
	relay := mailtest.Start(t, mailtest.StartTLS)
	rcv := newReceiver(t)
	e.run()
	lastOK := time.Time{}
	for i := 1; i <= 5; i++ {
		e.run("Work")
		// The login works, so the account is failing, never stale.
		all, err := e.store.SyncHealth(e.ctx, nil)
		if err != nil || !all[e.acc.ID].LastSuccessAt.After(lastOK) {
			t.Fatalf("last success %v, before %v, %v", all[e.acc.ID].LastSuccessAt, lastOK, err)
		}
		lastOK = *all[e.acc.ID].LastSuccessAt
		n := e.mailNotifier(webhook(t, rcv.srv.URL, "", ""))
		e.deliver(n)
		e.sendMail(relay)
		want, state := 0, store.HealthOK
		if i >= 3 {
			want, state = 1, store.HealthFailing
		}
		if streak, got := e.state(); streak != i || got != state {
			t.Fatalf("after %d failures: streak %d, %s", i, streak, got)
		}
		if w, m := len(rcv.got()), len(relay.Mails()); w != want || m != want {
			t.Fatalf("after %d failures: %d webhook alerts, %d mails, want %d", i, w, m, want)
		}
	}
	alert := rcv.got()[0].json
	if alert["event"] != "failing" || !strings.Contains(alert["text"].(string), "failed 3 syncs in a row") {
		t.Fatalf("alert %v", alert)
	}
	if last := alert["accounts"].([]any)[0].(map[string]any)["lastError"].(string); !strings.HasPrefix(last, "Work: ") {
		t.Fatalf("last error %q does not name the folder", last)
	}
	t.Logf("webhook: %s", rcv.got()[0].body)
	mail := decodeAll(t, relay)[0]
	if !strings.Contains(mail.subject, `syncs of account "work" keep failing`) || !strings.Contains(mail.body, "failed 3 times in a row") {
		t.Fatalf("mail %+v", mail)
	}
	t.Logf("mail: %s\n%s", mail.subject, mail.body)

	e.run()
	n := e.mailNotifier(webhook(t, rcv.srv.URL, "", ""))
	e.deliver(n)
	e.deliver(n)
	e.sendMail(relay)
	if got := rcv.got(); len(got) != 2 || got[1].json["event"] != "recovered" {
		t.Fatalf("%d webhook messages, want the alert and the recovery", len(got))
	}
	if got := decodeAll(t, relay); len(got) != 2 || !strings.Contains(got[1].subject, "works again") {
		t.Fatalf("mails %+v", got)
	}
}

// Which runs add up. Each step is one sync with the folders that fail in
// it; "login" is a sync whose login fails, "stopped" one that never ended.
// A second account has the same folders, synced once before the first step,
// and an empty run before each step: neither counts for the first account.
func TestFolderFailuresAddUp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		steps  [][]string
		streak []int
		events []string
	}{
		{"one failure", [][]string{{"Work"}, {}, {"Work"}, {}}, []int{1, 0, 1, 0}, nil},
		// A different folder each time: no mail stays behind.
		{"other folder each time", [][]string{{"INBOX"}, {"Sent"}, {"Work"}, {"INBOX"}, {"Sent"}, {"Work"}}, []int{1, 2, 0, 1, 2, 0}, nil},
		{"two take turns", [][]string{{"Work"}, {"Sent"}, {"Work"}, {"Sent"}, {"Work"}}, []int{1, 2, 0, 1, 2}, nil},
		// Work fails for good among folders that fail once.
		{"one for good among others", [][]string{{"INBOX"}, {"Work"}, {"Work", "Sent"}, {"Work"}}, []int{1, 2, 3, 4}, []string{"failing"}},
		// Sent breaks before Work is repaired: no recovery in between.
		{"second one for good", [][]string{{"Work"}, {"Work"}, {"Work", "Sent"}, {"Sent"}, {"Sent"}, {}}, []int{1, 2, 3, 4, 5, 0}, []string{"failing", "recovered"}},
		// A sync that a shutdown or crash cut off says nothing about Sent.
		{"first failure after a stop", [][]string{{"Work"}, {"Work"}, {"stopped"}, {"Sent"}}, []int{1, 2, 2, 0}, nil},
		{"after failed logins", [][]string{{"login"}, {"login"}, {"Work"}}, []int{1, 2, 3}, []string{"failing"}},
		// The logins work again, every folder synced since: recovered,
		// though one folder has a failure of its own.
		{"recovered by folder", [][]string{{"login"}, {"login"}, {"login"}, {"Work"}, {"Sent"}}, []int{1, 2, 3, 4, 0}, []string{"failing", "recovered"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFolderEnv(t, "INBOX", "Sent", "Work")
			rcv := newReceiver(t)
			n := e.notifier(webhook(t, rcv.srv.URL, "", ""))
			other := e.addAccount("other", "alice", "right")
			syncOther := func() {
				if r := e.sync(other); r.Err != nil {
					t.Fatal(r.Err)
				}
			}
			syncOther()
			e.exec(`UPDATE accounts SET excluded_folders = $2 WHERE id = $1`, other.ID, e.folders)
			e.run()
			for i, step := range tc.steps {
				syncOther()
				switch {
				case len(step) == 1 && step[0] == "stopped":
					if _, err := e.store.StartSyncRun(e.ctx, e.acc.ID); err != nil {
						t.Fatal(err)
					}
				case len(step) == 1 && step[0] == "login":
					e.setPassword(e.acc, "wrong")
					if r := e.sync(e.acc); r.Err == nil {
						t.Fatal("the login worked")
					}
					e.setPassword(e.acc, "right")
				default:
					e.run(step...)
				}
				if got, _ := e.state(); got != tc.streak[i] {
					t.Fatalf("step %d %v: streak %d, want %d", i+1, step, got, tc.streak[i])
				}
				e.deliver(n)
			}
			var events []string
			for _, r := range rcv.got() {
				events = append(events, r.json["event"].(string))
			}
			if fmt.Sprint(events) != fmt.Sprint(tc.events) {
				t.Fatalf("events %v, want %v", events, tc.events)
			}
		})
	}
}

// A folder that fails is deleted on the server, or excluded: the next sync
// has nothing left that fails.
func TestFailingFolderGone(t *testing.T) {
	for _, how := range []string{"deleted", "renamed", "excluded"} {
		t.Run(how, func(t *testing.T) {
			e := newFolderEnv(t, "INBOX", "Work")
			rcv := newReceiver(t)
			n := e.notifier(webhook(t, rcv.srv.URL, "", ""))
			for range 3 {
				e.run("Work")
			}
			e.deliver(n)
			var err error
			e.folders = []string{"INBOX"}
			switch how {
			case "deleted":
				err = e.user.Delete("Work")
			case "renamed":
				err = e.user.Rename("Work", "Old work", nil)
			case "excluded":
				e.exec(`UPDATE accounts SET excluded_folders = '{Work}' WHERE id = $1`, e.acc.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if r := e.run(); r.Err != nil {
				t.Fatal(r.Err)
			}
			e.deliver(n)
			if got := rcv.got(); len(got) != 2 || got[1].json["event"] != "recovered" {
				t.Fatalf("%d messages", len(got))
			}
		})
	}
}

// A folder that stores mail in every sync and then fails, such as a large
// first import over a connection that breaks, does not alert.
func TestFolderWithProgress(t *testing.T) {
	e := newFolderEnv(t, "INBOX")
	e.syncer.BatchSize = 1
	for i := range uint32(7) {
		for j := range 2 {
			imaptest.Append(t, e.user, "INBOX", fmt.Appendf(nil, "Message-ID: <%d-%d@example.com>\r\n\r\ntext\r\n", i, j))
		}
		e.exec(`TRUNCATE refused_folders`)
		e.exec(`INSERT INTO refused_folders VALUES ('INBOX', $1)`, 2*i+2)
		if r := e.sync(e.acc); r.Err == nil || r.New == 0 {
			t.Fatalf("run %d: %+v", i, r)
		}
		if streak, _ := e.state(); streak > 1 {
			t.Fatalf("run %d: streak %d", i, streak)
		}
	}
}
