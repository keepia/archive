package smtpd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/jreport/jreporttest"
	"github.com/pklnx/archivum/internal/mime/mimetest"
	"github.com/pklnx/archivum/internal/store"
)

// Mails whose words do not fit into the search index
// (internal/store/fittext.go).

func bodyMail(subject, body string) string {
	return "From: sender@example.com\r\nTo: alice@example.com\r\nSubject: " + subject +
		"\r\nMessage-ID: <" + subject + "@example.com>\r\n\r\n" + strings.ReplaceAll(body, "\n", "\r\n")
}

// rows are the message rows of a subject, as "accounts of the store: bytes of
// the body".
func (f *fixture) rows(subject string) []string {
	f.t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, f.dbURL)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = c.Close(ctx) }()
	r, err := c.Query(ctx, `SELECT (SELECT string_agg(a.name, '+' ORDER BY a.name) FROM accounts a JOIN folders fo ON fo.account_id = a.id
			JOIN message_locations l ON l.folder_id = fo.id AND l.message_sha256 = m.sha256 AND l.store_id = m.store_id) ||
			': ' || octet_length(body_text) FROM messages m WHERE subject = $1 ORDER BY 1`, subject)
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := pgx.CollectRows(r, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// TestTooLongSMTP: such a mail is accepted at the first attempt, for one
// account, for two, and as an Exchange Online journal report, and the text
// kept is a shortened one.
//
// Counter-proof: drop the check from ReceiveMessage and FitBody from Data:
// 451.
func TestTooLongSMTP(t *testing.T) {
	text := mimetest.TooLong(250_000)
	shortened := func(t *testing.T, rows []string, accounts ...string) {
		t.Helper()
		if len(rows) != len(accounts) {
			t.Fatalf("rows %v, want of %v", rows, accounts)
		}
		for i, r := range rows {
			var n int
			name, size, _ := strings.Cut(r, ": ")
			if _, err := fmt.Sscan(size, &n); err != nil || name != accounts[i] || n < 64<<10 || n >= len(text) {
				t.Errorf("row %q", r)
			}
		}
	}
	t.Run("smtp", func(t *testing.T) {
		f := newFixture(t, nil)
		f.account("other", "other@archive.test")
		if err := f.send("sender@example.com", []string{"archive@archive.test"}, bodyMail("one", text)); err != nil {
			t.Errorf("one account: %v", err)
		}
		if err := f.send("sender@example.com", []string{"archive@archive.test", "other@archive.test"}, bodyMail("two", text)); err != nil {
			t.Errorf("two accounts: %v", err)
		}
		shortened(t, f.rows("one"), "journal")
		shortened(t, f.rows("two"), "journal", "other")
	})
	t.Run("report", func(t *testing.T) {
		f := newJournalFixture(t, nil)
		addr, _ := f.journalAddress(f.journal, 0)
		rep := jreporttest.Build("Sender: alice@example.com\r\nSubject: x\r\nTo: bob@example.com\r\n", bodyMail("rep", text), "", true)
		if code, msg := f.tlsClient().deliver("postmaster@tenant.example", []string{addr}, string(rep)); code != 250 {
			t.Errorf("%d %s", code, msg)
		}
		shortened(t, f.rows("rep"), "journal")
	})
}

// TestTooLongSMTPOnce: a delivery checks its text once, however many accounts
// get it, and not again when it is known. The accounts that share a store
// share the row, and an account that gets a known mail for the first time has
// the whole text, in either order of the recipients. An account for which
// retention deleted the message stores no row, so the next one still sends
// the text.
//
// Counter-proofs: drop FitBody from Data: 3 checks for 3 accounts; drop
// served: the second and third account of the shared store send the text
// again; take Known of the first copy for all: an empty text in the new
// account; count a skipped message as served: 451 for the next account.
func TestTooLongSMTPOnce(t *testing.T) {
	var checks, unknown atomic.Int64
	var skip atomic.Bool // the next save finds the message deleted by retention
	f := newFixture(t, func(s *Server) {
		s.receive = func(ctx context.Context, account int64, m store.MessageMeta, env store.Envelope, exists func() bool) (store.ReceiveResult, error) {
			if skip.Swap(false) {
				return store.ReceiveResult{Skipped: true}, nil
			}
			if !m.Known {
				unknown.Add(1)
			}
			return s.Store.ReceiveMessage(ctx, account, m, env, exists)
		}
	})
	f.st.OnFitCheck(func() { checks.Add(1) })
	for _, n := range []string{"a", "b", "c", "d"} {
		f.account(n, n+"@archive.test")
	}
	ctx := context.Background()
	g, err := f.st.CreateGroupWith(ctx, "g", true)
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.st.CreateUserInGroup(ctx, store.NewUser{Name: "shared", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	f.owner = u.ID
	for _, n := range []string{"x", "y", "z"} {
		f.account(n, n+"@archive.test")
	}
	// 100 kB that fit, so one check says so.
	text := strings.TrimSpace(mimetest.Codes(10_000))
	// want is the number of checks, sent of the accounts that got the text.
	deliver := func(subject string, want, sent int64, rcpts ...string) {
		t.Helper()
		for i := range rcpts {
			rcpts[i] += "@archive.test"
		}
		checks.Store(0)
		unknown.Store(0)
		if err := f.send("sender@example.com", rcpts, bodyMail(subject, text)); err != nil {
			t.Errorf("%s to %v: %v", subject, rcpts, err)
		}
		if got := checks.Load(); got != want {
			t.Errorf("%s to %v: %d checks, want %d", subject, rcpts, got, want)
		}
		if got := unknown.Load(); got != sent {
			t.Errorf("%s to %v: the text sent %d times, want %d", subject, rcpts, got, sent)
		}
	}
	deliver("own", 1, 3, "a", "b", "c")
	deliver("own", 0, 0, "a", "b", "c")
	deliver("own", 1, 1, "a", "d")
	deliver("first", 1, 1, "a")
	deliver("first", 1, 1, "b", "a")
	deliver("group", 1, 1, "x", "y", "z")
	deliver("group", 0, 0, "z", "x")
	skip.Store(true)
	deliver("skipped", 1, 1, "x", "y", "z")
	size := ""
	for subject, want := range map[string][]string{"own": {"a", "b", "c", "d"}, "first": {"a", "b"}, "group": {"x+y+z"}, "skipped": {"y+z"}} {
		rows := f.rows(subject)
		if len(rows) != len(want) {
			t.Fatalf("%s: rows %v", subject, rows)
		}
		for i, r := range rows {
			name, n, _ := strings.Cut(r, ": ")
			if size == "" {
				size = n
			}
			if name != want[i] || n != size || len(n) != 6 {
				t.Errorf("%s: row %q, want %s with %s bytes", subject, r, want[i], size)
			}
		}
	}
}

// TestSMTPTimePerAccount: the save into each account has its own time limit,
// so that a slow one takes nothing from the next, within one limit for all of
// them; when that is over, the sender gets 451 and delivers again.
//
// Counter-proofs: one context of storeTimeout for all accounts: the same
// deadline for each, and the first is not over before the second starts; no
// limit around the loop: "all together" has different deadlines.
func TestSMTPTimePerAccount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		saveFor time.Duration
		own     bool
		code    int
	}{
		{"per account", 0, true, 0},
		{"all together", storeTimeout / 2, false, 0},
		{"over", time.Nanosecond, false, 451},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var ctxs []context.Context
			var deadlines []time.Time
			f := newFixture(t, func(s *Server) {
				s.saveFor = tc.saveFor
				s.receive = func(ctx context.Context, account int64, m store.MessageMeta, env store.Envelope, exists func() bool) (store.ReceiveResult, error) {
					mu.Lock()
					defer mu.Unlock()
					if tc.own && len(ctxs) > 0 && ctxs[len(ctxs)-1].Err() == nil {
						t.Error("the context of the account before is still open")
					}
					d, ok := ctx.Deadline()
					if !ok {
						t.Error("no deadline")
					}
					ctxs, deadlines = append(ctxs, ctx), append(deadlines, d)
					return s.Store.ReceiveMessage(ctx, account, m, env, exists)
				}
			})
			f.account("b", "b@archive.test")
			f.account("c", "c@archive.test")
			err := f.send("sender@example.com", []string{"archive@archive.test", "b@archive.test", "c@archive.test"}, message("t"))
			if code(err) != tc.code || tc.code == 0 && err != nil {
				t.Fatalf("answer %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.code != 0 {
				return
			}
			if len(deadlines) != 3 {
				t.Fatalf("%d accounts", len(deadlines))
			}
			if same := len(slices.CompactFunc(slices.Clone(deadlines), time.Time.Equal)) == 1; same == tc.own {
				t.Errorf("deadlines %v", deadlines)
			}
		})
	}
}
