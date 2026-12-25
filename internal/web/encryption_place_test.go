package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// The first content key over HTTP: creating it seals all users' own tags
// and notes (pklnx/archivum#269, part 2).

// firstKeyFixture is an encryptionFixture without a content key, on a pool of
// four connections. olga has a tag on a message. Making the key takes until
// letGo is called; making is closed once it begins.
type firstKeyFixture struct {
	*encryptionFixture
	c      *pgx.Conn
	making chan struct{}
	letGo  func()
	made   int // written under the place

	mu       sync.Mutex
	switches []*servedSwitch
}

// servedSwitch is a request to switch as the server sees it.
type servedSwitch struct {
	ctx  context.Context //nolint:containedctx // what the test watches
	done chan struct{}
}

func newFirstKeyFixture(t *testing.T) *firstKeyFixture {
	t.Helper()
	_, url := storetest.NewWithURL(t)
	ctx := context.Background()
	st, err := store.Open(ctx, storetest.WithMaxConns(t, url, 4))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	x := &firstKeyFixture{encryptionFixture: newEncryptionFixtureOn(t, newAuthFixtureOn(t, Options{}, io.Discard, st, url)), making: make(chan struct{})}
	x.exec(`UPDATE content_keys SET retired_at = now(), wrapped = NULL, data_key_id = NULL`)
	x.exec(`INSERT INTO message_annotations (user_id, sha256, version, size, tags) VALUES ($1, repeat('a', 64), gen_random_uuid(), 1, '{x}')`, x.olga.ID)
	if x.c, err = pgx.Connect(ctx, url); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.c.Close(ctx) })

	release := make(chan struct{})
	x.letGo = sync.OnceFunc(func() { close(release) })
	x.server.contentKeyWrap = func(uint16) (store.WrappedContentKey, error) {
		x.made++
		if x.made == 1 {
			close(x.making)
		}
		<-release
		return store.WrappedContentKey{DataKeyID: 1, Wrapped: make([]byte, 60), Key: bytes.Repeat([]byte{3}, contentcrypt.KeySize)}, nil
	}
	h := x.server.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut || r.Method == http.MethodPatch {
			sw := &servedSwitch{ctx: r.Context(), done: make(chan struct{})}
			defer close(sw.done)
			x.mu.Lock()
			x.switches = append(x.switches, sw)
			x.mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	x.srv.Close()
	x.srv = srv
	t.Cleanup(srv.Close)
	t.Cleanup(x.letGo) // runs first: the server's end waits for its requests
	return x
}

