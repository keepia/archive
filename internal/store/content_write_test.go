package store_test

import (
	"context"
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
	"github.com/pklnx/archivum/internal/testwait"
)

// Content encryption, part 1b (#22, pklnx/archivum#70): the write paths
// of the store seal, tokenize and tag into an encrypted account's store,
// and dependants take their row's form under its lock. Tests set the
// account state directly; nothing switches an account before part 3.

// writeFixture: otto in group Aus (no deduplication) owns the import
// accounts enc and plain and the smtp accounts senc and splain, each on
// its own store; the store's content keys are open.
type writeFixture struct {
	st                  *store.Store
	url                 string
	c                   *pgx.Conn
	keys                *contentcrypt.Keys
	ctx                 context.Context
	enc, plain          *store.Account
	senc, splain        *store.Account
	encFolder, plainFol int64
}

func newWriteFixture(t *testing.T) *writeFixture {
	t.Helper()
	st, url := storetest.NewWithURL(t)
	f := &writeFixture{st: st, url: url, c: connect(t, url), keys: storetest.ContentKeys(t), ctx: context.Background()}
	st.SetContentKeys(f.keys)
	g, err := st.CreateGroupWith(f.ctx, "Aus", false)
	if err != nil {
		t.Fatal(err)
	}
	otto, err := st.CreateUserInGroup(f.ctx, store.NewUser{Name: "otto", PasswordHash: "h", GroupID: g.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []**store.Account{&f.enc, &f.plain} {
		acc := &store.Account{Kind: store.KindImport, Name: fmt.Sprintf("i%d", len(f.accounts())), OwnerID: &otto.ID}
		if err := st.CreateAccount(f.ctx, acc); err != nil {
			t.Fatal(err)
		}
		*a = acc
	}
	for i, a := range []**store.Account{&f.senc, &f.splain} {
		acc := &store.Account{Name: fmt.Sprintf("s%d", i), Enabled: true, OwnerID: &otto.ID}
		if err := st.CreateSMTPAccount(f.ctx, acc, []string{fmt.Sprintf("s%d@archive.test", i)}); err != nil {
			t.Fatal(err)
		}
		*a = acc
	}
	for _, a := range f.accounts() {
		if _, own := accountStore(t, f.c, a.ID); !own {
			t.Fatalf("account %s is not on its own store", a.Name)
		}
	}
	f.encFolder, f.plainFol = f.folder(t, f.enc), f.folder(t, f.plain)
	storetest.SetContentState(t, url, f.enc.ID, store.ContentOn)
	storetest.SetContentState(t, url, f.senc.ID, store.ContentOn)
	return f
}

func (f *writeFixture) accounts() []*store.Account {
	var out []*store.Account
	for _, a := range []*store.Account{f.enc, f.plain, f.senc, f.splain} {
		if a != nil {
			out = append(out, a)
		}
	}
	return out
}

func (f *writeFixture) folder(t *testing.T, a *store.Account) int64 {
	t.Helper()
	fo, err := f.st.GetOrCreateFolder(f.ctx, a.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.ResetFolder(f.ctx, fo.ID, 1); err != nil {
		t.Fatal(err)
	}
	return fo.ID
}

func (f *writeFixture) storeOf(t *testing.T, a *store.Account) int64 {
	t.Helper()
	id, _ := accountStore(t, f.c, a.ID)
	return id
}

// writeMeta is message n with every content field holding a marker.
func writeMeta(n int) store.MessageMeta {
	sent := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	return store.MessageMeta{
		SHA256: fmt.Sprintf("d1%062x", n), Size: 100 + int64(n), StoredPath: fmt.Sprintf("p%d", n), SentAt: &sent,
		MessageID: fmt.Sprintf("zøqmsgid%d@example.com", n), Subject: fmt.Sprintf("Rechnung zäqsubject%d", n),
		From: "Zöqsender <a@example.com>",
		IndexData: store.IndexData{
			BodyText: "Grüße zêqbody " + strings.Repeat("lang ", 80), To: "züqrecipient <b@example.com>", Cc: "c@example.com",
			AttachmentNames: []string{"zæqfile.pdf", "zweite.txt"}, HasAttachment: true,
			InReplyTo: "zéqreply@example.com", ReferenceIDs: []string{"zèqref@example.com", "zéqreply@example.com"}, ThreadID: "zèqref@example.com",
		},
	}
}

func (f *writeFixture) save(t *testing.T, folder int64, uid uint32, metas ...store.MessageMeta) error {
	t.Helper()
	locs := make([]store.Location, len(metas))
	for i := range metas {
		locs[i] = store.Location{FolderID: folder, UIDValidity: 1, UID: uid + uint32(i)} //nolint:gosec // small test counts
	}
	_, err := f.st.SaveBatch(f.ctx, folder, uid+uint32(len(metas)), metas, locs) //nolint:gosec // small test counts
	return err
}

// rowOf is the row of sha in the account's store.
func (f *writeFixture) rowOf(t *testing.T, a *store.Account, sha string) storetest.MessageRow {
	t.Helper()
	for _, r := range storetest.Messages(t, f.url, f.keys, f.storeOf(t, a)) {
		if r.SHA256 == sha {
			return r
		}
	}
	t.Fatalf("no row %s in account %s", sha, a.Name)
	return storetest.MessageRow{}
}

// expectSealed checks a sealed row against the plaintext row of the same
// message: no plaintext column holds anything, the sealed values open to
// the plaintext row's fields, and the tokens and tags are those of the
// content under the current key.
func (f *writeFixture) expectSealed(t *testing.T, sealed, plain storetest.MessageRow, tokens ...[2]string) {
	t.Helper()
	if sealed.CryptVersion != 1 || sealed.KeyID != int(f.keys.Current()) {
		t.Fatalf("row %s: crypt_version %d, key %d", sealed.SHA256, sealed.CryptVersion, sealed.KeyID)
	}
	if plain.CryptVersion != 0 {
		t.Fatalf("the plaintext row %s is sealed", plain.SHA256)
	}
	empty := storetest.MessageContent{}
	if fmt.Sprint(sealed.Plain) != fmt.Sprint(empty) {
		t.Errorf("sealed row %s has plaintext: %+v", sealed.SHA256, sealed.Plain)
	}
	got, want := sealed.Content, plain.Content
	got.Preview = ""
	if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
		t.Errorf("sealed content\n%q\nplaintext row\n%q", got, want)
	}
	if want := []rune(plain.Content.Body); len(want) > 240 && sealed.Content.Preview != string(want[:240]) || len(want) <= 240 && sealed.Content.Preview != plain.Content.Body {
		t.Errorf("preview %q", sealed.Content.Preview)
	}
	if sealed.HasAttachment != plain.HasAttachment {
		t.Error("has_attachment differs")
	}
	x, err := f.keys.Indexer(f.keys.Current())
	if err != nil {
		t.Fatal(err)
	}
	if tokens == nil {
		tokens = metaTokens
	}
	for _, tok := range tokens {
		if !slices.Contains(sealed.Tokens, x.Token(tok[0], tok[1])) {
			t.Errorf("row %s has no token for %v", sealed.SHA256, tok)
		}
	}
	if sealed.IDTag != x.Tag(plain.Content.MessageID) || sealed.InReplyToTag != x.Tag(plain.Content.InReplyTo) || sealed.ThreadTag != x.Tag(plain.Content.ThreadID) {
		t.Errorf("tags %s %s %s", sealed.IDTag, sealed.InReplyToTag, sealed.ThreadTag)
	}
	var refs []string
	for _, r := range plain.Content.ReferenceIDs {
		refs = append(refs, x.Tag(r))
	}
	if !slices.Equal(sealed.ReferenceTags, refs) {
		t.Errorf("reference tags %v", sealed.ReferenceTags)
	}
}

// metaTokens are tokens a sealed row of writeMeta has: full text, word
// prefixes of the short fields, short words.
var metaTokens = [][2]string{{"t", "rechnung"}, {"t", "grüße"}, {"s", "rec"}, {"s", "rechnung"}, {"s", "zäq"}, {"f", "zöqsender"}, {"f", "com"},
	{"r", "züq"}, {"r", "c"}, {"a", "zæqfile"}, {"a", "pdf"}}

// batchMeta is writeMeta(n) with a sender and a body of its own, so that
// each row of a batch has full-text words no other row has: words that
// end in a digit, which every configuration keeps as they are (#116).
func batchMeta(n int) store.MessageMeta {
	m := writeMeta(n)
	m.From = fmt.Sprintf("Zöqsender%d <a%d@example.com>", n, n)
	m.BodyText = fmt.Sprintf("Grüße zêqbody%d ", n) + strings.Repeat("lang ", 80)
	return m
}

// batchTokens are the full-text tokens only row n of batchMeta has.
func batchTokens(n int) [][2]string {
	return [][2]string{{"t", fmt.Sprintf("zäqsubject%d", n)}, {"t", fmt.Sprintf("zöqsender%d", n)}, {"t", fmt.Sprintf("zêqbody%d", n)}}
}

// TestSaveBatchSeals: a save into the store of an account whose content
// encryption is on, or enabling, writes sealed rows; into an account that
// is off, plaintext rows, as before. The sealed values open to the
// plaintext row's fields, and each row of a batch has its own full-text
// tokens and none of the other rows' (#116). Counter-proofs: write the
// subject in plaintext as well (InsertSealedMessage with a subject): the
// save fails on the form CHECK and the test fails at "save"; reverse the
// bodies in ContentLexemes (unnest(array_reverse($3::text[]))) or the
// lexemes in placeLexemes (slices.Reverse(out)): rows 1 and 3 swap
// bodies, and the test fails at "row ... has no token for [t zêqbody1]".
func TestSaveBatchSeals(t *testing.T) {
	f := newWriteFixture(t)
	batch := []store.MessageMeta{batchMeta(1), batchMeta(2), batchMeta(3)}
	if err := f.save(t, f.encFolder, 1, batch...); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := f.save(t, f.plainFol, 1, batch...); err != nil {
		t.Fatalf("save: %v", err)
	}
	storetest.SetContentState(t, f.url, f.enc.ID, store.ContentEnabling)
	if err := f.save(t, f.encFolder, 4, batchMeta(4)); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := f.save(t, f.plainFol, 4, batchMeta(4)); err != nil {
		t.Fatalf("save: %v", err)
	}
	x, err := f.keys.Indexer(f.keys.Current())
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 4; n++ {
		sha := batchMeta(n).SHA256
		sealed := f.rowOf(t, f.enc, sha)
		f.expectSealed(t, sealed, f.rowOf(t, f.plain, sha), batchTokens(n)...)
		for o := 1; o <= 4; o++ {
			if o == n {
				continue
			}
			for _, tok := range batchTokens(o) {
				if slices.Contains(sealed.Tokens, x.Token(tok[0], tok[1])) {
					t.Errorf("row %d has the token %v of row %d", n, tok, o)
				}
			}
		}
	}
}

// TestSealedRowTokens: the exact token set of one sealed row. Full text:
// the lexemes of subject (simple, german, english), sender (simple) and
// body (all three), so the stems "haus" and "run" of the body; short
// fields: every prefix of 3 to 24 characters of a word, a shorter word as
// itself, so a 36-character subject word gives no prefix past 24 and no
// full-word token. The lexemes were read from to_tsvector on PostgreSQL
// 18. Counter-proofs: maxPrefixRunes = 1000, minPrefixRunes = 2, and the
// body in simple only in ContentLexemes: each fails at "tokens".
func TestSealedRowTokens(t *testing.T) {
	f := newWriteFixture(t)
	const long = "donaudampfschifffahrtsgesellschaften" // ASCII: bytes are characters
	meta := store.MessageMeta{
		SHA256: fmt.Sprintf("d2%062x", 1), Size: 100, StoredPath: "p", Subject: "Donaudampfschifffahrtsgesellschaften",
		From:      "Ab <x@example.de>",
		IndexData: store.IndexData{BodyText: "running Häuser", To: "cd@ef.gh", AttachmentNames: []string{"a.pdf"}, HasAttachment: true},
	}
	if err := f.save(t, f.encFolder, 1, meta); err != nil {
		t.Fatalf("save: %v", err)
	}
	want := [][2]string{
		{"t", "ab"}, {"t", "donaudampfschifffahrtsgesellschaft"}, {"t", long}, {"t", "haus"}, {"t", "häuser"},
		{"t", "run"}, {"t", "running"}, {"t", "x@example.de"},
		{"f", "ab"}, {"f", "x"}, {"f", "exa"}, {"f", "exam"}, {"f", "examp"}, {"f", "exampl"}, {"f", "example"}, {"f", "de"},
		{"r", "cd"}, {"r", "ef"}, {"r", "gh"},
		{"a", "a"}, {"a", "pdf"},
	}
	for n := 3; n <= 24; n++ {
		want = append(want, [2]string{"s", long[:n]})
	}
	x, err := f.keys.Indexer(f.keys.Current())
	if err != nil {
		t.Fatal(err)
	}
	var wantTokens []string
	for _, w := range want {
		wantTokens = append(wantTokens, x.Token(w[0], w[1]))
	}
	slices.Sort(wantTokens)
	got := slices.Clone(f.rowOf(t, f.enc, meta.SHA256).Tokens)
	slices.Sort(got)
	if !slices.Equal(got, wantTokens) {
		var missing []string
		for _, tok := range wantTokens {
			if !slices.Contains(got, tok) {
				missing = append(missing, fmt.Sprint(want[slices.IndexFunc(want, func(w [2]string) bool { return x.Token(w[0], w[1]) == tok })]))
			}
		}
		t.Fatalf("tokens: %d, want %d; missing %v", len(got), len(wantTokens), missing)
	}
}

// TestSaveBatchWithoutKeys: without the content keys, a save into an
// encrypted account's store fails with ErrKeysNotOpen and stores nothing;
// a save into an account that is off still works. Counter-proof: let
// newMessageWriter return without sealing when the keys are not open (the
// rows then go in as plaintext): the trigger refuses them, the error is
// not ErrKeysNotOpen, and the test fails at "save without keys".
func TestSaveBatchWithoutKeys(t *testing.T) {
	f := newWriteFixture(t)
	f.st.SetContentKeys(nil)
	err := f.save(t, f.encFolder, 1, writeMeta(1))
	if !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		t.Fatalf("save without keys: %v", err)
	}
	if strings.Contains(err.Error(), "zäq") {
		t.Errorf("the error names content: %v", err)
	}
	if n := f.count(t, `SELECT count(*) FROM messages`); n != 0 {
		t.Fatalf("%d rows stored", n)
	}
	if err := f.save(t, f.plainFol, 1, writeMeta(1)); err != nil {
		t.Fatal(err)
	}
}

func (f *writeFixture) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := f.c.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// journalFolder is the smtp account's journal folder.
func (f *writeFixture) journalFolder(t *testing.T, a *store.Account) int64 {
	t.Helper()
	var id int64
	if err := f.c.QueryRow(f.ctx, `SELECT id FROM folders WHERE account_id = $1 AND name = $2`, a.ID, store.SMTPFolder).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestJournalBatchSeals: the journal import's and the fill's batch
// (saveIntoJournal) seals into an encrypted smtp account. Counter-proof:
// always take the plaintext insert in saveIntoJournal: the trigger
// refuses the row and the test fails at "import".
func TestJournalBatchSeals(t *testing.T) {
	f := newWriteFixture(t)
	for _, a := range []*store.Account{f.senc, f.splain} {
		imp := &store.SMTPImport{AccountID: a.ID, Label: "x", Format: "eml", Source: "/x"}
		if err := f.st.CreateSMTPImport(f.ctx, imp); err != nil {
			t.Fatal(err)
		}
		folder := f.journalFolder(t, a)
		if _, _, err := f.st.SaveJournalImportBatch(f.ctx, folder, imp.ID, []store.MessageMeta{writeMeta(1)}, []store.Location{{FolderID: folder}}); err != nil {
			t.Fatalf("import: %v", err)
		}
	}
	sha := writeMeta(1).SHA256
	f.expectSealed(t, f.rowOf(t, f.senc, sha), f.rowOf(t, f.splain, sha))
}

// receive delivers meta to a with the recipients.
func (f *writeFixture) receive(t *testing.T, a *store.Account, meta store.MessageMeta, rcpts ...string) store.ReceiveResult {
	t.Helper()
	env := store.Envelope{MailFrom: "zûqenvfrom@example.com", RcptTo: rcpts, ReceivedAt: time.Now(), HELO: "zçqhelo.example"}
	res, err := f.st.ReceiveMessage(f.ctx, a.ID, meta, env, func() bool { return true })
	if err != nil {
		t.Fatalf("receive into %s: %v", a.Name, err)
	}
	return res
}

// locationOf is the id of sha's location in a's journal folder.
func (f *writeFixture) locationOf(t *testing.T, a *store.Account, sha string) int64 {
	t.Helper()
	var id int64
	if err := f.c.QueryRow(f.ctx, `SELECT l.id FROM message_locations l JOIN folders fo ON fo.id = l.folder_id
		WHERE fo.account_id = $1 AND l.message_sha256 = $2`, a.ID, sha).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestReceiveMessageSeals: SMTP into an encrypted smtp account seals the
// row and the envelope; a retry with a new recipient opens the sealed
// envelope, merges and seals it again; a retry with known recipients
// changes nothing. The plaintext account gets the same as plaintext.
// Counter-proof: write the envelope in plaintext whatever its row's form
// (writeEnvelope calling InsertEnvelope only): the test fails at
// "envelope form after the first delivery" (with the account enabling;
// on, the trigger refuses the delivery).
func TestReceiveMessageSeals(t *testing.T) {
	f := newWriteFixture(t)
	storetest.SetContentState(t, f.url, f.senc.ID, store.ContentEnabling)
	meta := writeMeta(1)
	for _, a := range []*store.Account{f.senc, f.splain} {
		if res := f.receive(t, a, meta, "zýqenvrcpt@example.com"); !res.New || res.AddedRecipients != 1 {
			t.Fatalf("first delivery: %+v", res)
		}
		e, _ := storetest.Envelope(t, f.url, f.keys, f.locationOf(t, a, meta.SHA256))
		if want := map[int64]int{f.senc.ID: 1, f.splain.ID: 0}[a.ID]; e.CryptVersion != want {
			t.Fatalf("envelope form after the first delivery to %s: %d", a.Name, e.CryptVersion)
		}
		if res := f.receive(t, a, meta, "ZÝQENVRCPT@example.com", "zweite@example.com"); res.New || res.AddedRecipients != 1 {
			t.Fatalf("retry: %+v", res)
		}
		if res := f.receive(t, a, meta, "zweite@example.com"); res.AddedRecipients != 0 {
			t.Fatalf("second retry: %+v", res)
		}
	}
	f.expectSealed(t, f.rowOf(t, f.senc, meta.SHA256), f.rowOf(t, f.splain, meta.SHA256))
	sealed, ok := storetest.Envelope(t, f.url, f.keys, f.locationOf(t, f.senc, meta.SHA256))
	if !ok || sealed.CryptVersion != 1 {
		t.Fatalf("envelope form: %+v", sealed)
	}
	plain, _ := storetest.Envelope(t, f.url, f.keys, f.locationOf(t, f.splain, meta.SHA256))
	if plain.CryptVersion != 0 || sealed.MailFrom != plain.MailFrom || sealed.HELO != plain.HELO || !slices.Equal(sealed.RcptTo, plain.RcptTo) ||
		!slices.Equal(plain.RcptTo, []string{"zýqenvrcpt@example.com", "zweite@example.com"}) {
		t.Fatalf("sealed %+v, plaintext %+v", sealed, plain)
	}
	x, _ := f.keys.Indexer(f.keys.Current())
	for _, w := range []string{"zýq", "zýqenvrcpt", "exa", "zwe", "com"} {
		if !slices.Contains(sealed.Tokens, x.Token("e", w)) {
			t.Errorf("no envelope token for %q", w)
		}
	}
}

// TestEnvelopeTakesRowForm (the form rule, finding 2 of the plan review):
// an smtp account of a deduplicating group receives a message onto the
// group's row; it is then switched to its own store and is enabling. An
// SMTP retry of that message merges into the envelope of the location on
// the group's plaintext row: the envelope stays plaintext. A new message
// goes into the account's store sealed, with a sealed envelope.
// Counter-proof: choose the envelope's form by the account's state
// (sealsInto of the account's store instead of the row's crypt_version in
// mergeRecipients): the retry tries a sealed envelope on the group row,
// the trigger refuses it, and the test fails at "retry".
func TestEnvelopeTakesRowForm(t *testing.T) {
	f := newWriteFixture(t)
	dedup, err := f.st.CreateGroupWith(f.ctx, "Dedup", true)
	if err != nil {
		t.Fatal(err)
	}
	gina, err := f.st.CreateUserInGroup(f.ctx, store.NewUser{Name: "gina", PasswordHash: "h", GroupID: dedup.ID})
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Name: "g", Enabled: true, OwnerID: &gina.ID}
	if err := f.st.CreateSMTPAccount(f.ctx, acc, []string{"g@archive.test"}); err != nil {
		t.Fatal(err)
	}
	grp, own := accountStore(t, f.c, acc.ID)
	if own {
		t.Fatal("g is not on its group's store")
	}
	meta := writeMeta(1)
	f.receive(t, acc, meta, "erste@example.com")
	if _, err := f.st.SwitchStore(f.ctx, acc.ID, store.SwitchSeparate); err != nil {
		t.Fatal(err)
	}
	storetest.SetContentState(t, f.url, acc.ID, store.ContentEnabling)
	env := store.Envelope{MailFrom: "a@example.com", RcptTo: []string{"zweite@example.com"}, ReceivedAt: time.Now(), HELO: "mx"}
	res, err := f.st.ReceiveMessage(f.ctx, acc.ID, meta, env, func() bool { return true })
	if err != nil || res.New || res.AddedRecipients != 1 {
		t.Fatalf("retry: %+v %v", res, err)
	}
	loc := f.locationOf(t, acc, meta.SHA256)
	if e, _ := storetest.Envelope(t, f.url, f.keys, loc); e.CryptVersion != 0 || !slices.Equal(e.RcptTo, []string{"erste@example.com", "zweite@example.com"}) {
		t.Fatalf("envelope on the group row: %+v", e)
	}
	if r := storetest.Messages(t, f.url, f.keys, grp); len(r) != 1 || r[0].CryptVersion != 0 {
		t.Fatalf("group row %+v", r)
	}
	other := writeMeta(2)
	f.receive(t, acc, other, "dritte@example.com")
	if e, _ := storetest.Envelope(t, f.url, f.keys, f.locationOf(t, acc, other.SHA256)); e.CryptVersion != 1 || !slices.Equal(e.RcptTo, []string{"dritte@example.com"}) {
		t.Fatalf("envelope of the new message: %+v", e)
	}
	if r := f.rowOf(t, acc, other.SHA256); r.CryptVersion != 1 {
		t.Fatal("the new message is not sealed")
	}
}

// texts are the attachment texts of the tests.
func texts() []store.AttachmentText {
	return []store.AttachmentText{
		{Part: 1, Filename: "zæqfile.pdf", Status: "ok", Text: "Zahlungserinnerung zîqtext"},
		{Part: 2, Filename: "kaputt.pdf", Status: "failed"},
	}
}

// expectTexts checks the attachment texts of sha in a against texts(), in
// the form want.
func (f *writeFixture) expectTexts(t *testing.T, a *store.Account, sha string, want int) {
	t.Helper()
	got := storetest.AttachmentTexts(t, f.url, f.keys, f.storeOf(t, a), sha)
	if len(got) != 2 {
		t.Fatalf("%d attachment texts", len(got))
	}
	exp := texts()
	for i, g := range got {
		if g.CryptVersion != want || g.Filename != exp[i].Filename || g.Status != exp[i].Status || g.Text != exp[i].Text || g.HasText != (exp[i].Status == "ok") {
			t.Errorf("attachment text %d: %+v", i, g)
		}
	}
	if want == 0 {
		return
	}
	x, _ := f.keys.Indexer(f.keys.Current())
	for _, tok := range [][2]string{{"t", "zahlungserinnerung"}, {"a", "zæq"}, {"a", "pdf"}} {
		if !slices.Contains(got[0].Tokens, x.Token(tok[0], tok[1])) {
			t.Errorf("no token %v in %v", tok, got[0].Tokens)
		}
	}
}

// TestAttachmentTextsSealed: the attachment texts of a sealed row are
// sealed, file name and text, with their tokens; those of a plaintext row
// stay plaintext. Counter-proof: drop the form branch of
// SaveAttachmentTexts (always the plaintext insert): with the account on,
// the trigger refuses the text and the test fails at "save texts".
func TestAttachmentTextsSealed(t *testing.T) {
	f := newWriteFixture(t)
	meta := writeMeta(1)
	for _, a := range []struct {
		acc    *store.Account
		folder int64
	}{{f.enc, f.encFolder}, {f.plain, f.plainFol}} {
		if err := f.save(t, a.folder, 1, meta); err != nil {
			t.Fatal(err)
		}
		saved, err := f.st.SaveAttachmentTexts(f.ctx, store.MessageKey{Store: f.storeOf(t, a.acc), SHA256: meta.SHA256}, texts(), nil, 0)
		if err != nil || !saved.Stored {
			t.Fatalf("save texts: %v %v", saved.Stored, err)
		}
	}
	f.expectTexts(t, f.enc, meta.SHA256, 1)
	f.expectTexts(t, f.plain, meta.SHA256, 0)
}

// reindexed is new index data for writeMeta(1).
func reindexed(sha string, st int64) store.Indexed {
	return store.Indexed{SHA256: sha, Store: st, IndexData: store.IndexData{
		BodyText: "neu zêqbody", To: "neu <n@example.com>", AttachmentNames: []string{"zæqanders.pdf"}, HasAttachment: true,
		InReplyTo: "zéqneu@example.com", ReferenceIDs: []string{"zéqneu@example.com"}, ThreadID: "zéqneu@example.com",
	}}
}

// TestSetIndexDataSealed: a reindex of a sealed row writes its new index
// data sealed and keeps its subject, From and Message-ID from its
// sealed_meta; a plaintext row is updated as before. Counter-proof: take
// the subject from the reindex instead of the opened sealed_meta (an
// empty subject): the comparison with the plaintext row fails.
func TestSetIndexDataSealed(t *testing.T) {
	f := newWriteFixture(t)
	meta := writeMeta(1)
	for _, a := range []struct {
		acc    *store.Account
		folder int64
	}{{f.enc, f.encFolder}, {f.plain, f.plainFol}} {
		if err := f.save(t, a.folder, 1, meta); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.c.Exec(f.ctx, `UPDATE messages SET index_version = 0`); err != nil {
		t.Fatal(err)
	}
	n, err := f.st.SetIndexData(f.ctx, []store.Indexed{reindexed(meta.SHA256, f.storeOf(t, f.enc)), reindexed(meta.SHA256, f.storeOf(t, f.plain))})
	if err != nil || n != 2 {
		t.Fatalf("reindex: %d %v", n, err)
	}
	sealed, plain := f.rowOf(t, f.enc, meta.SHA256), f.rowOf(t, f.plain, meta.SHA256)
	f.expectSealed(t, sealed, plain, [2]string{"t", "neu"}, [2]string{"s", "rec"}, [2]string{"r", "neu"}, [2]string{"a", "zæqanders"})
	if sealed.Content.Subject != meta.Subject || sealed.Content.To != "neu <n@example.com>" || sealed.Content.Body != "neu zêqbody" {
		t.Fatalf("reindexed content %+v", sealed.Content)
	}
	if f.count(t, `SELECT count(*) FROM messages WHERE index_version = $1`, store.IndexVersion) != 2 {
		t.Fatal("index_version not set")
	}
	// Without the keys, a sealed row is not reindexed, and nothing is.
	if _, err := f.c.Exec(f.ctx, `UPDATE messages SET index_version = 0`); err != nil {
		t.Fatal(err)
	}
	f.st.SetContentKeys(nil)
	if _, err := f.st.SetIndexData(f.ctx, []store.Indexed{reindexed(meta.SHA256, f.storeOf(t, f.plain)), reindexed(meta.SHA256, f.storeOf(t, f.enc))}); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		t.Fatalf("reindex without keys: %v", err)
	}
	if f.count(t, `SELECT count(*) FROM messages WHERE index_version = 0`) != 2 {
		t.Fatal("a row was reindexed")
	}
}

// race runs fn in a goroutine and returns its result channel.
func race(fn func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	return done
}

func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(testwait.Limit(t)):
		t.Fatal("the writer did not finish")
		return nil
	}
}

