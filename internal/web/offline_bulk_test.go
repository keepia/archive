package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	gomime "mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// The bulk fetch over HTTP (#245, part 4): the answers, their limits, the
// audit entry before them, and what a device cannot get. The turns are in
// offline_queue_test.go; the cases of texts and envelopes in
// internal/store. Without withFiles the server has no archive files at
// all, so a content request that opened one would fail its test.

// withFiles gives the server an archive.
func (w *offlineWorld) withFiles() {
	w.t.Helper()
	blobs, err := blobstore.New(w.t.TempDir())
	w.must(err)
	w.server.blobs = blobs
}

// mail stores a message of about size bytes with its file and returns its
// hash.
func (w *offlineWorld) mail(fo *store.Folder, subject string, size int) string {
	w.t.Helper()
	ctx := context.Background()
	raw := "From: a@example.com\r\nSubject: " + subject + "\r\nDate: Mon, 2 Mar 2026 10:00:00 +0000\r\n\r\n" + strings.Repeat("x", size) + "\r\n"
	m, err := archive.PutMeta(ctx, w.st, w.server.blobs, strings.NewReader(raw), fo.AccountID, true)
	w.must(err)
	w.uid++
	_, err = w.st.SaveBatch(ctx, fo.ID, w.uid, []store.MessageMeta{m},
		[]store.Location{{FolderID: fo.ID, UIDValidity: fo.UIDValidity, UID: w.uid, InternalDate: offlineDate}})
	w.must(err)
	return m.SHA256
}

// rawAnswer is an answer of POST /api/offline/raw.
type rawAnswer struct {
	header http.Header
	shas   []string
	files  map[string]string
	end    offlineRawEndJSON
}

var errNoEnd = errors.New("no last part")

// file is the path of a stored message.
func (w *offlineWorld) file(sha string) string {
	w.t.Helper()
	var s int64
	w.must(w.c.QueryRow(context.Background(), `SELECT store_id FROM messages WHERE sha256 = $1`, sha).Scan(&s))
	return filepath.Join(w.server.blobs.Root(), blobstore.RelPathIn(s, sha))
}

