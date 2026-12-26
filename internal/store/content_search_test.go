package store_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// Content encryption, part 2 (#22, pklnx/archivum#50): search, snippets,
// threads, conversations and legal holds on the keyed tokens. The fixture
// holds the same mail twice, in an account with content encryption (every
// row, attachment text and envelope sealed) and in one without; each
// search runs in both and lists the same messages, or the documented
// difference. The encrypted account's rows are sealed under two content
// keys (a rotation), so every search also finds rows under both.

// searchSent is the date of the fixture's mail: old enough for a
// one-year retention rule.
var searchSent = time.Date(2010, 3, 5, 10, 0, 0, 0, time.UTC)

// searchAttachment is one attachment text of a fixture message.
type searchAttachment struct {
	name, status, text string
}

// searchMail is message n of the fixture with its attachment texts.
func searchMail(n int) (store.MessageMeta, []searchAttachment) {
	sent := searchSent.Add(time.Duration(n) * time.Hour)
	m := store.MessageMeta{
		SHA256: fmt.Sprintf("f5%062x", n), Size: 1000 + int64(n), StoredPath: fmt.Sprintf("p%d", n), SentAt: &sent,
		MessageID: fmt.Sprintf("m%d@example.com", n),
	}
	m.ThreadID = m.MessageID
	var att []searchAttachment
	switch n {
	case 1:
		m.Subject, m.From, m.To = "Stromrechnung März", "Stadtwerke Kundenservice <service@stadtwerke.example>", "erika@example.com"
		m.BodyText = "Ihre Rechnung für März liegt bei. Zahlungsziel vierzehn Tage."
		att = []searchAttachment{{"Stromrechnung.pdf", "ok", "Betrag zweiundvierzig Euro, Zahlungserinnerung folgt."}}
	case 2:
		m.Subject, m.From, m.To, m.Cc = "Angebot Gartenhaus", "Otto Gärtner <otto@garten.example>", "erika@example.com", "buchhaltung@example.com"
		m.BodyText = "Das Angebot gilt bis Ende Mai. The big dog sleeps."
		att = []searchAttachment{{"angebot.txt", "ok", "Holz Lärche"}}
	case 3:
		m.Subject, m.From, m.To = "Re: Angebot Gartenhaus", "Erika <erika@example.com>", "otto@garten.example"
		m.BodyText = "Danke! The dog is big and red."
		m.InReplyTo, m.ReferenceIDs, m.ThreadID = "m2@example.com", []string{"m2@example.com"}, "m2@example.com"
	case 4:
		m.Subject, m.From, m.BodyText = "Protokoll", "Ada <ada@example.com>", "foo bar Besprechung"
		att = []searchAttachment{{"scan.pdf", "failed", ""}}
	case 5:
		m.Subject, m.From, m.BodyText = "Urlaub", "Personalabteilungsleitungsbüro <hr@example.com>", "Urlaubsantrag genehmigt"
	case 6, 8:
		// The start of a conversation (6 in plaintext, 8 sealed under the
		// first key).
		m.Subject, m.From, m.BodyText = "Termin", "Ada <ada@example.com>", "Wann passt es?"
	case 7, 9:
		// The reply to 6 (sealed), and to 8 (sealed under the second key).
		m.Subject, m.From, m.BodyText = "Re: Termin", "Otto <otto@example.com>", "Dienstag."
		parent := fmt.Sprintf("m%d@example.com", n-1)
		m.InReplyTo, m.ReferenceIDs, m.ThreadID = parent, []string{parent}, parent
	case 10:
		// ada's, shared with otto.
		m.Subject, m.From, m.BodyText = "Vertraulich", "Ada <ada@example.com>", "Sonderprüfung der Kasse"
	case 11, 12:
		// Their words are only in the attachment text; 11's location does
		// not show it (attachment_text_ok false).
		m.Subject, m.From, m.BodyText = "Vertrag", "Kanzlei <kanzlei@example.com>", "Anbei."
		att = []searchAttachment{{"vertrag.pdf", "ok", "Kündigungsfrist drei Monate"}}
	case 20, 21:
		// Received over SMTP with a recipient that is not in To or Cc: 20
		// by the plaintext account, the same mail as 21 by the encrypted
		// one (a to: filter matches the envelopes of all the viewer's smtp
		// accounts, and the listing finds a match by its hash).
		m.Subject, m.From, m.To, m.BodyText = "Rundschreiben", "Verband <info@verband.example>", "alle@example.com", "Mitteilung"
	}
	for _, a := range att {
		m.AttachmentNames = append(m.AttachmentNames, a.name)
	}
	m.HasAttachment = len(att) > 0
	return m, att
}

