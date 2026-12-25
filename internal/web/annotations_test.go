package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// The routes of users' own tags and notes (pklnx/archivum#269, part 4). The
// client that follows the rules of the API is in annotations_devices_test.go.

func annotationSHA(n int) string { return fmt.Sprintf("0f%062x", n) }

const annotationsPath = "/api/annotations"

// annotated signs in a device with the scope annotate and, for the feed,
// read.
func (w *offlineWorld) annotated() tokens {
	w.t.Helper()
	return w.grant(codeForm(w.confirmDevice(func(b map[string]any) { b["scope"], b["offlineCopy"] = "read annotate", true })))
}

// change posts changes and expects 200.
func (w *offlineWorld) change(token string, changes ...annotationChangeJSON) []annotationResultJSON {
	w.t.Helper()
	resp, body, err := w.post(token, annotationsPath, annotationChangesJSON{changes})
	w.must(err)
	var out annotationResultsJSON
	if resp.StatusCode == http.StatusOK {
		w.must(json.Unmarshal([]byte(body), &out))
	}
	if len(out.Results) != len(changes) {
		w.t.Fatalf("a change: %d %.300s", resp.StatusCode, body)
	}
	return out.Results
}

// annotations reads the entries on messages, or with none named a page
// after after.
func (w *offlineWorld) annotations(token, after string, shas ...string) (out annotationsJSON) {
	w.t.Helper()
	q := url.Values{"sha256": shas}
	if len(shas) == 0 {
		q = url.Values{"after": {after}}
	}
	if st, body := w.get(token, annotationsPath+"?"+q.Encode(), &out); st != 200 {
		w.t.Fatalf("a read: %d %.300s", st, body)
	}
	return out
}

func noteOf(text string, base *string) *noteChangeJSON {
	return &noteChangeJSON{Text: &text, Base: base}
}

// TestAnnotationRouteAccess: who opens the routes: an API key or a device
// with annotate, whatever its other scopes and whether it has an offline
// copy. A session, also an admin's, an auditor, and a key or device without
// the scope get 403; the gates for locked users, passwords and 2FA are those
// of every route. Counter-proofs: give the routes accessRead; drop the check
// of accessAnnotate from authenticate; register them with au.
func TestAnnotationRouteAccess(t *testing.T) {
	w := newOfflineWorld(t)
	w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	read := offlineRequest{"GET", annotationsPath, nil}
	write := offlineRequest{"POST", annotationsPath, map[string]any{"changes": []any{}}}
	both := func(what, token string, want int, body string) {
		t.Helper()
		for _, q := range []offlineRequest{read, write} {
			if st, got := w.call(token, q); st != want || !strings.Contains(got, body) {
				t.Errorf("%s: %s: %d %s, want %d %s", what, q.method, st, got, want, body)
			}
		}
	}
	device := func(scope string) string {
		return w.grant(codeForm(w.confirmDevice(func(b map[string]any) { b["scope"] = scope }))).access
	}
	mac, key := device("annotate"), w.createKey("a", []string{"annotate"}, "")
	both("device", mac, 200, "")
	both("device with every scope", device("read sync annotate"), 200, "")
	both("key", key, 200, "")
	both("key with every scope", w.createKey("all", []string{"read", "sync", "annotate"}, ""), 200, "")
	both("device without the scope", device("read sync"), 403, `{"error":"this device lacks the annotate scope","scope":"annotate"}`)
	both("key without the scope", w.createKey("rs", []string{"read", "sync"}, ""), 403, `{"error":"this API key lacks the annotate scope","scope":"annotate"}`)
	resp, _ := w.keyRequest(device("read"), "GET", annotationsPath, nil, nil)
	if got := resp.Header.Get("WWW-Authenticate"); got != `Bearer realm="archivum", error="insufficient_scope", scope="annotate"` {
		t.Errorf("WWW-Authenticate %q", got)
	}
	// The scope opens nothing else.
	for name, token := range map[string]string{"device": mac, "key": key} {
		if st := w.keyStatus(token, "GET", "/api/messages"); st != 403 {
			t.Errorf("%s with annotate alone reads messages: %d", name, st)
		}
	}

	admin := w.adminFixture()
	metrics := admin.createKey("m", []string{"metrics"}, w.code(w.adminSecrets["root"]))
	both("metrics key", metrics, 403, `"scope":"annotate"`)
	for name, f := range map[string]*authFixture{"session": w.authFixture, "admin": admin} {
		for _, q := range []offlineRequest{read, write} {
			if resp, out := f.do(q.method, q.path, q.body); resp.StatusCode != 403 || out["error"] != "only with an API key or a device token" {
				t.Errorf("%s: %s: %d %v", name, q.method, resp.StatusCode, out)
			}
		}
	}
	if resp, _ := w.as().do("GET", annotationsPath, nil); resp.StatusCode != 401 {
		t.Errorf("no login: %d", resp.StatusCode)
	}

	for _, g := range []struct {
		name, on, off string
		want          int
		body          string
	}{
		{"password to change", `must_change_password = true`, `must_change_password = false`, 403, `"passwordChangeRequired":true`},
		{"locked", `locked_at = now()`, `locked_at = NULL`, 401, `invalid`},
	} {
		w.sql(`UPDATE users SET ` + g.on + ` WHERE name = 'alice'`)
		both(g.name+", device", mac, g.want, g.body)
		both(g.name+", key", key, g.want, g.body)
		w.sql(`UPDATE users SET ` + g.off + ` WHERE name = 'alice'`)
	}
	w.server.require2FA = true
	both("2FA to set up, device", mac, 403, `"twoFactorSetupRequired":true`)
	both("2FA to set up, key", key, 403, `"twoFactorSetupRequired":true`)
	w.server.require2FA = false
	both("afterwards", mac, 200, "")

	// A device moved to an auditor past the store.
	w.sql(`UPDATE devices SET user_id = $1`, w.auditorUser())
	both("an auditor's device", mac, 403, errNotForAuditors)
}

