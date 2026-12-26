package mime

import "strings"

// maxRun is the longest run of printable ASCII characters ('!' to '~')
// IndexText leaves. PostgreSQL's text parser needs quadratic time on such
// runs, without checking for a cancel or a timeout.
const maxRun = 510

// IndexText prepares text for PostgreSQL's text parser. Every text that is
// stored for search, the bodies and the attachments, goes through it: no
// run of printable ASCII characters in the result is longer than maxRun,
// and "<!--", which the parser follows across blanks, does not occur. It
// only adds blanks, so nothing changes in ordinary text; preparing a text
// twice gives the same as once.
//
// The result has at most limit bytes and ends at a character boundary. cut
// is set when part of the text did not fit. The result is a copy: callers
// keep it for a whole batch or message, and a part of s, or the buffer s was
// built in, would keep all of that in memory with it.
func IndexText(s string, limit int) (text string, cut bool) {
	text = breakRuns(strings.ReplaceAll(truncate(s, limit), "<!--", "<! --"))
	return strings.Clone(truncate(text, limit)), len(s) > limit || len(text) > limit
}

func breakRuns(s string) string {
	var b strings.Builder
	from, run := 0, 0 // from: not yet written; run: start of the current piece
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= ' ' || c > '~' {
			run = i + 1
		} else if i-run == maxRun {
			run += breakAt(s[run:i])
			b.WriteString(s[from:run])
			b.WriteByte(' ')
			from = run
		}
	}
	if from == 0 {
		return s
	}
	b.WriteString(s[from:])
	return b.String()
}

// breakAt returns how many characters of the piece w stay before the blank.
// The places are tried in an order that keeps numbers, addresses and words
// whole where the text shows their ends: separators of lists and markup,
// then those of forms and URL parameters.
func breakAt(w string) int {
	for _, set := range []string{`,;|"(){}[]>`, "&=+*'!?#%<\\^`$~"} {
		if j := strings.LastIndexAny(w, set); j >= 0 {
			return j + 1
		}
	}
	// A line of dashes ends before the term that follows it.
	if j := strings.LastIndex(w, "--"); j >= 0 {
		return j + 2
	}
	// Words joined by hyphens: PostgreSQL stores every word and the chain
	// they form, so a text of chains would outgrow the size limit of its
	// index entry. Each word gets a blank instead, but only before a
	// letter, because RE-2025-90401 is one number.
	if strings.IndexFunc(w, func(r rune) bool { return r != '-' && notAlnum(r) }) < 0 {
		for j := 1; j < len(w); j++ {
			if w[j-1] == '-' && w[j] > '9' {
				return j
			}
		}
	}
	if j := strings.LastIndexFunc(w, notAlnum); j >= 0 {
		return j + 1
	}
	return len(w)
}

func notAlnum(r rune) bool {
	return (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
}