func shaOf(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

// readRaw reads the parts of an answer as a client does: it keeps a file
// only if its bytes have the hash of its name, and an answer without the
// last part is cut off.
func readRaw(header http.Header, body io.Reader) (rawAnswer, error) {
	a := rawAnswer{header: header, files: map[string]string{}}
	mt, params, err := gomime.ParseMediaType(header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" {
		return a, fmt.Errorf("content type %s: %w", mt, err)
	}
	for r := multipart.NewReader(body, params["boundary"]); ; {
		p, err := r.NextPart()
		if err != nil {
			return a, errNoEnd
		}
		b, err := io.ReadAll(p)
		if err != nil {
			return a, errNoEnd
		}
		if p.Header.Get("Content-Type") == "application/json" {
			if err := json.Unmarshal(b, &a.end); err != nil {
				return a, err
			}
			_, err = r.NextPart()
			if !errors.Is(err, io.EOF) {
				return a, fmt.Errorf("after the last part: %w", err)
			}
			return a, nil
		}
		sha := strings.TrimSuffix(p.FileName(), ".eml")
		if p.Header.Get("Content-Type") != "message/rfc822" || p.Header.Get("Content-Length") != strconv.Itoa(len(b)) || shaOf(string(b)) != sha {
			return a, fmt.Errorf("part %v with %d bytes", p.Header, len(b))
		}
		a.shas = append(a.shas, sha)
		a.files[sha] = string(b)
	}
}

func (w *offlineWorld) raw(token string, body any) rawAnswer {
	w.t.Helper()
	resp, out, err := w.post(token, "/api/offline/raw", body)
	if err != nil || resp.StatusCode != 200 {
		w.t.Fatalf("raw: %d %v %.300s", resp.StatusCode, err, out)
	}
	a, err := readRaw(resp.Header, strings.NewReader(out))
	w.must(err)
	return a
}

// lastBatch returns the details of the newest device.sync_batch.
func (w *offlineWorld) lastBatch() map[string]any {
	w.t.Helper()
	var b []byte
	var d map[string]any
	w.must(w.c.QueryRow(context.Background(), `SELECT details FROM audit_log WHERE action = 'device.sync_batch' ORDER BY id DESC LIMIT 1`).Scan(&b))
	w.must(json.Unmarshal(b, &d))
	return d
}

func sameJSON(t *testing.T, what string, got any, want string) {
	t.Helper()
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != want {
		t.Errorf("%s:\n%s, want\n%s", what, b, want)
	}
}

// TestOfflineContentAnswer: the records with every field, the last one, the
// headers, and the audit entry with what was sent. The server has no files.
// Counter-proofs: leave a field out of offlineText; name the messages that
// were not sent in the entry.
func TestOfflineContentAnswer(t *testing.T) {
	w := newOfflineWorld(t)
	mail, jour := w.imapAccount("mail", w.alice), w.journal(w.alice, "journal")
	one := w.save(w.folder(mail.ID, "INBOX"), 1)
	w.receive(jour.ID, 2, "a@example.com", "b@example.com")
	var two int64
	w.must(w.c.QueryRow(context.Background(), `SELECT location_id FROM envelopes`).Scan(&two))
	w.sql(`UPDATE envelopes SET client_ip = '192.0.2.7'`)
	w.sql(`UPDATE messages SET message_id = 'm1@example.com', in_reply_to = 'm0@example.com', reference_ids = '{m0@example.com}', thread_id = 'm0@example.com',
		from_addr = 'Ada <ada@example.com>', to_addr = 'b@example.com', cc_addr = 'c@example.com', sent_at = '2026-01-02T03:04:05Z' WHERE size = 1`)
	w.sql(`INSERT INTO attachment_index_state (store_id, message_sha256, version) SELECT store_id, sha256, 1 FROM messages WHERE size = 1`)
	w.sql(`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text) SELECT store_id, sha256, 1, 'a.pdf', 'ok', 'Rechnung' FROM messages WHERE size = 1`)
	w.sql(`UPDATE message_locations SET attachment_text_ok = true WHERE id = $1`, one)
	c := w.copyOf(w.offlineDevice())
	c.sync()

	body := map[string]any{"text": []int64{one, 777, one}, "envelopes": []int64{two, one}}
	resp, out, err := w.post(c.access, "/api/offline/content", body)
	w.must(err)
	for k, want := range map[string]string{"Content-Type": "application/x-ndjson", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
		"Content-Security-Policy": "default-src 'none'; sandbox"} {
		if got := resp.Header.Get(k); got != want {
			t.Errorf("%s: %q, want %q", k, got, want)
		}
	}
	index := w.count(`SELECT index_version FROM messages WHERE size = 1`)
	sha := func(n int) string { return fmt.Sprintf("0f%062x", n) }
	want := fmt.Sprintf(`{"type":"text","location":%d,"sha256":%q,"tag":%q,"size":1,"messageId":"m1@example.com","inReplyTo":"m0@example.com","references":["m0@example.com"],"thread":"m0@example.com","subject":"subject 1","from":"Ada \u003cada@example.com\u003e","to":"b@example.com","cc":"c@example.com","sentAt":"2026-01-02T03:04:05Z","sortAt":%s,"attachmentNames":["a.pdf"],"hasAttachment":true,"body":"body 1","indexVersion":%d,"attachments":[{"part":1,"filename":"a.pdf","status":"ok","text":"Rechnung"}]}
{"type":"envelope","location":%d,"sha256":%q,"value":%q,"mailFrom":"sender@example.com","rcptTo":["a@example.com","b@example.com"],"receivedAt":"2026-03-02T10:00:00Z","clientIp":"192.0.2.7","helo":"mx.example.com"}
{"type":"end","overLimit":{"text":[],"envelopes":[]},"notAvailable":{"text":[777],"envelopes":[%d]}}
`, one, sha(1), c.location(one).Text, mustJSON(t, c.location(one).SortAt), index, two, sha(2), *c.location(two).Envelope, one)
	if out != want {
		t.Errorf("answer\n%s\nwant\n%s", out, want)
	}
	records := len(want) - len(want[strings.Index(want, `{"type":"end"`):])
	sameJSON(t, "audit entry", w.lastBatch(), fmt.Sprintf(`{"account_ids":[%d,%d],"bytes":%d,"kind":"content","messages":2,"newest":"2026-03-02T10:00:00Z","oldest":%s,"sha256":[%q,%q]}`,
		mail.ID, jour.ID, records, mustJSON(t, c.location(one).SortAt), sha(1), sha(2)))
	if n := w.count(batchEntries + ` AND actor = 'device' AND user_name = 'alice' AND device_id = ` + itoa(c.id) + ` AND group_id IS NOT NULL AND target_type IS NULL`); n < 2 {
		t.Errorf("%d entries of the device", n)
	}

	// What did not fit is named as such and is not in the entry.
	a := w.content(c.access, map[string]any{"text": []int64{one, two}, "envelopes": []int64{two}, "maxBytes": 1})
	if len(a.texts) != 1 || len(a.envelopes) != 0 || !slices.Equal(a.end.OverLimit.Text, []int64{two}) || !slices.Equal(a.end.OverLimit.Envelopes, []int64{two}) {
		t.Errorf("over the limit: %+v", a.end)
	}
	if d := w.lastBatch(); d["messages"] != 1.0 || len(d["sha256"].([]any)) != 1 {
		t.Errorf("entry %v", d)
	}
	// JSON longer than the stored text: the limit is that of the answer.
	w.sql(`UPDATE messages SET body_text = repeat('<', 1000)`)
	a = w.content(c.access, map[string]any{"text": []int64{one, two}, "envelopes": []int64{two}, "maxBytes": 7500})
	if d := w.lastBatch(); len(a.texts) != 1 || len(a.envelopes) != 0 || !slices.Equal(a.end.OverLimit.Text, []int64{two}) || d["messages"] != 1.0 {
		t.Errorf("escaped text: %d texts, %+v", len(a.texts), a.end)
	}
	// Nothing to send is an answer, and recorded too.
	w.content(c.access, map[string]any{"text": []int64{777}})
	sameJSON(t, "empty entry", w.lastBatch(), `{"account_ids":[],"bytes":0,"kind":"content","messages":0,"sha256":[]}`)
}

// TestOfflineContentLeaveOut: on a line that carries only small answers, a
// device gets all texts but one that is larger alone, by leaving that one
// out, and gets it later on a faster line. Counter-proofs: ignore maxBytes;
// send no record that is larger than the limit.
func TestOfflineContentLeaveOut(t *testing.T) {
	w := newOfflineWorld(t)
	fo := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	var ids []int64
	for n := range 6 {
		ids = append(ids, w.save(fo, n+1))
	}
	large, line := ids[2], 3000
	w.sql(`UPDATE messages SET body_text = CASE size WHEN 3 THEN repeat('<', 20000) ELSE repeat('a', 800) END`)
	tok := w.offlineDevice()
	var got, missing []int64
	for ask := slices.Clone(ids); len(ask) > 0; {
		a := w.content(tok.access, map[string]any{"text": ask, "maxBytes": line})
		if len(strings.Join(a.lines[:len(a.lines)-1], "\n"))+1 > line {
			// Such an answer is cut off: the first record alone is too large.
			missing, ask = append(missing, ask[0]), ask[1:]
			continue
		}
		if len(a.texts) == 0 {
			t.Fatalf("asked for %v: no record", ask)
		}
		for _, r := range a.texts {
			got = append(got, r.Location)
		}
		ask = a.end.OverLimit.Text
	}
	if want := slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return id == large }); !slices.Equal(got, want) || !slices.Equal(missing, []int64{large}) {
		t.Fatalf("got %v and miss %v, want %v and %d", got, missing, want, large)
	}
	if a := w.content(tok.access, map[string]any{"text": missing}); len(a.texts) != 1 || a.texts[0].Location != large {
		t.Fatalf("the large one, later: %+v", a.end)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestOfflineRawAnswer: the files byte for byte in the order asked, what
// was left out by reason, and the audit entry. One larger than the answer
// may be comes through the raw route of the message. A device gets no file
// by its hash alone: not of another user's, a shared or a blocked account;
// one that is in a blocked account and in an open one comes through the
// open one. Counter-proofs: leave the accounts out of OfflineFiles; read
// the ViewerScope; list a large message under overLimit.
func TestOfflineRawAnswer(t *testing.T) {
	w := newOfflineWorld(t)
	w.withFiles()
	bob := w.addUser("bob", keyPassword, false)
	open, locked := w.imapAccount("open", w.alice), w.imapAccount("locked", w.alice)
	private, shared := w.imapAccount("private", bob), w.imapAccount("shared", bob)
	inbox, lockedBox := w.folder(open.ID, "INBOX"), w.folder(locked.ID, "INBOX")
	first, big, last := w.mail(inbox, "first", 100), w.mail(inbox, "big", 5000), w.mail(inbox, "last", 100)
	blocked, both := w.mail(lockedBox, "blocked", 10), w.mail(lockedBox, "both", 10)
	if again := w.mail(inbox, "both", 10); again != both {
		t.Fatal("two hashes of one message")
	}
	foreign, lent := w.mail(w.folder(private.ID, "INBOX"), "foreign", 10), w.mail(w.folder(shared.ID, "INBOX"), "lent", 10)
	got, err := w.st.GetAccount(context.Background(), shared.ID)
	w.must(err)
	if _, err := w.st.ShareAccount(context.Background(), got.Ref(), w.alice.ID); err != nil {
		t.Fatal(err)
	}
	storetest.SetContentState(t, w.dbURL, locked.ID, "on")
	w.sql(`UPDATE customer_groups SET no_offline_copies = true`)
	tok := w.offlineDevice()
	unknown := strings.Repeat("a", 64)

	a := w.raw(tok.access, map[string]any{"sha256": []string{last, unknown, foreign, both, lent, blocked, first, last}})
	if !slices.Equal(a.shas, []string{last, both, first}) || !strings.Contains(a.files[first], "Subject: first\r\n") {
		t.Fatalf("files %v", a.shas)
	}
	sameJSON(t, "last part", a.end, fmt.Sprintf(`{"overLimit":[],"tooLarge":[],"notAvailable":[%q,%q,%q,%q]}`, unknown, foreign, lent, blocked))
	if a.header.Get("Cache-Control") != "no-store" || a.header.Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Errorf("headers %v", a.header)
	}
	sameJSON(t, "audit entry", w.lastBatch(), fmt.Sprintf(`{"account_ids":[%d],"bytes":%d,"kind":"raw","messages":3,"newest":"2026-03-02T10:00:00Z","oldest":"2026-03-02T10:00:00Z","sha256":[%q,%q,%q]}`,
		open.ID, len(a.files[first])+len(a.files[last])+len(a.files[both]), last, both, first))

	a = w.raw(tok.access, map[string]any{"sha256": []string{big, first, last, both}, "maxBytes": len(a.files[first]) + 10})
	if !slices.Equal(a.shas, []string{first}) {
		t.Fatalf("files %v", a.shas)
	}
	sameJSON(t, "last part with a limit", a.end, fmt.Sprintf(`{"overLimit":[%q,%q],"tooLarge":[%q],"notAvailable":[]}`, last, both, big))
	req, _ := http.NewRequest("GET", w.srv.URL+"/api/messages/"+big+"/raw", nil)
	req.Header.Set("Authorization", "Bearer "+tok.access)
	req.Header.Set("Range", "bytes=0-3")
	resp, err := http.DefaultClient.Do(req)
	w.must(err)
	part, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(part) != "From" {
		t.Errorf("the large message: %d %q", resp.StatusCode, part)
	}

	w.sql(`UPDATE customer_groups SET no_offline_copies = false`)
	if a := w.raw(tok.access, map[string]any{"sha256": []string{blocked}}); len(a.shas) != 1 {
		t.Errorf("without the setting: %+v", a.end)
	}
}

