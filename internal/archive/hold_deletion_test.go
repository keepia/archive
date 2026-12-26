package archive

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pklnx/archivum/internal/attachtext"
	"github.com/pklnx/archivum/internal/attachtext/officetest"
	"github.com/pklnx/archivum/internal/attachtext/pdftest"
	"github.com/pklnx/archivum/internal/blobstore"
	"github.com/pklnx/archivum/internal/jobs"
	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/store/storetest"
)

// A legal hold keeps all mail of its user, account, group and period from
// every deletion, whatever its search filter finds: search can miss a
// message, and the stored sender, recipients and attachment names can be
// incomplete. These tests save mail that a filter misses (or may miss) and
// run real deletions over it.

// holdCase is one message and one hold. Every case has a user, a customer
// group and an account of its own.
type holdCase struct {
	name string
	raw  string
	// hold returns the hold's conditions; nil: no hold.
	hold func(a holdAccount) store.NewLegalHold
	keep bool
	// received is the received date (default 2010-03-05).
	received string
	released bool // the hold is released again
	waiting  bool // the attachment text is not extracted
	noOwner  bool // the account has no owner
}

type holdAccount struct {
	user, group, account int64
	otherUser, other     int64 // another user; another account of user
}

const holdMailHead = "From: Max Mueller <max@example.test>\r\nTo: a@example.test\r\nDate: Fri, 05 Mar 2010 10:00:00 +0000\r\nMIME-Version: 1.0\r\n"

// Dates outside 2010, for mail received in 2010.
const (
	holdDateBefore = "Date: Mon, 01 Jan 2001 00:00:00 +0000\r\n"
	holdDateAfter  = "Date: Fri, 05 Mar 2021 10:00:00 +0000\r\n"
)

func holdBase64(s string) string {
	e := base64.StdEncoding.EncodeToString([]byte(s))
	var b strings.Builder
	for len(e) > 76 {
		b.WriteString(e[:76] + "\r\n")
		e = e[76:]
	}
	return b.String() + e + "\r\n"
}

func holdText(charset, body string) string {
	return holdMailHead + "Subject: note\r\nContent-Type: text/plain; charset=" + charset + "\r\nContent-Transfer-Encoding: base64\r\n\r\n" + holdBase64(body)
}

func holdPart(contentType, disposition, body string) string {
	if disposition != "" {
		disposition = "Content-Disposition: " + disposition + "\r\n"
	}
	return "--B\r\nContent-Type: " + contentType + "\r\n" + disposition + "Content-Transfer-Encoding: base64\r\n\r\n" + holdBase64(body)
}

func holdFile(contentType, name, body string) string {
	return holdPart(contentType+"; name="+name, "attachment; filename="+name, body)
}

func holdMultipart(subtype string, parts ...string) string {
	return holdMailHead + "Subject: note\r\nContent-Type: multipart/" + subtype + "; boundary=B\r\n\r\n" + strings.Join(parts, "") + "--B--\r\n"
}

func holdHTML(body string) string {
	return holdMultipart("mixed", holdPart("text/html; charset=utf-8", "", body))
}

func holdDay(s string) *time.Time {
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return &d
}

