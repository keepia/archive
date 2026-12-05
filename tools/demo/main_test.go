package main

import (
	"strings"
	"testing"
	"time"
)

func TestParseNow(t *testing.T) {
	wall := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := func() time.Time { return wall }

	got, err := parseNow("", clock)
	if err != nil || !got.Equal(wall) {
		t.Fatalf("empty: got %v, %v; want the wall clock %v", got, err, wall)
	}

	got, err = parseNow("2026-10-23T08:41:00Z", clock)
	want := time.Date(2026, 10, 23, 8, 41, 0, 0, time.UTC)
	if err != nil || !got.Equal(want) {
		t.Fatalf("RFC 3339: got %v, %v; want %v", got, err, want)
	}

	got, err = parseNow("2026-10-23T10:41:00+02:00", clock)
	if err != nil || !got.Equal(want) {
		t.Fatalf("RFC 3339 with offset: got %v, %v; want %v", got, err, want)
	}

	for _, bad := range []string{"2026-10-23", "yesterday", "2026-10-23 08:41:00"} {
		if _, err := parseNow(bad, clock); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// The server gives a mail with inline SVG or MathML no remote images (the
// bytes "<svg" or "<math", any case; foreignContent in internal/web). The
// mails whose remote images the e2e specs load (referrer.spec.ts,
// css-images.spec.ts' controls, reading.spec.ts' long mail) must not have
// them; the stereoscope mail must.
func TestRemoteImageMailsHaveNoSVG(t *testing.T) {
	d := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	foreign := func(raw string) bool {
		l := strings.ToLower(raw)
		return strings.Contains(l, "<svg") || strings.Contains(l, "<math")
	}
	mails := map[string]message{"periscope": hintCheck(d), "semaphore": referrerCheck(d), "zoetrope": cssCheck(d)}
	for i, m := range offsite(func(days, hours int) time.Time { return d }) {
		mails["offsite "+string(rune('0'+i))] = m
	}
	for name, m := range mails {
		if foreign(m.raw) {
			t.Errorf("%s has inline SVG or MathML: its remote images would be refused", name)
		}
	}
	if !foreign(cssSVGCheck(d).raw) {
		t.Error("stereoscope has no inline SVG or MathML")
	}
}

// The auditor's grant window is dated from -now alone, and the demo stops
// once the wall clock reaches its last hour instead of moving it
// (keepia/archive#20). now is scripts/docs-screenshots.sh's DOCS_NOW.
func TestAuditorWindow(t *testing.T) {
	now := time.Date(2026, 10, 23, 8, 41, 0, 0, time.UTC)
	wantStart := time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC)
	wantEnd := time.Date(2027, 1, 20, 8, 0, 0, 0, time.UTC)
	for _, wall := range []time.Time{
		now,
		time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC),
		time.Date(2027, 1, 20, 6, 59, 0, 0, time.UTC),
	} {
		start, end, err := auditorWindow(now, wall)
		if err != nil || !start.Equal(wantStart) || !end.Equal(wantEnd) {
			t.Errorf("wall %v: %v to %v, %v; want %v to %v", wall, start, end, err, wantStart, wantEnd)
		}
	}
	for _, wall := range []time.Time{
		time.Date(2027, 1, 20, 7, 0, 0, 0, time.UTC),
		time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC),
	} {
		if _, _, err := auditorWindow(now, wall); err == nil || !strings.Contains(err.Error(), "DOCS_NOW") {
			t.Errorf("wall %v: %v; want an error that names DOCS_NOW", wall, err)
		}
	}
	// Without -now the demo's now is the wall clock: always covered.
	wall := time.Date(2030, 3, 4, 5, 6, 7, 0, time.UTC)
	if _, _, err := auditorWindow(wall, wall); err != nil {
		t.Errorf("now = wall: %v", err)
	}
}
