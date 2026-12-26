package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/archive"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// The storage split keeps every view (#35, part 3; #43 Done-when "keeps
// every group's view unchanged"; findings 1 of both reviews of
// pklnx/archivum#46).

// splitMail is a message with a PDF attachment and a plain text body.
func splitMail(id, subject, date, body, file string) string {
	return crlf(fmt.Sprintf(`Message-ID: <%s@x>
From: Sender <s@example.com>
To: r@example.com
Subject: %s
Date: %s
Content-Type: multipart/mixed; boundary="b"

--b
Content-Type: text/plain; charset=utf-8

%s
--b
Content-Type: application/pdf; name="%s"
Content-Disposition: attachment; filename="%s"
Content-Transfer-Encoding: base64

JVBERi0xLjQK
--b--
`, id, subject, date, body, file, file))
}

// splitWorld is an auditorWorld (a/info, a/second and k/kb, the admin x,
// the auditor auda with a grant of a/info's INBOX for 2026, and the
// owner-less accounts alice and bob of the API fixture) whose mail several
// accounts' stores share, as an upgrade from 1.8.0 leaves it:
//
//	V  (attachment Vertrag.pdf, its text extracted): a/info, a/second, k/kb
//	T1, T2 (a thread: T2 answers T1): a/info, k/kb
//	X  (attachment Rechnung.pdf, its extraction pending, the job failed): a/info, k/kb
//	M  (msgShared, attachment plan.pdf, never extracted): k/kb besides a/info
//	Old (2021), O2 (2020): k/kb besides a/info
//	A19 (2019): a/info, a/second
//
// a/second's location of V is gone (deleted on the server). info, second
// and kb have retention rules of one year; a hold covers group B (kb), a
// filter hold a's mail that mentions "Projektplan".
func newSplitWorld(t *testing.T) *auditorWorld {
	t.Helper()
	w := newAuditorWorld(t)
	v := splitMail("v", "Wartungsvertrag", "Tue, 6 Oct 2026 10:00:00 +0000", "Anbei der Wartungsvertrag.", "Vertrag.pdf")
	t1 := mail("t1", "Projekt Kick-off", "Wed, 7 Oct 2026 10:00:00 +0000", "Der Projektplan fuer das Quartal.")
	t2 := mail("t2", "Re: Projekt Kick-off", "Thu, 8 Oct 2026 10:00:00 +0000", "Antwort zum Projektplan.",
		"In-Reply-To: <t1@x>", "References: <t1@x>")
	x := splitMail("x", "Rechnung 42", "Fri, 9 Oct 2026 10:00:00 +0000", "Die Rechnung im Anhang.", "Rechnung.pdf")
	o2 := mail("o2", "Projektplan alt", "Mon, 1 Jun 2020 10:00:00 +0000", "Der alte Projektplan.")
	old := mail("old", "Steuer 2021", "Tue, 1 Jun 2021 10:00:00 +0000", "old mail")
	a19 := mail("a19", "Steuer 2019", "Mon, 3 Jun 2019 10:00:00 +0000", "older mail")
	for _, p := range []struct{ key, folder, name, raw string }{
		{"a/info", "INBOX", "V", v}, {"a/second", "INBOX", "V", v}, {"k/kb", "INBOX", "V", v},
		{"a/info", "INBOX", "T1", t1}, {"k/kb", "INBOX", "T1", t1},
		{"a/info", "INBOX", "T2", t2}, {"k/kb", "INBOX", "T2", t2},
		{"a/info", "INBOX", "X", x}, {"k/kb", "INBOX", "X", x},
		{"k/kb", "INBOX", "M", msgShared},
		{"a/info", "INBOX", "O2", o2}, {"k/kb", "INBOX", "O2", o2},
		{"k/kb", "INBOX", "Old", old},
		{"a/info", "INBOX", "A19", a19}, {"a/second", "INBOX", "A19", a19},
	} {
		w.put(p.key, p.folder, p.name, p.raw)
	}
	storetest.UpgradedBlobs(t, w.dbURL, w.blobs)
	ctx := context.Background()

	// V's attachment text, as the extraction of 1.8.0 left it on the row.
	vKey := store.MessageKey{Store: 0, SHA256: w.ids["V"]}
	needed, err := w.st.AttachmentTextNeeded(ctx, vKey)
	if err != nil {
		t.Fatal(err)
	}
	if saved, err := w.st.SaveAttachmentTexts(ctx, vKey, []store.AttachmentText{
		{Part: 2, Filename: "Vertrag.pdf", Status: "ok", Text: "Wartung mit Kuendigungsfrist von drei Monaten"},
	}, needed, 0); !saved.Stored || err != nil {
		t.Fatalf("V's texts: %v %v", saved.Stored, err)
	}
	// X's extraction is pending: its job failed (jobs retry would queue
	// it). M's was never done and has no job (the backfill queues it).
	w.sql(`DELETE FROM jobs WHERE kind = $1`, store.JobAttachmentText)
	xKey := store.MessageKey{Store: 0, SHA256: w.ids["X"]}
	if _, err := w.st.EnqueueJobs(ctx, []store.NewJob{{Kind: store.JobAttachmentText, Key: store.MessageJobKey(xKey),
		MessageSHA256: xKey.SHA256, StoreID: 0, Priority: 1, MaxAttempts: 5}}, true); err != nil {
		t.Fatal(err)
	}
	w.sql(`UPDATE jobs SET state = 'failed', attempts = 5, finished_at = now() WHERE kind = $1`, store.JobAttachmentText)
	w.sql(`UPDATE message_locations SET gone_at = now() WHERE message_sha256 = $1
		AND folder_id IN (SELECT id FROM folders WHERE account_id = $2)`, w.ids["V"], w.accounts["a/second"].ID)

	for _, acc := range []string{"a/info", "a/second", "k/kb"} {
		if _, err := w.st.AddRetentionRule(ctx, store.NewRetentionRule{AccountID: w.accounts[acc].ID, Years: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.st.AddLegalHold(ctx, store.NewLegalHold{Name: "Kunde B", Reason: "Pruefung", GroupID: &w.b.ID}); err != nil {
		t.Fatal(err)
	}
	// Its period leaves Old out, which the split makes due.
	projectEnd := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := w.st.AddLegalHold(ctx, store.NewLegalHold{Name: "Projekt", Reason: "Streit", OwnerID: &w.users["a"].ID,
		PeriodEnd: &projectEnd, Filter: &store.HoldFilter{Query: "Projektplan"}}); err != nil {
		t.Fatal(err)
	}
	if got := splitSharing(t, w.st); len(got) == 0 {
		t.Fatal("nothing shared after the upgrade")
	}
	return w
}

func splitSharing(t *testing.T, st *store.Store) []string {
	t.Helper()
	es, err := st.StoreSharing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range es {
		out = append(out, e.Kind+"/"+e.Reason)
	}
	return out
}

// splitViews is what users, the auditor and the admin see, by request.
type splitViews map[string]string

// audit returns the Log as the admin (x) and a see it, by viewer and id.
func (w *auditorWorld) audit() map[string]string {
	w.t.Helper()
	out := map[string]string{}
	for _, c := range []string{"x", "a"} {
		var p auditPageJSON
		w.fetchJSON(w.creds[c], "/api/audit?limit=500", &p)
		for _, e := range p.Entries {
			raw, _ := json.Marshal(e)
			out[fmt.Sprintf("%s %d", c, e.ID)] = string(raw)
		}
	}
	return out
}

// newAudit returns the entries of after that before lacks, without their
// id, time and run id, sorted: what a series of requests wrote.
func newAudit(t *testing.T, before, after map[string]string) []string {
	t.Helper()
	out := []string{}
	for k, raw := range after {
		if _, ok := before[k]; ok {
			continue
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			t.Fatal(err)
		}
		delete(e, "id")
		delete(e, "at")
		if d, ok := e["details"].(map[string]any); ok {
			delete(d, "run_id")
		}
		b, _ := json.Marshal(e)
		out = append(out, strings.SplitN(k, " ", 2)[0]+" "+string(b))
	}
	slices.Sort(out)
	return out
}

// views reads every view the split must keep (the audit log apart:
// audit).
func (w *auditorWorld) views() splitViews {
	w.t.Helper()
	out := splitViews{}
	get := func(c, path string) {
		w.t.Helper()
		status, body := w.fetch(w.creds[c], path)
		out[c+" "+path] = fmt.Sprintf("%d %s", status, body)
	}
	readers := []string{"a", "k", "x", "auda"}
	for _, c := range readers {
		for _, q := range []string{"", "q=Kuendigungsfrist", "q=Projektplan", "q=Rechnung", "gone=1", "has=attachment",
			"account=a/second", "account=k/kb"} {
			get(c, "/api/messages?"+q)
		}
		for _, name := range []string{"V", "T1", "T2", "X", "M", "Old", "O2"} {
			get(c, "/api/messages/"+w.ids[name])
			get(c, "/api/messages/"+w.ids[name]+"/conversation")
		}
		get(c, "/api/accounts")
	}
	for _, c := range []string{"a", "k"} {
		get(c, "/api/status")
	}
	for _, p := range []string{"/api/retention/rules", "/api/users", "/api/groups"} {
		get("x", p)
	}
	// The retention preview: a deletion run, reviewed and cancelled. It
	// matches the filter hold (matchedAt, the time of that, is left out
	// of the holds' view).
	status, body := w.send(w.creds["x"], "POST", "/api/retention/runs")
	var run deletionRunJSON
	if status != http.StatusCreated || json.Unmarshal(body, &run) != nil {
		w.t.Fatalf("retention run: %d %s", status, body)
	}
	var review struct {
		Groups     []deletionGroupJSON     `json:"groups"`
		Candidates []deletionCandidateJSON `json:"candidates"`
	}
	w.fetchJSON(w.creds["x"], fmt.Sprintf("/api/retention/runs/%d", run.ID), &review)
	reviewGroups := []string{}
	for _, g := range review.Groups {
		b, _ := json.Marshal(g)
		reviewGroups = append(reviewGroups, string(b))
	}
	slices.Sort(reviewGroups)
	hashes := []string{}
	for _, c := range review.Candidates {
		if !slices.Contains(hashes, c.SHA256) {
			hashes = append(hashes, c.SHA256)
		}
	}
	slices.Sort(hashes)
	out["retention preview"] = fmt.Sprintf("groups %v, messages %v", reviewGroups, hashes)
	if status, body := w.send(w.creds["x"], "POST", fmt.Sprintf("/api/retention/runs/%d/cancel", run.ID)); status != http.StatusNoContent {
		w.t.Fatalf("cancel: %d %s", status, body)
	}
	for _, c := range []string{"a", "k", "x"} {
		get(c, "/api/legal-holds")
		out[c+" /api/legal-holds"] = matchedAt.ReplaceAllString(out[c+" /api/legal-holds"], `"matchedAt":"…"`)
	}
	return out
}

var (
	matchedAt      = regexp.MustCompile(`"matchedAt":"[^"]*"`)
	previewFigures = regexp.MustCompile(`"bytes":(\d+),"candidates":(\d+)`)
)

// extraction is, per location of a message with an attachment, the
// extraction state and the attachment texts of the row it is on, and
// whether a job extracts it.
func (w *auditorWorld) extraction() []string {
	w.t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, w.dbURL)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	rows, err := conn.Query(ctx, `
		SELECT format('%s/%s/%s %s: state %s, texts %s, job %s, ok %s', a.name, f.name, l.uid, left(l.message_sha256, 8),
		       coalesce((SELECT s.version::text FROM attachment_index_state s WHERE s.store_id = l.store_id AND s.message_sha256 = l.message_sha256), 'none'),
		       coalesce((SELECT string_agg(t.part_index || ':' || t.filename || ':' || t.status || ':' || coalesce(t.body_text, ''), ',' ORDER BY t.part_index)
		                 FROM attachment_texts t WHERE t.store_id = l.store_id AND t.message_sha256 = l.message_sha256), ''),
		       coalesce((SELECT j.state FROM jobs j WHERE j.kind = 'attachment_text' AND j.store_id = l.store_id AND j.message_sha256 = l.message_sha256), 'none'),
		       l.attachment_text_ok)
		FROM message_locations l
		JOIN folders f ON f.id = l.folder_id
		JOIN accounts a ON a.id = f.account_id
		JOIN messages m ON m.store_id = l.store_id AND m.sha256 = l.message_sha256
		WHERE m.has_attachment
		ORDER BY 1`)
	if err != nil {
		w.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// runSplit runs the split's jobs until nothing is due.
func (w *auditorWorld) runSplit() {
	w.t.Helper()
	w.sql(`UPDATE jobs SET run_after = now() WHERE kind IN ('store_split', 'store_separate') AND state = 'queued'`)
	reg := &jobs.Registry{}
	sp := &archive.StoreSplitter{Store: w.st, Blobs: w.blobs, Logger: slog.New(slog.DiscardHandler)}
	if err := sp.Register(reg); err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Limit(w.t))
	defer cancel()
	if err := (&jobs.Pool{Store: w.st, Kinds: reg, Workers: 1, Logger: slog.New(slog.DiscardHandler), UntilIdle: true}).Run(ctx); err != nil {
		w.t.Fatal(err)
	}
	var state string
	w.queryRow(&state, `SELECT state FROM jobs WHERE kind = 'store_split'`)
	if state != "done" {
		w.t.Fatalf("split job: %s", state)
	}
}

// TestSplitKeepsViews (#43, Done-when: the split keeps every group's view
// unchanged): an archive as an upgrade from 1.8.0 leaves it, with rows
// that several accounts' stores share (newSplitWorld). The split gives
// every further holder a copy; before and after it, every user (a, k),
// the admin (x) and the auditor (auda, through a's grant) see the same:
// the message list with counts and search (body, subject and an
// attachment's text), gone mail, each message with its locations, flags
// and attachments, each conversation, the accounts with their folders,
// the own status, the rules and holds, and the retention preview with
// the holds' effect (the review's counts per account and folder, and the
// messages it names). The audit log keeps every entry; the split adds
// only storage.split entries. The extraction state per location is the
// same, except that a copy of a message whose extraction was pending gets
// a job of its own (M and X: kb's copies); V's copies carry its text and
// state, so no job. After the split a save of k (V into another folder, a
// new message) and of a (T1 again) leaves nothing shared.
//
// Counter-proofs (each in the code under test, the test fails):
// CopyAttachmentTexts copies nothing (AND false), at "views changed" (k's
// search for Kuendigungsfrist); CopyAttachmentState copies nothing, at
// "extraction" (kb's copy of V gets a job); InsertSplitCopy writes
// body_text NULL, at "views changed" (search for Projektplan); it writes
// thread_id NULL, at "views changed" (conversation); copyDependants
// queues no job for a pending extraction, at "extraction".
func TestSplitKeepsViews(t *testing.T) {
	w := newSplitWorld(t)
	audit0 := w.audit()
	before := w.views()
	audit1 := w.audit()
	extractionBefore := w.extraction()
	w.runSplit()
	audit2 := w.audit()
	if got := splitSharing(t, w.st); len(got) != 0 {
		t.Fatalf("still shared after the split: %v", got)
	}
	var copies int
	w.queryRow(&copies, `SELECT count(*) FROM messages WHERE split_from_seq IS NOT NULL`)
	if copies == 0 {
		t.Fatal("the split made no copy")
	}
	after := w.views()
	audit3 := w.audit()

	// Old was kept for a/info only because kb, in group B under a hold,
	// held the same row; after the split each group's copy follows its own
	// rules and holds (#35, plan section 4: per copy), so a/info's Old is
	// due. Every other part of the preview is unchanged.
	oldEntry := fmt.Sprintf(`{"owner":"a","account":"info","folder":"INBOX","group":{"id":%d,"name":"Default"},"year":2022,"messages":1}`, w.def.ID)
	wantAfter := splitViews{}
	for k, v := range before {
		wantAfter[k] = v
	}
	wantAfter["retention preview"] = previewWith(t, before["retention preview"], oldEntry, w.ids["Old"])
	for k, want := range wantAfter {
		if got := after[k]; got != want {
			t.Errorf("views changed: %s\nbefore %s\nafter  %s\nwant   %s", k, before[k], got, want)
		}
	}
	if len(after) != len(before) {
		t.Errorf("views: %d after, %d before", len(after), len(before))
	}

	// The audit log keeps every entry; the split adds storage.split
	// entries only, and the same reads write the same entries before and
	// after it.
	for k, b := range audit0 {
		if a := audit3[k]; a != b {
			t.Errorf("audit entry %s changed:\nbefore %s\nafter  %s", k, b, a)
		}
	}
	splitEntries := newAudit(t, audit1, audit2)
	if len(splitEntries) == 0 {
		t.Error("no storage.split entry")
	}
	for _, e := range splitEntries {
		if !strings.Contains(e, `"action":"storage.split"`) {
			t.Errorf("entry of the split: %s", e)
		}
	}
	// The retention preview's entry names its figures: one message more
	// (Old, above), with its bytes.
	r1, r2 := newAudit(t, audit0, audit1), newAudit(t, audit2, audit3)
	var oldSize int64
	w.queryRow(&oldSize, `SELECT size FROM messages WHERE sha256 = $1 LIMIT 1`, w.ids["Old"])
	for i, e := range r1 {
		if strings.Contains(e, `"action":"retention.preview"`) {
			r1[i] = previewFigures.ReplaceAllStringFunc(e, func(f string) string {
				m := previewFigures.FindStringSubmatch(f)
				b, _ := strconv.ParseInt(m[1], 10, 64)
				c, _ := strconv.Atoi(m[2])
				return fmt.Sprintf(`"bytes":%d,"candidates":%d`, b+oldSize, c+1)
			})
		}
	}
	if !slices.Equal(r1, r2) {
		var only1, only2 []string
		for _, e := range r1 {
			if !slices.Contains(r2, e) {
				only1 = append(only1, e)
			}
		}
		for _, e := range r2 {
			if !slices.Contains(r1, e) {
				only2 = append(only2, e)
			}
		}
		t.Errorf("the reads' entries differ (%d, %d):\nbefore only %q\nafter only  %q", len(r1), len(r2), only1, only2)
	}

	// Extraction: equal per location, except that the copies of messages
	// whose extraction was pending (M, X) get a job of their own.
	extractionAfter := w.extraction()
	var wantExtraction []string
	for _, l := range extractionBefore {
		for _, name := range []string{"M", "X"} {
			if strings.HasPrefix(l, "kb/INBOX/") && strings.Contains(l, " "+w.ids[name][:8]+":") {
				l = strings.Replace(l, "job none", "job queued", 1)
				l = strings.Replace(l, "job failed", "job queued", 1)
			}
		}
		wantExtraction = append(wantExtraction, l)
	}
	if !slices.Equal(extractionAfter, wantExtraction) {
		t.Errorf("extraction:\nbefore %q\nafter  %q\nwant   %q", extractionBefore, extractionAfter, wantExtraction)
	}

	// Write paths after the split share nothing.
	w.put("k/kb", "Archive", "V again", splitMail("v", "Wartungsvertrag", "Tue, 6 Oct 2026 10:00:00 +0000", "Anbei der Wartungsvertrag.", "Vertrag.pdf"))
	w.put("k/kb", "Archive", "N", mail("n", "Neu", "Mon, 12 Oct 2026 10:00:00 +0000", "neue Mail"))
	w.put("a/info", "Archive", "T1 again", mail("t1", "Projekt Kick-off", "Wed, 7 Oct 2026 10:00:00 +0000", "Der Projektplan fuer das Quartal."))
	if got := splitSharing(t, w.st); len(got) != 0 {
		t.Fatalf("shared after saves following the split: %v", got)
	}
	var mismatch int
	w.queryRow(&mismatch, `
		WITH agg AS (
		    SELECT a.store_id, l.message_sha256 AS sha256, l.store_id AS row_store_id, count(*)::int AS n
		    FROM message_locations l JOIN folders f ON f.id = l.folder_id JOIN accounts a ON a.id = f.account_id
		    WHERE l.store_id <> a.store_id
		    GROUP BY 1, 2, 3)
		SELECT count(*) FROM store_holdings h FULL JOIN agg g USING (store_id, sha256, row_store_id)
		WHERE h.locations IS DISTINCT FROM g.n`)
	if mismatch != 0 {
		t.Fatalf("holdings differ from the locations in %d rows", mismatch)
	}
}

// previewWith is a "retention preview" view with one more review group
// (JSON) and message.
func previewWith(t *testing.T, view, group, sha string) string {
	t.Helper()
	g, m, ok := strings.Cut(strings.TrimPrefix(view, "groups "), ", messages ")
	if !ok {
		t.Fatalf("preview %q", view)
	}
	groups := strings.Fields(strings.Trim(g, "[]"))
	shas := strings.Fields(strings.Trim(m, "[]"))
	groups = append(groups, group)
	shas = append(shas, sha)
	slices.Sort(groups)
	slices.Sort(shas)
	return fmt.Sprintf("groups %v, messages %v", groups, shas)
}
