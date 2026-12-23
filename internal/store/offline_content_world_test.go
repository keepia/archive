package store_test

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/pklnx/archivum/internal/store"
)

// The texts and envelopes of the test client (#245, part 4). It follows the
// rules of docs/reference/api.md: a text per message and tag, an envelope
// per location and value, fetched when missing and dropped when no
// location names them.

type textKey struct{ sha, tag string }

type offlineContents struct {
	texts     map[textKey]store.OfflineText
	envelopes map[int64]store.OfflineEnvelope
	// Records fetched since the test last set them to 0.
	fetchedTexts, fetchedEnvelopes int
}

func newOfflineContents() offlineContents {
	return offlineContents{texts: map[textKey]store.OfflineText{}, envelopes: map[int64]store.OfflineEnvelope{}}
}

// wanted are the text keys the locations name, each with one location.
func (c *offlineClient) wanted() map[textKey]int64 {
	out := map[textKey]int64{}
	for id, l := range c.locs {
		k := textKey{l.SHA256, l.Text}
		if at, ok := out[k]; !ok || id < at {
			out[k] = id
		}
	}
	return out
}

// tidy drops what no location names any more.
func (c *offlineClient) tidy() {
	want := c.wanted()
	maps.DeleteFunc(c.texts, func(k textKey, _ store.OfflineText) bool { _, ok := want[k]; return !ok })
	maps.DeleteFunc(c.envelopes, func(id int64, e store.OfflineEnvelope) bool {
		return c.locs[id].SHA256 != e.SHA256 || c.locs[id].Envelope != e.Value
	})
}

// needs are the locations to ask for.
func (c *offlineClient) needs() store.OfflineIDs {
	var ids store.OfflineIDs
	for k, id := range c.wanted() {
		if _, ok := c.texts[k]; !ok {
			ids.Texts = append(ids.Texts, id)
		}
	}
	for id, l := range c.locs {
		if _, ok := c.envelopes[id]; !ok && l.Envelope != "" {
			ids.Envelopes = append(ids.Envelopes, id)
		}
	}
	slices.Sort(ids.Texts)
	slices.Sort(ids.Envelopes)
	return ids
}

// keep takes the records that are of the client's present entries. The
// others belong to a state the feed has still to bring.
func (c *offlineClient) keep(got *store.OfflineContent) {
	for _, t := range got.Texts {
		if l, ok := c.locs[t.Location]; ok && l.SHA256 == t.SHA256 && l.Text == t.Tag {
			c.fetchedTexts++
			c.texts[textKey{t.SHA256, t.Tag}] = anyLocation(t)
		}
	}
	for _, e := range got.Envelopes {
		if l, ok := c.locs[e.Location]; ok && l.SHA256 == e.SHA256 && l.Envelope == e.Value {
			c.fetchedEnvelopes++
			c.envelopes[e.Location] = e
		}
	}
}

// anyLocation is a text without the location it was asked for by.
func anyLocation(t store.OfflineText) store.OfflineText {
	t.Location, t.AccountID = 0, 0
	return t
}

func (c *offlineClient) fill() {
	c.w.t.Helper()
	c.tidy()
	if ids := c.needs(); len(ids.Texts)+len(ids.Envelopes) > 0 {
		c.keep(c.fetch(ids, 1<<30))
	}
}

func (c *offlineClient) fetch(ids store.OfflineIDs, maxBytes int64) *store.OfflineContent {
	c.w.t.Helper()
	got, err := c.w.st.OfflineContent(c.w.ctx, c.user, c.device, ids, maxBytes)
	c.w.must(err)
	return got
}