// TestAnnotationDeviceTokens: the rules of a device's tokens hold for these
// routes too (#283): a request with the new access token ends the time in
// which the replaced refresh token is accepted again; the tokens of a pair
// dropped for a lost answer, of a revoked device and of one signed out by a
// password change get 401, and nothing changes. Counter-proofs: leave
// MarkDeviceAccessUsed out of DeviceLogin; drop revoked_at IS NULL from
// GetDeviceLogin.
func TestAnnotationDeviceTokens(t *testing.T) {
	w := newOfflineWorld(t)
	w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	key := w.createKey("a", []string{"annotate"}, "")
	refused := func(what string, tok tokens) {
		t.Helper()
		was := toJSON(w.annotations(key, ""))
		for _, q := range []offlineRequest{
			{"GET", annotationsPath, nil},
			{"POST", annotationsPath, annotationChangesJSON{[]annotationChangeJSON{{SHA256: annotationSHA(1), AddTags: []string{what}}}}},
		} {
			if st, body := w.call(tok.access, q); st != 401 {
				t.Errorf("%s: %s: %d %s", what, q.method, st, body)
			}
		}
		if now := toJSON(w.annotations(key, "")); now != was {
			t.Errorf("%s: %s, before %s", what, now, was)
		}
	}
	first := w.annotated()
	lost := w.grant(refreshForm(first.refresh))
	next := w.grant(refreshForm(first.refresh)) // the answer was lost
	refused("replaced", first)
	refused("dropped", lost)
	w.change(next.access, annotationChangeJSON{SHA256: annotationSHA(1), AddTags: []string{"next"}})
	if c := w.refreshCode(first.refresh); c != "token_reused" {
		t.Errorf("a replaced token after a change with the new one: code %v", c)
	}
	refused("signed out for it", next)

	revoked := w.annotated()
	w.change(revoked.access, annotationChangeJSON{SHA256: annotationSHA(1), AddTags: []string{"before"}})
	w.expect("DELETE", fmt.Sprintf("/api/profile/devices/%d", revoked.id), nil, 204)
	refused("revoked", revoked)

	changed := w.annotated()
	w.expect("PUT", "/api/profile/password", map[string]string{"current": keyPassword, "new": "another long password"}, 204)
	refused("password changed", changed)
}

// TestAnnotationAuditor: an auditor's session gets 403 and auditor.denied.
// Counter-proof: register the routes with au.
func TestAnnotationAuditor(t *testing.T) {
	w := newAuditorWorld(t)
	for _, method := range []string{"GET", "POST"} {
		if code, body := w.sendJSON(w.creds["auda"], method, annotationsPath, map[string]any{"changes": []any{}}); code != 403 || !strings.Contains(string(body), errNotForAuditors) {
			t.Errorf("%s: %d %s", method, code, body)
		}
	}
	var n int
	w.queryRow(&n, `SELECT count(*) FROM audit_log WHERE action = 'auditor.denied' AND details->>'route' LIKE '% /api/annotations'`)
	if n != 2 {
		t.Errorf("%d entries auditor.denied, want 2", n)
	}
}

