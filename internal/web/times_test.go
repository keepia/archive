package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/imaptest"
	"github.com/pklnx/archivum/internal/jreport/jreporttest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// The first and the last time an answer gives.
const firstTime, lastTime = "0001-01-01T00:00:00Z", "9999-12-31T23:59:59Z"

// beyond is a time outside the years 1 to 9999 in UTC: as a Date header, in
// RFC 3339 and as a value; want is what an answer gives for it.
type beyond struct {
	header, text string
	at           time.Time
	want         string
}

var bothEnds = map[string]beyond{
	"early": {"Sat, 1 Jan 0000 00:00:00 +1400", "0000-01-01T00:00:00+14:00", time.Date(-1, 12, 31, 10, 0, 0, 0, time.UTC), firstTime},
	"late":  {"Fri, 31 Dec 9999 23:59:59 -1200", "9999-12-31T23:59:59-12:00", time.Date(10000, 1, 1, 11, 59, 59, 0, time.UTC), lastTime},
}

// checkTimes checks that body is a whole JSON answer in which each field
// has the value want, every time it occurs.
func checkTimes(t *testing.T, what string, body []byte, want string, fields ...string) {
	t.Helper()
	if !json.Valid(body) || !bytes.HasSuffix(body, []byte("}\n")) {
		t.Errorf("%s: no whole answer: %q", what, body)
		return
	}
	for _, f := range fields {
		n := bytes.Count(body, []byte(`"`+f+`":`))
		if n == 0 || bytes.Count(body, []byte(`"`+f+`":"`+want+`"`)) != n {
			t.Errorf("%s: %s is not %s: %s", what, f, want, body)
		}
	}
}

// countRows runs a count on the database at url.
func countRows(t *testing.T, url, query string, args ...any) int {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var n int
	if err := conn.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// Every time.Time is given in UTC, within the years 1 to 9999, whatever
// holds it. Counter-proofs: without apiTimes the encoder fails; with
// apiTimes in another zone than UTC the text differs.
func TestEncodeJSONTimes(t *testing.T) {
	type inner struct {
		At *time.Time `json:"at"`
	}
	type outer struct {
		inner
		Field  time.Time            `json:"field"`
		Absent *time.Time           `json:"absent"`
		Slice  []time.Time          `json:"slice"`
		Map    map[string]time.Time `json:"map"`
		Key    map[time.Time]int    `json:"key"`
		Any    any                  `json:"any"`
	}
	for name, c := range map[string]struct {
		at   time.Time
		want string
	}{
		"early":        {bothEnds["early"].at, firstTime},
		"late":         {bothEnds["late"].at, lastTime},
		"early, zone":  {time.Date(0, 1, 1, 0, 0, 0, 0, time.FixedZone("", 14*3600)), firstTime},
		"late, zone":   {time.Date(9999, 12, 31, 23, 59, 59, 0, time.FixedZone("", -12*3600)), lastTime},
		"within, zone": {time.Date(2026, 7, 1, 1, 30, 0, 250_000_000, time.FixedZone("", 2*3600)), "2026-06-30T23:30:00.25Z"},
	} {
		v := outer{
			inner: inner{&c.at}, Field: c.at, Slice: []time.Time{c.at}, Map: map[string]time.Time{"k": c.at},
			Key: map[time.Time]int{c.at: 1}, Any: []any{c.at, &c.at, map[string]any{"k": c.at}},
		}
		want := strings.ReplaceAll(`{"at":T,"field":T,"absent":null,"slice":[T],"map":{"k":T},"key":{T:1},"any":[T,T,{"k":T}]}`, "T", `"`+c.want+`"`)
		if got, err := encodeJSON(v); err != nil || string(got) != want {
			t.Errorf("%s: %v\n got %s\nwant %s", name, err, got, want)
		}
	}
}

// Everything but a time outside the range or in another zone is encoded as
// by json.Marshal. Counter-proof: without DefaultOptionsV1 the bytes differ.
func TestEncodeJSONKeepsOtherValues(t *testing.T) {
	type embedded struct {
		E string `json:"e"`
	}
	now, seven := time.Now().UTC(), 7
	for name, v := range map[string]any{
		"nil":    nil,
		"error":  apiError{Error: "<a> & \u2028 \xff", HoldIDs: []int64{3, 1}},
		"grant":  toGrantJSON(store.AuditorGrant{PeriodFrom: &now, StartsAt: now, EndsAt: now.Truncate(time.Second), CreatedAt: now}, now),
		"audit":  auditEntryJSON{At: now, Details: json.RawMessage("{\"b\" : \"<&>\u2028\", \"a\":1.0}")},
		"no raw": auditEntryJSON{At: now},
		"map": map[string]any{
			"z": 1, "a": int64(math.MaxInt64), "f": 1e21, "g": 0.1, "bytes": []byte{1, 2}, "nil bytes": []byte(nil),
			"nil map": map[string]int(nil), "nil slice": []int(nil), "k<": &seven, "number": json.Number("1.50"), "d": time.Second,
		},
		"int keys": map[int64]time.Time{3: now, 20: now, 1: now},
		"struct": struct {
			*embedded
			N int64    `json:",string"`
			O *int     `json:"o,omitempty"`
			S []string `json:"s,omitempty"`
			Z int      `json:"z,omitempty"`
		}{embedded: &embedded{"x"}, N: 1},
	} {
		want, err := json.Marshal(v)
		if err != nil {
			t.Fatal(name, err)
		}
		if got, err := encodeJSON(v); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %v\n got %s\nwant %s", name, err, got, want)
		}
	}
}

