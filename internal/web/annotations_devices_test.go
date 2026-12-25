package web

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/auth"
	"github.com/pklnx/archivum/internal/store"
)

// Two devices of one user, offline and online (pklnx/archivum#269, part 4):
// noteDevice follows the rules that "Tags and notes" in
// docs/reference/api.md sets for a client, over HTTP.

// noteDraft is an edit of a note on a device. Its text has two parts when it
// was joined with another device's: the other and the own one, kept apart
// until the user opened the joined text.
type noteDraft struct {
	own    string // in the server's form
	other  string
	joined int    // how often it was joined: which other text it has; 0 none
	base   string // the noteVersion it is sent with, "" for null
	from   string // the noteVersion the user's edit started from
	// after: it waits for the answer to that one, whose text the user edited;
	// base, and from if the user had all of that text on the screen, come
	// with the answer.
	after      *noteDraft
	fromAnswer bool
	saved      bool   // the server has it, as version
	version    string // of the answer
	waiting    bool   // not sent yet
}

// asBlock reports whether b stands in a as a whole block.
func asBlock(a, b string) bool { return strings.Contains("\n\n"+a+"\n\n", "\n\n"+b+"\n\n") }

func (d *noteDraft) text() string {
	switch {
	case d.joined == 0:
		return d.own
	case d.own == "" || asBlock(d.other, d.own):
		return d.other
	}
	return d.other + "\n\n" + d.own
}

// noteEditor is an open editor: the draft it was opened on, and what of it
// stood on the screen.
type noteEditor struct {
	d      *noteDraft
	joined int
	shown  string
}

type markedNote struct {
	text, from string
	limits     []string
}

// noteDevice is what a device keeps about one message.
type noteDevice struct {
	name  string
	saved *annotationJSON // the server's state as last seen, nil for none
	// The changes that wait, and those of the request on its way.
	note, noteSent *noteDraft
	tags, tagsSent map[string]bool // on or off
	request        *annotationChangeJSON
	// What a limit refused, for the user to decide.
	marked     []markedNote
	markedTags []string
	dropped    bool // told the user that a change was dropped
}

func newNoteDevice(name string) *noteDevice {
	return &noteDevice{name: name, tags: map[string]bool{}, tagsSent: map[string]bool{}}
}

func str(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (d *noteDevice) savedNote() (text, version string) {
	if d.saved == nil {
		return "", ""
	}
	return str(d.saved.Note), str(d.saved.NoteVersion)
}

// open shows the note as it is on the device now.
func (d *noteDevice) open() *noteEditor {
	draft := d.note
	if draft == nil {
		draft = d.noteSent
	}
	if draft == nil {
		text, version := d.savedNote()
		draft = &noteDraft{own: text, saved: true, version: version}
	}
	return &noteEditor{d: draft, joined: draft.joined, shown: draft.text()}
}

func clientForm(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s))
}

// save is the user's edit of the note in e, which stays open.
func (d *noteDevice) save(e *noteEditor, text string) {
	text = clientForm(text)
	if text == e.shown {
		return
	}
	was := e.d
	n := &noteDraft{own: text, waiting: true}
	unseen := was.joined != 0 && was.joined != e.joined
	if unseen {
		n.other, n.joined, n.from = was.other, 1, was.from
	}
	switch {
	case was.waiting:
		n.base, n.after = was.base, was.after
		if n.after != nil {
			n.fromAnswer = !unseen
		} else if !unseen {
			n.from = was.base
		}
	case was == d.noteSent:
		n.after, n.fromAnswer = was, !unseen
	case was.saved:
		n.base = was.version
		if !unseen {
			n.from = was.version
		}
	default: // given up or marked: an older text
		n.other, n.joined, n.base, n.from = "", 0, was.from, was.from
	}
	d.note = n
	e.d, e.joined, e.shown = n, 0, text
}

func (d *noteDevice) tag(name string, on bool) { d.tags[name] = on }

// tryAgain sends a marked text again, with the base its edit started from.
func (d *noteDevice) tryAgain(text string) {
	m := d.marked[0]
	d.marked = d.marked[1:]
	d.note = &noteDraft{own: clientForm(text), base: m.from, from: m.from, waiting: true}
}