// TestAnnotationAnswers: the answers of both routes, field by field: the
// version is the feed's value; without a note its fields are null; every
// list is there; the walk ends with null. Counter-proofs: another form of
// the UUID; an empty string for no note.
func TestAnnotationAnswers(t *testing.T) {
	w := newOfflineWorld(t)
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	loc := w.save(inbox, 1)
	w.save(inbox, 2)
	tok := w.annotated()
	send := func(body string) string {
		t.Helper()
		resp, out, err := w.post(tok.access, annotationsPath, json.RawMessage(body))
		w.must(err)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", body, resp.StatusCode, out)
		}
		return strings.TrimSpace(out)
	}
	one, two := annotationSHA(1), annotationSHA(2)
	got := send(`{"changes":[{"sha256":"` + one + `","addTags":["b","a"],"note":{"text":" x\r\ny ","base":null}},{"sha256":"` + two + `","addTags":["t"]}]}`)
	set := w.annotations(tok.access, "")
	if len(set.Annotations) != 2 {
		t.Fatalf("%+v", set)
	}
	a, b := set.Annotations[0], set.Annotations[1]
	at := func(a annotationJSON) string { return a.ChangedAt.Format(time.RFC3339Nano) }
	first := `{"sha256":"` + one + `","version":"` + a.Version + `","tags":["b","a"],"note":"x\ny","noteVersion":"` + *a.NoteVersion + `","changedAt":"` + at(a) + `"}`
	second := `{"sha256":"` + two + `","version":"` + b.Version + `","tags":["t"],"note":null,"noteVersion":null,"changedAt":"` + at(b) + `"}`
	if want := `{"results":[{"sha256":"` + one + `","result":"done","tagsNotAdded":[],"note":"ok","limits":[],"current":` + first +
		`},{"sha256":"` + two + `","result":"done","tagsNotAdded":[],"limits":[],"current":` + second + `}]}`; got != want {
		t.Errorf("the write answers\n%s\nwant\n%s", got, want)
	}
	for path, want := range map[string]string{
		"":                                  `{"annotations":[` + first + `,` + second + `],"unreadable":[],"after":null}`,
		"?after=" + one:                     `{"annotations":[` + second + `],"unreadable":[],"after":null}`,
		"?after=" + two:                     `{"annotations":[],"unreadable":[],"after":null}`,
		"?sha256=" + two + "&sha256=" + two: `{"annotations":[` + second + `],"unreadable":[],"after":null}`,
		"?sha256=" + annotationSHA(3):       `{"annotations":[],"unreadable":[],"after":null}`,
		"?sha256=" + two + "&sha256=" + one + "&": `{"annotations":[` + first + `,` + second + `],"unreadable":[],"after":null}`,
	} {
		if st, body := w.get(tok.access, annotationsPath+path, nil); st != 200 || strings.TrimSpace(body) != want {
			t.Errorf("GET %s: %d\n%s\nwant\n%s", path, st, body, want)
		}
	}
	c := w.copyOf(tok)
	c.sync()
	if l := c.location(loc); l.Annotation == nil || *l.Annotation == nil || **l.Annotation != a.Version {
		t.Errorf("the feed has %v, the entry %s", l.Annotation, a.Version)
	}
	got = send(`{"changes":[{"sha256":"` + one + `","removeTags":["a","b"],"note":{"text":"","base":"` + *a.NoteVersion + `"}}]}`)
	if want := `{"results":[{"sha256":"` + one + `","result":"done","tagsNotAdded":[],"note":"ok","limits":[],"current":null}]}`; got != want {
		t.Errorf("a deletion answers %s, want %s", got, want)
	}
}

// TestAnnotationWalk: the walk gives every entry once over its pages.
// Counter-proof: leave after out of the answer.
func TestAnnotationWalk(t *testing.T) {
	w := newOfflineWorld(t)
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	const n = 250 // a page has 200
	w.uid = 0
	for i := range n {
		w.save(inbox, i+1)
	}
	w.sql(`INSERT INTO message_annotations (user_id, sha256, version, size, tags) SELECT $1, '0f' || lpad(to_hex(i), 62, '0'), gen_random_uuid(), 1, '{x}' FROM generate_series(1, $2::int) i`, w.alice.ID, n)
	tok := w.annotated()
	var got []string
	pages := 0
	for after := ""; ; {
		p := w.annotations(tok.access, after)
		pages++
		for _, a := range p.Annotations {
			got = append(got, a.SHA256)
		}
		if p.After == nil || pages == 10 {
			break
		}
		after = *p.After
	}
	want := make([]string, n)
	for i := range want {
		want[i] = annotationSHA(i + 1)
	}
	if pages != 2 || !slices.Equal(got, want) {
		t.Errorf("%d entries on %d pages, want %d on 2", len(got), pages, n)
	}
}