// TestSaveRacesSwitch: a switch (the account locked FOR UPDATE, its state
// set to enabling) runs while a save starts; the save waits for the
// account's lock and then writes the row sealed; a save before the switch
// wrote plaintext. Counter-proof: read the account's state before
// lockAccountGroup (from GetAccount, outside the lock): the waiting save
// writes plaintext and the test fails at "after the switch".
func TestSaveRacesSwitch(t *testing.T) {
	f := newWriteFixture(t)
	storetest.SetContentState(t, f.url, f.enc.ID, store.ContentOff)
	if err := f.save(t, f.encFolder, 1, writeMeta(1)); err != nil {
		t.Fatal(err)
	}
	tx, err := f.c.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, f.enc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(f.ctx, `UPDATE accounts SET content_encryption = 'enabling' WHERE id = $1`, f.enc.ID); err != nil {
		t.Fatal(err)
	}
	done := race(func() error { return f.save(t, f.encFolder, 2, writeMeta(2)) })
	waitForLockWait(t, f.c2(t), done)
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	if r := f.rowOf(t, f.enc, writeMeta(1).SHA256); r.CryptVersion != 0 {
		t.Error("before the switch: sealed")
	}
	if r := f.rowOf(t, f.enc, writeMeta(2).SHA256); r.CryptVersion != 1 {
		t.Error("after the switch: plaintext")
	}
}