// An answer that cannot be encoded is a 500 with a JSON error and an error
// in the log. Counter-proofs: the status sent before the encoding; no line
// break at the end.
func TestWriteJSONEncodeError(t *testing.T) {
	var log bytes.Buffer
	s := &Server{log: slog.New(slog.NewTextHandler(&log, nil))}
	send := func(v any) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.writeJSON(w, http.StatusCreated, v)
		h := w.Result().Header
		if h.Get("Content-Type") != "application/json; charset=utf-8" || h.Get("Cache-Control") != "no-store" || h.Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Errorf("headers %v", h)
		}
		return w
	}
	if w := send(map[string]int{"a": 1}); w.Code != http.StatusCreated || w.Body.String() != "{\"a\":1}\n" || log.Len() != 0 {
		t.Errorf("answer %d %q, log %s", w.Code, w.Body, &log)
	}
	if w := send(map[string]any{"a": make(chan int)}); w.Code != http.StatusInternalServerError || w.Body.String() != "{\"error\":\"internal error\"}\n" {
		t.Errorf("not encodable: %d %q", w.Code, w.Body)
	}
	if !strings.Contains(log.String(), "level=ERROR") || !strings.Contains(log.String(), "encode response") {
		t.Errorf("log: %s", &log)
	}
}

// importRaw imports the messages, by name, into a new account of the
// fixture's user, the way the command line does.
func importRaw(t *testing.T, messages map[string]string) *manageFixture {
	t.Helper()
	f := newManageFixture(t, imapmemserver.NewUser("alice", "secret"))
	ctx := context.Background()
	u, err := f.st.GetUserByName(ctx, "tester")
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Kind: store.KindImport, Name: "files", OwnerID: &u.ID}
	if err := f.st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, raw := range messages {
		if err := os.WriteFile(filepath.Join(dir, name+".eml"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	folders, _, err := archive.ImportFolders("eml", dir, "in")
	if err != nil {
		t.Fatal(err)
	}
	im := &archive.Importer{Store: f.st, Blobs: f.blobs, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if res, err := im.Import(ctx, acc, folders); err != nil || res.Total().Added != len(messages) {
		t.Fatalf("import: %+v, %v", res, err)
	}
	return f
}

// Every answer with an imported message is whole, whatever its date, and
// the stored date is the exact one. Counter-proof: without apiTimes.
func TestMessageDatesInAnswers(t *testing.T) {
	for name, d := range bothEnds {
		t.Run(name, func(t *testing.T) {
			f := importRaw(t, map[string]string{
				"1": mail("m1", "Falke", d.header, "one"),
				"2": mail("m2", "Falke", d.header, "two", "In-Reply-To: <m1@x>", "References: <m1@x>"),
			})
			var l listResp
			for path, n := range map[string]int{"/api/messages": 2, "/api/messages?group=1": 1, "/api/messages?q=falke": 2} {
				b := f.do("GET", path, nil, 200)
				checkTimes(t, path, b, d.want, "sentAt", "sortAt")
				if l = (listResp{}); json.Unmarshal(b, &l) != nil || len(l.Messages) != n {
					t.Fatalf("%s: %d messages, want %d", path, len(l.Messages), n)
				}
			}
			path := "/api/messages/" + l.Messages[0].ID
			checkTimes(t, "message", f.do("GET", path, nil, 200), d.want, "sentAt", "sortAt")
			b := f.do("GET", path+"/conversation", nil, 200)
			checkTimes(t, "conversation", b, d.want, "sentAt", "sortAt")
			var c conversationResp
			if json.Unmarshal(b, &c) != nil || len(c.Messages) != 2 {
				t.Errorf("conversation: %s", b)
			}
			if n := countRows(t, f.dbURL, `SELECT count(*) FROM messages WHERE sent_at = $1 AND sort_at = $1`, d.at); n != 2 {
				t.Errorf("%d messages keep the exact date", n)
			}
		})
	}
}

// The message view gives the date an IMAP server set. Counter-proof:
// without apiTimes.
func TestInternalDateInMessageView(t *testing.T) {
	for name, d := range bothEnds {
		t.Run(name, func(t *testing.T) {
			at, err := time.Parse(time.RFC3339, d.text)
			if err != nil {
				t.Fatal(err)
			}
			u := imapmemserver.NewUser("alice", "secret")
			imaptest.CreateMailboxes(t, u, "INBOX")
			imaptest.AppendAt(t, u, "INBOX", []byte(msgInvoice), at)
			f := newManageFixture(t, u)
			f.do("POST", "/api/accounts", f.newAccount("private", "alice", "secret"), http.StatusCreated)
			f.waitIdle("private")
			var l listResp
			if err := json.Unmarshal(f.do("GET", "/api/messages", nil, 200), &l); err != nil || len(l.Messages) != 1 {
				t.Fatalf("list %+v, %v", l, err)
			}
			checkTimes(t, "message", f.do("GET", "/api/messages/"+l.Messages[0].ID, nil, 200), d.want, "internalDate")
			if n := countRows(t, f.dbURL, `SELECT count(*) FROM message_locations WHERE internal_date = $1`, d.at); n != 1 {
				t.Errorf("%d locations keep the exact date", n)
			}
		})
	}
}

// Paging through the list and the grouped list gives every message once,
// also when its date is outside the range. Each message is a conversation of
// its own. Counter-proofs: a cursor with the limited time; the bounds of a
// position a day narrower, at either end.
func TestPagingWithDatesBeyondRange(t *testing.T) {
	raw := map[string]string{}
	var want []string
	for i := range 3 {
		for name, date := range map[string]string{
			"early": bothEnds["early"].header, "late": bothEnds["late"].header, "middle": "Wed, 2 Dec 2026 09:00:00 +0000",
			// The largest offset the parser accepts.
			"first": "Sat, 1 Jan 0000 00:00:00 +2460", "last": "Fri, 31 Dec 9999 23:59:59.999999999 -2460",
		} {
			name += strconv.Itoa(i)
			raw[name] = mail(name, name, date, name)
			want = append(want, name)
		}
	}
	slices.Sort(want)
	f := importRaw(t, raw)
	for _, path := range []string{"/api/messages?limit=1", "/api/messages?limit=1&group=1"} {
		var got []string
		cursor := ""
		for range len(want) + 1 {
			var l listResp
			if err := json.Unmarshal(f.do("GET", path+cursor, nil, 200), &l); err != nil {
				t.Fatal(err)
			}
			for _, m := range l.Messages {
				got = append(got, m.Subject)
			}
			if l.Next == nil {
				cursor = ""
				break
			}
			cursor = "&cursor=" + *l.Next
		}
		if cursor != "" {
			t.Errorf("%s: no end after %v", path, got)
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", path, got, want)
		}
	}
	// A time no message can have is refused like any invalid cursor.
	c := base64.RawURLEncoding.EncodeToString([]byte("@" + strconv.FormatInt(math.MaxInt64, 10) + "|" + strings.Repeat("a", 64)))
	f.do("GET", "/api/messages?cursor="+c, nil, http.StatusBadRequest)
}

// Every answer with an auditor grant is whole, whatever its period and its
// window, and what is stored is exact. Counter-proof: without apiTimes.
func TestGrantTimesInAnswers(t *testing.T) {
	period := map[string]string{"early": "periodFrom", "late": "periodUntil"}
	column := map[string]string{"early": "period_from", "late": "period_until"}
	for name, d := range bothEnds {
		t.Run(name, func(t *testing.T) {
			w := newAuditorWorld(t)
			w.sql("DELETE FROM auditor_grants WHERE id = $1", w.grant)
			body := grantBody("auda")
			body["periodFrom"], body["periodUntil"] = nil, nil
			body[period[name]] = d.text
			owner := w.creds["a"]
			status, out := w.sendJSON(owner, "POST", "/api/auditor-grants", body)
			if status != http.StatusCreated {
				t.Fatalf("creation: %d %s", status, out)
			}
			checkTimes(t, "creation", out, d.want, period[name])
			id := decodeGrant(t, out).ID
			auditor := w.auditorSession("auda", id)
			one := "/api/auditor-grants/" + strconv.FormatInt(id, 10)
			for _, r := range []struct {
				what         string
				c            credential
				method, path string
				body         any
			}{
				{"owner's list", owner, "GET", "/api/auditor-grants", nil},
				{"one grant", owner, "GET", one, nil},
				{"auditor's list", auditor, "GET", "/api/auditor-grants", nil},
				{"session", auditor, "GET", "/api/session", nil},
				{"choice", auditor, "PUT", "/api/session/grant", map[string]any{"id": id}},
				{"extension", owner, "PATCH", one, map[string]any{"endsAt": time.Now().AddDate(0, 0, 60), "currentPassword": auditorTestPassword}},
			} {
				status, out := w.sendJSON(r.c, r.method, r.path, r.body)
				if status != 200 {
					t.Errorf("%s: %d", r.what, status)
				}
				checkTimes(t, r.what, out, d.want, period[name])
			}
			if n := countRows(t, w.dbURL, `SELECT count(*) FROM auditor_grants WHERE `+column[name]+` = $1`, d.at); n != 1 {
				t.Errorf("%d grants keep the exact period", n)
			}
		})
	}
	t.Run("window", func(t *testing.T) {
		w := newAuditorWorld(t)
		w.sql("DELETE FROM auditor_grants WHERE id = $1", w.grant)
		body := grantBody("auda")
		body["startsAt"], body["endsAt"] = "9999-12-31T13:00:00-12:00", bothEnds["late"].text
		status, out := w.sendJSON(w.creds["a"], "POST", "/api/auditor-grants", body)
		if status != http.StatusCreated {
			t.Fatalf("creation: %d %s", status, out)
		}
		checkTimes(t, "creation", out, lastTime, "startsAt", "endsAt")
		_, out = w.send(w.creds["a"], "GET", "/api/auditor-grants")
		checkTimes(t, "owner's list", out, lastTime, "startsAt", "endsAt")
	})
}

// The answer to an auditor's login is whole, whatever the period of the
// grant. Counter-proof: without apiTimes.
func TestGrantTimesInAuditorLogin(t *testing.T) {
	const password = "auditor passphrase 1"
	for name, d := range bothEnds {
		t.Run(name, func(t *testing.T) {
			f := newAuthFixture(t)
			aud := f.addAuditor("aud", password)
			if err := f.st.SetUserPassword(context.Background(), aud.ID, mustHash(t, password), store.PasswordReset{}); err != nil {
				t.Fatal(err)
			}
			secret, _ := f.enableTOTP(aud)
			owner, err := f.st.GetUserByName(context.Background(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			g := store.NewGrant{
				OwnerID: owner.ID, AuditorID: aud.ID, Label: "Prüfung", EndsAt: time.Now().AddDate(0, 0, 10),
				Accounts: []store.GrantAccount{{AccountID: f.imapAccount("work", owner).ID}},
			}
			field := "periodFrom"
			if name == "late" {
				field, g.PeriodUntil = "periodUntil", &d.at
			} else {
				g.PeriodFrom = &d.at
			}
			if _, err := f.st.CreateGrant(context.Background(), storetest.CredentialVersion(t, f.st, g.OwnerID), g); err != nil {
				t.Fatal(err)
			}
			out := f.secondStep(f.passwordStep("aud", password), f.code(secret), 200)
			if g, _ := out["grant"].(map[string]any); g[field] != d.want {
				t.Errorf("login answer %v", out)
			}
		})
	}
}

// The received time of an imported journal report: in the message view and,
// as the first received message, in the accounts list. Counter-proof:
// without apiTimes.
func TestJournalReportTimesInAnswers(t *testing.T) {
	for name, d := range bothEnds {
		t.Run(name, func(t *testing.T) {
			f, acc := fillFixture(t)
			ctx := context.Background()
			acc, err := f.st.GetAccount(ctx, acc.ID)
			if err != nil {
				t.Fatal(err)
			}
			local, hash, hint, err := auth.NewJournalAddressSecret()
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.st.CreateSMTPCredential(ctx, acc.Ref(), store.NewSMTPCredential{Kind: store.SMTPKindJournal, Hash: hash, Hint: hint, Now: time.Now()}); err != nil {
				t.Fatal(err)
			}
			report := jreporttest.BuildTo(local+"@archive.test", "Sender: a@example.com\r\nSubject: o\r\nTo: b@example.com\r\n",
				mail("o", "o", "Tue, 1 Dec 2026 08:00:00 +0000", "hello"), "", true)
			report = bytes.Replace(report, []byte("X-MS-Journal-Report:\r\n"), []byte("X-MS-Journal-Report:\r\nDate: "+d.header+"\r\n"), 1)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "1.eml"), report, 0o600); err != nil {
				t.Fatal(err)
			}
			folders, _, err := archive.JournalImportFolders("eml", dir)
			if err != nil {
				t.Fatal(err)
			}
			im := &archive.Importer{Store: f.st, Blobs: f.blobs, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if res, err := im.ImportExchangeReports(ctx, acc, folders); err != nil || res.Total().Stored != 1 {
				t.Fatalf("import: %+v, %v", res, err)
			}
			if n := countRows(t, f.dbURL, `SELECT count(*) FROM envelopes WHERE received_at = $1`, d.at); n != 1 {
				t.Fatalf("%d envelopes keep the exact time", n)
			}
			var l listResp
			if err := json.Unmarshal(f.do("GET", "/api/messages", nil, 200), &l); err != nil || len(l.Messages) != 1 {
				t.Fatalf("list %+v, %v", l, err)
			}
			checkTimes(t, "message", f.do("GET", "/api/messages/"+l.Messages[0].ID, nil, 200), d.want, "receivedAt")
			b := f.do("GET", "/api/accounts", nil, 200)
			checkTimes(t, "accounts", b, d.want, "at")
			if !bytes.Contains(b, []byte(`"firstReceived":{`)) {
				t.Errorf("accounts: %s", b)
			}
		})
	}
}

// The period of a legal hold, in the answer to its creation and in the list.
// Counter-proof: without apiTimes.
func TestHoldPeriodInAnswers(t *testing.T) {
	f := newAuthFixture(t)
	f.addUser("admin", keyPassword, true)
	f.loginOK("admin", keyPassword)
	early, late := bothEnds["early"], bothEnds["late"]
	f.expect("POST", "/api/legal-holds", map[string]any{"name": "h", "reason": "r", "since": early.text, "until": late.text}, http.StatusCreated)
	holds, _ := f.expect("GET", "/api/legal-holds", nil, 200)["holds"].([]any)
	if len(holds) != 1 {
		t.Fatalf("holds %v", holds)
	}
	if h := holds[0].(map[string]any); h["since"] != early.want || h["until"] != late.want {
		t.Errorf("hold %v", h)
	}
	if n := countRows(t, f.dbURL, `SELECT count(*) FROM legal_holds WHERE period_start = $1 AND period_end = $2`, early.at, late.at); n != 1 {
		t.Errorf("%d holds keep the exact period", n)
	}
}

// The cut-off of a fill in the accounts list. Counter-proof: without
// apiTimes.
func TestFillCutoffInAccounts(t *testing.T) {
	for name, d := range bothEnds {
		t.Run(name, func(t *testing.T) {
			f, _ := fillFixture(t)
			body := f.fillBody("secret")
			body["confirmFolders"], body["before"] = true, d.text
			f.do("POST", "/api/accounts/journal/fills", body, http.StatusAccepted)
			checkTimes(t, "accounts", f.do("GET", "/api/accounts", nil, 200), d.want, "before")
			if n := countRows(t, f.dbURL, `SELECT count(*) FROM smtp_fills WHERE cutoff = $1`, d.at); n != 1 {
				t.Errorf("%d fills keep the exact cut-off", n)
			}
		})
	}
}