// TestAnnotationRefused: a malformed request gets 400, one that is too
// large 413, and nothing changes. Counter-proofs: take a missing text for an
// empty one; leave out the check for UTF-8, for half a character, for what follows the object, for
// the form of base, for the size, for the number of hashes.
func TestAnnotationRefused(t *testing.T) {
	w := newOfflineWorld(t)
	w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	tok := w.createKey("a", []string{"annotate"}, "")
	// More requests than a user has in a minute.
	w.server.annotationRate = auth.NewRate(1000, time.Hour)
	sha := annotationSHA(1)
	base := *w.change(tok, annotationChangeJSON{SHA256: sha, AddTags: []string{"tag"}, Note: noteOf("note", nil)})[0].Current.NoteVersion
	was := w.annotations(tok, "")
	many := make([]string, 0, store.MaxAnnotationChanges+1)
	for i := range store.MaxAnnotationChanges + 1 {
		many = append(many, `{"sha256":"`+annotationSHA(i)+`"}`)
	}
	valid := `{"changes":[{"sha256":"` + sha + `","addTags":["more"]}]}`
	for what, c := range map[string]struct {
		body string
		want int
	}{
		"no body":           {``, 400},
		"no JSON":           {`{`, 400},
		"unknown field":     {`{"changes":[{"sha256":"` + sha + `","tags":["x"]}]}`, 400},
		"second value":      {valid + `{}`, 400},
		"tag of a number":   {`{"changes":[{"sha256":"` + sha + `","addTags":[1]}]}`, 400},
		"no hash":           {`{"changes":[{"addTags":["x"]}]}`, 400},
		"hash twice":        {`{"changes":[{"sha256":"` + sha + `"},{"sha256":"` + sha + `"}]}`, 400},
		"101 changes":       {`{"changes":[` + strings.Join(many, ",") + `]}`, 400},
		"tag in both lists": {`{"changes":[{"sha256":"` + sha + `","addTags":["x"],"removeTags":["x"]}]}`, 400},
		"long tag":          {`{"changes":[{"sha256":"` + sha + `","addTags":["` + strings.Repeat("ä", 65) + `"]}]}`, 400},
		"note without text": {`{"changes":[{"sha256":"` + sha + `","note":{"base":"` + base + `"}}]}`, 400},
		"base no UUID":      {`{"changes":[{"sha256":"` + sha + `","note":{"text":"x","base":"1"}}]}`, 400},
		"base without -":    {`{"changes":[{"sha256":"` + sha + `","note":{"text":"x","base":"` + strings.ReplaceAll(base, "-", "") + `"}}]}`, 400},
		"not UTF-8":         {`{"changes":[{"sha256":"` + sha + `","note":{"text":"` + "\xff" + `","base":"` + base + `"}}]}`, 400},
		"lone surrogate":    {`{"changes":[{"sha256":"` + sha + `","note":{"text":"a\ud800b","base":"` + base + `"}}]}`, 400},
		"wrong other half":  {`{"changes":[{"sha256":"` + sha + `","note":{"text":"\\\ud83d\u0041","base":"` + base + `"}}]}`, 400},
		"no list":           {`{"changes":{}}`, 400},
		"NUL":               {`{"changes":[{"sha256":"` + sha + `","note":{"text":"\u0000","base":"` + base + `"}}]}`, 400},
		"over 1 MiB":        {valid + strings.Repeat(" ", maxAnnotationBody+1-len(valid)), 413},
	} {
		req, _ := http.NewRequest("POST", w.srv.URL+annotationsPath, strings.NewReader(c.body))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		w.must(err)
		out, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != c.want || !strings.HasPrefix(string(out), `{"error":"`) {
			t.Errorf("%s: %d %s, want %d", what, resp.StatusCode, out, c.want)
		}
	}
	for what, path := range map[string]string{
		"no hash":            "?sha256=x",
		"51 hashes":          "?sha256=" + strings.Repeat(sha+"&sha256=", 50) + sha,
		"hash and after":     "?sha256=" + sha + "&after=" + sha,
		"another after":      "?after=x",
		"capital hex digits": "?sha256=" + strings.ToUpper(sha),
	} {
		if st, body := w.get(tok, annotationsPath+path, nil); st != 400 {
			t.Errorf("GET, %s: %d %.200s", what, st, body)
		}
	}
	if now := w.annotations(tok, ""); toJSON(now) != toJSON(was) {
		t.Errorf("a refused request changed %s to %s", toJSON(was), toJSON(now))
	}
	// Exactly 1 MiB passes.
	if resp, body, err := w.post(tok, annotationsPath, json.RawMessage(valid)); err != nil || resp.StatusCode != 200 {
		t.Errorf("a valid request: %d %v %s", resp.StatusCode, err, body)
	}
	req, _ := http.NewRequest("POST", w.srv.URL+annotationsPath, strings.NewReader(valid+strings.Repeat(" ", maxAnnotationBody-len(valid))))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	w.must(err)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("a request of 1 MiB: %d", resp.StatusCode)
	}
}

// TestAnnotationEscapes: a character written as two escapes is stored as
// that character, and an escaped backslash begins no escape. Counter-proof:
// refuse every surrogate.
func TestAnnotationEscapes(t *testing.T) {
	w := newOfflineWorld(t)
	w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	body := `{"changes":[{"sha256":"` + annotationSHA(1) + `","note":{"text":"\ud83d\ude00 \\ud800 \"\u00e4","base":null}}]}`
	resp, out, err := w.post(w.createKey("a", []string{"annotate"}, ""), annotationsPath, json.RawMessage(body))
	w.must(err)
	var got annotationResultsJSON
	w.must(json.Unmarshal([]byte(out), &got))
	if resp.StatusCode != 200 || len(got.Results) != 1 || *got.Results[0].Current.Note != "\U0001F600 \\ud800 \"ä" {
		t.Errorf("%d %s", resp.StatusCode, out)
	}
}