// checkContents compares the texts and envelopes with a fresh fetch of
// those of every location, and that with the database: nothing missing,
// nothing left over. The text of a truncated attachment is left out: where
// it is cut can differ under one tag.
func (c *offlineClient) checkContents() {
	c.w.t.Helper()
	w := c.w
	var all store.OfflineIDs
	for id, l := range c.locs {
		all.Texts = append(all.Texts, id)
		if l.Envelope != "" {
			all.Envelopes = append(all.Envelopes, id)
		}
	}
	fresh := c.fetch(all, 1<<30)
	if len(fresh.Texts) != len(all.Texts) || len(fresh.Envelopes) != len(all.Envelopes) || !reflect.DeepEqual(fresh.NotAvailable, store.OfflineIDs{}) {
		w.t.Fatalf("a fresh fetch of %v: %d texts, %d envelopes, not available %v", all, len(fresh.Texts), len(fresh.Envelopes), fresh.NotAvailable)
	}
	texts := map[textKey]bool{}
	for _, t := range fresh.Texts {
		k := textKey{t.SHA256, t.Tag}
		texts[k] = true
		if got, want := whole(c.texts[k]), whole(anyLocation(t)); !reflect.DeepEqual(got, want) {
			w.t.Fatalf("location %d: the copy has the text %+v, a fresh fetch %+v", t.Location, got, want)
		}
		w.checkText(t)
	}
	if len(texts) != len(c.texts) {
		w.t.Fatalf("the copy has %d texts, a fresh fetch %d", len(c.texts), len(texts))
	}
	for _, e := range fresh.Envelopes {
		if !reflect.DeepEqual(c.envelopes[e.Location], e) {
			w.t.Fatalf("location %d: the copy has the envelope %+v, a fresh fetch %+v", e.Location, c.envelopes[e.Location], e)
		}
		if got, want := strings.Join(e.RcptTo, "\n"), w.str(`SELECT coalesce((SELECT rcpt_text FROM envelopes WHERE location_id = $1), $2)`,
			e.Location, strings.Join(e.RcptTo, "\n")); got != want || len(e.RcptTo) == 0 {
			w.t.Fatalf("location %d: recipients %q, the database has %q", e.Location, got, want)
		}
	}
	if len(fresh.Envelopes) != len(c.envelopes) {
		w.t.Fatalf("the copy has %d envelopes, a fresh fetch %d", len(c.envelopes), len(fresh.Envelopes))
	}
}

func whole(t store.OfflineText) store.OfflineText {
	t.Attachments = slices.Clone(t.Attachments)
	for i := range t.Attachments {
		if t.Attachments[i].Status == "truncated" {
			t.Attachments[i].Text = ""
		}
	}
	return t
}

// checkText compares a text with the columns of its location's copy; the
// content of a sealed one with what the tests stored (offlineMeta).
func (w *offlineWorld) checkText(t store.OfflineText) {
	w.t.Helper()
	var sealed bool
	var subject, body string
	w.must(w.c.QueryRow(w.ctx, `SELECT m.crypt_version <> 0, coalesce(m.subject, ''), coalesce(m.body_text, '')
		FROM message_locations l JOIN messages m ON m.store_id = l.store_id AND m.sha256 = l.message_sha256 WHERE l.id = $1`,
		t.Location).Scan(&sealed, &subject, &body))
	var n int
	if _, err := fmt.Sscanf(t.SHA256, "0f%x", &n); err != nil && sealed {
		w.t.Fatal(err)
	} else if m := offlineMeta(n); err == nil && (sealed || subject == m.Subject) {
		subject, body = m.Subject, m.BodyText
		thread := m.ThreadID
		if thread == "" {
			thread = m.SHA256
		}
		if t.Thread != thread || t.MessageID != m.MessageID || t.InReplyTo != m.InReplyTo || !slices.Equal(t.References, m.ReferenceIDs) ||
			t.From != m.From || t.To != m.To || t.Cc != m.Cc || !slices.Equal(t.AttachmentNames, m.AttachmentNames) || t.HasAttachment != m.HasAttachment || t.Size != m.Size {
			w.t.Fatalf("location %d: %+v, stored was %+v", t.Location, t, m)
		}
	}
	if t.Subject != subject || t.Body != body {
		w.t.Fatalf("location %d: subject %q and body %q, want %q and %q", t.Location, t.Subject, t.Body, subject, body)
	}
	var shown string
	for _, a := range t.Attachments {
		shown += strconv.Itoa(a.Part) + a.Status + ","
	}
	if want := w.str(`SELECT concat_ws(' ', m.index_version, extract(epoch FROM m.sort_at)::numeric(20,6),
			(SELECT string_agg(a.part_index || a.status || ',', '' ORDER BY a.part_index) FROM attachment_texts a
			 WHERE l.attachment_text_ok AND a.store_id = l.store_id AND a.message_sha256 = l.message_sha256))
		FROM message_locations l JOIN messages m ON m.store_id = l.store_id AND m.sha256 = l.message_sha256 WHERE l.id = $1`, t.Location); want != strings.TrimSpace(strconv.Itoa(t.IndexVersion)+" "+
		strconv.FormatFloat(float64(t.SortAt.UnixMicro())/1e6, 'f', 6, 64)+" "+shown) {
		w.t.Fatalf("location %d: index version %d, sort date %v, attachments %q; the database has %q", t.Location, t.IndexVersion, t.SortAt, shown, want)
	}
}