// waits reports whether the device has something to send.
func (d *noteDevice) waits() bool { return d.request != nil || d.note != nil || len(d.tags) > 0 }

// send returns the request on its way, which stays as it is until it is
// answered, or makes one of all that waits.
func (d *noteDevice) send(sha string) annotationChangeJSON {
	if d.request != nil {
		return *d.request
	}
	c := annotationChangeJSON{SHA256: sha}
	for _, t := range slices.Sorted(maps.Keys(d.tags)) {
		if d.tags[t] {
			c.AddTags = append(c.AddTags, t)
		} else {
			c.RemoveTags = append(c.RemoveTags, t)
		}
	}
	d.tagsSent, d.tags = d.tags, map[string]bool{}
	if n := d.note; n != nil {
		var base *string
		if n.base != "" {
			base = &n.base
		}
		c.Note = noteOf(n.text(), base)
		n.waiting = false
		d.noteSent, d.note = n, nil
	}
	d.request = &c
	return c
}

// answered takes the server's answer to the request.
func (d *noteDevice) answered(r annotationResultJSON) {
	n, next, tags := d.noteSent, d.note, d.tagsSent
	d.request, d.noteSent, d.tagsSent = nil, nil, map[string]bool{}
	if r.Result == store.AnnotationNotFound {
		*d = *newNoteDevice(d.name)
		d.dropped = true
		return
	}
	d.saved = r.Current
	for _, t := range r.TagsNotAdded {
		if _, newer := d.tags[t]; tags[t] && !newer {
			d.markedTags = append(d.markedTags, t)
		}
	}
	if n == nil {
		return
	}
	present, version := d.savedNote()
	if next != nil {
		if next.after != n {
			panic("an edit that waits for another request")
		}
		next.after = nil
	}
	settle := func(base string) {
		next.base = base
		if next.fromAnswer {
			next.from, next.fromAnswer = base, false
		}
	}
	switch r.Note {
	case store.NoteOK:
		n.saved, n.version = true, version
		if next != nil {
			settle(version)
		}
	case store.NoteLimit:
		if next != nil {
			settle(n.base)
		} else {
			d.mark(n, r.Limits)
		}
	case store.NoteConflict:
		if next != nil {
			settle(n.base)
			n = next
		}
		d.note = nil
		switch {
		case n.own == "", asBlock(present, n.own):
			n.waiting = false // the device takes the server's text
		case present == "":
			n.other, n.joined, n.base = "", 0, ""
			n.waiting, d.note = true, n
		default:
			n.other, n.joined, n.base = present, n.joined+1, version
			if len(n.text()) > store.MaxNoteBytes {
				d.mark(n, []string{store.LimitNoteSize})
				break
			}
			n.waiting, d.note = true, n
		}
	}
}

// mark keeps the user's own text beside the server's note.
func (d *noteDevice) mark(n *noteDraft, limits []string) {
	d.marked = append(d.marked, markedNote{n.own, n.from, limits})
	n.waiting = false
}

// read takes what the server has now. No waiting change is touched.
func (d *noteDevice) read(now *annotationJSON) { d.saved = now }

// shownTags are the server's tags with the changes that wait.
func (d *noteDevice) shownTags() []string {
	on := map[string]bool{}
	if d.saved != nil {
		for _, t := range d.saved.Tags {
			on[t] = true
		}
	}
	maps.Copy(on, d.tagsSent)
	maps.Copy(on, d.tags)
	maps.DeleteFunc(on, func(_ string, v bool) bool { return !v })
	return slices.Sorted(maps.Keys(on))
}

// noteFeed is a device's place in the feed, and the value of annotation it
// has for each message.
type noteFeed struct {
	w       *offlineWorld
	token   string
	cursor  string
	values  map[string]string // by hash; "" for null
	resyncs int
}