// TestAnnotationMemory: a request of 1 MiB of empty changes is refused
// without decoding them all. The bound holds the client's part and the body
// (about 5 MiB); all of the changes took 149 MiB. The smallest of a few runs
// counts, since the process does other work too. Counter-proof: decode the
// whole list.
func TestAnnotationMemory(t *testing.T) {
	w := newOfflineWorld(t)
	tok := w.createKey("a", []string{"annotate"}, "")
	body := `{"changes":[` + strings.Repeat(`{},`, (maxAnnotationBody-20)/3) + `{}]}`
	const bound = 16 << 20
	least := uint64(math.MaxUint64)
	for range 5 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		req, _ := http.NewRequest("POST", w.srv.URL+annotationsPath, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		w.must(err)
		out, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		runtime.ReadMemStats(&after)
		if resp.StatusCode != 400 || !strings.Contains(string(out), "more than 100 changes") {
			t.Fatalf("%d %s", resp.StatusCode, out)
		}
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	t.Logf("%d KiB allocated for a body of %d KiB", least>>10, len(body)>>10)
	if least > bound {
		t.Errorf("%d bytes allocated, want at most %d", least, bound)
	}
}

// TestAnnotationTurn: while a write of a user is decoded and done, another
// one of theirs gets 429 before it is decoded, over any token, and other
// users are not held up. Counter-proofs: leave out the place; one place for
// all users; do not give it back.
func TestAnnotationTurn(t *testing.T) {
	w := newOfflineWorld(t)
	w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	w.addUser("bob", keyPassword, false)
	b := w.as()
	b.loginOK("bob", keyPassword)
	key, device, bobs := w.createKey("a", []string{"annotate"}, ""), w.annotated().access, b.createKey("b", []string{"annotate"}, "")
	try := func(tok, body string) string {
		resp, out, err := w.post(tok, annotationsPath, json.RawMessage(body))
		w.must(err)
		return fmt.Sprintf("%d %s %s", resp.StatusCode, resp.Header.Get("Retry-After"), strings.TrimSpace(out))
	}
	const none, busy = `{"changes":[]}`, `429 1 {"error":"another change of your tags and notes is running","retryAfter":1}`
	w.server.annotationTurns.Store(w.alice.ID, true)
	for _, tok := range []string{key, device} {
		for _, body := range []string{none, `{"changes":1}`} {
			if got := try(tok, body); got != busy {
				t.Errorf("%s: %s", body, got)
			}
		}
	}
	if got := try(bobs, none); got != `200  {"results":[]}` {
		t.Errorf("another user: %s", got)
	}
	w.server.annotationTurns.Delete(w.alice.ID)
	for _, body := range []string{none, `{"changes":1}`, none} {
		if got := try(key, body); got == busy {
			t.Errorf("%s after it: %s", body, got)
		}
	}
}

// heldAnswer is a client that takes nothing of the answer until free is
// closed; then its connection is cut off.
type heldAnswer struct {
	header        http.Header
	writing, free chan struct{}
	status        int
	deadline      time.Time
	once          sync.Once
}

func (h *heldAnswer) Header() http.Header                 { return h.header }
func (h *heldAnswer) WriteHeader(status int)              { h.status = status }
func (h *heldAnswer) SetWriteDeadline(at time.Time) error { h.deadline = at; return nil }
func (h *heldAnswer) Write([]byte) (int, error) {
	h.once.Do(func() { close(h.writing) })
	<-h.free
	return 0, os.ErrDeadlineExceeded
}

// TestAnnotationAnswerTurn: a write of a user runs until its answer, of a
// success or an error, is written, and the answer has a deadline; another
// one of theirs gets 429 until then. Counter-proofs: give the place back
// before the answer; set no deadline; set it only for a success.
func TestAnnotationAnswerTurn(t *testing.T) {
	w := newOfflineWorld(t)
	w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	tok := w.createKey("a", []string{"annotate"}, "")
	for want, body := range map[int]string{
		200: `{"changes":[{"sha256":"` + annotationSHA(1) + `","addTags":["x"]}]}`,
		400: `{"unknown":1}`,
	} {
		h := &heldAnswer{header: http.Header{}, writing: make(chan struct{}), free: make(chan struct{})}
		done := make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest("POST", w.srv.URL+annotationsPath, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+tok)
			w.srv.Config.Handler.ServeHTTP(h, req)
		}()
		<-h.writing
		if h.status != want {
			t.Fatalf("status %d, want %d", h.status, want)
		}
		if left := time.Until(h.deadline); left <= 0 || left > annotationAnswerTime {
			t.Errorf("%d: %v left for the answer", want, left)
		}
		other := func() int {
			resp, _, err := w.post(tok, annotationsPath, json.RawMessage(`{"changes":[]}`))
			w.must(err)
			return resp.StatusCode
		}
		if st := other(); st != 429 {
			t.Errorf("%d: another write during the answer: %d", want, st)
		}
		close(h.free)
		<-done
		if st := other(); st != 200 {
			t.Errorf("%d: another write after it: %d", want, st)
		}
	}
}