// send sends a switch as b's user; the reply has its status and code, or an
// error when it was given up.
func (x *firstKeyFixture) send(ctx context.Context, b *authFixture, method, path string, body map[string]any) <-chan attemptReply {
	x.t.Helper()
	j, err := json.Marshal(body)
	if err != nil {
		x.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, method, x.srv.URL+path, bytes.NewReader(j))
	if err != nil {
		x.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", x.srv.URL)
	got := make(chan attemptReply, 1)
	go func() {
		resp, err := b.client.Do(req)
		if err != nil {
			got <- attemptReply{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct {
			Code string `json:"code"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		got <- attemptReply{status: resp.StatusCode, msg: out.Code}
	}()
	return got
}

func (x *firstKeyFixture) on(ctx context.Context, b *authFixture, account string) <-chan attemptReply {
	x.t.Helper()
	return x.send(ctx, b, "PUT", "/api/accounts/"+account+"/encryption", map[string]any{"on": true})
}

func received[T any](t *testing.T, what string, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(testwait.Limit(t)):
		t.Fatalf("waiting for %s", what)
	}
	return v
}

func (x *firstKeyFixture) served(i int) *servedSwitch {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.switches[i]
}

// lockWaits is the number of the database's statements that wait for a lock.
func (x *firstKeyFixture) lockWaits() (n int) {
	x.t.Helper()
	if err := x.c.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
		x.t.Fatal(err)
	}
	return n
}

// want checks the number of live content keys and of sealed entries.
func (x *firstKeyFixture) want(what string, keys, sealed int) {
	x.t.Helper()
	var k, s int
	if err := x.c.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM content_keys WHERE retired_at IS NULL),
		(SELECT count(*) FROM message_annotations WHERE crypt_version = 1)`).Scan(&k, &s); err != nil {
		x.t.Fatal(err)
	}
	if k != keys || s != sealed {
		x.t.Errorf("%s: %d live keys and %d sealed entries, want %d and %d", what, k, s, keys, sealed)
	}
}

// TestRefusedSwitchTakesNoLock: a member with an account on the group's
// store is refused while another session holds the writers' lock on tags and
// notes and no content key is live. Counter-proof: leave
// ContentSwitchAllowed out of handleSetAccountEncryption: the request waits
// in pg_locks.
func TestRefusedSwitchTakesNoLock(t *testing.T) {
	x := newFirstKeyFixture(t)
	x.letGo()
	kim := x.browser("kim")
	tx, err := x.c.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `LOCK TABLE message_annotations IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	got := x.on(context.Background(), kim, "kims")
	var r attemptReply
	spinUntil(t, "an answer or a lock wait", func() bool {
		select {
		case r = <-got:
			return true
		default:
			return x.lockWaits() > 0
		}
	})
	if r.status != http.StatusForbidden || r.msg != errEncryptionNeedsAdmin {
		t.Errorf("answer %+v with %d lock waits, want 403 %s", r, x.lockWaits(), errEncryptionNeedsAdmin)
	}
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	if x.made != 0 {
		t.Errorf("%d keys made", x.made)
	}
}

// TestSwitchRefusedAfterWaiting: between the first check of a switch on and
// its transaction the account gets another owner, is gone, or uses its
// group's store: it is refused, and no key is made. The switches are held
// at the shared place. Counter-proof: call newContentKey right after
// firstContentKey in SwitchContentEncryptionAs: a key is made each time.
func TestSwitchRefusedAfterWaiting(t *testing.T) {
	for name, c := range map[string]struct {
		change []string // of olga's account $1; $2 is sven
		status int
		code   string
	}{
		"another owner": {[]string{`UPDATE accounts SET owner_id = $2 WHERE id = $1`}, 403, errEncryptionOwnerOnly},
		"gone":          {[]string{`UPDATE accounts SET id = 1000 + $2 WHERE id = $1`}, 404, ""},
		"group's store": {[]string{`UPDATE message_stores SET account_id = NULL, group_id = (SELECT group_id FROM users WHERE id = $2) WHERE account_id = $1`}, 403, errEncryptionNeedsAdmin},
	} {
		t.Run(name, func(t *testing.T) {
			x := newFirstKeyFixture(t)
			x.letGo()
			olga := x.browser("olga")
			release, err := x.st.ContentKeyPlace(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			got := x.on(context.Background(), olga, "mail")
			spinUntil(t, "the switch to wait for the place", func() bool { return x.st.ContentKeyWaiters() == 1 })
			ctx := context.Background()
			for _, sql := range append([]string{`SET session_replication_role = replica`}, c.change...) {
				var args []any
				if sql != `SET session_replication_role = replica` {
					args = []any{x.mail.ID, x.sven.ID}
				}
				if _, err := x.c.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			release()
			if r := received(t, "the answer", got); r.status != c.status || r.msg != c.code {
				t.Errorf("answer %+v, want %d %q", r, c.status, c.code)
			}
			x.want("after the refusal", 0, 0)
			if x.made != 0 {
				t.Errorf("%d keys made", x.made)
			}
		})
	}
}

// TestSwitchOutlivesCaller: a switch on, and a group default on, whose
// caller goes away while the first content key is being made is finished:
// the key is live and the tags are sealed. Counter-proof: let inKeyPlace
// run with the request's context: nothing is kept.
func TestSwitchOutlivesCaller(t *testing.T) {
	for _, name := range []string{"account", "group"} {
		t.Run(name, func(t *testing.T) {
			x := newFirstKeyFixture(t)
			ctx, giveUp := context.WithCancel(context.Background())
			defer giveUp()
			var got <-chan attemptReply
			if name == "account" {
				got = x.on(ctx, x.browser("olga"), "mail")
			} else {
				got = x.send(ctx, x.browser("adam"), "PATCH", "/api/groups/"+jsonID(x.dedup.ID), map[string]any{"encryptionDefault": true})
			}
			received(t, "the key to be made", x.making)
			giveUp()
			if r := received(t, "the caller", got); r.err == nil {
				t.Fatalf("answered %+v", r)
			}
			sw := x.served(0)
			received(t, "the server to see the caller go", sw.ctx.Done())
			x.want("while the key is being made", 0, 0)
			x.letGo()
			received(t, "the request's end", sw.done)
			x.want("afterwards", 1, 1)
		})
	}
}

// TestServerStopUndoesSwitch: the end of the server's context ends a switch
// on that is making the first content key, also with its caller still
// there, and undoes it whole. Counter-proof: leave the AfterFunc out of
// inKeyPlace, or s.running out of Start: the key is live afterwards.
func TestServerStopUndoesSwitch(t *testing.T) {
	x := newFirstKeyFixture(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	if _, err := x.server.Start(ctx); err != nil {
		t.Fatal(err)
	}
	got := x.on(context.Background(), x.browser("olga"), "mail")
	received(t, "the key to be made", x.making)
	stop()
	x.letGo()
	if r := received(t, "the answer", got); r.status != http.StatusInternalServerError {
		t.Errorf("answer %+v", r)
	}
	x.want("after the stop", 0, 0)
	if got := x.state(x.mail); got != store.ContentOff {
		t.Errorf("the account is %s", got)
	}
}

// TestSwitchesWaitWithoutConnections: while the first content key is being
// made, more switches on wait than the pool has connections; another
// request is answered. One whose caller goes away starts nothing; the
// others find the key. Counter-proof: leave ContentKeyPlace out of
// inKeyPlace: the switches wait in pg_locks and hold every connection.
func TestSwitchesWaitWithoutConnections(t *testing.T) {
	x := newFirstKeyFixture(t)
	olga := x.browser("olga")
	x.imapAccount("second", x.olga)
	first := x.on(context.Background(), olga, "mail")
	received(t, "the key to be made", x.making)

	ctx, giveUp := context.WithCancel(context.Background())
	defer giveUp()
	dropped := x.on(ctx, olga, "second")
	spinUntil(t, "the switch to wait", func() bool { return x.st.ContentKeyWaiters() == 1 || x.lockWaits() > 0 })
	if n := x.lockWaits(); n > 0 {
		t.Fatalf("%d switches wait with a connection", n)
	}
	var others []<-chan attemptReply
	for range 6 {
		others = append(others, x.on(context.Background(), olga, "mail"))
	}
	spinUntil(t, "every switch to wait", func() bool { return x.st.ContentKeyWaiters() == 7 })
	olga.expect("GET", "/api/accounts", nil, 200)

	giveUp()
	if r := received(t, "the dropped caller", dropped); r.err == nil {
		t.Fatalf("answered %+v", r)
	}
	received(t, "the dropped request's end", x.served(1).done)
	x.letGo()
	for i, c := range append(others, first) {
		if r := received(t, "a switch", c); r.status != http.StatusOK {
			t.Errorf("switch %d: %+v", i, r)
		}
	}
	x.want("afterwards", 1, 1)
	if x.made != 1 {
		t.Errorf("%d keys made", x.made)
	}
	second, err := x.st.GetOwnedAccount(context.Background(), x.olga.ID, "second")
	if err != nil {
		t.Fatal(err)
	}
	if got := x.state(second); got != store.ContentOff {
		t.Errorf("the dropped switch: %s", got)
	}
}