// TestOfflineBulkRequests: a request that is not one, or asks for too much,
// gets 400 and no entry. Counter-proofs: raise a limit; drop the check of
// the hashes.
func TestOfflineBulkRequests(t *testing.T) {
	w := newOfflineWorld(t)
	tok := w.offlineDevice()
	ids := make([]int64, offlineContentIDs+1)
	shas := make([]string, offlineRawMessages+1)
	for i := range shas {
		shas[i] = fmt.Sprintf("%064x", i)
	}
	if offlineContentIDs != 200 || offlineRawMessages != 100 || offlineContentBytes != 2<<20 || offlineRawBytes != 32<<20 {
		t.Error("the limits are not those of docs/reference/api.md")
	}
	w.content(tok.access, map[string]any{"text": ids[:100], "envelopes": ids[:100], "maxBytes": 1 << 40})
	w.raw(tok.access, map[string]any{"sha256": shas[:100], "maxBytes": 1 << 40})
	for _, c := range []struct {
		path string
		body any
	}{
		{"content", map[string]any{}},
		{"content", map[string]any{"text": []int64{}, "envelopes": []int64{}}},
		{"content", map[string]any{"text": ids}},
		{"content", map[string]any{"text": ids[:100], "envelopes": ids[:101]}},
		{"content", map[string]any{"text": ids[:1], "maxBytes": 0}},
		{"content", map[string]any{"text": ids[:1], "maxBytes": -1}},
		{"content", map[string]any{"text": []string{"1"}}},
		{"content", map[string]any{"text": ids[:1], "accounts": ids[:1]}},
		{"content", []int64{1}},
		{"raw", map[string]any{}},
		{"raw", map[string]any{"sha256": shas}},
		{"raw", map[string]any{"sha256": []string{"../../etc/passwd"}}},
		{"raw", map[string]any{"sha256": []string{strings.Repeat("A", 64)}}},
		{"raw", map[string]any{"sha256": shas[:1], "maxBytes": 0}},
	} {
		if resp, out, err := w.post(tok.access, "/api/offline/"+c.path, c.body); err != nil || resp.StatusCode != 400 {
			t.Errorf("%s %.80s: %d %v %.200s", c.path, mustJSON(t, c.body), resp.StatusCode, err, out)
		}
	}
	if n := w.count(batchEntries); n != 2 {
		t.Errorf("%d entries, want those of the two answers", n)
	}
	// The limit of the store's answer to the handler, whatever is asked.
	if got, ok := w.server.offlineMaxBytes(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), new(int64(1)<<40), offlineRawBytes); !ok || got != 32<<20 {
		t.Errorf("maxBytes %d", got)
	}
}