// TestSaveRacesStoreSwitch: a switch that also moves the account from its
// group's store to its own store (store_switch, then enabling) runs while
// a save starts, by folder (SaveBatch) and by account (ReceiveMessage,
// which already waits at ShareAccount); the save waits for the account's
// lock and then writes a sealed row into the new store. Counter-proofs:
// join message_stores in the lock statements again: "folder" fails with
// "not found" at "save after the switch"; read own_store with a scalar
// subquery in LockFolderAccountGroup instead: "folder" writes plaintext
// into the own store and fails at "after the switch"; set OwnStore to
// false after StoreAccount: both fail at "after the switch".
func TestSaveRacesStoreSwitch(t *testing.T) {
	for _, path := range []string{"folder", "account"} {
		t.Run(path, func(t *testing.T) {
			f := newWriteFixture(t)
			dedup, err := f.st.CreateGroupWith(f.ctx, "Dedup", true)
			if err != nil {
				t.Fatal(err)
			}
			gina, err := f.st.CreateUserInGroup(f.ctx, store.NewUser{Name: "gina", PasswordHash: "h", GroupID: dedup.ID})
			if err != nil {
				t.Fatal(err)
			}
			acc := &store.Account{Kind: store.KindImport, Name: "g", OwnerID: &gina.ID}
			var save func() error
			if path == "folder" {
				if err := f.st.CreateAccount(f.ctx, acc); err != nil {
					t.Fatal(err)
				}
				folder := f.folder(t, acc)
				save = func() error { return f.save(t, folder, 1, writeMeta(1)) }
			} else {
				acc = &store.Account{Name: "gs", Enabled: true, OwnerID: &gina.ID}
				if err := f.st.CreateSMTPAccount(f.ctx, acc, []string{"gs@archive.test"}); err != nil {
					t.Fatal(err)
				}
				save = func() error {
					env := store.Envelope{MailFrom: "a@example.com", RcptTo: []string{"gs@archive.test"}, ReceivedAt: time.Now()}
					_, err := f.st.ReceiveMessage(f.ctx, acc.ID, writeMeta(1), env, func() bool { return true })
					return err
				}
			}
			old, own := accountStore(t, f.c, acc.ID)
			if own {
				t.Fatal("the account is not on its group's store")
			}
			tx, err := f.c.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(f.ctx) }()
			if _, err := tx.Exec(f.ctx, `SELECT store_switch($1)`, acc.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(f.ctx, `UPDATE accounts SET content_encryption = 'enabling' WHERE id = $1`, acc.ID); err != nil {
				t.Fatal(err)
			}
			done := race(save)
			waitForLockWait(t, f.c2(t), done)
			if err := tx.Commit(f.ctx); err != nil {
				t.Fatal(err)
			}
			if err := waitDone(t, done); err != nil {
				t.Fatalf("save after the switch: %v", err)
			}
			st, own := accountStore(t, f.c, acc.ID)
			if !own || st == old {
				t.Fatal("not switched")
			}
			rows := storetest.Messages(t, f.url, f.keys, st)
			if len(rows) != 1 || rows[0].CryptVersion != 1 {
				t.Fatalf("after the switch: %+v", rows)
			}
			if n := len(storetest.Messages(t, f.url, f.keys, old)); n != 0 {
				t.Fatalf("%d rows in the group's store", n)
			}
		})
	}
}