// sync follows the feed to its end, and starts again where it must.
func (f *noteFeed) sync() {
	f.w.t.Helper()
	f.w.settled()
	take := func(list []json.RawMessage) {
		for _, raw := range list {
			var l offlineLocationJSON
			f.w.must(json.Unmarshal(raw, &l))
			if l.SHA256 == "" {
				continue // removed
			}
			v := ""
			if l.Annotation != nil {
				v = str(*l.Annotation)
			}
			f.values[l.SHA256] = v
		}
	}
	for range 10_000 {
		first := f.cursor == ""
		if first {
			f.resyncs++
			f.values = map[string]string{}
		}
		var p offlinePage
		st, body := f.w.get(f.token, changesPath(f.cursor), &p)
		if st == http.StatusGone {
			f.cursor = ""
			continue
		}
		if st != 200 {
			f.w.t.Fatalf("the feed: %d %s", st, body)
		}
		take(p.Changes)
		if first {
			for _, a := range p.Accounts {
				for after := ""; ; {
					var q offlinePage
					if st, body := f.w.get(f.token, walkPath(a.ID, after), &q); st != 200 {
						f.w.t.Fatalf("the walk: %d %s", st, body)
					}
					take(q.Locations)
					if q.After == nil {
						break
					}
					after = *q.After
				}
			}
		}
		if f.cursor = p.Cursor; !p.More {
			return
		}
	}
	f.w.t.Fatal("the feed does not end")
}

// noteWorld is alice's archive with a first and a second device. The rates
// of the routes have a test of their own.
type noteWorld struct {
	*offlineWorld
	feeds [2]*noteFeed
}

func newNoteWorld(t *testing.T, messages int) *noteWorld {
	t.Helper()
	w := newOfflineWorld(t)
	inbox := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	w.save(inbox, 1)
	if messages > 1 {
		w.sql(`INSERT INTO messages (sha256, store_id, size, stored_path, index_version)
			SELECT '0f' || lpad(to_hex(i), 62, '0'), store_id, 1, 'p' || i, index_version FROM messages, generate_series(2, $1::int) i`, messages)
		w.sql(`INSERT INTO message_locations (message_sha256, store_id, folder_id, uidvalidity, uid)
			SELECT m.sha256, m.store_id, $1, 1, 1000 + row_number() OVER () FROM messages m WHERE m.sha256 <> $2`, inbox.ID, annotationSHA(1))
	}
	w.server.annotationRate, w.server.annotationDay = auth.NewRate(1<<30, time.Hour), auth.NewRate(1<<30, time.Hour)
	w.server.apiKeyRate = auth.NewRate(1<<30, time.Hour)
	out := &noteWorld{offlineWorld: w}
	for i := range out.feeds {
		out.feeds[i] = &noteFeed{w: w, token: w.annotated().access}
	}
	return out
}

// noteRun is one message and the two devices, with one request at a time.
type noteRun struct {
	*noteWorld
	sha string
	dev [2]*noteDevice
}

func (w *noteWorld) run(n int) *noteRun {
	return &noteRun{w, annotationSHA(n), [2]*noteDevice{newNoteDevice("A"), newNoteDevice("B")}}
}

// post sends the device's request and returns the answer, which the device
// does not have yet.
func (r *noteRun) post(i int) annotationResultJSON {
	r.t.Helper()
	return r.change(r.feeds[i].token, r.dev[i].send(r.sha))[0]
}

// exchange sends what waits until nothing does.
func (r *noteRun) exchange(i int) {
	r.t.Helper()
	for range 10 {
		if !r.dev[i].waits() {
			return
		}
		r.dev[i].answered(r.post(i))
	}
	r.t.Fatalf("device %s does not come to an end", r.dev[i].name)
}

// read follows the feed, and fetches the entry when its value is another.
func (r *noteRun) read(i int) {
	r.t.Helper()
	r.feeds[i].sync()
	value, ok := r.feeds[i].values[r.sha]
	switch d := r.dev[i]; {
	case !ok || value == "":
		d.read(nil)
	case d.saved == nil || d.saved.Version != value:
		got := r.annotations(r.feeds[i].token, "", r.sha).Annotations
		if len(got) != 1 || got[0].Version != value {
			r.t.Fatalf("the feed has %s, the entry is %+v", value, got)
		}
		d.read(&got[0])
	}
}

