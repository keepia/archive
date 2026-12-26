package store_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/pklnx/archivum/internal/mime"
	"github.com/pklnx/archivum/internal/mime/mimetest"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
	"github.com/pklnx/archivum/internal/testwait"
)

// Texts too big for the search index (fittext.go, tokenSet.list). Every text
// here has blanks as usual: PostgreSQL's parser takes minutes for long text
// without any.

// lexemeBytes is what the lexemes of a body take, as fitText counts it; ok is
// false when PostgreSQL refuses the text.
func lexemeBytes(t *testing.T, st *store.Store, body string) (n int, ok bool) {
	t.Helper()
	lex, err := st.ContentLexemesForTest(context.Background(), []string{""}, []string{""}, []string{body})
	if state, coded := store.SQLState(err); coded && state == "54000" {
		return 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lex[0] {
		n += len(l) + 5
	}
	return n, true
}

// dense is at most n bytes of words made by word, cut at a character.
func dense(n int, word func(r *rand.Rand) string) string {
	r := rand.New(rand.NewPCG(2, 2)) //nolint:gosec // a fixed synthetic text
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(word(r))
	}
	return strings.ToValidUTF8(b.String()[:n], "")
}

func pick(r *rand.Rand, from []rune, n int) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = from[r.IntN(len(from))]
	}
	return string(b)
}

var (
	ascii   = []rune("abcdefghijklmnopqrstuvwxyz")
	umlauts = []rune("abcdefghijklmnopqrstuvwxyzäöüéèàßäöüéèàßäöüéèàß")
	endings = []string{"en", "ung", "ungen", "ing", "ings", "ed", "es", "er", "lich", "ly", "ation", "ations"}
)

// densest are the kinds of text with the most lexeme bytes per byte found.
var densest = map[string]func(r *rand.Rand) string{
	"ascii":     func(r *rand.Rand) string { return pick(r, ascii, 5) + "ly-" + pick(r, ascii, 5) + "ly " },
	"umlauts 4": func(r *rand.Rand) string { return pick(r, umlauts, 4) + "ly-" + pick(r, umlauts, 4) + "ly " },
	"umlauts 3": func(r *rand.Rand) string {
		return pick(r, umlauts, 3) + endings[r.IntN(len(endings))] + "-" + pick(r, umlauts, 3) + endings[r.IntN(len(endings))] + " "
	},
	"codes": func(r *rand.Rand) string { return pick(r, ascii, 4) + "-" + pick(r, ascii, 4) + "\n" },
}

// TestFitText: a text too big for the index is shortened to a start that ends
// at a blank, and saves with a subject and a sender of 2,000 dense bytes,
// plaintext and sealed; ordinary words and a list of codes of 256 KiB stay
// whole. A cut never splits a character.
//
// Counter-proofs: drop the loop from fitText: the save fails with 54000; set
// maxLexemeBytes to 500,000: the codes are cut; cut at a byte in shorten: a
// split character.
func TestFitText(t *testing.T) {
	f := newWriteFixture(t)
	fit := func(text string) string {
		m := store.MessageMeta{BodyText: text}
		if err := f.st.FitBody(f.ctx, &m); err != nil {
			t.Fatal(err)
		}
		return m.BodyText
	}
	head := mimetest.TooLong(2000)[:2000]
	n := 0
	for name, text := range map[string]string{
		"words": mimetest.TooLong(250_000), "umlauts": dense(mime.MaxIndexText, densest["umlauts 4"]),
	} {
		got := fit(text)
		if len(got) >= len(text) || len(got) < store.AlwaysFits || !strings.HasPrefix(text, got) || !utf8.ValidString(got) ||
			!strings.ContainsAny(text[len(got):len(got)+1], " \n") {
			t.Errorf("%s: %d of %d bytes kept, ends %q", name, len(got), len(text), got[len(got)-20:])
		}
		t.Logf("%s: %d of %d bytes kept", name, len(got), len(text))
		for _, folder := range []int64{f.plainFol, f.encFolder} {
			n++
			m := writeMeta(n)
			m.Subject, m.From, m.BodyText = head, head, text
			if err := f.save(t, folder, uint32(n*10), m); err != nil { //nolint:gosec // small
				t.Errorf("%s, folder %d: %v", name, folder, err)
			}
		}
	}
	for name, text := range map[string]string{
		"codes": mimetest.Codes(mimetest.ManyCodes), "words": newSynthWords(1, 5000).text(mime.MaxIndexText),
	} {
		if len(text) <= store.AlwaysFits {
			t.Fatalf("%s: only %d bytes", name, len(text))
		}
		if got := fit(text); got != text {
			t.Errorf("%s: %d of %d bytes kept", name, len(got), len(text))
		}
	}
	for n := 1000; n < 1020; n++ {
		if s := store.Shorten(strings.Repeat("ü", n)); !utf8.ValidString(s) {
			t.Fatalf("a cut of %d characters splits one", n)
		}
	}
}