// c2 is a second connection, for waiting while c holds a transaction.
func (f *writeFixture) c2(t *testing.T) *pgx.Conn {
	t.Helper()
	return connect(t, f.url)
}

// convert seals the plaintext row sha of a's store in tx, as the
// conversion job will: the row FOR UPDATE, its content sealed, its
// envelopes too; it returns once the row is converted (uncommitted).
func (f *writeFixture) convert(t *testing.T, tx pgx.Tx, a *store.Account, sha string) {
	t.Helper()
	st := f.storeOf(t, a)
	var c storetest.MessageContent
	if err := tx.QueryRow(f.ctx, `SELECT coalesce(subject, ''), coalesce(from_addr, ''), coalesce(message_id, ''), coalesce(body_text, '')
		FROM messages WHERE sha256 = $1 AND store_id = $2 FOR UPDATE`, sha, st).Scan(&c.Subject, &c.From, &c.MessageID, &c.Body); err != nil {
		t.Fatal(err)
	}
	meta, body := storetest.SealMessage(t, f.keys, st, sha, c)
	if _, err := tx.Exec(f.ctx, `UPDATE messages SET subject = NULL, from_addr = NULL, message_id = NULL, body_text = NULL, to_addr = NULL,
		cc_addr = NULL, attachment_names = NULL, in_reply_to = NULL, reference_ids = '{}', thread_id = NULL,
		crypt_version = 1, crypt_key_id = $3, sealed_meta = $4, sealed_body = $5, tokens = '', reference_tags = '{}'
		WHERE sha256 = $1 AND store_id = $2`, sha, st, int16(f.keys.Current()), meta, body); err != nil { //nolint:gosec // key id 1
		t.Fatal(err)
	}
	rows, err := tx.Query(f.ctx, `SELECT e.location_id, e.mail_from, e.rcpt_to, e.helo FROM envelopes e JOIN message_locations l ON l.id = e.location_id
		WHERE l.store_id = $1 AND l.message_sha256 = $2`, st, sha)
	if err != nil {
		t.Fatal(err)
	}
	type env struct {
		loc        int64
		from, helo string
		rcpt       []string
	}
	var envs []env
	for rows.Next() {
		var e env
		if err := rows.Scan(&e.loc, &e.from, &e.rcpt, &e.helo); err != nil {
			t.Fatal(err)
		}
		envs = append(envs, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, e := range envs {
		sealed := storetest.SealEnvelope(t, f.keys, e.loc, e.from, e.rcpt, e.helo)
		tags := storetest.AddressTags(t, f.keys, store.EnvelopeAddressKeys(e.from, e.rcpt)...)
		if _, err := tx.Exec(f.ctx, `UPDATE envelopes SET mail_from = NULL, rcpt_to = NULL, rcpt_text = NULL, helo = '',
			crypt_version = 1, crypt_key_id = $2, sealed = $3, rcpt_tokens = '', addr_keys = $4 WHERE location_id = $1`,
			e.loc, int16(f.keys.Current()), sealed, tags); err != nil { //nolint:gosec // key id 1
			t.Fatal(err)
		}
	}
}

// conversionRace: a plaintext row of an enabling account is converted by
// a test transaction while writer runs; the writer waits for the row's
// lock and then writes in the row's new form. It returns the writer's
// error.
func (f *writeFixture) conversionRace(t *testing.T, a *store.Account, sha string, writer func() error) error {
	t.Helper()
	tx, err := f.c.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	f.convert(t, tx, a, sha)
	done := race(writer)
	waitForLockWait(t, f.c2(t), done)
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	return waitDone(t, done)
}

// TestAttachmentTextsRaceConversion (finding 3): attachment texts written
// while the row is converted land sealed. Counter-proof: read the row's
// form without its lock (LockMessageForText without FOR SHARE): the
// writer reads plaintext before the conversion commits, writes plaintext
// texts on the sealed row, and the test fails at "form".
func TestAttachmentTextsRaceConversion(t *testing.T) {
	f := newWriteFixture(t)
	storetest.SetContentState(t, f.url, f.enc.ID, store.ContentOff)
	meta := writeMeta(1)
	if err := f.save(t, f.encFolder, 1, meta); err != nil {
		t.Fatal(err)
	}
	storetest.SetContentState(t, f.url, f.enc.ID, store.ContentEnabling)
	k := store.MessageKey{Store: f.storeOf(t, f.enc), SHA256: meta.SHA256}
	err := f.conversionRace(t, f.enc, meta.SHA256, func() error {
		_, err := f.st.SaveAttachmentTexts(f.ctx, k, texts(), nil, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.expectTexts(t, f.enc, meta.SHA256, 1)
}

// TestSetIndexDataRacesConversion (finding 3): a reindex of a row that is
// converted meanwhile writes its index data sealed, keeping the subject
// the conversion sealed. Counter-proof: lock the row without FOR NO KEY
// UPDATE in LockMessageForIndex: the reindex reads the plaintext form,
// its plaintext update then fails on the sealed row's form CHECK, and the
// test fails at "reindex".
func TestSetIndexDataRacesConversion(t *testing.T) {
	f := newWriteFixture(t)
	storetest.SetContentState(t, f.url, f.enc.ID, store.ContentOff)
	meta := writeMeta(1)
	if err := f.save(t, f.encFolder, 1, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.Exec(f.ctx, `UPDATE messages SET index_version = 0`); err != nil {
		t.Fatal(err)
	}
	storetest.SetContentState(t, f.url, f.enc.ID, store.ContentEnabling)
	err := f.conversionRace(t, f.enc, meta.SHA256, func() error {
		n, err := f.st.SetIndexData(f.ctx, []store.Indexed{reindexed(meta.SHA256, f.storeOf(t, f.enc))})
		if err == nil && n != 1 {
			err = fmt.Errorf("%d rows", n)
		}
		return err
	})
	if err != nil {
		t.Fatalf("reindex: %v", err)
	}
	r := f.rowOf(t, f.enc, meta.SHA256)
	if r.CryptVersion != 1 || r.Content.Subject != meta.Subject || r.Content.To != "neu <n@example.com>" || r.Content.Body != "neu zêqbody" {
		t.Fatalf("row %+v", r)
	}
}

// TestEnvelopeMergeRacesConversion: an SMTP retry that merges recipients
// while the row and its envelope are converted waits for the row and
// merges into the sealed envelope. Counter-proof: read the row's form
// without the row's lock (LockLocationRow without FOR SHARE on the
// message): the retry reads the plaintext form, writes the merged
// envelope in plaintext on the sealed row, and the test fails at
// "recipients".
func TestEnvelopeMergeRacesConversion(t *testing.T) {
	f := newWriteFixture(t)
	storetest.SetContentState(t, f.url, f.senc.ID, store.ContentOff)
	meta := writeMeta(1)
	f.receive(t, f.senc, meta, "erste@example.com")
	storetest.SetContentState(t, f.url, f.senc.ID, store.ContentEnabling)
	err := f.conversionRace(t, f.senc, meta.SHA256, func() error {
		env := store.Envelope{MailFrom: "a@example.com", RcptTo: []string{"zweite@example.com"}, ReceivedAt: time.Now(), HELO: "mx"}
		_, err := f.st.ReceiveMessage(f.ctx, f.senc.ID, meta, env, func() bool { return true })
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	e, _ := storetest.Envelope(t, f.url, f.keys, f.locationOf(t, f.senc, meta.SHA256))
	if e.CryptVersion != 1 || !slices.Equal(e.RcptTo, []string{"erste@example.com", "zweite@example.com"}) {
		t.Fatalf("recipients: %+v", e)
	}
}

// purgeRace: a test transaction locks the account FOR UPDATE, as a purge
// batch does (lockPurge), while writer runs; once the writer waits, the
// transaction locks the message row FOR UPDATE, as the purge's delete of
// the row does, and commits. Neither may fail with a deadlock (40P01):
// the writer locks the account before the row.
func (f *writeFixture) purgeRace(t *testing.T, a *store.Account, sha string, writer func() error) {
	t.Helper()
	tx, err := f.c.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, a.ID); err != nil {
		t.Fatal(err)
	}
	done := race(writer)
	waitForLockWait(t, f.c2(t), done)
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM messages WHERE sha256 = $1 FOR UPDATE`, sha); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := waitDone(t, done); err != nil {
		t.Fatalf("writer: %v", err)
	}
}

// TestDependantsWaitForPurge (the lock order of the notes on #70, both
// reviews of #72): SetIndexData and SaveAttachmentTexts racing a purge of
// the account wait for the account before they lock the row, so the
// purge's row lock does not wait for them; neither side deadlocks. The
// row is plaintext in an account store, where the content trigger locks
// the account (content_store_on).
// Counter-proof: drop lockStoreAccounts from SetIndexData or
// SaveAttachmentTexts: the writer holds the row while the trigger waits
// for the account, the purge's row lock waits for the writer, and one of
// them fails with 40P01 ("deadlock detected").
func TestDependantsWaitForPurge(t *testing.T) {
	f := newWriteFixture(t)
	storetest.SetContentState(t, f.url, f.enc.ID, store.ContentOff)
	meta := writeMeta(1)
	if err := f.save(t, f.encFolder, 1, meta); err != nil {
		t.Fatal(err)
	}
	k := store.MessageKey{Store: f.storeOf(t, f.enc), SHA256: meta.SHA256}
	if _, err := f.c.Exec(f.ctx, `UPDATE messages SET index_version = 0`); err != nil {
		t.Fatal(err)
	}
	f.purgeRace(t, f.enc, meta.SHA256, func() error {
		n, err := f.st.SetIndexData(f.ctx, []store.Indexed{reindexed(meta.SHA256, k.Store)})
		if err == nil && n != 1 {
			err = fmt.Errorf("%d rows", n)
		}
		return err
	})
	f.purgeRace(t, f.enc, meta.SHA256, func() error {
		saved, err := f.st.SaveAttachmentTexts(f.ctx, k, texts(), nil, 0)
		if err == nil && !saved.Stored {
			err = errors.New("texts not stored")
		}
		return err
	})
	f.expectTexts(t, f.enc, meta.SHA256, 0)
}