// TestAnnotationListTwice: of a list of changes named twice the last counts,
// as with every other field. Counter-proof: keep the elements of the first.
func TestAnnotationListTwice(t *testing.T) {
	w := newOfflineWorld(t)
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	w.save(inbox, 1)
	w.save(inbox, 2)
	tok := w.createKey("a", []string{"annotate"}, "")
	list := func(n int) string {
		return `"changes":[{"sha256":"` + annotationSHA(n) + `","addTags":["x"]}]`
	}
	resp, body, err := w.post(tok, annotationsPath, json.RawMessage(`{`+list(1)+`,`+list(2)+`}`))
	w.must(err)
	var out annotationResultsJSON
	w.must(json.Unmarshal([]byte(body), &out))
	if resp.StatusCode != 200 || len(out.Results) != 1 || out.Results[0].SHA256 != annotationSHA(2) {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	if as := w.annotations(tok, "").Annotations; len(as) != 1 || as[0].SHA256 != annotationSHA(2) {
		t.Errorf("entries %s", toJSON(as))
	}
}

// TestAnnotationForeign: a message of another user and one that does not
// exist get the same answers, in both routes, and leave no trace.
// Counter-proof: answer 403 for a message that is not the user's.
func TestAnnotationForeign(t *testing.T) {
	w := newOfflineWorld(t)
	w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	bob := w.addUser("bob", keyPassword, false)
	w.save(w.folder(w.imapAccount("bobs", bob).ID, "INBOX"), 2)
	// Bob's own entry on it.
	w.sql(`INSERT INTO message_annotations (user_id, sha256, version, size, tags) VALUES ($1, $2, gen_random_uuid(), 1, '{x}')`, bob.ID, annotationSHA(2))
	tok := w.createKey("a", []string{"annotate"}, "")
	answers := func(n int) string {
		sha := annotationSHA(n)
		st, read := w.get(tok, annotationsPath+"?sha256="+sha, nil)
		resp, write, err := w.post(tok, annotationsPath, annotationChangesJSON{[]annotationChangeJSON{{SHA256: sha, AddTags: []string{"t"}, Note: noteOf("n", nil)}}})
		w.must(err)
		return strings.ReplaceAll(fmt.Sprint(st, read, resp.StatusCode, write), sha, "SHA")
	}
	foreign, unknown := answers(2), answers(99)
	if want := `200{"annotations":[],"unreadable":[],"after":null}
200{"results":[{"sha256":"SHA","result":"not_found","tagsNotAdded":[],"limits":[],"current":null}]}
`; foreign != want || unknown != want {
		t.Errorf("another user's message:\n%s\nan unknown one:\n%s\nwant\n%s", foreign, unknown, want)
	}
	if n := w.count(`SELECT count(*) FROM message_annotations`); n != 1 {
		t.Errorf("%d entries, want bob's", n)
	}
	if n := w.count(`SELECT count(*) FROM audit_log WHERE action = 'annotation.change'`); n != 0 {
		t.Errorf("%d audit entries", n)
	}
}

// TestAnnotationUnreadable: a damaged entry is named by a read, by hash and
// in the walk, and by a write, which leaves it as it is; the server's log
// names user and message, and neither tag nor note. Counter-proofs: leave
// Unreadable out of the answer; leave out logUnreadable.
func TestAnnotationUnreadable(t *testing.T) {
	w := newOfflineWorld(t)
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	w.save(inbox, 1)
	w.save(inbox, 2)
	tok := w.createKey("a", []string{"annotate"}, "")
	sha := annotationSHA(1)
	for n := range 2 {
		w.change(tok, annotationChangeJSON{SHA256: annotationSHA(n + 1), AddTags: []string{"secrettag"}, Note: noteOf("secretnote", nil)})
	}
	w.sql(`UPDATE message_annotations SET crypt_version = 1, crypt_key_id = 1, sealed = '\x01', tags = NULL, note = NULL WHERE sha256 = $1`, sha)
	named := fmt.Sprintf("user_id=%d message=%s", w.alice.ID, sha)
	logged := func(what string, call func()) {
		t.Helper()
		before := len(w.logs.String())
		call()
		log := w.logs.String()[before:]
		if strings.Count(log, named) != 1 || strings.Contains(log, "secret") || strings.Contains(log, annotationSHA(2)) {
			t.Errorf("%s: the log has %q, want %s once", what, log, named)
		}
	}
	check := func(what string, got annotationsJSON) {
		t.Helper()
		if !slices.Equal(got.Unreadable, []string{sha}) || len(got.Annotations) != 1 || got.Annotations[0].SHA256 != annotationSHA(2) {
			t.Errorf("%s: %+v", what, got)
		}
	}
	logged("by hash", func() { check("by hash", w.annotations(tok, "", sha, annotationSHA(2))) })
	logged("walk", func() { check("walk", w.annotations(tok, "")) })
	logged("write", func() {
		r := w.change(tok, annotationChangeJSON{SHA256: sha, AddTags: []string{"secret2"}, Note: noteOf("secret3", nil)})[0]
		if r.Result != "unreadable" || r.Current != nil || r.Note != "" {
			t.Errorf("a write: %+v", r)
		}
	})
	if n := w.count(`SELECT count(*) FROM message_annotations WHERE sealed = '\x01'`); n != 1 {
		t.Error("the damaged entry changed")
	}
}

// TestAnnotationAuditEntry: a write leaves one entry with the credential,
// written before the answer, with counts and hashes and no tag, text or
// length; GET /api/audit gives the number alone, to the author and to
// admins, and nothing to the owner of the shared account. Without the entry
// nothing changes and the answer is 503. Counter-proofs: drop
// annotation.change from withoutHashes; add the owner as via; write without
// WithAudit.
func TestAnnotationAuditEntry(t *testing.T) {
	w := newOfflineWorld(t)
	bob := w.addUser("bob", keyPassword, false)
	shared := w.imapAccount("shared", bob)
	w.save(w.folder(shared.ID, "INBOX"), 1)
	a, err := w.st.GetAccount(context.Background(), shared.ID)
	w.must(err)
	_, err = w.st.ShareAccount(context.Background(), a.Ref(), w.alice.ID)
	w.must(err)
	tok := w.annotated()
	n := len(auditLog(t, w.st))
	sha := annotationSHA(1)
	change := annotationChangeJSON{SHA256: sha, AddTags: []string{"secret1", "secret2"}, Note: noteOf("secret3", nil)}
	w.change(tok.access, change)
	w.change(tok.access, change) // no effect
	w.annotations(tok.access, "")
	got := newEntries(t, w.st, n)
	if len(got) != 1 {
		t.Fatalf("%d entries, want 1: %+v", len(got), got)
	}
	e := got[0]
	if want := `{"messages":1,"changes":[{"sha256":"` + sha + `","tags_added":2,"tags_removed":0,"note":"set"}]}`; toJSON(details(t, e)) != toJSON(unJSON(t, want)) {
		t.Errorf("details %s, want %s", e.Details, want)
	}
	if e.Action != "annotation.change" || e.Actor != store.ActorDevice || e.UserName != "alice" || e.TargetID != "" {
		t.Errorf("entry %+v", e)
	}
	owner := w.as()
	owner.loginOK("bob", keyPassword)
	for name, x := range map[string]struct {
		f    *authFixture
		want int
	}{"author": {w.authFixture, 1}, "admin": {w.adminFixture(), 1}, "owner": {owner, 0}} {
		out := x.f.expect("GET", "/api/audit?action=annotation.change", nil, 200)
		list := out["entries"].([]any)
		if len(list) != x.want {
			t.Errorf("%s sees %d entries, want %d", name, len(list), x.want)
			continue
		}
		for _, e := range list {
			if d := toJSON(e.(map[string]any)["details"]); d != `{"messages":1}` {
				t.Errorf("%s: details %s", name, d)
			}
		}
	}

	breakAudit(t, w.dbURL)
	resp, body, err := w.post(tok.access, annotationsPath, annotationChangesJSON{[]annotationChangeJSON{{SHA256: sha, RemoveTags: []string{"secret1"}}}})
	w.must(err)
	if resp.StatusCode != 503 || strings.TrimSpace(body) != `{"error":"`+errAuditUnavailable+`"}` || resp.Header.Get("Retry-After") != "5" {
		t.Errorf("without the audit log: %d %s", resp.StatusCode, body)
	}
	if got := w.annotations(tok.access, "", sha).Annotations[0].Tags; !slices.Equal(got, []string{"secret1", "secret2"}) {
		t.Errorf("changed without an entry: %v", got)
	}
}

func unJSON(t *testing.T, s string) (v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// tried posts a change and returns status, body and Retry-After.
func (w *offlineWorld) tried(token string, c annotationChangeJSON) string {
	w.t.Helper()
	resp, body, err := w.post(token, annotationsPath, annotationChangesJSON{[]annotationChangeJSON{c}})
	w.must(err)
	return strings.TrimSpace(fmt.Sprintf("%d %s %s", resp.StatusCode, resp.Header.Get("Retry-After"), body))
}

// TestAnnotationRates: 60 write requests per minute and 50,000 changed
// messages per day, each counted per user over all keys and devices; reads
// and requests without an effect do not count for the day, and the next
// window opens again. Counter-proofs: count per token; count every change of
// a request; leave out Retry-After; leave out Blocked.
func TestAnnotationRates(t *testing.T) {
	w := newOfflineWorld(t)
	w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	key, mac := w.createKey("a", []string{"annotate"}, ""), w.annotated().access
	bob := w.addUser("bob", keyPassword, false)
	b := w.as()
	b.loginOK("bob", keyPassword)
	other := b.createKey("b", []string{"annotate"}, "")
	nothing := annotationChangeJSON{SHA256: annotationSHA(1), RemoveTags: []string{"none"}}
	many := func(wait int) string {
		return fmt.Sprintf(`429 %d {"error":"too many changes","retryAfter":%d}`, wait, wait)
	}
	for i := range 60 {
		if got := w.tried([]string{key, mac}[i%2], nothing); !strings.HasPrefix(got, "200 ") {
			t.Fatalf("request %d: %s", i+1, got)
		}
	}
	for name, token := range map[string]string{"key": key, "device": mac} {
		if got := w.tried(token, nothing); got != many(60) {
			t.Errorf("%s, request 61: %s", name, got)
		}
		w.annotations(token, "")
	}
	if got := w.tried(other, nothing); !strings.HasPrefix(got, "200 ") {
		t.Errorf("another user: %s", got)
	}
	w.clock.Advance(time.Minute)
	if got := w.tried(key, nothing); !strings.HasPrefix(got, "200 ") {
		t.Errorf("the next minute: %s", got)
	}

	// The day: 49,999 changes so far.
	user := strconv.FormatInt(w.alice.ID, 10)
	w.server.annotationDay.Add(user, annotationDayLimit-1)
	add := func(n int) annotationChangeJSON {
		return annotationChangeJSON{SHA256: annotationSHA(1), AddTags: []string{fmt.Sprint(n)}}
	}
	for what, c := range map[string]annotationChangeJSON{"no effect": nothing, "not found": {SHA256: annotationSHA(9), AddTags: []string{"x"}}} {
		if got := w.tried(key, c); !strings.HasPrefix(got, "200 ") {
			t.Errorf("%s: %s", what, got)
		}
	}
	if got := w.tried(key, add(1)); !strings.HasPrefix(got, "200 ") {
		t.Errorf("change 50,000: %s", got)
	}
	day := int(annotationDayWindow / time.Second)
	for name, token := range map[string]string{"key": key, "device": mac} {
		if got := w.tried(token, add(2)); got != many(day) {
			t.Errorf("%s, change 50,001: %s", name, got)
		}
	}
	if n := w.count(`SELECT cardinality(tags) FROM message_annotations WHERE user_id = $1`, w.alice.ID); n != 1 {
		t.Errorf("%d tags after the limit", n)
	}
	if n := w.server.annotationDay.Blocked(strconv.FormatInt(bob.ID, 10)); n != 0 {
		t.Errorf("bob waits %v", n)
	}
	w.clock.Advance(annotationDayWindow)
	if got := w.tried(key, add(2)); !strings.HasPrefix(got, "200 ") {
		t.Errorf("the next day: %s", got)
	}
}

// TestAnnotationWaits: while another change of the user runs, whichever
// credential sent it, a write gets 429 with Retry-After 1; while the entries
// change their form, 503 with Retry-After 5; while a content key is not
// open, 503 on both routes. Nothing changes, and it works again afterwards.
// Counter-proofs: answer the errors with failStore; leave out the header.
func TestAnnotationWaits(t *testing.T) {
	w := newOfflineWorld(t)
	w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	key, mac := w.createKey("a", []string{"annotate"}, ""), w.annotated().access
	c := annotationChangeJSON{SHA256: annotationSHA(1), AddTags: []string{"x"}}
	held := func(want, q string, args ...any) {
		t.Helper()
		w.must(pgx.BeginFunc(context.Background(), w.c, func(tx pgx.Tx) error {
			if _, err := tx.Exec(context.Background(), q, args...); err != nil {
				return err
			}
			for name, token := range map[string]string{"key": key, "device": mac} {
				if got := w.tried(token, c); got != want {
					t.Errorf("%s: %s, want %s", name, got, want)
				}
			}
			return nil
		}))
	}
	held(`429 1 {"error":"another change of your tags and notes is running","retryAfter":1}`, `SELECT pg_advisory_xact_lock($1::int, $2::int)`, 0x6d6b, w.alice.ID)
	const locked = `503 5 {"error":"tags and notes cannot be changed right now"}`
	held(locked, `LOCK TABLE message_annotations IN SHARE ROW EXCLUSIVE MODE`)
	w.change(key, c)
	w.change(mac, annotationChangeJSON{SHA256: c.SHA256, RemoveTags: c.AddTags})

	w.sql(`INSERT INTO content_keys (id, data_key_id, wrapped) VALUES (1, 1, $1)`, make([]byte, 60))
	if got := w.tried(key, c); got != locked {
		t.Errorf("a key that is not open: %s", got)
	}
	resp, body := w.getRaw(annotationsPath, map[string]string{"Authorization": "Bearer " + key})
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "5" || strings.TrimSpace(body) != `{"error":"the keys of encrypted accounts are not open on the server"}` {
		t.Errorf("a read: %d %s", resp.StatusCode, body)
	}
	if n := w.count(`SELECT count(*) FROM message_annotations`); n != 0 {
		t.Errorf("%d entries", n)
	}
}

// TestAnnotationUserRemoved: a user removed after the login gets 401.
// Counter-proof: leave ErrNotFound out of failAnnotations (404).
func TestAnnotationUserRemoved(t *testing.T) {
	s := &Server{log: slog.New(slog.DiscardHandler)}
	for want, ctx := range map[string]context.Context{
		"invalid API key":      context.Background(),
		"invalid device token": context.WithValue(context.Background(), deviceKey{}, &store.Device{}),
	} {
		r, _ := http.NewRequestWithContext(ctx, "POST", annotationsPath, http.NoBody)
		rec := httptest.NewRecorder()
		s.failAnnotations(rec, r, fmt.Errorf("change: %w", store.ErrNotFound))
		if rec.Code != 401 || !strings.Contains(rec.Body.String(), want) || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%d %s, want 401 %s", rec.Code, rec.Body, want)
		}
	}
}