// TestOfflineBulkAccess: a location that is not the user's to copy gets
// the answer of one that does not exist, for text and envelope: another
// user's, a shared one, one read by address, one of a blocked account,
// also a journal account whose envelopes the web UI shows. A hold and the
// role of an admin change nothing. Counter-proofs: ViewerScope in
// offlineScopes; Scope.envelopeIDs for the envelopes; leave out
// attachment_text_ok.
func TestOfflineBulkAccess(t *testing.T) {
	w := newOfflineWorld(t)
	ctx := context.Background()
	bob := w.addUser("bob", keyPassword, false)
	own := w.imapAccount("own", w.alice)
	mine := w.save(w.folder(own.ID, "INBOX"), 1)
	locked := w.journal(w.alice, "locked")
	w.receive(locked.ID, 2, "alice@example.com")
	storetest.SetContentState(t, w.dbURL, locked.ID, "on")
	private, shared, jour := w.imapAccount("private", bob), w.imapAccount("shared", bob), w.journal(bob, "bobs-journal")
	w.save(w.folder(private.ID, "INBOX"), 3)
	w.save(w.folder(shared.ID, "INBOX"), 4)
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
	// An attachment text that the own location does not show.
	w.sql(`INSERT INTO attachment_index_state (store_id, message_sha256, version) SELECT store_id, sha256, 1 FROM messages WHERE size = 1`)
	w.sql(`INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text) SELECT store_id, sha256, 1, 'a.pdf', 'ok', 'secret text' FROM messages WHERE size = 1`)
	w.sql(`UPDATE message_locations SET attachment_text_ok = false`)
	tok := w.offlineDevice()

	in := func(account int64) (id int64) {
		w.must(w.c.QueryRow(ctx, `SELECT l.id FROM message_locations l JOIN folders f ON f.id = l.folder_id WHERE f.account_id = $1`, account).Scan(&id))
		return id
	}
	check := func(what string) {
		t.Helper()
		for name, account := range map[string]int64{"blocked": locked.ID, "another user's": private.ID, "shared": shared.ID, "by address": jour.ID} {
			id := in(account)
			ask := func(id int64) string {
				a := w.content(tok.access, map[string]any{"text": []int64{id}, "envelopes": []int64{id}})
				return strings.ReplaceAll(strings.Join(a.lines, "\n"), itoa(id), "ID")
			}
			if got, unknown := ask(id), ask(999999); got != unknown {
				t.Errorf("%s: %s: %s, an unknown one %s", what, name, got, unknown)
			}
		}
		a := w.content(tok.access, map[string]any{"text": []int64{mine}})
		if len(a.texts) != 1 || !strings.Contains(a.lines[0], `"attachments":[]`) || strings.Contains(a.lines[0], "secret") || strings.Contains(strings.ToLower(a.lines[0]), "hold") {
			t.Errorf("%s: the own message: %v", what, a.lines)
		}
	}
	check("a user")
	w.sql(`INSERT INTO legal_holds (name, reason, account_id) VALUES ('case', 'court', $1)`, own.ID)
	check("with a hold")
	w.sql(`UPDATE users SET is_admin = true, two_factor_enabled = true, two_factor_secret = '\x01' WHERE id = $1`, w.alice.ID)
	check("an admin")
	w.sql(`UPDATE customer_groups SET no_offline_copies = false`)
	if a := w.content(tok.access, map[string]any{"envelopes": []int64{in(locked.ID)}}); len(a.envelopes) != 1 {
		t.Errorf("without the setting: %v", a.lines)
	}
}

