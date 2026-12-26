package mime

import (
	"io"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"

	"golang.org/x/net/html"
)

// oldHTMLToText and oldCollapse are HTMLToText as it was up to 1.16.0, the
// reference for its result.
func oldHTMLToText(src string) string {
	z := html.NewTokenizer(strings.NewReader(src))
	var b strings.Builder
	skip := 0
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return oldCollapse(b.String())
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			if skipped[string(name)] && tt == html.StartTagToken {
				skip++
			}
			if blocks[string(name)] {
				b.WriteByte('\n')
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if skipped[string(name)] && skip > 0 {
				skip--
			}
			if blocks[string(name)] {
				b.WriteByte('\n')
			}
		case html.TextToken:
			if skip == 0 {
				b.Write(z.Text())
			}
		}
	}
}

func oldCollapse(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\u00a0", " "), "\n")
	out := make([]string, 0, len(lines))
	blank := true
	for _, l := range lines {
		l = strings.Join(strings.Fields(l), " ")
		if l == "" {
			if !blank {
				out = append(out, "")
			}
			blank = true
			continue
		}
		out = append(out, l)
		blank = false
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// TestHTMLToTextUnchanged: HTMLToText, and what Index stores of an HTML
// mail, are byte for byte what they were when collapse built lists of lines.
//
// Counter-proofs, each in collapse: no empty line between paragraphs; an
// empty line for each empty one; a separator before the first word; no
// blank between words; split at ASCII blanks only; keep the lines untrimmed.
func TestHTMLToTextUnchanged(t *testing.T) {
	check := func(src string) {
		t.Helper()
		if got, want := collapse(src), oldCollapse(src); got != want {
			t.Fatalf("collapse(%q)\n got %q\nwant %q", src, got, want)
		}
		want := oldHTMLToText(src)
		if got := HTMLToText(src); got != want {
			t.Fatalf("HTMLToText(%q)\n got %q\nwant %q", src, got, want)
		}
		mail := "Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n" + src
		want, _ = IndexText(clean(oldHTMLToText(Parse(strings.NewReader(mail)).HTML)), MaxIndexText)
		if got := Index(strings.NewReader(mail)).Text; got != want {
			t.Fatalf("Index of %q\n got %q\nwant %q", src, got, want)
		}
	}
	for _, src := range []string{
		"", " ", "\n", "\n\n\n", "a", " a ", "\na\n", "a\nb", "a\n\nb", "a\n\n\n\nb", "a\n \t\u00a0\nb",
		"a  b\t\tc", "\u00a0a\u00a0\u00a0b\u00a0", "a\r\n\r\nb", "a\u2003b\u0085c\u2028d\u3000e", "a\u200bb\ufeff",
		"a\xc2", "\xa0a\xe1\xc2\xa0b", "\x00", "a\x00b",
		"<p>Eins</p><p>Zwei</p>", "<p>a&nbsp;&nbsp;b<br><br><br>c</p>", "<pre>  a\n   b</pre>",
		"<style>p{\n}</style>x<script>a<b</script>y", "<head><title>T</title></head><body>z", "a<", "<unfinished",
		"<table><tr><td>1</td><td>2</td></tr><tr><td>3</td></tr></table>",
		strings.Repeat("<p>Absatz &amp; mehr</p>\r\n", 20_000), // cut at MaxIndexText
	} {
		check(src)
	}
	pieces := []string{
		"\n", "\n", "\n\n\n", " ", "  ", "\t", "\r\n", "\v", "\f", "\u0085", "\u00a0", "\u2003", "\u200b", "\u2028",
		"\xff", "\xc2", "\xa0", "\x00", "word", "Grüße", "漢字", "😀", ".", "&", "<", ">",
		"&nbsp;", "&#160;", "&amp;", "&uuml;", "&#13;", "&emsp;", "<p>", "</p>", "<div class='x'>", "</div>", "<br>", "<br/>",
		"<td>", "</tr>", "<b>", "</b>", "<style>", "</style>", "<!-- c -->",
	}
	r := rand.New(rand.NewPCG(5, 1161))
	for range 20_000 {
		var b strings.Builder
		for range r.IntN(30) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		check(b.String())
	}
}

// TestHTMLToTextMemory: a body of the largest size takes a small multiple of
// its size, whatever its lines are. Building lists of lines took about 150 MiB
// for the first body.
//
// Counter-proof: collapse as it was (oldCollapse): the bodies of short lines
// fail.
func TestHTMLToTextMemory(t *testing.T) {
	for name, line := range map[string]string{
		"line breaks": "\n", "short lines": "x\n", "empty paragraphs": "a\n\n", "br": "<br>", "ordinary": "<p>Guten Tag, anbei die Rechnung.</p>\r\n",
	} {
		src := strings.Repeat(line, maxBody/len(line))
		if n := allocated(func() { HTMLToText(src) }); n > 48 {
			t.Errorf("%s: %d MiB allocated for a body of %d MiB", name, n, len(src)>>20)
		}
	}
}

// retained returns the KiB that stay in memory because of what fn returns.
func retained(fn func() any) int64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&a)
	v := fn()
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&b)
	runtime.KeepAlive(v)
	return (int64(b.HeapAlloc) - int64(a.HeapAlloc)) >> 10
}