// ends sends and reads on both devices and compares: both have the state of
// the server, with this note and these tags, and nothing waits.
func (r *noteRun) ends(note string, tags ...string) {
	r.t.Helper()
	r.exchange(0)
	r.exchange(1)
	r.read(0)
	r.read(1)
	for _, d := range r.dev {
		text, _ := d.savedNote()
		if text != note || !slices.Equal(d.shownTags(), tags) || d.waits() {
			r.t.Errorf("device %s ends with note %q and tags %v, want %q and %v", d.name, text, d.shownTags(), note, tags)
		}
	}
	if a, b := toJSON(r.dev[0].saved), toJSON(r.dev[1].saved); a != b {
		r.t.Errorf("the devices end with\n%s\n%s", a, b)
	}
}

// types is an edit in the note opened now.
func (r *noteRun) types(i int, text string) *noteEditor {
	e := r.dev[i].open()
	r.dev[i].save(e, text)
	return e
}

// TestTwoDevicesNamed: the examples of the rules, word for word, over the
// feed and the routes. Counter-proofs in noteDevice: take the base of the
// answer and the edit alone always; forget the two parts when the answer
// comes; compare and join the text as it was typed; send a marked text with
// the base of the joined one; take a text that stands in the other as part
// of a sentence for a block; drop what a limit refuses; change a request on
// its way.
func TestTwoDevicesNamed(t *testing.T) {
	const eva, own, anna = "sent to Eva", "not paid yet", "call Anna"
	w := newNoteWorld(t, 40)
	n := 0
	named := func(name string, fn func(t *testing.T, r *noteRun)) {
		n++
		r := w.run(n)
		t.Run(name, func(t *testing.T) {
			defer func(was *testing.T) { w.t = was }(w.t)
			w.t = t
			fn(t, r)
		})
	}
	// joined: B's text is there, and A, whose own text conflicted, has the
	// joined one ready to send, with the editor of its own text open.
	joined := func(r *noteRun) *noteEditor {
		r.types(1, eva)
		r.exchange(1)
		e := r.types(0, own)
		r.dev[0].answered(r.post(0))
		if d := r.dev[0].note; d == nil || d.text() != eva+"\n\n"+own {
			r.t.Fatalf("joined %+v", d)
		}
		return e
	}
	for _, c := range []struct{ what, edit, want string }{
		{"edit", anna, eva + "\n\n" + anna},
		{"empty edit", "", eva},
		{"edit that stands in the other part", eva, eva},
	} {
		named("own part, "+c.what+" before the joined text is sent", func(_ *testing.T, r *noteRun) {
			r.dev[0].save(joined(r), c.edit)
			r.ends(c.want)
		})
		named("own part, "+c.what+" during the request", func(_ *testing.T, r *noteRun) {
			e := joined(r)
			answer := r.post(0)
			r.dev[0].save(e, c.edit)
			r.dev[0].answered(answer)
			r.ends(c.want)
		})
		named("own part, "+c.what+" after a lost answer", func(_ *testing.T, r *noteRun) {
			e := joined(r)
			r.post(0)
			r.dev[0].save(e, c.edit)
			r.ends(c.want)
		})
		named("own part, "+c.what+" after ok", func(_ *testing.T, r *noteRun) {
			e := joined(r)
			r.dev[0].answered(r.post(0))
			r.dev[0].save(e, c.edit)
			r.ends(c.want)
		})
	}
	named("the joined text opened before it was sent", func(t *testing.T, r *noteRun) {
		joined(r)
		version := *r.dev[0].saved.NoteVersion
		r.types(0, anna)
		if c := r.dev[0].send(r.sha); *c.Note.Text != anna || str(c.Note.Base) != version {
			t.Errorf("sends %s", toJSON(c))
		}
		r.ends(anna)
	})
	named("the joined text opened after it was sent", func(_ *testing.T, r *noteRun) {
		joined(r)
		r.exchange(0)
		r.types(0, eva+", "+anna)
		r.ends(eva + ", " + anna)
	})
	named("a text sent and changed meanwhile", func(_ *testing.T, r *noteRun) {
		e := r.types(0, own)
		r.post(0)
		r.dev[0].save(e, anna)
		r.ends(anna)
	})
	for _, c := range []struct{ name, start, first, second, want string }{
		{"two texts", "", "not paid yet", "paid", "not paid yet\n\npaid"},
		{"a longer text", "Invoice open", "Invoice open, unpaid", "paid", "Invoice open, unpaid\n\npaid"},
		{"a block", "", "a\n\npaid", "paid", "a\n\npaid"},
		{"white space", "", "paid", "paid \r\n", "paid"},
		{"white space, a block", "", "a\n\npaid", "paid \r\n", "a\n\npaid"},
		{"line ends", "", "a\r\nb", " a\rb", "a\nb"},
		{"a text and a deletion", "old", "new", "", "new"},
		{"a deletion and a text", "old", "", "new", "new"},
		{"two deletions", "old", "", "", ""},
	} {
		named(c.name, func(_ *testing.T, r *noteRun) {
			if c.start != "" {
				r.types(0, c.start)
				r.exchange(0)
				r.read(1)
			}
			r.types(0, c.first)
			r.types(1, c.second)
			r.ends(c.want)
		})
	}
	named("the same tag on and off", func(_ *testing.T, r *noteRun) {
		r.dev[0].tag("a", true)
		r.exchange(0)
		r.read(1)
		r.dev[0].tag("a", false)
		r.dev[0].tag("b", true)
		r.dev[1].tag("a", true)
		r.dev[1].tag("b", false)
		r.ends("", "a") // B's came last
	})
	named("20 and 20 tags", func(t *testing.T, r *noteRun) {
		var want []string
		for i := range 20 {
			r.dev[0].tag(fmt.Sprintf("a%02d", i), true)
			r.dev[1].tag(fmt.Sprintf("b%02d", i), true)
			want = append(want, fmt.Sprintf("a%02d", i))
		}
		for i := range 12 {
			want = append(want, fmt.Sprintf("b%02d", i))
		}
		r.types(1, "note")
		r.ends("note", want...)
		if got := r.dev[1].markedTags; len(got) != 8 || got[0] != "b12" || got[7] != "b19" || r.dev[0].markedTags != nil {
			t.Errorf("marked tags %v and %v", r.dev[0].markedTags, got)
		}
	})
	named("two notes of 10 KiB", func(t *testing.T, r *noteRun) {
		a, b := strings.Repeat("a", 10<<10), strings.Repeat("b", 10<<10)
		r.types(0, a)
		r.types(1, b)
		r.ends(a)
		if m := r.dev[1].marked; len(m) != 1 || m[0].text != b || !slices.Equal(m[0].limits, []string{store.LimitNoteSize}) {
			t.Fatalf("marked %d texts", len(m))
		}
		// The user shortens it.
		r.dev[1].tryAgain(b[:100])
		r.ends(a + "\n\n" + b[:100])
	})
	named("a joined note over the total", func(t *testing.T, r *noteRun) {
		a, b := strings.Repeat("a", 1000), strings.Repeat("b", 1000)
		var used int64
		w.must(w.c.QueryRow(context.Background(), `SELECT coalesce(sum(size), 0) FROM message_annotations`).Scan(&used))
		w.sql(`INSERT INTO message_annotations (user_id, sha256, version, size, tags) VALUES ($1, $2, gen_random_uuid(), $3, '{x}')`,
			w.alice.ID, annotationSHA(9999), 32<<20-used-1500)
		r.types(0, a)
		r.types(1, b)
		r.ends(a)
		if m := r.dev[1].marked; len(m) != 1 || m[0].text != b || !slices.Equal(m[0].limits, []string{store.LimitTotalSize}) {
			t.Fatalf("marked %+v", m)
		}
		w.sql(`DELETE FROM message_annotations WHERE sha256 = $1`, annotationSHA(9999))
		r.dev[1].tryAgain(b)
		r.ends(a + "\n\n" + b)
	})
	named("an edit of the own part over the limit after ok, then shortened", func(t *testing.T, r *noteRun) {
		e := joined(r)
		answer := r.post(0)
		r.dev[0].save(e, strings.Repeat("x", 16<<10))
		r.dev[0].answered(answer)
		r.ends(eva + "\n\n" + own)
		if m := r.dev[0].marked; len(m) != 1 || !slices.Equal(m[0].limits, []string{store.LimitNoteSize}) {
			t.Fatalf("marked %d texts", len(m))
		}
		// The user never had the other part on the screen.
		r.dev[0].tryAgain(anna)
		r.ends(eva + "\n\n" + own + "\n\n" + anna)
	})
	named("a message that is gone", func(t *testing.T, r *noteRun) {
		r.types(0, own)
		r.exchange(0)
		r.read(1)
		r.types(1, anna)
		r.dev[1].tag("a", true)
		w.sql(`DELETE FROM message_locations WHERE message_sha256 = $1`, r.sha)
		r.exchange(1)
		if d := r.dev[1]; !d.dropped || d.waits() || d.saved != nil {
			t.Errorf("device B has %+v", d)
		}
	})
}

