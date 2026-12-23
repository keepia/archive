package timerange

import (
	"math"
	"net/mail"
	"strconv"
	"testing"
	"time"
)

const layout = "2006-01-02T15:04:05.999999Z07:00"

func zone(hours int) *time.Location { return time.FixedZone("", hours*3600) }

// Counter-proofs: one of the two limits left out; the years compared before
// the conversion to loc.
func TestIn(t *testing.T) {
	first := func(loc *time.Location) time.Time { return time.Date(1, 1, 1, 0, 0, 0, 0, loc) }
	last := func(loc *time.Location) time.Time { return time.Date(9999, 12, 31, 23, 59, 59, 0, loc) }
	for _, loc := range []*time.Location{time.UTC, zone(14), zone(2), zone(-12)} {
		end := time.Date(9999, 12, 31, 23, 59, 59, 999_999_000, loc)
		for name, c := range map[string]struct{ in, want time.Time }{
			"first instant":     {first(loc), first(loc)},
			"before the first":  {first(loc).Add(-time.Microsecond), first(loc)},
			"last instant":      {end, end},
			"after the last":    {end.Add(time.Microsecond), last(loc)},
			"far before":        {time.Date(-4000, 1, 1, 0, 0, 0, 0, time.UTC), first(loc)},
			"far after":         {time.Date(200_000, 1, 1, 0, 0, 0, 0, time.UTC), last(loc)},
			"within, unchanged": {time.Date(2026, 7, 1, 0, 0, 0, 1000, loc), time.Date(2026, 7, 1, 0, 0, 0, 1000, loc)},
		} {
			// The zone the time comes in does not matter.
			for _, from := range []*time.Location{time.UTC, zone(14), zone(-12)} {
				got := In(c.in.In(from), loc)
				if !got.Equal(c.want) || got.Location() != loc || got.Year() < 1 || got.Year() > 9999 {
					t.Errorf("%s in %v from %v: %s, want %s", name, loc, from, got.Format(layout), c.want.Format(layout))
				}
			}
		}
	}
}

// Counter-proofs: FormatPosition limits the time with In; ParsePosition
// without its bounds.
func TestPosition(t *testing.T) {
	for _, at := range []time.Time{
		{},
		time.Date(-1, 12, 30, 23, 0, 0, 0, time.UTC),
		time.Date(-1, 12, 31, 10, 0, 0, 0, time.UTC),
		time.Date(-1, 12, 31, 23, 59, 59, 999_999_000, time.UTC),
		time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 7, 1, 1, 30, 0, 123_456_000, zone(2)),
		time.Date(9999, 12, 31, 23, 59, 59, 999_999_000, time.UTC),
		time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(10000, 1, 1, 11, 59, 59, 999_999_000, time.UTC),
		time.Date(10000, 1, 2, 0, 59, 59, 999_999_000, time.UTC),
	} {
		s := FormatPosition(at)
		if got, err := ParsePosition(s); err != nil || !got.Equal(at) {
			t.Errorf("%s: %q reads as %s, %v", at.Format(layout), s, got.Format(layout), err)
		}
		// The form of the years RFC 3339 can carry stays.
		if y := at.UTC().Year(); y >= 0 && y <= 9999 && s != at.UTC().Format(time.RFC3339Nano) {
			t.Errorf("%s: %q", at.Format(layout), s)
		}
	}
	micros := func(t time.Time) string { return "@" + strconv.FormatInt(t.UnixMicro(), 10) }
	for _, s := range []string{
		"", "@", "@x", "@1.5", "x", "2026-07-01",
		micros(time.Date(-1, 12, 30, 22, 59, 59, 999_999_000, time.UTC)),
		micros(time.Date(10000, 1, 2, 1, 0, 0, 0, time.UTC)),
		"@" + strconv.FormatInt(math.MinInt64, 10), "@" + strconv.FormatInt(math.MaxInt64, 10), "@9223372036854775808",
	} {
		if at, err := ParsePosition(s); err == nil {
			t.Errorf("%q reads as %s", s, at.Format(layout))
		}
	}
}

// The bounds are the first and the last date the parser of the Date header
// gives, to the microsecond. Counter-proofs: maxOffset a minute shorter; a
// minute longer.
func TestPositionBounds(t *testing.T) {
	for date, want := range map[string]time.Time{
		"Sat, 1 Jan 0000 00:00:00 +2460":            firstPosition,
		"Fri, 31 Dec 9999 23:59:59.999999999 -2460": endPosition.Add(-time.Microsecond),
	} {
		at, err := mail.ParseDate(date)
		if err != nil || at.UnixMicro() != want.UnixMicro() {
			t.Errorf("%s is %s, %v, want %s", date, at.UTC().Format(layout), err, want.Format(layout))
		}
		if got, err := ParsePosition(FormatPosition(at)); err != nil || got.UnixMicro() != at.UnixMicro() {
			t.Errorf("%s reads as %s, %v", date, got.Format(layout), err)
		}
	}
	// The parser accepts no larger offset.
	for _, zone := range []string{"+2461", "-2461", "+2500", "-2500"} {
		if at, err := mail.ParseDate("Wed, 1 Jul 2026 00:00:00 " + zone); err == nil {
			t.Errorf("%s gives %s", zone, at.UTC().Format(layout))
		}
	}
}