// sealedFixture: otto (group Aus, no deduplication) owns pairs of
// accounts with the same mail, one encrypted (content encryption on, its
// rows sealed) and one not: enc and plain hold messages 1 to 5, attEnc and
// attPlain 11 and 12, the smtp accounts smtpEnc and smtpPlain received the
// same mail as 21 and 20.
// cross holds 7, the sealed reply to 6 in crossPlain, and 8 and 9, a
// conversation under two content keys. conv is converting: 1 plaintext,
// written before it was switched on, and 5 sealed. ada owns adaEnc and
// adaPlain, both holding 10, and shares them with otto.
type sealedFixture struct {
	st         *store.Store
	url        string
	c          *pgx.Conn
	ctx        context.Context
	keys1      *contentcrypt.Keys // the first content key alone
	keys       *contentcrypt.Keys // both keys, the second current
	otto, ada  *store.User
	enc, plain *store.Account
	attEnc     *store.Account
	attPlain   *store.Account
	smtpEnc    *store.Account
	smtpPlain  *store.Account
	cross      *store.Account
	crossPlain *store.Account
	conv       *store.Account
	adaEnc     *store.Account
	adaPlain   *store.Account
}

func newSealedFixture(t *testing.T) *sealedFixture {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	f := &sealedFixture{st: st, url: url, c: connect(t, url), ctx: context.Background(), keys1: contentcrypt.NewKeys(), keys: contentcrypt.NewKeys()}
	for id := uint16(1); id <= 2; id++ {
		key := make([]byte, contentcrypt.KeySize)
		if _, err := rand.Read(key); err != nil {
			t.Fatal(err)
		}
		if id == 1 {
			if err := f.keys1.Add(id, key); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.keys.Add(id, key); err != nil {
			t.Fatal(err)
		}
	}
	g, err := st.CreateGroupWith(f.ctx, "Aus", false)
	if err != nil {
		t.Fatal(err)
	}
	if f.otto, err = st.CreateUserInGroup(f.ctx, store.NewUser{Name: "otto", PasswordHash: "h", GroupID: g.ID}); err != nil {
		t.Fatal(err)
	}
	if f.ada, err = st.CreateUserInGroup(f.ctx, store.NewUser{Name: "ada", PasswordHash: "h", GroupID: g.ID}); err != nil {
		t.Fatal(err)
	}
	imp := func(owner *store.User, name string, encrypted bool) *store.Account {
		a := &store.Account{Kind: store.KindImport, Name: name, OwnerID: &owner.ID}
		if err := st.CreateAccount(f.ctx, a); err != nil {
			t.Fatal(err)
		}
		if encrypted {
			storetest.SetContentState(t, url, a.ID, store.ContentOn)
		}
		return a
	}
	f.enc, f.plain = imp(f.otto, "enc", true), imp(f.otto, "plain", false)
	f.attEnc, f.attPlain = imp(f.otto, "attenc", true), imp(f.otto, "attplain", false)
	f.cross, f.crossPlain = imp(f.otto, "cross", true), imp(f.otto, "crossplain", false)
	f.conv = imp(f.otto, "conv", false)
	f.adaEnc, f.adaPlain = imp(f.ada, "adaenc", true), imp(f.ada, "adaplain", false)
	for _, a := range []*store.Account{f.adaEnc, f.adaPlain} {
		if _, err := st.ShareAccount(f.ctx, a.Ref(), f.otto.ID); err != nil {
			t.Fatal(err)
		}
	}
	for i, a := range []**store.Account{&f.smtpEnc, &f.smtpPlain} {
		acc := &store.Account{Name: fmt.Sprintf("smtp%d", i), Enabled: true, OwnerID: &f.otto.ID}
		if err := st.CreateSMTPAccount(f.ctx, acc, []string{fmt.Sprintf("smtp%d@archive.test", i)}); err != nil {
			t.Fatal(err)
		}
		*a = acc
	}
	storetest.SetContentState(t, url, f.smtpEnc.ID, store.ContentOn)

	// The rotation: 1 to 3 and 8 under the first key, the rest under the
	// second.
	st.SetContentKeys(f.keys1)
	f.save(t, f.enc, 1, 2, 3)
	f.save(t, f.cross, 8)
	st.SetContentKeys(f.keys)
	f.save(t, f.enc, 4, 5)
	f.save(t, f.cross, 7, 9)
	f.save(t, f.plain, 1, 2, 3, 4, 5)
	f.save(t, f.crossPlain, 6)
	f.save(t, f.attEnc, 11, 12)
	f.save(t, f.attPlain, 11, 12)
	f.save(t, f.adaEnc, 10)
	f.save(t, f.adaPlain, 10)
	// conv during a conversion: 1 written while off, 5 after the switch.
	f.save(t, f.conv, 1)
	storetest.SetContentState(t, url, f.conv.ID, store.ContentEnabling)
	f.save(t, f.conv, 5)
	for n, a := range map[int]*store.Account{21: f.smtpEnc, 20: f.smtpPlain} {
		m, _ := searchMail(n)
		env := store.Envelope{MailFrom: "info@verband.example", RcptTo: []string{"geheimbcc@example.com"}, ReceivedAt: searchSent, HELO: "verband.example"}
		if _, err := st.ReceiveMessage(f.ctx, a.ID, m, env, present); err != nil {
			t.Fatal(err)
		}
	}
	// 11 does not show its attachment text.
	if _, err := f.c.Exec(f.ctx, `UPDATE message_locations SET attachment_text_ok = false WHERE message_sha256 = $1`, searchSHA(11)); err != nil {
		t.Fatal(err)
	}

	// The forms: encrypted accounts' rows sealed, under both keys in enc;
	// conv holds both forms.
	for _, c := range []struct {
		a      *store.Account
		sealed bool
		keys   []int16
	}{
		{f.enc, true, []int16{1, 2}}, {f.cross, true, []int16{1, 2}}, {f.attEnc, true, []int16{2}}, {f.adaEnc, true, []int16{2}},
		{f.smtpEnc, true, []int16{2}}, {f.plain, false, nil}, {f.attPlain, false, nil}, {f.conv, true, []int16{2}},
	} {
		var keys []int16
		var plain int64
		if err := f.c.QueryRow(f.ctx, `
SELECT coalesce(array_agg(DISTINCT m.crypt_key_id) FILTER (WHERE m.crypt_version > 0), '{}'), count(*) FILTER (WHERE m.crypt_version = 0)
FROM messages m JOIN message_stores s ON s.id = m.store_id WHERE s.account_id = $1`, c.a.ID).Scan(&keys, &plain); err != nil {
			t.Fatal(err)
		}
		wantPlain := map[bool]int64{true: 0, false: 1}[c.sealed]
		if c.a == f.conv {
			wantPlain = 1
		}
		if !slices.Equal(keys, c.keys) || (wantPlain == 0) != (plain == 0) {
			t.Fatalf("account %s: keys %v, %d plaintext rows", c.a.Name, keys, plain)
		}
	}
	return f
}

func searchSHA(n int) string {
	m, _ := searchMail(n)
	return m.SHA256
}

// save writes messages ns into the account's INBOX, with their attachment
// texts shown by their locations.
func (f *sealedFixture) save(t *testing.T, a *store.Account, ns ...int) {
	t.Helper()
	fo, err := f.st.GetOrCreateFolder(f.ctx, a.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.ResetFolder(f.ctx, fo.ID, 1); err != nil {
		t.Fatal(err)
	}
	id, _ := accountStore(t, f.c, a.ID)
	for _, n := range ns {
		m, att := searchMail(n)
		if _, err := f.st.SaveBatch(f.ctx, fo.ID, uint32(n), []store.MessageMeta{m}, //nolint:gosec // small
			[]store.Location{{FolderID: fo.ID, UIDValidity: 1, UID: uint32(n), InternalDate: *m.SentAt}}); err != nil { //nolint:gosec // small
			t.Fatal(err)
		}
		if len(att) == 0 {
			continue
		}
		k := store.MessageKey{Store: id, SHA256: m.SHA256}
		needed, err := f.st.AttachmentTextNeeded(f.ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		texts := make([]store.AttachmentText, len(att))
		for i, x := range att {
			texts[i] = store.AttachmentText{Part: i + 1, Filename: x.name, Status: x.status, Text: x.text}
		}
		if _, err := f.st.SaveAttachmentTexts(f.ctx, k, texts, needed, 0); err != nil {
			t.Fatal(err)
		}
	}
}

// scope is otto's whole scope (his accounts and ada's shared ones), or
// one account of it.
func (f *sealedFixture) scope(t *testing.T, a *store.Account) store.Scope {
	t.Helper()
	sc := storetest.Viewer(t, f.st, f.otto.ID)
	if a != nil {
		sc = sc.Only(a.ID)
	}
	return sc
}

// numbers maps listed hashes back to message numbers.
func numbers(t *testing.T, shas []string) []int {
	t.Helper()
	var out []int
	for _, sha := range shas {
		var n int
		if _, err := fmt.Sscanf(strings.TrimRight(sha, " "), "f5%062x", &n); err != nil {
			t.Fatalf("hash %q: %v", sha, err)
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// list returns the numbers of the messages a search lists.
func (f *sealedFixture) list(t *testing.T, sf store.SearchFilter) []int {
	t.Helper()
	rows, err := f.st.SearchMessages(f.ctx, sf)
	if err != nil {
		t.Fatalf("search %+v: %v", sf, err)
	}
	shas := make([]string, len(rows))
	for i, r := range rows {
		shas[i] = r.SHA256
	}
	return numbers(t, shas)
}

// TestSearchSealed: every search feature of the table in
// docs/guide/web-ui.md, "Encrypted accounts", lists the same messages of
// the encrypted account as of the plaintext one, or the documented
// difference (an infix is not found; a phrase means all its words).
// Counter-proofs, each applied and run: drop the crypt_version = 0 guard
// of the plaintext full-text arm in the filters of SearchMessages ("q
// negated word" lists 3, whose empty search vector matches, and
// TestSearchFilterCopies fails); drop the status guard of the attachment
// token arm of AttachmentMatches ("q negated, attachment without text"
// lists 4 through its failed attachment); compare the OR of every key's
// query instead of the row's own (drop the array_position arm: "q negated
// word" lists 3, under the first key, through the second key's query);
// use only the current key (every row under the first key is missed: "q
// word", "rotation"); do not cut query words to 24 characters ("from:
// long word" misses 5).
//
// Every case runs twice: with the attachment and envelope matches found
// first as lists (att_shas, to_shas), and with each message's
// attachments and envelopes checked instead (att_walk, to_walk; "walks",
// no list taken). Counter-proofs of the walks, each applied to the four
// filter copies and run: drop the status guard of the sealed arm of
// att_walk ("walks/q negated, attachment without text" lists 4 through
// its failed attachment); switch that arm off ("walks/q word in an
// attachment" misses 1); switch off the rcpt_tokens arm of to_walk
// ("walks": to:geheimbcc misses 21).
func TestSearchSealed(t *testing.T) {
	t.Run("lists", testSearchSealed)
	t.Run("walks", func(t *testing.T) {
		defer store.SetMaxAttachmentMatches(0)()
		defer store.SetMaxEnvelopeMatches(0)()
		testSearchSealed(t)
	})
}

func testSearchSealed(t *testing.T) {
	f := newSealedFixture(t)
	cases := []struct {
		name   string
		sf     store.SearchFilter
		plain  []int
		sealed []int // nil: as plain
	}{
		{"q word", store.SearchFilter{Query: "Rechnung"}, []int{1}, nil},
		{"q word in an attachment", store.SearchFilter{Query: "Zahlungserinnerung"}, []int{1}, nil},
		{"q word with umlaut, in the sender", store.SearchFilter{Query: "Gärtner"}, []int{2}, nil},
		{"q negated word", store.SearchFilter{Query: "-Angebot"}, []int{1, 2, 4, 5}, nil},
		{"q negated, attachment without text", store.SearchFilter{Query: "-foo"}, []int{1, 2, 3, 5}, nil},
		{"q or", store.SearchFilter{Query: "Urlaubsantrag or Zahlungsziel"}, []int{1, 5}, nil},
		{"q substring arm, word prefix", store.SearchFilter{Query: "garten"}, []int{2, 3}, nil},
		{"q substring arm, infix", store.SearchFilter{Query: "artenhaus"}, []int{2, 3}, []int{}},
		{"q phrase", store.SearchFilter{Query: `"big dog"`}, []int{2}, []int{2, 3}},
		{"from: word", store.SearchFilter{From: "stadtwerke"}, []int{1}, nil},
		{"from: prefix", store.SearchFilter{From: "Kunden"}, []int{1}, nil},
		{"from: infix", store.SearchFilter{From: "werke"}, []int{1}, []int{}},
		{"from: long word", store.SearchFilter{From: "Personalabteilungsleitungsbüro"}, []int{5}, nil},
		{"to: Cc", store.SearchFilter{To: "buchhaltung"}, []int{2}, nil},
		{"to: To", store.SearchFilter{To: "erika"}, []int{1, 2}, nil},
		{"attachment: prefix", store.SearchFilter{Attachment: "strom"}, []int{1}, nil},
		{"attachment: infix", store.SearchFilter{Attachment: "rechnung"}, []int{1}, []int{}},
		{"has:attachment", store.SearchFilter{HasAttachment: true}, []int{1, 2, 4}, nil},
		{"q and has:attachment", store.SearchFilter{Query: "Angebot", HasAttachment: true}, []int{2}, nil},
		{"rotation: a query over rows under both keys", store.SearchFilter{Query: "Urlaubsantrag or Rechnung"}, []int{1, 5}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sf := c.sf
			sf.Limit = 50
			sf.Scope = f.scope(t, f.plain)
			if got := f.list(t, sf); !slices.Equal(got, c.plain) {
				t.Fatalf("plaintext: %v, want %v", got, c.plain)
			}
			want := c.sealed
			if want == nil {
				want = c.plain
			}
			sf.Scope = f.scope(t, f.enc)
			if got := f.list(t, sf); !slices.Equal(got, want) {
				t.Fatalf("sealed: %v, want %v", got, want)
			}
		})
	}
	// The envelope arm of to: (the viewer's own smtp accounts).
	for _, c := range []struct {
		to            string
		plain, sealed []int
	}{{"geheimbcc", []int{20}, []int{21}}, {"heimbcc", []int{20}, []int{}}} {
		for _, a := range []*store.Account{f.smtpPlain, f.smtpEnc} {
			want := map[bool][]int{true: c.sealed, false: c.plain}[a == f.smtpEnc]
			if got := f.list(t, store.SearchFilter{Scope: f.scope(t, a), To: c.to, Limit: 50}); !slices.Equal(got, want) {
				t.Errorf("to:%s in %s: %v, want %v", c.to, a.Name, got, want)
			}
		}
	}
}

// TestSearchSealedSnippets: the snippets of a query, and the matched
// attachment, are the same on a sealed row as on its plaintext; threads
// count the same. Counter-proofs, each applied and run: skip the sealed
// bodies' headlines (sealedSnippets.apply returns at once: the body
// snippet is empty); skip opening the sealed attachment text (its file
// name and snippet are empty).
func TestSearchSealedSnippets(t *testing.T) {
	f := newSealedFixture(t)
	for _, q := range []string{"Zahlungsziel", "Zahlungserinnerung", "-Angebot", "Holz"} {
		t.Run(q, func(t *testing.T) {
			var out [2][]store.MessageSummary
			for i, a := range []*store.Account{f.plain, f.enc} {
				rows, err := f.st.SearchMessages(f.ctx, store.SearchFilter{Scope: f.scope(t, a), Query: q, Limit: 50})
				if err != nil {
					t.Fatal(err)
				}
				out[i] = rows
			}
			if len(out[0]) == 0 || len(out[0]) != len(out[1]) {
				t.Fatalf("rows %d and %d", len(out[0]), len(out[1]))
			}
			for i := range out[0] {
				p, s := out[0][i], out[1][i]
				if p.Snippet == "" || !strings.Contains(p.Snippet, store.HighlightStart) && q[0] != '-' {
					t.Fatalf("plaintext snippet %q", p.Snippet)
				}
				if s.SHA256 != p.SHA256 || s.Snippet != p.Snippet || s.Subject != p.Subject || s.From != p.From ||
					fmt.Sprint(s.MatchedAttachment) != fmt.Sprint(p.MatchedAttachment) {
					t.Errorf("sealed %+v %v\nplaintext %+v %v", s, s.MatchedAttachment, p, p.MatchedAttachment)
				}
			}
		})
	}
	t.Run("attachment snippet", func(t *testing.T) {
		rows, err := f.st.SearchMessages(f.ctx, store.SearchFilter{Scope: f.scope(t, f.enc), Query: "Zahlungserinnerung", Limit: 50})
		if err != nil || len(rows) != 1 || rows[0].MatchedAttachment == nil || rows[0].MatchedAttachment.Filename != "Stromrechnung.pdf" ||
			!strings.Contains(rows[0].Snippet, store.HighlightStart+"Zahlungserinnerung"+store.HighlightEnd) {
			t.Fatalf("%+v %v", rows, err)
		}
	})
	t.Run("threads", func(t *testing.T) {
		var out [2][]string
		for i, a := range []*store.Account{f.plain, f.enc} {
			rows, err := f.st.SearchThreads(f.ctx, store.SearchFilter{Scope: f.scope(t, a), Query: "Angebot or Rechnung", Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				out[i] = append(out[i], fmt.Sprintf("%d:%d:%s", numbers(t, []string{r.SHA256})[0], r.Count, r.Snippet))
			}
		}
		// 3 stands for the thread of 2 and 3, both matching.
		if !slices.Equal(out[0], out[1]) || len(out[0]) != 2 || !strings.HasPrefix(out[0][0], "3:2:") {
			t.Fatalf("plaintext %q\nsealed %q", out[0], out[1])
		}
	})
}

// TestSearchSealedMixedScope: a scope with encrypted and plaintext
// accounts lists each message once and uses both arms; an account during
// its conversion (rows of both forms in its store) is searched in both.
// Counter-proof: drop the token arm of q in SearchMessages' filters (and
// TestSearchFilterCopies fails as well): conv misses 5.
func TestSearchSealedMixedScope(t *testing.T) {
	f := newSealedFixture(t)
	sf := store.SearchFilter{Scope: f.scope(t, f.conv), Query: "Rechnung or Urlaubsantrag", Limit: 50}
	if got := f.list(t, sf); !slices.Equal(got, []int{1, 5}) {
		t.Fatalf("conv: %v", got)
	}
	// otto's whole scope: 1 is in enc (sealed), plain and conv
	// (plaintext); 5 in enc and conv (sealed) and plain.
	sf.Scope = f.scope(t, nil)
	if got := f.list(t, sf); !slices.Equal(got, []int{1, 5}) {
		t.Fatalf("whole scope: %v", got)
	}
	sf.Query = "Kündigungsfrist"
	if got := f.list(t, sf); !slices.Equal(got, []int{12}) {
		t.Fatalf("whole scope, attachment text: %v", got)
	}
}

// TestSearchSealedConversations: the conversation of a sealed message has
// the same members and relations as of its plaintext; one spans both
// forms (6 plaintext, its reply 7 sealed) and one two content keys (8 and
// its reply 9). Counter-proofs, each applied and run: compute the tags of
// the current key only (conversationKeys: 8 and 9 lose each other, and the
// sealed conversation of 2 and 3, under the first key, is empty); pass
// only the tags, no plaintext thread key, Message-ID or In-Reply-To (6 and
// 7 lose each other).
func TestSearchSealedConversations(t *testing.T) {
	f := newSealedFixture(t)
	conv := func(sc store.Scope, n int) []string {
		t.Helper()
		c, err := f.st.GetConversation(f.ctx, sc, searchSHA(n))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range c.Messages {
			out = append(out, fmt.Sprintf("%d %s %s", numbers(t, []string{m.SHA256})[0], m.Relation, m.Subject))
		}
		if int(c.Total) != len(out) {
			t.Fatalf("total %d, %d listed", c.Total, len(out))
		}
		return out
	}
	for _, n := range []int{2, 3} {
		p, s := conv(f.scope(t, f.plain), n), conv(f.scope(t, f.enc), n)
		if !slices.Equal(p, s) || len(p) != 2 {
			t.Errorf("conversation of %d: plaintext %q, sealed %q", n, p, s)
		}
	}
	all := f.scope(t, nil)
	for _, c := range []struct {
		n    int
		want []string
	}{
		{6, []string{"6 self Termin", "7 reply Re: Termin"}},
		{7, []string{"6 parent Termin", "7 self Re: Termin"}},
		{8, []string{"8 self Termin", "9 reply Re: Termin"}},
		{9, []string{"8 parent Termin", "9 self Re: Termin"}},
	} {
		if got := conv(all, c.n); !slices.Equal(got, c.want) {
			t.Errorf("conversation of %d: %q, want %q", c.n, got, c.want)
		}
	}
	// Without the content keys a conversation in a scope with encrypted
	// accounts fails, also when the message itself is plaintext.
	f.st.SetContentKeys(nil)
	if _, err := f.st.GetConversation(f.ctx, all, searchSHA(6)); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		t.Fatalf("without keys: %v", err)
	}
	if _, err := f.st.GetConversation(f.ctx, f.scope(t, f.crossPlain), searchSHA(6)); err != nil {
		t.Fatalf("plaintext scope without keys: %v", err)
	}
	if _, err := f.st.SearchMessages(f.ctx, store.SearchFilter{Scope: all, Query: "Termin", Limit: 5}); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		t.Fatalf("search without keys: %v", err)
	}
}

// held returns the numbers of the messages a hold holds.
func (f *sealedFixture) held(t *testing.T, id int64) []int {
	t.Helper()
	rows, err := f.c.Query(f.ctx, `SELECT message_sha256::text FROM legal_hold_messages WHERE hold_id = $1`, id)
	if err != nil {
		t.Fatal(err)
	}
	shas, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return numbers(t, shas)
}

func (f *sealedFixture) addHold(t *testing.T, h store.NewLegalHold) int64 {
	t.Helper()
	if h.Name == "" {
		h.Name = "hold"
	}
	h.Reason = "r"
	id, err := f.st.AddLegalHold(f.ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// subset reports whether every element of a is in b.
func subset(a, b []int) bool {
	for _, x := range a {
		if !slices.Contains(b, x) {
			return false
		}
	}
	return true
}

// TestLegalHoldsSealed: a legal hold holds the same messages of an
// encrypted account as of a plaintext one, and more only for a phrase,
// matched in one pass for all holds; it keeps matchHold's scope rules.
// Counter-proofs, each applied and run: translate a negated phrase as
// !(a & b) (tokenTree in holdMode keeps the negation: "negated phrase"
// does not hold 3); build the hold's scope with ViewerScope instead of
// OwnerScope ("shared account" holds 10); drop the location check
// (attachment_text_ok) from the attachment arm of SealedHoldHits
// ("attachment text without attachment_text_ok" holds 11); switch that
// arm off ("q word in an attachment" holds nothing); let the to: condition of
// MatchSealedHolds also accept a row through a sealed envelope of its
// locations ("to: an envelope recipient" holds 21); match a row's full
// text with the queries of every key, not only its own (drop
// ft.key = r.crypt_key_id: "q negated word" holds 3, under the first key,
// through the second key's query); let newSealedHoldPass return an empty pass without the
// content keys ("without the content keys" stores matches and succeeds);
// drop the rows looked up for a q without a negation (hit always false
// in walk: "q word in an attachment" and "q phrase" hold nothing); pass
// per_row false for every hold (the negated cases hold nothing).
//
// It runs twice: with the default batch of the sealed pass, which takes
// each store's sealed rows in one batch, and with batches of 2, so that
// the pass pages through every store (SetSealedHoldBatch). Counter-proof
// of the paging: stop after the first batch (if true || len(rows) <
// sealedHoldBatch in walk: "batches of 2/q negated word" holds [1 2],
// not [1 2 4 5]).
func TestLegalHoldsSealed(t *testing.T) {
	t.Run("one batch", testLegalHoldsSealed)
	t.Run("batches of 2", func(t *testing.T) {
		defer store.SetSealedHoldBatch(2)()
		testLegalHoldsSealed(t)
	})
}

func testLegalHoldsSealed(t *testing.T) {
	f := newSealedFixture(t)
	cases := []struct {
		name   string
		filter store.HoldFilter
		plain  []int
		sealed []int // a superset of plain; nil: as plain
	}{
		{"q word", store.HoldFilter{Query: "Rechnung"}, []int{1}, nil},
		{"q word in an attachment", store.HoldFilter{Query: "Zahlungserinnerung"}, []int{1}, nil},
		{"q negated word", store.HoldFilter{Query: "-Angebot"}, []int{1, 2, 4, 5}, nil},
		{"q negated, attachment without text", store.HoldFilter{Query: "-foo"}, []int{1, 2, 3, 5}, nil},
		{"q phrase", store.HoldFilter{Query: `"big dog"`}, []int{2}, []int{2, 3}},
		{"q negated phrase", store.HoldFilter{Query: `-"big dog"`}, []int{1, 2, 3, 4, 5}, nil},
		{"q negated phrase and a word", store.HoldFilter{Query: `Angebot -"big dog"`}, []int{3}, []int{2, 3}},
		{"q substring arm, infix", store.HoldFilter{Query: "artenhaus"}, []int{2, 3}, nil},
		{"from: infix", store.HoldFilter{From: "werke"}, []int{1}, nil},
		{"to: infix of Cc", store.HoldFilter{To: "uchhaltung"}, []int{2}, nil},
		{"attachment: infix", store.HoldFilter{Attachment: "rechnung"}, []int{1}, nil},
		{"has:attachment", store.HoldFilter{HasAttachment: true}, []int{1, 2, 4}, nil},
		{"q and has:attachment", store.HoldFilter{Query: "Angebot", HasAttachment: true}, []int{2}, nil},
	}
	type pair struct{ plain, sealed int64 }
	holds := make([]pair, len(cases))
	for i, c := range cases {
		filter := c.filter
		holds[i] = pair{
			f.addHold(t, store.NewLegalHold{AccountID: &f.plain.ID, Filter: &filter}),
			f.addHold(t, store.NewLegalHold{AccountID: &f.enc.ID, Filter: &filter}),
		}
	}
	// The scope rules, each for a sealed and a plaintext account with the
	// same mail: a hold on otto never covers ada's accounts shared with
	// him; attachment text counts only through a location that shows it;
	// to: never matches envelopes.
	rules := []struct {
		name   string
		hold   func(a *store.Account) store.NewLegalHold
		plain  *store.Account
		sealed *store.Account
		want   []int
	}{
		{"shared account", func(*store.Account) store.NewLegalHold {
			return store.NewLegalHold{OwnerID: &f.otto.ID, Filter: &store.HoldFilter{Query: "Sonderprüfung"}}
		}, f.adaPlain, f.adaEnc, []int{}},
		{"attachment text without attachment_text_ok", func(a *store.Account) store.NewLegalHold {
			return store.NewLegalHold{AccountID: &a.ID, Filter: &store.HoldFilter{Query: "Kündigungsfrist"}}
		}, f.attPlain, f.attEnc, []int{12}},
		{"to: an envelope recipient", func(a *store.Account) store.NewLegalHold {
			return store.NewLegalHold{AccountID: &a.ID, Filter: &store.HoldFilter{To: "geheimbcc"}}
		}, f.smtpPlain, f.smtpEnc, []int{}},
	}
	ruleHolds := make([]pair, len(rules))
	for i, r := range rules {
		// The shared-account hold is on otto, so it is one hold; it must
		// hold neither copy of 10.
		p := f.addHold(t, r.hold(r.plain))
		s := p
		if r.name != "shared account" {
			s = f.addHold(t, r.hold(r.sealed))
		}
		ruleHolds[i] = pair{p, s}
	}

	// Without the content keys, matching fails before storing anything.
	f.st.SetContentKeys(nil)
	if _, err := f.st.MatchLegalHolds(f.ctx); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		t.Fatalf("without the content keys: %v", err)
	}
	var stored int64
	if err := f.c.QueryRow(f.ctx, `SELECT count(*) FROM legal_hold_messages`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("without the content keys %d matches stored: %v", stored, err)
	}
	f.st.SetContentKeys(f.keys)

	// One matching for all holds.
	if _, err := f.st.MatchLegalHolds(f.ctx); err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := f.held(t, holds[i].plain); !slices.Equal(got, c.plain) {
				t.Fatalf("plaintext: %v, want %v", got, c.plain)
			}
			want := c.sealed
			if want == nil {
				want = c.plain
			}
			got := f.held(t, holds[i].sealed)
			if !slices.Equal(got, want) || !subset(c.plain, got) {
				t.Fatalf("sealed: %v, want %v", got, want)
			}
		})
	}
	for i, r := range rules {
		t.Run(r.name, func(t *testing.T) {
			for _, id := range []int64{ruleHolds[i].plain, ruleHolds[i].sealed} {
				if got := f.held(t, id); !slices.Equal(got, r.want) && (len(got) != 0 || len(r.want) != 0) {
					t.Fatalf("hold %d: %v, want %v", id, got, r.want)
				}
			}
		})
	}

	// The web matches one hold, as the whole matching does.
	t.Run("one hold", func(t *testing.T) {
		id := f.addHold(t, store.NewLegalHold{AccountID: &f.enc.ID, Filter: &store.HoldFilter{Attachment: "rechnung"}})
		if n, err := f.st.MatchLegalHold(f.ctx, id); err != nil || n != 1 {
			t.Fatalf("%d %v", n, err)
		}
		if got := f.held(t, id); !slices.Equal(got, []int{1}) {
			t.Fatalf("%v", got)
		}
	})
}

// TestLegalHoldsSealedForeignText: a sealed attachment text under a
// content key that is not open fails the sealed pass, before anything is
// stored, rather than holding less: its message opens under the open key,
// but its text's tokens could not match. Counter-proof: ignore
// foreign_texts (if false && r.ForeignTexts in walk: the matching
// succeeds and holds nothing).
func TestLegalHoldsSealedForeignText(t *testing.T) {
	f := newSealedFixture(t)
	a := &store.Account{Kind: store.KindImport, Name: "foreign", OwnerID: &f.otto.ID}
	if err := f.st.CreateAccount(f.ctx, a); err != nil {
		t.Fatal(err)
	}
	storetest.SetContentState(t, f.url, a.ID, store.ContentOn)
	fo, err := f.st.GetOrCreateFolder(f.ctx, a.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.ResetFolder(f.ctx, fo.ID, 1); err != nil {
		t.Fatal(err)
	}
	// Message 1 under the first key, its attachment text under the second.
	m, att := searchMail(1)
	f.st.SetContentKeys(f.keys1)
	if _, err := f.st.SaveBatch(f.ctx, fo.ID, 1, []store.MessageMeta{m},
		[]store.Location{{FolderID: fo.ID, UIDValidity: 1, UID: 1, InternalDate: *m.SentAt}}); err != nil {
		t.Fatal(err)
	}
	f.st.SetContentKeys(f.keys)
	id, _ := accountStore(t, f.c, a.ID)
	k := store.MessageKey{Store: id, SHA256: m.SHA256}
	needed, err := f.st.AttachmentTextNeeded(f.ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.SaveAttachmentTexts(f.ctx, k, []store.AttachmentText{{Part: 1, Filename: att[0].name, Status: att[0].status, Text: att[0].text}}, needed, 0); err != nil {
		t.Fatal(err)
	}
	var msgKey, textKey int16
	if err := f.c.QueryRow(f.ctx, `SELECT m.crypt_key_id, ax.crypt_key_id FROM messages m
		JOIN attachment_texts ax ON ax.message_sha256 = m.sha256 AND ax.store_id = m.store_id
		WHERE m.store_id = $1 AND m.crypt_version > 0 AND ax.crypt_version > 0`, id).Scan(&msgKey, &textKey); err != nil {
		t.Fatal(err)
	}
	if msgKey != 1 || textKey != 2 {
		t.Fatalf("message under key %d, text under key %d", msgKey, textKey)
	}

	f.st.SetContentKeys(f.keys1)
	hold := f.addHold(t, store.NewLegalHold{AccountID: &a.ID, Filter: &store.HoldFilter{Query: "Zahlungserinnerung"}})
	// Only this hold, so that no other account's rows under the second key
	// fail the pass.
	if _, err := f.st.MatchLegalHold(f.ctx, hold); !errors.Is(err, contentcrypt.ErrUnknownKey) || !strings.Contains(fmt.Sprint(err), "attachment text") {
		t.Fatalf("matching with the text's key not open: %v", err)
	}
	if got := f.held(t, hold); len(got) != 0 {
		t.Fatalf("held %v", got)
	}
}

// TestLegalHoldSealedDeletion: a hold attachment: rechnung over an
// encrypted account finds Stromrechnung.pdf (message 1), and a deletion run
// lists nothing of the account, found or not; it lists everything once the
// hold is released. Counter-proofs: match the hold through search with its
// token arms (set plainArms false in matchHold and skip the sealed pass):
// attachment: rechnung finds no word prefix, and 1 is not held; pass the
// hash instead of NULL to location_held in InsertDeletionCandidates: the
// run lists 2 to 5.
func TestLegalHoldSealedDeletion(t *testing.T) {
	f := newSealedFixture(t)
	if _, err := f.st.AddRetentionRule(f.ctx, store.NewRetentionRule{AccountID: f.enc.ID, Years: 1}); err != nil {
		t.Fatal(err)
	}
	hold := f.addHold(t, store.NewLegalHold{AccountID: &f.enc.ID, Filter: &store.HoldFilter{Attachment: "rechnung"}})
	listed := func() []int {
		t.Helper()
		run, err := f.st.ProposeDeletion(f.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		cands, err := f.st.DeletionCandidates(f.ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.st.CancelDeletionRun(f.ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		var shas []string
		for _, c := range cands {
			shas = append(shas, c.SHA256)
		}
		return numbers(t, shas)
	}
	if got := listed(); len(got) != 0 {
		t.Fatalf("listed under the hold: %v", got)
	}
	if got := f.held(t, hold); !slices.Equal(got, []int{1}) {
		t.Fatalf("held %v", got)
	}
	if err := f.st.ReleaseLegalHold(f.ctx, hold, nil, "done"); err != nil {
		t.Fatal(err)
	}
	if got := listed(); !slices.Equal(got, []int{1, 2, 3, 4, 5}) {
		t.Fatalf("listed after the release: %v", got)
	}
}