// TestTwoDevicesRestore: a cursor that is refused (410), after a new epoch
// and after a restore of the database, costs no waiting change: the device
// walks again, takes the server's values, and its changes follow the same
// rules. A change confirmed after the backup is gone, as the docs say.
// Counter-proof: drop what waits in noteFeed's new start.
func TestTwoDevicesRestore(t *testing.T) {
	w := newNoteWorld(t, 3)
	gone := func() { w.sql(`UPDATE offline_feed SET epoch = gen_random_uuid()`) }

	r := w.run(1)
	r.types(0, "one")
	r.exchange(0)
	r.read(0)
	r.read(1)
	r.types(1, "two")
	r.dev[1].tag("b", true)
	r.types(0, "three")
	r.exchange(0)
	gone()
	r.read(1) // before it sends: the walk, then the changes
	if got := w.feeds[1].resyncs; got != 2 {
		t.Errorf("%d first syncs, want 2", got)
	}
	r.ends("three\n\ntwo", "b")

	// The backup has "one"; "two" of A was confirmed after it. B's edit
	// started from "one", C's (another message) from a text of after it.
	r, s := w.run(2), w.run(3)
	for _, x := range []*noteRun{r, s} {
		x.types(0, "one")
		x.exchange(0)
		x.read(1)
	}
	w.sql(`CREATE TABLE backup AS SELECT * FROM message_annotations`)
	r.types(1, "of B")
	r.types(0, "two")
	r.exchange(0)
	s.types(0, "two")
	s.exchange(0)
	s.read(1)
	s.types(1, "two, and more")
	answer := s.post(1) // the server had it, and the device not the answer
	w.sql(`DELETE FROM message_annotations`)
	w.sql(`INSERT INTO message_annotations SELECT * FROM backup`)
	gone()
	if answer.Note != store.NoteOK {
		t.Fatalf("%+v", answer)
	}
	r.read(0)
	if got, _ := r.dev[0].savedNote(); got != "one" {
		t.Errorf("after the restore A has %q", got)
	}
	r.ends("of B")
	s.ends("one\n\ntwo, and more")
}

