package mime

import (
	"io"
	"strings"

	"golang.org/x/net/html"
)

// maxConversions is how many HTML bodies are converted at once in the
// process. The tokenizer keeps every attribute of a tag, also those nobody
// asks for, so a body can take some sixty times its size while it is read.
const maxConversions = 2

// conversions has a place for each conversion that runs. A variable for
// tests.
var conversions = make(chan struct{}, maxConversions)

// HoldConversions takes every place, so that HTMLToText waits until release
// is called. For tests, also of other packages.
func HoldConversions() (release func()) {
	for range cap(conversions) {
		conversions <- struct{}{}
	}
	return func() {
		for range cap(conversions) {
			<-conversions
		}
	}
}

// HTMLToText converts an HTML document to readable plain text. Scripts,
// styles and the head are dropped; block elements become line breaks.
//
// At most maxConversions run at once; further callers wait for their turn,
// in the order they came.
func HTMLToText(src string) string {
	return htmlToText(strings.NewReader(src), func() {})
}

// HTMLToTextTurn is HTMLToText for a caller that limits the time of its
// work: turn is called when the wait is over and the conversion begins, so
// that the wait need not count. turn must not wait for anything.
func HTMLToTextTurn(src string, turn func()) string {
	return htmlToText(strings.NewReader(src), turn)
}

// htmlToText is HTMLToText. While it has its place it must not wait for
// anything else, nor convert another document: both could block for good.
func htmlToText(r io.Reader, turn func()) string {
	conversions <- struct{}{}
	defer func() { <-conversions }()
	turn()
	z := html.NewTokenizer(r)
	var b strings.Builder
	skip := 0 // depth inside elements whose text is not content
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return collapse(b.String())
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

var skipped = map[string]bool{"script": true, "style": true, "head": true, "title": true, "noscript": true, "template": true}

var blocks = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "tr": true, "table": true, "h1": true, "h2": true,
	"h3": true, "h4": true, "h5": true, "h6": true, "blockquote": true, "pre": true, "hr": true,
	"section": true, "article": true, "header": true, "footer": true, "ul": true, "ol": true,
}

// collapse trims each line, squeezes runs of spaces and keeps at most one
// empty line between paragraphs. It writes line by line: a list of the lines
// takes 32 bytes each, for a body of line breaks many times its size.
func collapse(s string) string {
	var b strings.Builder
	b.Grow(len(s)) // the result is never longer
	blank := false
	for l := range strings.SplitSeq(s, "\n") {
		sep := "\n"
		if blank {
			sep = "\n\n"
		}
		blank = true
		for w := range strings.FieldsSeq(l) {
			if b.Len() > 0 {
				b.WriteString(sep)
			}
			b.WriteString(w)
			sep, blank = " ", false
		}
	}
	return b.String()
}