// TestOfflineBulkAudit: without the entry nothing is sent, on both routes,
// and a date that JSON cannot write does not keep the entry from being
// written. Counter-proofs: write the entry after the answer; put the date
// into the entry as it is.
func TestOfflineBulkAudit(t *testing.T) {
	w := newOfflineWorld(t)
	w.withFiles()
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	sha := w.mail(inbox, "secret subject", 10)
	late := w.saveAt(inbox, 1, time.Date(20000, 1, 1, 0, 0, 0, 0, time.UTC))
	early := w.saveAt(inbox, 2, time.Date(-1, 1, 1, 0, 0, 0, 0, time.UTC))
	tok := w.offlineDevice()
	w.content(tok.access, map[string]any{"text": []int64{late, early}})
	if d := w.lastBatch(); d["oldest"] != firstTime || d["newest"] != lastTime {
		t.Errorf("entry %v", d)
	}
	breakAudit(t, w.dbURL)
	for path, body := range map[string]any{
		"/api/offline/content": map[string]any{"text": []int64{late}},
		"/api/offline/raw":     map[string]any{"sha256": []string{sha}},
	} {
		resp, out, err := w.post(tok.access, path, body)
		if err != nil || resp.StatusCode != http.StatusServiceUnavailable || strings.TrimSpace(out) != `{"error":"`+errAuditUnavailable+`"}` {
			t.Errorf("%s without the audit log: %d %v %.200s", path, resp.StatusCode, err, out)
		}
	}
}