// TestFitTextTag: PostgreSQL skips what is inside a tag, so a cut that takes
// the end of the tag away can give more lexemes than the whole. Such a text
// is cut on until it fits.
//
// Counter-proof: accept the first cut without a check: the save fails with
// 54000.
func TestFitTextTag(t *testing.T) {
	f := newWriteFixture(t)
	all := dense(262_000, densest["umlauts 4"])
	at := func(n int) int { return n + strings.IndexByte(all[n:], ' ') }
	i, j := at(108_000), at(238_000)
	inside := dense(118_000, densest["ascii"])
	text := all[:i] + " <a " + inside + "> " + all[j:]
	whole, ok := lexemeBytes(t, f.st, text)
	if !ok || whole <= store.MaxLexemeBytes {
		t.Fatalf("the whole text has %d bytes of lexemes (accepted %v): no cut, or a test of nothing", whole, ok)
	}
	if first, ok := lexemeBytes(t, f.st, store.Shorten(text)); ok {
		t.Fatalf("the first cut fits: %d bytes of lexemes, the whole %d", first, whole)
	}
	m := writeMeta(1)
	m.BodyText = text
	if err := f.save(t, f.plainFol, 10, m); err != nil {
		t.Fatal(err)
	}
}

// TestFitTextOtherError: any other error than "too long" is returned, and the
// body stays as it is.
//
// Counter-proof: treat every error as too long: no error, a cut body.
func TestFitTextOtherError(t *testing.T) {
	st := storetest.New(t)
	st.OnFitCheck(st.Close) // every query fails from here on
	text := mimetest.TooLong(100_000)
	m := store.MessageMeta{BodyText: text}
	if err := st.FitBody(context.Background(), &m); err == nil || m.BodyText != text {
		t.Errorf("%v, %d of %d bytes", err, len(m.BodyText), len(text))
	}
}

// TestAlwaysFits: the densest texts known stay below maxLexemeBytes at the
// length fitText no longer checks.
//
// Counter-proof: alwaysFits at 256 KiB.
func TestAlwaysFits(t *testing.T) {
	st := storetest.New(t)
	for name, word := range densest {
		n, ok := lexemeBytes(t, st, dense(store.AlwaysFits, word))
		if !ok || n > store.MaxLexemeBytes {
			t.Errorf("%s: %d bytes of lexemes, accepted %v", name, n, ok)
		}
		t.Logf("%s: %.1f bytes per byte", name, float64(n)/float64(store.AlwaysFits))
	}
}

// TestFitChecksOneAtATime: while one check runs, another waits without a
// connection, and its wait ends with its context.
//
// Counter-proof: drop the wait slot from indexable: the second check starts
// while the first runs.
func TestFitChecksOneAtATime(t *testing.T) {
	st := storetest.New(t)
	ctx, stop := context.WithTimeout(context.Background(), testwait.Limit(t))
	defer stop()
	started, release := make(chan struct{}, 4), make(chan struct{})
	st.OnFitCheck(func() { started <- struct{}{}; <-release })
	text := newSynthWords(1, 500).text(70_000)
	check := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			m := store.MessageMeta{BodyText: text}
			done <- st.FitBody(ctx, &m)
		}()
		return done
	}
	first := check(ctx)
	select {
	case <-started:
	case err := <-first:
		t.Fatalf("no check: %v", err)
	}
	second, cancel := context.WithCancel(ctx)
	defer cancel()
	waiting := check(second)
	for st.FitCheckWaiters() == 0 {
		select {
		case <-started:
			close(release)
			<-first
			<-waiting
			t.Fatal("two checks at the same time")
		case <-ctx.Done():
			close(release)
			t.Fatal("the second check does not wait")
		default:
		}
	}
	if n := st.AcquiredConnsForTest(); n != 0 {
		t.Errorf("%d connections taken", n)
	}
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Errorf("the waiting check: %v", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Errorf("the first check: %v", err)
	}
	if err := <-check(ctx); err != nil { // the slot is free again
		t.Errorf("the next check: %v", err)
	}
}