// noteCase is a run of TestTwoDevicesAllOrders.
type noteCase struct {
	start         bool // both know the note "start" with the tag x
	first, second int  // the changes of the device that sends first and of the other
	lost          int  // which request loses its answer, from 1; 0 none
	between       bool // the other device sends before the repeat
	readFirst     bool // the second device reads before it sends
	later         int  // the point of a later edit, from 1; 0 none
	who           int  // whose
	fresh         bool // in the note opened afresh, not in the open editor
	edit          int
}

// The changes at the start: the note, and a tag on or off.
var noteChanges = [2][]struct {
	note string // "-" leaves it
	x    int    // 1 on, -1 off
}{
	{{"start, and paid", 0}, {"", -1}, {"-", 1}, {"alpha", -1}},
	{{"paid", 0}, {"", 1}, {"-", -1}, {"beta\n\nstart, and paid", 1}},
}

var laterEdits = []string{"later", "", "paid"}

// noteOp is a request of a run, answered through its channel.
type noteOp struct {
	dev    int
	change *annotationChangeJSON // nil: a read
	sha    string
	result chan annotationResultJSON
	entry  chan *annotationJSON
}

// noteSim runs one case. It hands its requests to do, so that many runs
// share one.
type noteSim struct {
	noteCase
	sha      string
	dev      [2]*noteDevice
	editors  [2]*noteEditor
	do       func(noteOp)
	points   int
	requests int
	// alive are the texts a user typed and nobody replaced who had them on
	// the screen. arrived are the tag's changes as the server got them.
	alive   map[string]bool
	arrived []annotationChangeJSON
	problem string
}