// TestOfflineAuditPage: GET /api/audit gives the number of a batch's
// messages and not their hashes, to the user and to an admin; the log and
// ./archivum audit have them; other entries stay as they are.
// Counter-proofs: drop withoutHashes; apply it to every action.
func TestOfflineAuditPage(t *testing.T) {
	w := newOfflineWorld(t)
	id := w.save(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), 1)
	tok := w.offlineDevice()
	w.content(tok.access, map[string]any{"text": []int64{id}})
	w.sql(`UPDATE users SET name = name`)
	admin := w.adminFixture()
	for name, f := range map[string]*authFixture{"user": w.authFixture, "admin": admin} {
		out := f.expect("GET", "/api/audit?action=device.sync_batch", nil, 200)
		e := out["entries"].([]any)[0].(map[string]any)
		d := e["details"].(map[string]any)
		if d["messages"] != 1.0 || d["kind"] != "content" || d["bytes"] == nil || d["sha256"] != nil || e["device"] != "Office Mac" {
			t.Errorf("%s: %v", name, e)
		}
	}
	if d := w.lastBatch(); len(d["sha256"].([]any)) != 1 {
		t.Errorf("the log has %v", d)
	}
	other := json.RawMessage(`{"sha256":["x"]}`)
	if got, err := withoutHashes("data.export", other); err != nil || string(got) != string(other) {
		t.Errorf("another entry: %s %v", got, err)
	}
}

// whileAudited sends a raw request and calls do while its audit entry waits
// for a lock: the files are open then, and nothing is sent.
func (w *offlineWorld) whileAudited(token string, body any, do func()) (http.Header, string, error) {
	w.t.Helper()
	ctx := context.Background()
	tx, err := w.c.Begin(ctx)
	w.must(err)
	_, err = tx.Exec(ctx, `LOCK TABLE audit_log IN EXCLUSIVE MODE`)
	w.must(err)
	type result struct {
		header http.Header
		body   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		resp, out, err := w.post(token, "/api/offline/raw", body)
		done <- result{resp.Header, out, err}
	}()
	waitForLockWaitWeb(w.t, w.authFixture)
	do()
	w.must(tx.Commit(ctx))
	r := <-done
	return r.header, r.body, r.err
}

// queue returns once the server's queue is as ok wants it.
func (w *offlineWorld) queue(what string, ok func(*offlineQueue) bool) {
	w.t.Helper()
	q := w.server.offlineQueue
	is := func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return ok(q)
	}
	for begin := time.Now(); !is(); runtime.Gosched() {
		if time.Since(begin) > testwait.Limit(w.t) {
			w.t.Fatalf("waiting for %s", what)
		}
	}
}