// holdWordCases: the hold's words are in the message, or may be, and
// search can miss them.
func holdWordCases() []holdCase {
	plain := func(body string) string { return holdText("utf-8", body) }
	filler := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "word%d ", i%3000)
		}
		return b.String()
	}
	var codes strings.Builder
	for i := range 9000 {
		fmt.Fprintf(&codes, "ab-%dx cd ", i)
	}
	hello := holdPart("text/plain; charset=utf-8", "", "hello")
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	comment := officetest.WordPart("word/comments.xml", "application/vnd.openxmlformats-officedocument.wordprocessingml.comments+xml",
		"comments", `<w:comment w:id="1">`+officetest.P("falcon")+`</w:comment>`)
	var out []holdCase
	for _, c := range []struct {
		name, q, raw string
	}{
		{"a plain word", "falcon", plain("the falcon file")},
		// (a) text after a cut of the index.
		{"a: body after 256 KiB", "falcon", plain(filler(40000) + " falcon")},
		{"a: attachment after 256 KiB", "falcon", holdMultipart("mixed", hello, holdFile("text/csv", "a.csv", filler(40000)+" falcon"))},
		{"a: 21st attachment", "falcon", holdMultipart("mixed", hello, strings.Repeat(holdFile("text/plain", "a.txt", "x"), 20), holdFile("text/plain", "z.txt", "falcon"))},
		{"a: Subject after the header limit", "falcon", "MIME-Version: 1.0\r\nFrom: a@example.test\r\nDate: Fri, 05 Mar 2010 10:00:00 +0000\r\n" +
			strings.Repeat("X-A: b\r\n", 10100) + "Subject: falcon\r\n\r\nnothing\r\n"},
		// (b) phrases and what PostgreSQL splits, after its last position.
		{"b: late phrase", `"alten Vertrag"`, plain(filler(16500) + " der alte Vertrag")},
		{"b: phrase after 255 places of a word", `"Rechnung falsch"`, plain(strings.Repeat("Rechnung x ", 255) + "Rechnung falsch")},
		{"b: number with hyphens", "RE-2024-117", plain(codes.String() + " RE-2024-117")},
		{"b: amount", "12.500,00", plain(filler(17000) + " EUR 12.500,00")},
		{"b: underscore", "rechnung_2024", plain(filler(17000) + " rechnung_2024")},
		{"b: apostrophe", "O'Neill", plain(filler(17000) + " O'Neill")},
		{"b: web address", "https://example.test/vertrag/falcon.html", plain(filler(17000) + " https://example.test/vertrag/falcon.html")},
		{"b: late phrase and a negation", `"alten Vertrag" -entwurf`, plain(filler(16500) + " der alte Vertrag")},
		{"b: late phrase in an OR", `nirgends OR "alten Vertrag"`, plain(filler(16500) + " der alte Vertrag")},
		// (c) what PostgreSQL takes for a tag.
		{"c: inside < and >", "contract", plain("please <see the contract> now")},
		{"c: after <script>", "contract", plain("write <script> and the contract")},
		{"c: word stem inside < and >", "Verträge", plain("bitte <siehe Vertrag> beachten")},
		{"c: tag in the query", "nirgends <b> OR falcon", plain("falcon file")},
		// (d) attachments without extracted text ("waiting" is below).
		{"d: damaged PDF", "falcon", holdMultipart("mixed", hello, holdFile("application/pdf", "a.pdf", "%PDF-1.4 broken"))},
		{"d: PDF with a page without text", "falcon", holdMultipart("mixed", hello, holdFile("application/pdf", "a.pdf", string(pdftest.Text("page one", ""))))},
		{"d: ZIP", "falcon", holdMultipart("mixed", hello, holdFile("application/zip", "a.zip", "PK"))},
		{"d: too big text file", "falcon", holdMultipart("mixed", hello, holdFile("text/plain", "a.txt", strings.Repeat("abcdefg ", 600000)+"falcon"))},
		// Further text that search does not read, or reads differently.
		{"HTML says more than plain", "falcon", holdMultipart("alternative", holdPart("text/plain; charset=utf-8", "", "Your mail program cannot show HTML."),
			holdPart("text/html; charset=utf-8", "", "<p>The falcon offer</p>"))},
		{"second text part", "falcon", holdMultipart("mixed", hello, holdPart("image/png", "inline; filename=x.png", "x"), holdPart("text/plain; charset=utf-8", "", "falcon"))},
		{"attached mail", "falcon", holdMultipart("mixed", hello, "--B\r\nContent-Type: message/rfc822\r\n\r\nSubject: inner\r\n\r\nfalcon\r\n")},
		{"table cells", "falcon", holdHTML("<table><tr><td>offer</td><td>falcon</td><td>2024</td></tr></table>")},
		{"cell with a styled first letter", "falcon", holdHTML("<table><tr><td>offer</td><td><b>F</b>alcon</td><td>2024</td></tr></table>")},
		{"word in two spans", "falcon", holdHTML("<table><tr><td>offer</td><td><span>fal</span><span>con</span></td><td>2024</td></tr></table>")},
		{"image description", "falcon", holdHTML(`<p>offer</p><img alt="Falcon contract" src="https://x.test/1.png">`)},
		{"link target", "falcon", holdHTML(`<p><a href="https://x.test/falcon/contract.pdf">here</a></p>`)},
		{"form value", "falcon", holdHTML(`<p>form</p><input value="falcon">`)},
		{"HTML comment for Outlook", "falcon", holdHTML(`<p>hi</p><!--[if mso]><p>falcon</p><![endif]-->`)},
		{"XML attribute", "falcon", holdMultipart("mixed", hello, holdFile("text/xml", "a.xml", `<order name="falcon"/>`))},
		{"folded calendar line", "falcon", holdMultipart("mixed", hello, holdPart("text/calendar; charset=utf-8", "",
			"BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nDESCRIPTION:Meeting about the settlement and all the open points of the fal\r\n con file\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))},
		{"RTF umlaut", "Verträge", holdMultipart("mixed", hello, holdFile("text/rtf", "a.rtf", `{\rtf1\ansi alte Vertr\'e4ge hier}`))},
		{"UTF-8 text labelled iso-8859-1", "Verträge", holdText("iso-8859-1", "alte Verträge hier")},
		{"raw Latin-1 subject", "Verträge", holdMailHead + "Subject: alte Vertr\xe4ge hier\r\nContent-Type: text/plain\r\n\r\nhello\r\n"},
		{"hyphen at a line end", "Mietvertrag", plain("der Miet-\nvertrag gilt")},
		{"hyphen at a line end, PDF", "Mietvertrag", holdMultipart("mixed", hello, holdFile("application/pdf", "a.pdf", string(pdftest.Text("der Miet-\nvertrag gilt"))))},
		{"Chinese word in a sentence", "合同", plain("请查看附件中的合同文件。")},
		{"Japanese word in a sentence", "契約書", plain("昨日の契約書を送ります。")},
		{"Thai word in a sentence", "สัญญา", plain("กรุณาดูสัญญาฉบับนี้")},
		{"HTML with a picture only, cid", "falcon", holdMultipart("related", holdPart("text/html; charset=utf-8", "", `<img src="cid:a@x">`),
			"--B\r\nContent-Type: image/jpeg; name=scan.jpg\r\nContent-Disposition: inline; filename=scan.jpg\r\nContent-ID: <a@x>\r\nContent-Transfer-Encoding: base64\r\n\r\n"+holdBase64("jpeg"))},
		{"HTML with a picture only, data", "falcon", holdHTML(`<img src="data:image/png;base64,bm90IHJlYWxseSBhIHBuZw==">`)},
		{"picture part only", "falcon", holdMultipart("mixed", holdPart("image/jpeg", "", "jpeg"))},
		{"uuencoded file in the text", "falcon", plain("see file\n\nbegin 644 a.txt\n'9F%L8V]N\n`\nend\n")},
		{"PDF called a signature", "falcon", holdMultipart("mixed", hello, holdFile("application/pkcs7-signature", "a.pdf", string(pdftest.Text("falcon"))))},
		{"comment in a DOCX", "falcon", holdMultipart("mixed", hello, holdFile(docx, "a.docx", string(officetest.DOCX(officetest.P("hello"), comment))))},
		{"word in an address", "falcon", plain("write to falcon@example.test")},
		{"soft hyphen", "falcon", plain("the fal\u00adcon file")},
		{"decomposed umlaut", "Verträge", plain("alte Vertra\u0308ge hier")},
		{"damaged base64, no closing boundary", "falcon", strings.TrimSuffix(holdMultipart("mixed", hello), "--B--\r\n") +
			"--B\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\nZmFs*Y29u"},
		// By decision: the words count for nothing in a deletion.
		{"word not in the message", "falcon", plain("nothing here")},
	} {
		out = append(out, holdCase{name: c.name, raw: c.raw, keep: true, hold: holdFilter(store.HoldFilter{Query: c.q})})
	}
	return append(out, holdCase{name: "d: attachment waiting for extraction", waiting: true, keep: true,
		raw:  holdMultipart("mixed", hello, holdFile("text/plain", "a.txt", "falcon")),
		hold: holdFilter(store.HoldFilter{Query: "falcon"})})
}

// holdFilter is a hold on the case's user with a filter.
func holdFilter(f store.HoldFilter) func(holdAccount) store.NewLegalHold {
	return func(a holdAccount) store.NewLegalHold { return store.NewLegalHold{OwnerID: &a.user, Filter: &f} }
}

// holdConditionCases: the other filter conditions, the period, and whose
// mail a hold covers.
func holdConditionCases() []holdCase {
	head := func(extra string) string {
		return "MIME-Version: 1.0\r\nSubject: n\r\nDate: Fri, 05 Mar 2010 10:00:00 +0000\r\n" + extra
	}
	const text = "Content-Type: text/plain\r\n\r\nplease see the falcon\r\n"
	ordinary := head("From: Max <max@example.test>\r\nTo: a@example.test\r\n" + text)
	dated := func(line string) string {
		return "MIME-Version: 1.0\r\nSubject: n\r\nFrom: Max <max@example.test>\r\n" + line + text
	}
	many := strings.Repeat("X-A: b\r\n", 10100) // past the header limit
	noDate, badDate := dated(""), dated("Date: 5. Maerz 2009\r\n")
	lateDate := dated(many + "To: bob@example.test\r\nDate: Thu, 05 Mar 2009 10:00:00 +0000\r\n")
	mixed := func(parts string) string {
		return head("From: a@example.test\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n") + "--b\r\nContent-Type: text/plain\r\n\r\nhello\r\n" + parts + "--b--\r\n"
	}
	pdf := func(filename string) string {
		return "--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"" + filename + "\"\r\n\r\nx\r\n"
	}
	uuencoded := head("From: a@example.test\r\nContent-Type: text/plain\r\n\r\nbegin 644 offer.pdf\r\n#0V%T\r\n`\r\nend\r\n")
	noBoundary := head("Content-Type: multipart/mixed\r\n\r\n" + pdf("offer.pdf") + "--b--\r\n")
	var recipients, files strings.Builder
	for i := range 700 {
		fmt.Fprintf(&recipients, "person%03d@example.test, ", i)
	}
	for i := range 100 {
		files.WriteString(pdf(fmt.Sprintf("a%d.bin", i)))
	}
	nested := "Content-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"offer.pdf\"\r\n\r\nx\r\n"
	for i := range 60 {
		nested = fmt.Sprintf("Content-Type: multipart/mixed; boundary=n%d\r\n\r\n--n%d\r\n%s--n%d--\r\n", i, i, nested, i)
	}
	nested = head("From: a@example.test\r\n") + nested

	from := func(s string) func(holdAccount) store.NewLegalHold { return holdFilter(store.HoldFilter{From: s}) }
	to := func(s string) func(holdAccount) store.NewLegalHold { return holdFilter(store.HoldFilter{To: s}) }
	file := func(s string) func(holdAccount) store.NewLegalHold {
		return holdFilter(store.HoldFilter{Attachment: s})
	}
	hasFile := holdFilter(store.HoldFilter{HasAttachment: true})
	falcon := &store.HoldFilter{Query: "falcon"}
	period := func(from, until string, f *store.HoldFilter) func(holdAccount) store.NewLegalHold {
		return func(a holdAccount) store.NewLegalHold {
			return store.NewLegalHold{OwnerID: &a.user, PeriodStart: holdDay(from), PeriodEnd: holdDay(until), Filter: f}
		}
	}
	out := []holdCase{
		{name: "from: raw Latin-1 name", raw: head("From: M\xfcller <m@example.test>\r\n" + text), keep: true, hold: from("Müller")},
		{name: "from: header line without a colon", raw: "garbage line\r\n" + ordinary, keep: true, hold: from("max@")},
		{name: "from: second From line", raw: head("From: a@example.test\r\nFrom: Max <max@example.test>\r\n" + text), keep: true, hold: from("max@")},
		{name: "from: unknown charset", raw: head("From: =?x-foo?Q?Falk?= <m@example.test>\r\n" + text), keep: true, hold: from("Falk")},
		{name: "from: finds it", raw: ordinary, keep: true, hold: from("max@")},
		{name: "from: another sender", raw: ordinary, keep: true, hold: from("nobody")},
		{name: "from: and words", raw: head("From: M\xfcller <m@example.test>\r\n" + text), keep: true, hold: holdFilter(store.HoldFilter{Query: "falcon", From: "Müller"})},
		{name: "to: header line without a colon", raw: "garbage line\r\n" + ordinary, keep: true, hold: to("a@")},
		{name: "to: raw Latin-1 name", raw: head("To: M\xfcller <m@example.test>\r\n" + text), keep: true, hold: to("Müller")},
		{name: "to: after 16 KiB of recipients", raw: head("To: " + recipients.String() + "max@example.test\r\n" + text), keep: true, hold: to("max@")},
		{name: "to: after the header limit", raw: lateDate, keep: true, hold: to("bob")},
		{name: "to: and words", raw: lateDate, keep: true, hold: holdFilter(store.HoldFilter{Query: "falcon", To: "bob"})},
		{name: "attachment: raw Latin-1 name", raw: mixed(pdf("Gesch\xe4ft.pdf")), keep: true, hold: file("Geschäft")},
		{name: "attachment: uuencoded", raw: uuencoded, keep: true, hold: file("offer.pdf")},
		{name: "attachment: multipart without a boundary", raw: noBoundary, keep: true, hold: file("offer.pdf")},
		{name: "attachment: 60 levels deep", raw: nested, keep: true, hold: file("offer.pdf")},
		{name: "attachment: 101st name", raw: mixed(files.String() + pdf("offer.bin")), keep: true, hold: file("offer.bin")},
		{name: "attachment: and words", raw: ordinary, keep: true, hold: holdFilter(store.HoldFilter{Query: "falcon", Attachment: "x.pdf"})},
		{name: "has:attachment uuencoded", raw: uuencoded, keep: true, hold: hasFile},
		{name: "has:attachment multipart without a boundary", raw: noBoundary, keep: true, hold: hasFile},
		{name: "has:attachment 60 levels deep", raw: nested, keep: true, hold: hasFile},
		{name: "has:attachment after 1,000 parts", raw: mixed(strings.Repeat("--b\r\nContent-Type: text/plain\r\n\r\nx\r\n", 1001) + pdf("offer.pdf")), keep: true, hold: hasFile},

		{name: "no hold", raw: ordinary},
		{name: "released hold", raw: ordinary, released: true, hold: holdFilter(*falcon)},
		{name: "another user", raw: ordinary, hold: func(a holdAccount) store.NewLegalHold {
			return store.NewLegalHold{OwnerID: &a.otherUser, Filter: falcon}
		}},
		{name: "another account", raw: ordinary, hold: func(a holdAccount) store.NewLegalHold {
			return store.NewLegalHold{AccountID: &a.other, Filter: falcon}
		}},
		{name: "own account", raw: ordinary, keep: true, hold: func(a holdAccount) store.NewLegalHold {
			return store.NewLegalHold{AccountID: &a.account, Filter: &store.HoldFilter{Query: "absent"}}
		}},
		{name: "own group", raw: ordinary, keep: true, hold: func(a holdAccount) store.NewLegalHold {
			return store.NewLegalHold{GroupID: &a.group, Filter: &store.HoldFilter{Query: "absent"}}
		}},
		{name: "group hold, account without an owner", raw: ordinary, noOwner: true, hold: func(a holdAccount) store.NewLegalHold {
			return store.NewLegalHold{GroupID: &a.group, Filter: falcon}
		}},
	}
	for _, f := range []*store.HoldFilter{nil, falcon} {
		with := ""
		if f != nil {
			with = ", with words"
		}
		out = append(out, []holdCase{
			{name: "period before" + with, raw: ordinary, hold: period("2009-01-01", "2010-01-01", f)},
			{name: "period after" + with, raw: ordinary, hold: period("2011-01-01", "2012-01-01", f)},
			{name: "period around" + with, raw: ordinary, keep: true, hold: period("2010-01-01", "2011-01-01", f)},
			{name: "period, no Date" + with, raw: noDate, keep: true, hold: period("2009-01-01", "2010-01-01", f)},
			{name: "period, Date not readable" + with, raw: badDate, keep: true, hold: period("2009-01-01", "2010-01-01", f)},
			{name: "period, Date after the header limit" + with, raw: lateDate, keep: true, hold: period("2009-01-01", "2010-01-01", f)},
			// 23:30 in New York is 04:30 UTC of the next day, but EST is
			// read as UTC; 03:00 in Tokyo is 18:00 UTC of the day before.
			{name: "period start, Date in EST" + with, raw: dated("Date: Thu, 31 Dec 2009 23:30:00 EST\r\n"), received: "2009-12-31", keep: true, hold: period("2010-01-01", "2011-01-01", f)},
			{name: "period end, Date in JST" + with, raw: dated("Date: Fri, 01 Jan 2010 03:00:00 JST\r\n"), received: "2010-01-02", keep: true, hold: period("2009-01-01", "2010-01-01", f)},
			// A readable but wrong Date: the received date is enough.
			{name: "received in the period, Date before" + with, raw: dated(holdDateBefore), received: "2010-03-05", keep: true, hold: period("2010-01-01", "2011-01-01", f)},
			{name: "received in the period, Date after" + with, raw: dated(holdDateAfter), received: "2010-03-05", keep: true, hold: period("2010-01-01", "2011-01-01", f)},
			// The day added at each end is one day, not more.
			{name: "two days before the period" + with, raw: dated("Date: Wed, 30 Dec 2009 10:00:00 +0000\r\n"), received: "2009-12-30", hold: period("2010-01-01", "2011-01-01", f)},
			{name: "two days after the period" + with, raw: dated("Date: Sat, 02 Jan 2010 10:00:00 +0000\r\n"), received: "2010-01-02", hold: period("2009-01-01", "2010-01-01", f)},
		}...)
	}
	return out
}

// holdWorld is an archive with one message per case.
type holdWorld struct {
	t     *testing.T
	st    *store.Store
	cases []holdCase
	accs  []holdAccount
	shas  []string
}

func newHoldWorld(t *testing.T, encrypted bool, cases []holdCase) *holdWorld {
	t.Helper()
	ctx := context.Background()
	st, dbURL := storetest.NewWithURL(t)
	st.SetContentKeys(storetest.ContentKeys(t))
	blobs, err := blobstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ex := attachtext.New(nil)
	defer func() { _ = ex.Close() }()
	indexer := &AttachmentIndexer{Store: st, Blobs: blobs, Extractor: ex}
	w := &holdWorld{t: t, st: st}
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	nobody, err := st.CreateUser(ctx, "nobody", "h", false)
	must("user", err)
	for i, c := range cases {
		if encrypted && c.noOwner {
			continue // such an account cannot be encrypted
		}
		g, err := st.CreateGroup(ctx, fmt.Sprintf("group %d", i))
		must("group", err)
		u, err := st.CreateUserInGroup(ctx, store.NewUser{Name: fmt.Sprintf("user%d", i), PasswordHash: "h", GroupID: g.ID})
		must("user", err)
		acc := &store.Account{Kind: store.KindImport, Name: "old", OwnerID: &u.ID}
		if c.noOwner {
			acc.OwnerID = nil
		}
		other := &store.Account{Kind: store.KindImport, Name: "other", OwnerID: &u.ID}
		must("account", st.CreateAccount(ctx, acc))
		must("account", st.CreateAccount(ctx, other))
		if encrypted {
			storetest.SetContentState(t, dbURL, acc.ID, store.ContentOn)
		}
		f, err := st.GetOrCreateFolder(ctx, acc.ID, "INBOX")
		must("folder", err)
		// A header of its own: the messages of the cases are distinct.
		raw := strings.Replace(c.raw, "MIME-Version: 1.0\r\n", fmt.Sprintf("MIME-Version: 1.0\r\nX-Case: %d\r\n", i), 1)
		if raw == c.raw {
			t.Fatalf("%s: no MIME-Version header", c.name)
		}
		m, err := PutMeta(ctx, st, blobs, strings.NewReader(raw), acc.ID, true)
		must(c.name, err)
		received := "2010-03-05"
		if c.received != "" {
			received = c.received
		}
		_, err = st.SaveBatch(ctx, f.ID, 1, []store.MessageMeta{m}, []store.Location{{FolderID: f.ID, UID: 1, InternalDate: *holdDay(received)}})
		must(c.name, err)
		if m.HasAttachment && !c.waiting {
			sid, err := st.AccountStoreID(ctx, acc.ID)
			must("store", err)
			must(c.name, indexer.extractMessage(ctx, jobs.Job{MessageSHA256: m.SHA256, StoreID: sid}))
		}
		w.cases = append(w.cases, c)
		w.accs = append(w.accs, holdAccount{user: u.ID, group: g.ID, account: acc.ID, otherUser: nobody.ID, other: other.ID})
		w.shas = append(w.shas, m.SHA256)
	}
	return w
}

// hold adds the hold of case i and returns its id; 0 without one.
func (w *holdWorld) hold(i int) int64 {
	w.t.Helper()
	ctx := context.Background()
	if w.cases[i].hold == nil {
		return 0
	}
	h := w.cases[i].hold(w.accs[i])
	h.Name = "Case " + w.cases[i].name
	id, err := w.st.AddLegalHold(ctx, h)
	if err != nil {
		w.t.Fatal(err)
	}
	if h.Filter != nil {
		if _, err := w.st.MatchLegalHold(ctx, id); err != nil {
			w.t.Fatal(err)
		}
	}
	if w.cases[i].released {
		w.release(id)
	}
	return id
}

func (w *holdWorld) release(id int64) {
	w.t.Helper()
	if err := w.st.ReleaseLegalHold(context.Background(), id, nil, "done"); err != nil {
		w.t.Fatal(err)
	}
}

func (w *holdWorld) exists(i int) bool {
	w.t.Helper()
	ok, err := w.st.MessageExists(context.Background(), w.shas[i])
	if err != nil {
		w.t.Fatal(err)
	}
	return ok
}

func forHoldCases(t *testing.T, test func(t *testing.T, w *holdWorld)) {
	cases := append(holdWordCases(), holdConditionCases()...)
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%v", encrypted), func(t *testing.T) {
			t.Parallel()
			test(t, newHoldWorld(t, encrypted, cases))
		})
	}
}