func (s *noteSim) fail(format string, args ...any) {
	if s.problem == "" {
		s.problem = fmt.Sprintf(format, args...)
	}
}

func (s *noteSim) types(i int, fresh bool, text string) {
	if fresh || s.editors[i] == nil {
		s.editors[i] = s.dev[i].open()
	}
	e := s.editors[i]
	if text == e.shown {
		return
	}
	for t := range s.alive {
		if asBlock(e.shown, t) {
			delete(s.alive, t)
		}
	}
	if text != "" {
		s.alive[text] = true
	}
	s.dev[i].save(e, text)
}

// point is a moment at which the later edit can happen.
func (s *noteSim) point() {
	if s.points++; s.points == s.later {
		s.types(s.who, s.fresh, laterEdits[s.edit])
		s.dev[s.who].tag("x", s.edit == 0)
	}
}

func (s *noteSim) post(i int) annotationResultJSON {
	c := s.dev[i].send(s.sha)
	s.arrived = append(s.arrived, c)
	op := noteOp{dev: i, change: &c, sha: s.sha, result: make(chan annotationResultJSON, 1)}
	s.do(op)
	return <-op.result
}

func (s *noteSim) read(i int) {
	op := noteOp{dev: i, sha: s.sha, entry: make(chan *annotationJSON, 1)}
	s.do(op)
	d := s.dev[i]
	d.read(<-op.entry)
	for t, on := range d.tags {
		if slices.Contains(d.shownTags(), t) != on {
			s.fail("device %s shows %v, with %v waiting", d.name, d.shownTags(), d.tags)
		}
	}
}

func (s *noteSim) exchange(i int) {
	for range 12 {
		s.point()
		if !s.dev[i].waits() {
			return
		}
		s.requests++
		lost := s.requests == s.lost
		r := s.post(i)
		s.point()
		if lost {
			if s.between {
				s.exchange(1 - i)
			}
			r = s.post(i)
		}
		s.dev[i].answered(r)
	}
	s.fail("device %s does not come to an end", s.dev[i].name)
}

func (s *noteSim) play() {
	s.alive = map[string]bool{}
	s.dev = [2]*noteDevice{newNoteDevice("A"), newNoteDevice("B")}
	if s.start {
		s.types(0, true, "start")
		s.dev[0].tag("x", true)
		s.dev[0].answered(s.post(0))
	}
	s.read(0)
	s.read(1)
	for i, n := range []int{s.first, s.second} {
		s.editors[i] = s.dev[i].open()
		c := noteChanges[i][n]
		if c.note != "-" {
			s.types(i, false, c.note)
		}
		if c.x != 0 {
			s.dev[i].tag("x", c.x > 0)
		}
	}
	s.exchange(0)
	if s.readFirst {
		s.read(1)
	}
	s.exchange(1)
	s.read(1)
	s.exchange(0)
	s.read(0)
	s.exchange(1)
	for range 3 { // a later edit at the last points
		if s.dev[0].waits() || s.dev[1].waits() {
			s.exchange(0)
			s.exchange(1)
		}
	}
	s.read(0)
	s.read(1)
	s.check()
}

func (s *noteSim) check() {
	a, b := s.dev[0], s.dev[1]
	if a.waits() || b.waits() {
		s.fail("a change still waits")
	}
	if x, y := toJSON(a.saved), toJSON(b.saved); x != y {
		s.fail("the devices end with\n%s\n%s", x, y)
	}
	note, _ := a.savedNote()
	for t := range s.alive {
		if !asBlock(note, t) {
			s.fail("the text %q is not in the note %q", t, note)
		}
	}
	x := false
	for _, c := range s.arrived {
		x = (x || slices.Contains(c.AddTags, "x")) && !slices.Contains(c.RemoveTags, "x")
	}
	if got := slices.Contains(a.shownTags(), "x"); got != x {
		s.fail("the tag is %v, the last change to it %v", got, x)
	}
}