// TestTokenLimit: a sealed row holds at most 80,659 tokens. Beyond that the
// longest words of the text are left out, the tokens of the short fields
// stay, and the mark says so; the list is the same each time. PostgreSQL
// takes it. At the limit, nothing is left out and there is no mark.
//
// Counter-proofs: drop the cap: the save fails with 54000; sort by token
// only: tokens of the short fields are missing; always set the mark: "at the
// limit"; add the mark on top: 80,660 tokens.
func TestTokenLimit(t *testing.T) {
	f := newWriteFixture(t)
	x, err := f.keys.Indexer(f.keys.Current())
	if err != nil {
		t.Fatal(err)
	}
	mark := x.Token("t", store.TermsLeftOut)
	m, codes := writeMeta(1), mimetest.Codes(mimetest.ManyCodes)
	m.BodyText = codes
	if err := f.save(t, f.encFolder, 10, m); err != nil {
		t.Fatal(err)
	}
	row := f.rowOf(t, f.enc, m.SHA256)
	has := map[string]bool{}
	for _, tok := range row.Tokens {
		has[tok] = true
	}
	if len(row.Tokens) != store.MaxTokens || !has[mark] || row.Content.Body != codes {
		t.Errorf("%d tokens, mark %v, body whole %v", len(row.Tokens), has[mark], row.Content.Body == codes)
	}
	for _, tok := range metaTokens {
		if tok[0] != "t" && !has[x.Token(tok[0], tok[1])] {
			t.Errorf("no token for %v", tok)
		}
	}
	lex, err := f.st.ContentLexemesForTest(f.ctx, []string{m.Subject}, []string{m.From}, []string{codes})
	if err != nil {
		t.Fatal(err)
	}
	kept, left, missing := 0, 1<<30, 0
	for _, l := range lex[0] {
		if has[x.Token("t", l)] {
			kept = max(kept, len(l))
		} else {
			missing++
			left = min(left, len(l))
		}
	}
	if missing == 0 || left < kept {
		t.Errorf("%d words left out, the shortest of %d bytes, the longest kept of %d", missing, left, kept)
	}

	for _, tc := range []struct {
		name  string
		words []string
		cut   bool
	}{
		{"below", lex[0][:100], false}, {"at the limit", lex[0][:store.MaxTokens-3], false}, {"one above", lex[0][:store.MaxTokens-2], true},
	} {
		got := store.TokensForTest(x, tc.words, "abcde") // and abc, abcd, abcde
		if len(got) != min(len(tc.words)+3, store.MaxTokens) || slices.Contains(got, mark) != tc.cut {
			t.Errorf("%s: %d tokens, mark %v", tc.name, len(got), slices.Contains(got, mark))
		}
		if !slices.Equal(got, store.TokensForTest(x, tc.words, "abcde")) {
			t.Errorf("%s: another list for the same words", tc.name)
		}
		for _, p := range []string{"abc", "abcd", "abcde"} {
			if !slices.Contains(got, x.Token("s", p)) {
				t.Errorf("%s: no token for the subject's %q", tc.name, p)
			}
		}
	}
}

// TestEnvelopeManyRecipients: a delivery to 10,000 recipients, which give
// more tokens than a row takes, is stored in an encrypted account with all of
// them; so is one that gains them later.
//
// Counter-proof: drop the cap of tokenSet.list: 54000.
func TestEnvelopeManyRecipients(t *testing.T) {
	f := newWriteFixture(t)
	rcpts := make([]string, 10_000)
	r := rand.New(rand.NewPCG(3, 3)) //nolint:gosec // synthetic
	for i := range rcpts {
		rcpts[i] = pick(r, ascii, 9) + "." + pick(r, ascii, 9) + "@example.com"
	}
	for i, first := range [][]string{rcpts, rcpts[:1]} {
		m := writeMeta(i + 1)
		var res store.ReceiveResult
		for _, to := range [][]string{first, rcpts} {
			var err error
			if res, err = f.st.ReceiveMessage(f.ctx, f.senc.ID, m, envelope(to...), present); err != nil {
				t.Fatal(err)
			}
		}
		var loc int64
		if err := f.c.QueryRow(f.ctx, `SELECT l.id FROM message_locations l JOIN folders f ON f.id = l.folder_id
			WHERE f.account_id = $1 AND l.uid = $2`, f.senc.ID, int64(res.UID)).Scan(&loc); err != nil {
			t.Fatal(err)
		}
		env, ok := storetest.Envelope(t, f.url, f.keys, loc)
		if !ok || env.CryptVersion != 1 || !slices.Equal(env.RcptTo, rcpts) || len(env.Tokens) != store.MaxTokens {
			t.Errorf("delivery %d: %d recipients, %d tokens, version %d", i+1, len(env.RcptTo), len(env.Tokens), env.CryptVersion)
		}
	}
}