// TestOfflineRawFiles: a file deleted after the entry was made is still
// sent whole; one deleted before that is not available; one that turns out
// shorter than it was cuts the answer off, without a last part.
// Counter-proofs: open the files after the entry; send the last part after
// a failed read.
func TestOfflineRawFiles(t *testing.T) {
	w := newOfflineWorld(t)
	w.withFiles()
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	one, two, three := w.mail(inbox, "one", 100_000), w.mail(inbox, "two", 100_000), w.mail(inbox, "three", 100)
	tok := w.offlineDevice()
	body := map[string]any{"sha256": []string{one, two, three}}

	header, out, err := w.whileAudited(tok.access, body, func() { w.must(os.Remove(w.file(one))) })
	w.must(err)
	a, err := readRaw(header, strings.NewReader(out))
	if err != nil || !slices.Equal(a.shas, []string{one, two, three}) {
		t.Fatalf("deleted while it is sent: %v %v", a.shas, err)
	}
	a = w.raw(tok.access, body)
	if !slices.Equal(a.shas, []string{two, three}) || !slices.Equal(a.end.NotAvailable, []string{one}) {
		t.Fatalf("deleted before: %v %+v", a.shas, a.end)
	}
	if d := w.lastBatch(); d["messages"] != 2.0 {
		t.Errorf("entry %v", d)
	}

	header, out, err = w.whileAudited(tok.access, body, func() { w.must(os.Truncate(w.file(two), 50_000)) })
	if a, errRead := readRaw(header, strings.NewReader(out)); err == nil || !errors.Is(errRead, errNoEnd) || len(a.shas) != 0 {
		t.Fatalf("a short file: %v %v, files %v", err, errRead, a.shas)
	}
}

// openHandles counts the open files of this process that are path. /dev/fd
// lists them on Linux and macOS.
func (w *offlineWorld) openHandles(path string) int {
	w.t.Helper()
	info, err := os.Stat(path)
	w.must(err)
	want := info.Sys().(*syscall.Stat_t)
	fds, err := os.ReadDir("/dev/fd")
	w.must(err)
	n := 0
	for _, e := range fds {
		fd, err := strconv.Atoi(e.Name())
		w.must(err)
		// An entry can be gone by now, such as that of the listing itself.
		var got syscall.Stat_t
		if syscall.Fstat(fd, &got) == nil && got.Dev == want.Dev && got.Ino == want.Ino {
			n++
		}
	}
	return n
}

// TestOfflineRawFilesClosed: a raw answer has its files open until it is
// sent, and none after it, also when it is cut off or its audit entry
// cannot be written. Counter-proof: do not close them in handleOfflineRaw.
func TestOfflineRawFilesClosed(t *testing.T) {
	w := newOfflineWorld(t)
	w.withFiles()
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	one, two := w.mail(inbox, "one", 100_000), w.mail(inbox, "two", 100_000)
	tok := w.offlineDevice()
	body := map[string]any{"sha256": []string{one, two}}
	open := func() int { return w.openHandles(w.file(one)) + w.openHandles(w.file(two)) }
	closed := func(what string) {
		t.Helper()
		// The slot is given back after the files are closed.
		w.queue("the end of the answer", func(q *offlineQueue) bool { return len(q.holding) == 0 })
		if n := open(); n != 0 {
			t.Errorf("%s: %d files left open", what, n)
		}
	}

	_, _, err := w.whileAudited(tok.access, body, func() {
		if n := open(); n != 2 {
			t.Errorf("%d files open before the answer, want 2", n)
		}
	})
	w.must(err)
	closed("a whole answer")

	if _, _, err := w.whileAudited(tok.access, body, func() { w.must(os.Truncate(w.file(one), 50_000)) }); err == nil {
		t.Fatal("a short file did not cut the answer off")
	}
	closed("an answer cut off")

	w.sql(`ALTER TABLE audit_log ADD CONSTRAINT stop CHECK (action <> 'device.sync_batch') NOT VALID`)
	if resp, out, err := w.post(tok.access, "/api/offline/raw", body); err != nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("without an entry: %v %s %v", resp, out, err)
	}
	closed("no audit entry")
}

