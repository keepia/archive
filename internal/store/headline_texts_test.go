package store

import (
	"fmt"
	"maps"
	"regexp"
	"strings"
	"testing"
)

// TestHeadlineTexts: ts_headline parses its text again, so it may only get
// text that mime.IndexText prepared: stored bodies and attachment texts,
// or the same opened from their sealed form (Headlines). A new call needs a
// look at where its text comes from.
//
// Counter-proof: a query with ts_headline on m.subject fails the test.
func TestHeadlineTexts(t *testing.T) {
	want := map[string]string{
		"SearchMessages":     "m.body_text",
		"SearchThreads":      "m.body_text",
		"AttachmentSnippets": "a.body_text",
		"Headlines":          "u.body",
	}
	call := regexp.MustCompile(`ts_headline\s*\(\s*'german'\s*,\s*(?:coalesce\s*\(\s*)?([a-z_.]+)`)
	got := map[string]string{}
	for name, sql := range queryTextsByName(t, "queries") {
		n := strings.Count(sql, "ts_headline")
		if n == 0 {
			continue
		}
		var on []string
		for _, m := range call.FindAllStringSubmatch(sql, -1) {
			on = append(on, m[1])
		}
		if len(on) != n {
			on = append(on, fmt.Sprintf("%d calls in another form", n-len(on)))
		}
		got[name] = strings.Join(on, ", ")
	}
	if !maps.Equal(got, want) {
		t.Errorf("ts_headline is called on %v, want %v", got, want)
	}
}