// TestIndexKeepsOnlyTheText: what a batch of Index results keeps in memory is
// the texts and names themselves, not the bodies and headers they were cut
// from.
//
// Counter-proofs: drop the Clone in IndexText: the bodies fail; drop the
// Clone of the names in Index: "names" fails.
func TestIndexKeepsOnlyTheText(t *testing.T) {
	const mails = 10
	mail := func(ctype, body string) string { return "Content-Type: " + ctype + "; charset=utf-8\r\n\r\n" + body }
	fill := func(line string) string { return strings.Repeat(line, maxBody/len(line)) }
	var names strings.Builder
	names.WriteString(topB0)
	for range 50 {
		names.WriteString("--b0\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"" + strings.Repeat("n", 60<<10) + "\"\r\n\r\nx\r\n")
	}
	names.WriteString("--b0--\r\n")
	for name, raw := range map[string]string{
		"text, cut":             mail("text/plain", fill("Guten Tag. ")),
		"text, cut, runs split": mail("text/plain", fill("x")),
		"HTML, cut":             mail("text/html", fill("<p>Guten Tag.</p>")),
		"HTML, little text":     mail("text/html", "<p>Guten Tag.</p>"+fill("\n")),
		"names":                 names.String(),
	} {
		var size int
		kib := retained(func() any {
			out := make([]Indexed, mails)
			for i := range out {
				out[i] = Index(strings.NewReader(raw))
				size += len(out[i].Text)
				for _, n := range out[i].AttachmentNames {
					size += len(n)
				}
			}
			return out
		})
		if size == 0 {
			t.Errorf("%s: nothing indexed", name)
		}
		if limit := int64(size>>10) + 2<<10; kib > limit {
			t.Errorf("%s: %d mails keep %d KiB, their texts are %d KiB", name, mails, kib, size>>10)
		}
	}
}

// gate is a document that ends when its channel is closed; reached counts the
// conversions that have started to read one.
type gate struct {
	reached *int
	open    chan struct{}
}

func (g gate) Read([]byte) (int, error) {
	*g.reached++
	<-g.open
	return 0, io.EOF
}

// TestHTMLToTextConversionsAtOnce: at most maxConversions documents are
// converted at once, each keeps its place until it is done, HTMLToText waits
// for a place too, and every place is free again at the end. synctest.Wait
// returns when no goroutine can go on, so nothing here depends on time.
//
// Counter-proofs, each in htmlToText: take no place, and free the place
// before the conversion: all the documents are read at once; keep the place:
// the waiting ones never end.
func TestHTMLToTextConversionsAtOnce(t *testing.T) {
	was := conversions
	defer func() { conversions = was }()
	if cap(was) != maxConversions {
		t.Fatalf("%d places, want %d", cap(was), maxConversions)
	}
	synctest.Test(t, func(t *testing.T) {
		conversions = make(chan struct{}, maxConversions) // of this bubble
		const docs = 3 * maxConversions
		counts := make([]int, docs)
		gates := make([]chan struct{}, docs)
		running := func() (n int) {
			synctest.Wait()
			for i, c := range counts {
				if c > 0 && gates[i] != nil {
					n++
				}
			}
			return n
		}
		for i := range docs {
			gates[i] = make(chan struct{})
			go htmlToText(gate{&counts[i], gates[i]}, func() {})
		}
		text := ""
		if running() == maxConversions {
			go func() { text = HTMLToText("<p>a</p>") }()
		}
		for left := docs; left > 0; left-- {
			if n, want := running(), min(left, maxConversions); n != want {
				t.Errorf("%d documents left: %d are converted at once, want %d", left, n, want)
			}
			if left > maxConversions && text != "" {
				t.Error("HTMLToText did not wait for a place")
			}
			for i, c := range counts {
				if c > 0 && gates[i] != nil {
					close(gates[i])
					gates[i] = nil
					break
				}
			}
		}
		synctest.Wait()
		if text != "a" || len(conversions) != 0 {
			t.Errorf("at the end: text %q, %d places taken", text, len(conversions))
		}
	})
}