// TestOfflineRawResume: a client whose connection breaks in the middle, and
// that asks for small answers, ends with every file by asking for what it
// lacks. Counter-proof: list nothing under overLimit (the client ends
// without the rest).
func TestOfflineRawResume(t *testing.T) {
	w := newOfflineWorld(t)
	w.withFiles()
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	var missing []string
	for i := range 12 {
		missing = append(missing, w.mail(inbox, fmt.Sprintf("m%d", i), 300_000))
	}
	tok := w.offlineDevice()
	have := map[string]string{}
	keep := func(a rawAnswer) {
		maps.Copy(have, a.files)
		missing = slices.DeleteFunc(missing, func(s string) bool { return have[s] != "" })
	}

	// The client reads 1 MB and is gone.
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", w.srv.URL+"/api/offline/raw", bytes.NewReader([]byte(mustJSON(t, map[string]any{"sha256": missing}))))
	req.Header.Set("Authorization", "Bearer "+tok.access)
	resp, err := http.DefaultClient.Do(req)
	w.must(err)
	a, err := readRaw(resp.Header, io.LimitReader(resp.Body, 1_000_000))
	cancel()
	_ = resp.Body.Close()
	if !errors.Is(err, errNoEnd) || len(a.shas) != 3 {
		t.Fatalf("the cut answer: %v, %d files", err, len(a.shas))
	}
	keep(a)

	// The server ends the turn of the broken connection by itself.
	w.queue("the turn of the broken connection to end", func(q *offlineQueue) bool { return len(q.users) == 0 })
	requests := 0
	for len(missing) > 0 {
		a := w.raw(tok.access, map[string]any{"sha256": missing, "maxBytes": 1_000_000})
		if len(a.shas) == 0 || len(a.shas)+len(a.end.OverLimit) != len(missing) {
			t.Fatalf("%d files, %d over the limit of %d missing", len(a.shas), len(a.end.OverLimit), len(missing))
		}
		keep(a)
		requests++
	}
	if len(have) != 12 || requests != 3 {
		t.Fatalf("%d files after %d more requests", len(have), requests)
	}
}

// TestOfflineBulkTurns: the turns belong to the user, not to the device or
// the route, and a device revoked while it waited gets 401. The queue
// itself is in offline_queue_test.go. Counter-proofs: queue by device;
// drop OfflineDeviceLive.
func TestOfflineBulkTurns(t *testing.T) {
	w := newOfflineWorld(t)
	w.withFiles()
	sha := w.mail(w.folder(w.imapAccount("mail", w.alice).ID, "INBOX"), "one", 100)
	a, b := w.offlineDevice(), w.offlineDevice()
	_, _, err := w.whileAudited(a.access, map[string]any{"sha256": []string{sha}}, func() {
		resp, out, err := w.post(b.access, "/api/offline/content", map[string]any{"text": []int64{1}})
		if err != nil || resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "5" || !strings.Contains(out, errOfflineBusy.Error()) {
			t.Errorf("a second request of the user: %d %v %s", resp.StatusCode, resp.Header, out)
		}
	})
	w.must(err)

	q := w.server.offlineQueue
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Limit(t))
	defer cancel()
	busy, err := q.enter(ctx, -1)
	w.must(err)
	status := make(chan int, 1)
	go func() {
		resp, _, _ := w.post(b.access, "/api/offline/content", map[string]any{"text": []int64{1}})
		status <- resp.StatusCode
	}()
	w.queue("the request to wait", func(q *offlineQueue) bool { return len(q.waiting) == 1 })
	w.sql(`UPDATE devices SET revoked_at = now(), revoke_reason = 'user' WHERE id = $1`, b.id)
	q.leave(busy)
	if st := <-status; st != 401 {
		t.Errorf("revoked while it waited: %d", st)
	}
}

// TestOfflineFetchErrors: the answers to a store that cannot read sealed
// mail, and to one that fails, which name nothing internal.
func TestOfflineFetchErrors(t *testing.T) {
	w := newOfflineWorld(t)
	for _, c := range []struct {
		err  error
		want int
		body string
	}{
		{fmt.Errorf("messages.sealed_meta in store 7: %w", contentcrypt.ErrKeysNotOpen), 503, `{"error":"the keys of encrypted accounts are not open on the server"}`},
		{store.ErrOfflineDevice, 401, `{"error":"invalid device token"}`},
		{errors.New("messages.sealed_meta in store 7 is damaged"), 500, `{"error":"internal error"}`},
	} {
		rec := httptest.NewRecorder()
		w.server.failOfflineFetch(rec, httptest.NewRequest("POST", "/api/offline/content", nil), c.err)
		if rec.Code != c.want || strings.TrimSpace(rec.Body.String()) != c.body {
			t.Errorf("%v: %d %s", c.err, rec.Code, rec.Body)
		}
	}
}