// TestOfficeAddedKeepsLength: an Office text added to an older copy keeps
// exactly what the copy has left of 1 MiB. When less is left in the
// transaction than before it, the text gets at most 64 KiB, which always
// fits. A part whose row is there already takes nothing more. A cut too big
// for the index is shortened.
//
// Counter-proofs: always cut to alwaysFits: 65,536 bytes instead of what is
// left; count a row that is there again in officeCuts: 48,556 bytes instead
// of 98,556; take the cut unchecked: the dense text fails with 54000.
func TestOfficeAddedKeepsLength(t *testing.T) {
	f := newWriteFixture(t)
	words := newSynthWords(4, 3000).text(260_000)
	older := func(n, size int) copyRef {
		c := f.copyIn(t, f.plain, f.plainFol, n)
		var extra []store.AttachmentText
		for p := 3; p <= 6; p++ {
			extra = append(extra, store.AttachmentText{Part: p, Filename: "a.txt", Status: "ok", Text: words[:size]})
		}
		c.asVersion1(extra...)
		return c
	}
	office := func(c copyRef) storetest.AttachmentRow {
		for _, a := range storetest.AttachmentTexts(t, f.url, f.keys, c.k.Store, c.k.SHA256) {
			if a.Part == 8 {
				return a
			}
		}
		t.Fatal("no Office row")
		return storetest.AttachmentRow{}
	}
	left := func(size int) int { return store.AttachmentMaxBytes - 4*size - len("Mahnbescheid erkannt") }

	c := older(1, 225_000)
	c.save([]store.AttachmentText{officeText(7, words[:1000]), officeText(8, words[:200_000]), officeText(9, words[:1000])}, nil, 1)
	if a := office(c); a.Status != "truncated" || a.Text != words[:left(225_000)-1000] {
		t.Errorf("%s, %d bytes, want %d", a.Status, len(a.Text), left(225_000)-1000)
	}

	c = older(2, 225_000)
	// The first check is of the whole text, the second of the cut, after the
	// usage was read: a row added then is seen in the transaction only.
	checks := 0
	f.st.OnFitCheck(func() {
		if checks++; checks != 2 {
			return
		}
		if _, err := f.c.Exec(f.ctx, `INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text)
			VALUES ($1, $2, 7, 'b.txt', 'ok', $3)`, c.k.Store, c.k.SHA256, words[:30_000]); err != nil {
			t.Error(err)
		}
	})
	c.save([]store.AttachmentText{officeText(8, words[:200_000])}, nil, 1)
	f.st.OnFitCheck(func() {})
	if a := office(c); a.Status != "truncated" || a.Text != words[:store.AlwaysFits] {
		t.Errorf("less left: %s, %d bytes, want %d", a.Status, len(a.Text), store.AlwaysFits)
	}

	// Part 7 has its row already: it counts once, not again as a text to add.
	c = older(4, 225_000)
	if _, err := f.c.Exec(f.ctx, `INSERT INTO attachment_texts (store_id, message_sha256, part_index, filename, status, body_text)
		VALUES ($1, $2, 7, 'Angebot.docx', 'ok', $3)`, c.k.Store, c.k.SHA256, words[:50_000]); err != nil {
		t.Fatal(err)
	}
	c.save([]store.AttachmentText{officeText(7, words[:50_000]), officeText(8, words[:200_000])}, nil, 1)
	if a := office(c); a.Status != "truncated" || a.Text != words[:left(225_000)-50_000] {
		t.Errorf("row there: %s, %d bytes, want %d", a.Status, len(a.Text), left(225_000)-50_000)
	}

	c = older(3, 200_000)
	c.save([]store.AttachmentText{officeText(8, words[:10]+" "+dense(250_000, densest["umlauts 4"]))}, nil, 1)
	if a := office(c); a.Status != "truncated" || len(a.Text) >= left(200_000) || len(a.Text) < store.AlwaysFits {
		t.Errorf("dense: %s, %d bytes", a.Status, len(a.Text))
	}
}