// TestTwoDevicesAllOrders: every pair of changes of two offline devices, in
// both orders, with a lost answer in each place, repeated at once or after
// the other device sent, and with a later edit on either device at each
// point, in the editor left open and in the note opened afresh. Both end
// with the server's state, which the feed names too; every text typed stands
// as a whole block in the note, unless a user who had it on the screen
// replaced it; and the last change to a tag counts. The later edit is left
// out where a change leaves the note alone, where the third answer is lost,
// and where one is lost and the second device reads first. Counter-proofs:
// those of TestTwoDevicesNamed; move the base of what waits with a read; in
// the store, write the note on a conflict.
func TestTwoDevicesAllOrders(t *testing.T) {
	var plain []noteCase
	for _, start := range []bool{false, true} {
		for first := range noteChanges[0] {
			for second := range noteChanges[1] {
				for _, readFirst := range []bool{false, true} {
					c := noteCase{start: start, first: first, second: second, readFirst: readFirst}
					plain = append(plain, c)
					for lost := 1; lost <= 3; lost++ {
						for _, between := range []bool{false, true} {
							c.lost, c.between = lost, between
							plain = append(plain, c)
						}
					}
				}
			}
		}
	}
	w := newNoteWorld(t, 40_000)
	var sims []*noteSim
	play := func(cases []noteCase) []*noteSim {
		from := len(sims)
		for _, c := range cases {
			sims = append(sims, &noteSim{noteCase: c, sha: annotationSHA(len(sims) + 1)})
		}
		for part := range slices.Chunk(sims[from:], store.MaxAnnotationChanges) {
			w.together(part)
		}
		return sims[from:]
	}
	// Each once without a later edit, which tells its number of points.
	var cases []noteCase
	for _, s := range play(plain) {
		c := s.noteCase
		if noteChanges[0][c.first].note == "-" || noteChanges[1][c.second].note == "-" || c.lost == 3 || c.readFirst && c.lost > 0 {
			continue
		}
		for later := 1; later <= s.points; later++ {
			for n := range 2 * 2 * len(laterEdits) {
				c.later, c.who, c.fresh, c.edit = later, n%2, n/2%2 == 1, n/4
				cases = append(cases, c)
			}
		}
	}
	play(cases)
	failed := 0
	for _, s := range sims {
		if s.problem != "" {
			if failed++; failed <= 5 {
				t.Errorf("%+v: %s", s.noteCase, s.problem)
			}
		}
	}
	for i, f := range w.feeds {
		f.sync()
		for _, s := range sims {
			want := ""
			if a := s.dev[i].saved; a != nil {
				want = a.Version
			}
			if got, ok := f.values[s.sha]; !ok || got != want {
				t.Fatalf("%+v: the feed has %q, the device %q", s.noteCase, got, want)
			}
		}
	}
	t.Logf("%d cases, %d failed", len(sims), failed)
}

// together plays runs side by side: when each of them waits for an answer,
// the requests of each device go out as one.
func (w *noteWorld) together(sims []*noteSim) {
	w.t.Helper()
	ops := make(chan noteOp)
	ended := make(chan struct{})
	for _, s := range sims {
		s.do = func(op noteOp) { ops <- op }
		go func() {
			s.play()
			ended <- struct{}{}
		}()
	}
	var waiting []noteOp
	for running := len(sims); running > 0; {
		select {
		case op := <-ops:
			waiting = append(waiting, op)
		case <-ended:
			running--
		}
		if running == 0 || len(waiting) < running {
			continue
		}
		for i, f := range w.feeds {
			var writes, reads []noteOp
			for _, op := range waiting {
				switch {
				case op.dev != i:
				case op.change != nil:
					writes = append(writes, op)
				default:
					reads = append(reads, op)
				}
			}
			if len(writes) > 0 {
				changes := make([]annotationChangeJSON, len(writes))
				for k, op := range writes {
					changes[k] = *op.change
				}
				for k, r := range w.change(f.token, changes...) {
					writes[k].result <- r
				}
			}
			for part := range slices.Chunk(reads, maxAnnotationHashes) {
				shas := make([]string, len(part))
				for k, op := range part {
					shas[k] = op.sha
				}
				got := map[string]*annotationJSON{}
				for _, a := range w.annotations(f.token, "", shas...).Annotations {
					got[a.SHA256] = &a
				}
				for _, op := range part {
					op.entry <- got[op.sha]
				}
			}
		}
		waiting = nil
	}
}