// TestHoldKeepsFromRetentionRun: a run neither lists nor deletes a message
// in the scope of a hold; a hold added after the run was proposed keeps
// its messages when the batches run. Counter-proofs: pass the hash instead
// of NULL to location_held in InsertDeletionCandidates (held messages are
// listed) or in DeletableOf (they are deleted); drop the interval there
// (EST and JST), the CASE on sent_at (no readable Date), or internal_date
// ("received in the period").
func TestHoldKeepsFromRetentionRun(t *testing.T) {
	forHoldCases(t, func(t *testing.T, w *holdWorld) {
		ctx := context.Background()
		var holds []int64
		for i := range w.cases {
			if _, err := w.st.AddRetentionRule(ctx, store.NewRetentionRule{AccountID: w.accs[i].account, Years: 1}); err != nil {
				t.Fatal(err)
			}
			if id := w.hold(i); id != 0 && !w.cases[i].released {
				holds = append(holds, id)
			}
		}
		propose := func() (*store.DeletionRun, []string) {
			t.Helper()
			run, err := w.st.ProposeDeletion(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			cands, err := w.st.DeletionCandidates(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			shas := make([]string, len(cands))
			for i, c := range cands {
				shas[i] = c.SHA256
			}
			return run, shas
		}

		// The preview under the holds.
		run, listed := propose()
		for i, c := range w.cases {
			if got := slices.Contains(listed, w.shas[i]); got == c.keep {
				t.Errorf("%s: listed %v, want %v", c.name, got, !c.keep)
			}
		}
		if err := w.st.CancelDeletionRun(ctx, run.ID); err != nil {
			t.Fatal(err)
		}

		// A run proposed without them lists everything; its batches keep
		// what the holds added since then cover.
		for _, id := range holds {
			w.release(id)
		}
		run, listed = propose()
		if len(listed) != len(w.cases) {
			t.Fatalf("%d of %d messages listed without holds", len(listed), len(w.cases))
		}
		if err := w.st.ConfirmDeletionRun(ctx, run.ID, nil); err != nil {
			t.Fatal(err)
		}
		for i := range w.cases {
			w.hold(i)
		}
		if _, err := ExecuteDeletionRun(ctx, w.st, run.ID, DeletionOptions{}); err != nil {
			t.Fatal(err)
		}
		for i, c := range w.cases {
			if got := w.exists(i); got != c.keep {
				t.Errorf("%s: kept %v, want %v", c.name, got, c.keep)
			}
		}
	})
}

// TestHoldKeepsFromAccountDeletion: a hold set after an account deletion
// was confirmed cancels it before anything is deleted, and the deletion
// cannot be confirmed again; both name the hold. Counter-proof: pass the
// hash instead of NULL to location_holds in PurgeHolds, or drop
// internal_date there ("received in the period").
func TestHoldKeepsFromAccountDeletion(t *testing.T) {
	forHoldCases(t, func(t *testing.T, w *holdWorld) {
		ctx := context.Background()
		for i, c := range w.cases {
			acc, err := w.st.GetAccount(ctx, w.accs[i].account)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.st.DeleteOrRemoveAccount(ctx, acc.Ref()); err != nil {
				t.Fatal(err)
			}
			if acc, err = w.st.GetAccount(ctx, acc.ID); err != nil {
				t.Fatal(err)
			}
			p, err := w.st.ConfirmPurge(ctx, acc.Ref(), 1, nil)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			id := w.hold(i)
			done, err := ExecutePurge(ctx, w.st, p.ID, PurgeOptions{})
			if !c.keep {
				if err != nil || done.Deleted != 1 || w.exists(i) {
					t.Errorf("%s: not deleted: %+v %v", c.name, done, err)
				}
				if id != 0 && !c.released {
					w.release(id)
				}
				continue
			}
			var cancelled *PurgeCancelledError
			name := fmt.Sprintf("legal hold #%d %q", id, "Case "+c.name)
			if !errors.As(err, &cancelled) || !errors.Is(err, store.ErrOnHold) || !strings.Contains(err.Error(), name) || !w.exists(i) {
				t.Errorf("%s: kept %v, error %v, want it cancelled by %s", c.name, w.exists(i), err, name)
				// The other cases need the account deletion closed.
				_ = w.st.CancelPurge(ctx, p.ID, "test")
			}
			if p, err := w.st.ConfirmPurge(ctx, acc.Ref(), 1, nil); !errors.Is(err, store.ErrOnHold) || !strings.Contains(err.Error(), name) {
				t.Errorf("%s: confirmed under the hold: %+v %v", c.name, p, err)
				if err == nil {
					_ = w.st.CancelPurge(ctx, p.ID, "test")
				}
			}
			w.release(id)
		}
	})
}

// TestFilterHoldOverWholeArchive: a hold with only a filter, which finds
// nothing, keeps everything, also the mail of an account without an owner,
// which no search covers.
func TestFilterHoldOverWholeArchive(t *testing.T) {
	ctx := context.Background()
	mail := holdText("utf-8", "nothing here")
	w := newHoldWorld(t, false, []holdCase{{name: "owned", raw: mail}, {name: "without an owner", raw: mail, noOwner: true}})
	for _, a := range w.accs {
		if _, err := w.st.AddRetentionRule(ctx, store.NewRetentionRule{AccountID: a.account, Years: 1}); err != nil {
			t.Fatal(err)
		}
	}
	id, err := w.st.AddLegalHold(ctx, store.NewLegalHold{Name: "h", Filter: &store.HoldFilter{Query: "falcon"}})
	if err != nil {
		t.Fatal(err)
	}
	run, err := w.st.ProposeDeletion(ctx, nil)
	if err != nil || run.Candidates != 0 {
		t.Fatalf("listed under the hold: %+v %v", run, err)
	}
	if n, err := w.st.LegalHoldMatched(ctx, id); err != nil || n != 0 {
		t.Fatalf("matched %d %v", n, err)
	}
	// The mark follows the filter, not what is kept.
	d, err := w.st.GetMessageDetail(ctx, storetest.Viewer(t, w.st, w.accs[0].user), w.shas[0])
	if err != nil || len(d.Locations) != 1 || d.Locations[0].OnHold {
		t.Fatalf("detail %+v %v", d, err)
	}
	if err := w.st.CancelDeletionRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	w.release(id)
	if run, err := w.st.ProposeDeletion(ctx, nil); err != nil || run.Candidates != 2 {
		t.Fatalf("listed after the release: %+v %v", run, err)
	}
}

// holdThree is one account with three messages, in the order a deletion
// takes them (by hash).
type holdThree struct {
	*holdWorld
	acc   *store.Account
	years []int // of the received dates
}

// newHoldThree has messages of 2010, 2011 and 2012.
func newHoldThree(t *testing.T, encrypted bool) *holdThree {
	t.Helper()
	var raws, received []string
	for _, year := range []string{"2010", "2011", "2012"} {
		raws = append(raws, strings.Replace(holdText("utf-8", "please <see the falcon>"), "05 Mar 2010", "05 Mar "+year, 1))
		received = append(received, year+"-03-05")
	}
	return newHoldThreeOf(t, encrypted, raws, received)
}

func newHoldThreeOf(t *testing.T, encrypted bool, raws, received []string) *holdThree {
	t.Helper()
	ctx := context.Background()
	w := newHoldWorld(t, encrypted, []holdCase{{name: "first", raw: raws[0], received: received[0]}})
	f, err := w.st.GetOrCreateFolder(ctx, w.accs[0].account, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := blobstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	years := map[string]int{w.shas[0]: holdDay(received[0]).Year()}
	for i := 1; i < 3; i++ {
		m, err := PutMeta(ctx, w.st, blobs, strings.NewReader(raws[i]), f.AccountID, true)
		if err != nil {
			t.Fatal(err)
		}
		uid := uint32(i + 1) //nolint:gosec // small
		if _, err := w.st.SaveBatch(ctx, f.ID, uid, []store.MessageMeta{m}, []store.Location{{FolderID: f.ID, UID: uid, InternalDate: *holdDay(received[i])}}); err != nil {
			t.Fatal(err)
		}
		w.shas = append(w.shas, m.SHA256)
		years[m.SHA256] = holdDay(received[i]).Year()
	}
	slices.Sort(w.shas)
	h := &holdThree{holdWorld: w}
	for _, sha := range w.shas {
		h.years = append(h.years, years[sha])
	}
	return h
}

func (h *holdThree) removeAccount() {
	h.t.Helper()
	ctx := context.Background()
	acc, err := h.st.GetAccount(ctx, h.accs[0].account)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.st.DeleteOrRemoveAccount(ctx, acc.Ref()); err != nil {
		h.t.Fatal(err)
	}
	if h.acc, err = h.st.GetAccount(ctx, acc.ID); err != nil {
		h.t.Fatal(err)
	}
}

func (h *holdThree) add(nh store.NewLegalHold) {
	h.t.Helper()
	nh.Name = "Late"
	if _, err := h.st.AddLegalHold(context.Background(), nh); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.st.MatchLegalHolds(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *holdThree) left() []bool {
	h.t.Helper()
	return []bool{h.exists(0), h.exists(1), h.exists(2)}
}

// TestHoldAddedDuringDeletion: a filter hold whose word search misses,
// added between two batches, keeps the rest. Counter-proofs: pass the hash
// instead of NULL to location_held in DeletableOf (run) or PurgeHeldOf
// (account deletion).
func TestHoldAddedDuringDeletion(t *testing.T) {
	ctx := context.Background()
	want := []bool{false, true, true}
	falcon := store.NewLegalHold{Filter: &store.HoldFilter{Query: "falcon"}}
	t.Run("run", func(t *testing.T) {
		h := newHoldThree(t, false)
		if _, err := h.st.AddRetentionRule(ctx, store.NewRetentionRule{AccountID: h.accs[0].account, Years: 1}); err != nil {
			t.Fatal(err)
		}
		run, err := h.st.ProposeDeletion(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.st.ConfirmDeletionRun(ctx, run.ID, nil); err != nil {
			t.Fatal(err)
		}
		added := false
		done, err := ExecuteDeletionRun(ctx, h.st, run.ID, DeletionOptions{BatchSize: 1, Progress: func(int, int) {
			if !added {
				added = true
				h.add(falcon)
			}
		}})
		if err != nil || done.Deleted != 1 || done.Kept != 2 || !slices.Equal(h.left(), want) {
			t.Fatalf("run %+v %v, left %v", done, err, h.left())
		}
	})
	t.Run("account deletion", func(t *testing.T) {
		h := newHoldThree(t, false)
		h.removeAccount()
		p, err := h.st.ConfirmPurge(ctx, h.acc.Ref(), 3, nil)
		if err != nil {
			t.Fatal(err)
		}
		added := false
		_, err = ExecutePurge(ctx, h.st, p.ID, PurgeOptions{BatchSize: 1, Progress: func(*store.AccountPurge) {
			if !added {
				added = true
				h.add(falcon)
			}
		}})
		if !errors.Is(err, store.ErrOnHold) || !strings.Contains(err.Error(), `"Late"`) || !slices.Equal(h.left(), want) {
			t.Fatalf("purge %v, left %v", err, h.left())
		}
		if p, err = h.st.AccountPurge(ctx, p.ID); err != nil || p.State != store.PurgeCancelled || p.Deleted != 1 || !strings.Contains(p.Note, `"Late"`) {
			t.Fatalf("purge %+v %v", p, err)
		}
	})
}

// TestHoldAddedDuringAccountDeletionByDate: the batches of an account
// deletion count the dates as the check before the first batch does
// (TestHoldKeepsFromAccountDeletion). Counter-proofs, in PurgeHeldOf: drop
// internal_date (the first two cases), the CASE on sent_at (no Date) or the
// interval (EST).
func TestHoldAddedDuringAccountDeletionByDate(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ name, date, received string }{
		{"Date before the period", holdDateBefore, "2010-03-05"},
		{"Date after the period", holdDateAfter, "2010-03-05"},
		{"no Date", "", "2012-03-05"},
		{"Date in EST", "Date: Thu, 31 Dec 2009 23:30:00 EST\r\n", "2009-12-31"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var raws []string
			for i := range 3 {
				raws = append(raws, fmt.Sprintf("MIME-Version: 1.0\r\nSubject: n%d\r\nFrom: a@example.test\r\n%s\r\nnothing\r\n", i, c.date))
			}
			h := newHoldThreeOf(t, false, raws, []string{c.received, c.received, c.received})
			h.removeAccount()
			p, err := h.st.ConfirmPurge(ctx, h.acc.Ref(), 3, nil)
			if err != nil {
				t.Fatal(err)
			}
			added := false
			_, err = ExecutePurge(ctx, h.st, p.ID, PurgeOptions{BatchSize: 1, Progress: func(*store.AccountPurge) {
				if !added {
					added = true
					h.add(store.NewLegalHold{Filter: &store.HoldFilter{Query: "falcon"}, PeriodStart: holdDay("2010-01-01"), PeriodEnd: holdDay("2011-01-01")})
				}
			}})
			if !errors.Is(err, store.ErrOnHold) || !strings.Contains(err.Error(), `"Late"`) || !slices.Equal(h.left(), []bool{false, true, true}) {
				t.Fatalf("purge %v, left %v", err, h.left())
			}
		})
	}
}

// TestHoldStopsAccountDeletionBeforeItsStart: a hold set after the
// confirmation that covers only the last message stops the deletion before
// the first batch, so no account is half deleted. Counter-proof: drop
// CheckPurgeHolds from ExecutePurge, and two messages are gone.
func TestHoldStopsAccountDeletionBeforeItsStart(t *testing.T) {
	ctx := context.Background()
	for _, f := range []*store.HoldFilter{nil, {Query: "falcon"}} {
		t.Run(fmt.Sprintf("filter=%v", f != nil), func(t *testing.T) {
			h := newHoldThree(t, false)
			h.removeAccount()
			p, err := h.st.ConfirmPurge(ctx, h.acc.Ref(), 3, nil)
			if err != nil {
				t.Fatal(err)
			}
			last := h.years[2]
			h.add(store.NewLegalHold{Filter: f, PeriodStart: holdDay(fmt.Sprintf("%d-01-01", last)), PeriodEnd: holdDay(fmt.Sprintf("%d-01-01", last+1))})
			_, err = ExecutePurge(ctx, h.st, p.ID, PurgeOptions{BatchSize: 1})
			if !errors.Is(err, store.ErrOnHold) || !strings.Contains(err.Error(), `"Late"`) || !slices.Equal(h.left(), []bool{true, true, true}) {
				t.Fatalf("purge %v, left %v", err, h.left())
			}
			if p, err = h.st.AccountPurge(ctx, p.ID); err != nil || p.State != store.PurgeCancelled || p.Deleted != 0 {
				t.Fatalf("purge %+v %v", p, err)
			}
		})
	}
}

// TestDeletionWithLockedContentKeys: when the holds cannot be matched,
// nothing is deleted, and the deletion can go on later. Counter-proof:
// ignore the error of MatchLegalHolds in ExecuteDeletionRun or
// ExecutePurge.
func TestDeletionWithLockedContentKeys(t *testing.T) {
	ctx := context.Background()
	all := []bool{true, true, true}
	hold := store.NewLegalHold{Filter: &store.HoldFilter{Query: "falcon"}, PeriodStart: holdDay("2015-01-01")}
	t.Run("run", func(t *testing.T) {
		h := newHoldThree(t, true)
		if _, err := h.st.AddRetentionRule(ctx, store.NewRetentionRule{AccountID: h.accs[0].account, Years: 1}); err != nil {
			t.Fatal(err)
		}
		h.add(hold)
		run, err := h.st.ProposeDeletion(ctx, nil)
		if err != nil || run.Candidates != 3 {
			t.Fatalf("%+v %v", run, err)
		}
		if err := h.st.ConfirmDeletionRun(ctx, run.ID, nil); err != nil {
			t.Fatal(err)
		}
		h.st.SetContentKeys(nil)
		if _, err := ExecuteDeletionRun(ctx, h.st, run.ID, DeletionOptions{}); err == nil || !slices.Equal(h.left(), all) {
			t.Fatalf("run %v, left %v", err, h.left())
		}
		if run, err = h.st.DeletionRun(ctx, run.ID); err != nil || run.State != store.RunConfirmed {
			t.Fatalf("%+v %v", run, err)
		}
	})
	t.Run("account deletion", func(t *testing.T) {
		h := newHoldThree(t, true)
		h.add(hold)
		h.removeAccount()
		p, err := h.st.ConfirmPurge(ctx, h.acc.Ref(), 3, nil)
		if err != nil {
			t.Fatal(err)
		}
		h.st.SetContentKeys(nil)
		if _, err := ExecutePurge(ctx, h.st, p.ID, PurgeOptions{}); err == nil || !slices.Equal(h.left(), all) {
			t.Fatalf("purge %v, left %v", err, h.left())
		}
		if p, err = h.st.AccountPurge(ctx, p.ID); err != nil || p.State != store.PurgeConfirmed {
			t.Fatalf("%+v %v", p, err)
		}
	})
}

// TestDeletedMailUnderHoldIsArchivedAgain: mail that was deleted and
// arrives again under a period hold is archived when the deletion would
// have kept it: without a readable Date, or received in the period.
// Counter-proofs, in SkipRearchive: pass sent_at and internal_date as they
// are to location_held (no Date), or drop internal_date (the others).
func TestDeletedMailUnderHoldIsArchivedAgain(t *testing.T) {
	for _, c := range []struct{ name, date, from, until string }{
		{"no Date", "", "2009-01-01", "2010-01-01"},
		{"Date before the period", holdDateBefore, "2010-01-01", "2011-01-01"},
		{"Date after the period", holdDateAfter, "2010-01-01", "2011-01-01"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			deletedMailArrivesAgain(t, c.date, store.NewLegalHold{Name: "h", PeriodStart: holdDay(c.from), PeriodEnd: holdDay(c.until)})
		})
	}
}

// deletedMailArrivesAgain deletes a message received on 5 March 2010, and
// lets it arrive again without and with the hold.
func deletedMailArrivesAgain(t *testing.T, date string, hold store.NewLegalHold) {
	t.Helper()
	ctx := context.Background()
	st := storetest.New(t)
	blobs, err := blobstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateUser(ctx, "alice", "h", false)
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{Kind: store.KindImport, Name: "old", OwnerID: &u.ID}
	if err := st.CreateAccount(ctx, acc); err != nil {
		t.Fatal(err)
	}
	f, err := st.GetOrCreateFolder(ctx, acc.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	save := func(uid uint32) bool {
		t.Helper()
		m, err := PutMeta(ctx, st, blobs, strings.NewReader("Subject: n\r\nFrom: a@example.test\r\n"+date+"\r\nnothing\r\n"), acc.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.SaveBatch(ctx, f.ID, uid, []store.MessageMeta{m}, []store.Location{{FolderID: f.ID, UID: uid, InternalDate: *holdDay("2010-03-05")}}); err != nil {
			t.Fatal(err)
		}
		ok, err := st.MessageExists(ctx, m.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !save(1) {
		t.Fatal("not archived")
	}
	if _, err := st.AddRetentionRule(ctx, store.NewRetentionRule{AccountID: acc.ID, Years: 1}); err != nil {
		t.Fatal(err)
	}
	run, err := st.ProposeDeletion(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmDeletionRun(ctx, run.ID, nil); err != nil {
		t.Fatal(err)
	}
	if done, err := ExecuteDeletionRun(ctx, st, run.ID, DeletionOptions{}); err != nil || done.Deleted != 1 {
		t.Fatalf("run %+v %v", done, err)
	}
	if save(2) {
		t.Fatal("archived again without a hold")
	}
	if _, err := st.AddLegalHold(ctx, hold); err != nil {
		t.Fatal(err)
	}
	if !save(3) {
		t.Fatal("not archived again under the hold")
	}
}