// TestHoldTermsLeftOut: a legal hold on a word that a sealed row has no token
// for, since the text has too many, still covers the message: body and
// attachment, encrypted from the start and switched on later, and after a
// change of the content key. The hold's other conditions still count, and an
// ordinary message is not covered. Switched off again, the matches are the
// usual ones.
//
// Counter-proofs: no mark in the row (tokenSet.list), or none in the hold
// query (sealedHoldPass.prepare): the holds on the words left out cover
// nothing.
func TestHoldTermsLeftOut(t *testing.T) {
	f := newCryptFixture(t)
	k1, k2 := newRawKey(t), newRawKey(t)
	f.keys = rawKeys(t, k1)
	f.st.SetContentKeys(f.keys)
	codes := mimetest.Codes(mimetest.ManyCodes)
	fo, err := f.st.GetOrCreateFolder(f.ctx, f.enc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	// Messages 1 (codes in the body), 2 (in an attachment) and 3 (ordinary)
	// are saved before the switch, 4 to 6, the same, after it.
	save := func(n int) {
		m, _ := searchMail(n)
		m.Subject, m.BodyText = "Post", "ganz normaler Text"
		if n%3 == 1 {
			m.BodyText = codes + "normaler"
		}
		if _, err := f.st.SaveBatch(f.ctx, fo.ID, uint32(n), []store.MessageMeta{m}, //nolint:gosec // small
			[]store.Location{{FolderID: fo.ID, UIDValidity: 1, UID: uint32(n), InternalDate: *m.SentAt}}); err != nil { //nolint:gosec // small
			t.Fatal(err)
		}
		text := "ein Anhang"
		if n%3 == 2 {
			text = codes
		}
		k := store.MessageKey{Store: f.sid, SHA256: m.SHA256}
		needed, err := f.st.AttachmentTextNeeded(f.ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.SaveAttachmentTexts(f.ctx, k, []store.AttachmentText{{Part: 1, Filename: "a.txt", Status: "ok", Text: text}}, needed, 0); err != nil {
			t.Fatal(err)
		}
	}
	x, err := f.keys.Indexer(f.keys.Current())
	if err != nil {
		t.Fatal(err)
	}
	// leftOut are the codes that neither message 1 nor the attachment of
	// message 2 has a token for.
	leftOut := func(one, two int) (out []string) {
		has := map[string]bool{}
		for _, q := range []struct {
			sql string
			n   int
		}{{`SELECT tsvector_to_array(tokens) FROM messages WHERE sha256 = $1`, one}, {`SELECT tsvector_to_array(tokens) FROM attachment_texts WHERE message_sha256 = $1`, two}} {
			var tokens []string
			m, _ := searchMail(q.n)
			if err := f.c.QueryRow(f.ctx, q.sql, m.SHA256).Scan(&tokens); err != nil {
				t.Fatal(err)
			}
			for _, tok := range tokens {
				has[tok] = true
			}
		}
		for _, c := range strings.Fields(codes) {
			if !has[x.Token("t", c)] {
				out = append(out, c)
			}
		}
		return out
	}
	covered := func(filter store.HoldFilter) []int {
		t.Helper()
		id, err := f.st.AddLegalHold(f.ctx, store.NewLegalHold{Name: "h", Reason: "r", OwnerID: &f.otto.ID, Filter: &filter})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.MatchLegalHold(f.ctx, id); err != nil {
			t.Fatal(err)
		}
		got := f.held(t, id)
		slices.Sort(got)
		return got
	}
	for _, n := range []int{1, 2, 3} {
		save(n)
	}
	f.switchTo(t, true)
	f.convert(t)
	for _, n := range []int{4, 5, 6} {
		save(n)
	}
	missing := leftOut(1, 2)
	if len(missing) < 100 || !slices.Equal(missing, leftOut(4, 5)) {
		t.Fatalf("%d and %d codes left out", len(missing), len(leftOut(4, 5)))
	}
	check := func(when string) {
		t.Helper()
		for i := 0; i < len(missing); i += len(missing)/6 + 1 {
			if got := covered(store.HoldFilter{Query: missing[i]}); !slices.Equal(got, []int{1, 2, 4, 5}) {
				t.Errorf("%s: a hold on %q covers %v", when, missing[i], got)
			}
		}
		// The first word is in no text: only the mark matches.
		if got := covered(store.HoldFilter{Query: "nirgendwort -" + missing[0]}); !slices.Equal(got, []int{1, 2, 4, 5}) {
			t.Errorf("%s: a hold with -word covers %v", when, got)
		}
		if got := covered(store.HoldFilter{Query: missing[0], From: "niemand@example.org"}); len(got) != 0 {
			t.Errorf("%s: with another sender: %v", when, got)
		}
		if got := covered(store.HoldFilter{Query: "normaler"}); !slices.Equal(got, []int{1, 2, 3, 4, 5, 6}) {
			t.Errorf("%s: a hold on an ordinary word covers %v", when, got)
		}
	}
	check("encrypted")
	// Every code left out, in one pass over all holds.
	for _, c := range missing {
		if _, err := f.st.AddLegalHold(f.ctx, store.NewLegalHold{Name: "all", Reason: "r", OwnerID: &f.otto.ID, Filter: &store.HoldFilter{Query: c}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.st.SealedHoldPassForTest(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := cryptCount(t, f.c, `SELECT count(*) FROM legal_holds h WHERE h.name = 'all'
		AND (SELECT count(*) FROM legal_hold_messages m WHERE m.hold_id = h.id) <> 4`); n != 0 {
		t.Errorf("%d of %d holds on a code left out do not cover the four messages", n, len(missing))
	}

	wrap := func(uint16) (uint32, []byte, error) { return 2, make([]byte, 60), nil }
	rewrap := func(store.ContentKey) (uint32, []byte, bool, error) { return 2, make([]byte, 60), true, nil }
	if _, err := f.st.RekeyContentKeys(f.ctx, 2, wrap, rewrap); err != nil {
		t.Fatal(err)
	}
	f.keys = rawKeys(t, k1, k2)
	f.st.SetContentKeys(f.keys)
	f.convert(t)
	if n := cryptCount(t, f.c, `SELECT count(*) FROM messages WHERE crypt_key_id = 2`); n != 6 {
		t.Fatalf("rows under key 2: %d", n)
	}
	check("under a new key")

	f.switchTo(t, false)
	f.convert(t)
	if got := covered(store.HoldFilter{Query: missing[0]}); !slices.Equal(got, []int{1, 2, 4, 5}) {
		t.Errorf("switched off: a hold on a code covers %v", got)
	}
	if got := covered(store.HoldFilter{Query: "nirgendwort"}); len(got) != 0 {
		t.Errorf("switched off: a hold on a word of no text covers %v", got)
	}
}

// TestRequeueTooLongJobs: jobs of any kind that failed or wait because a text
// was too long are due again from scratch and keep their cursor; jobs with
// another error, running and done ones stay as they are.
//
// Counter-proofs: drop the state or the error from the statement's WHERE.
func TestRequeueTooLongJobs(t *testing.T) {
	f := newJobsFixture(t)
	jobs := []struct {
		kind, state, err string
		again            bool
	}{
		{"test", "failed", "db 54000", true},
		{"test", "queued", "db 54000", true},
		{"other", "failed", "db 54000", true},
		{"test", "failed", "timeout", false},
		{"test", "queued", "db 40001", false},
		{"test", "running", "db 54000", false},
		{"test", "done", "db 54000", false},
	}
	for i, j := range jobs {
		f.enqueue(store.NewJob{Kind: j.kind, Key: fmt.Sprint(i), MaxAttempts: 3, Payload: []byte(`{"after": "x"}`)})
		f.exec(`UPDATE jobs SET attempts = 2, state = $2, last_error = $3, run_after = now() + interval '1 hour',
			finished_at = CASE WHEN $2 IN ('failed', 'done') THEN now() END,
			lease_token = CASE WHEN $2 = 'running' THEN '\x01'::bytea END,
			lease_until = CASE WHEN $2 = 'running' THEN now() + interval '1 hour' END WHERE key = $1`, fmt.Sprint(i), j.state, j.err)
	}
	kinds, err := f.st.RequeueTooLongJobs(f.ctx)
	if err != nil || !slices.Equal(kinds, []string{"other", "test", "test"}) {
		t.Errorf("kinds %v, %v", kinds, err)
	}
	for i, j := range jobs {
		r := f.job(j.kind, fmt.Sprint(i))
		if !strings.Contains(r.Payload, `"after": "x"`) {
			t.Errorf("job %d: payload %s", i, r.Payload)
		}
		if j.again {
			if r.State != store.JobQueued || r.Attempts != 0 || r.LastError != nil || r.DueIn > 0 {
				t.Errorf("job %d: %+v", i, r)
			}
		} else if r.State != j.state || r.Attempts != 2 || r.LastError == nil || *r.LastError != j.err || r.DueIn <= 0 {
			t.Errorf("job %d changed: %+v", i, r)
		}
	}
}
