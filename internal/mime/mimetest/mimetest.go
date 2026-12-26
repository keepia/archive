// Package mimetest helps tests of text stored for search.
package mimetest

import "strings"

// Unsafe returns the start of the first part of text that mime.IndexText
// must not leave: a run of over 510 printable ASCII characters, or "<!--".
// It is "" for prepared text.
func Unsafe(text string) string {
	if strings.Contains(text, "<!--") {
		return "<!--"
	}
	run := 0
	for i := range len(text) {
		if text[i] <= ' ' || text[i] > '~' {
			run = 0
		} else if run++; run > 510 {
			return text[i-run+1:][:20] + "…"
		}
	}
	return ""
}
