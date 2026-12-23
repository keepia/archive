// Package timerange keeps times that are sent or formatted within the years
// 1 to 9999, and writes positions in lists ordered by time exactly.
//
// The database stores times of messages and periods exactly as they came,
// and its range is far wider than that of RFC 3339.
package timerange

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// In is t in loc, kept within the years 1 to 9999 of loc: an earlier time
// is the first second of year 1, a later one the last second of year 9999.
// Only for output: sorting, matching and retention use the stored value.
func In(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	switch {
	case t.Year() < 1:
		return time.Date(1, 1, 1, 0, 0, 0, 0, loc)
	case t.Year() > 9999:
		return time.Date(9999, 12, 31, 23, 59, 59, 0, loc)
	}
	return t
}

// positionMark starts a position in microseconds since 1970.
const positionMark = "@"

// FormatPosition writes t exactly, to the microsecond (the precision of the
// database): as RFC 3339 in UTC where that can carry the year, else as
// microseconds since 1970.
func FormatPosition(t time.Time) string {
	t = t.UTC()
	if y := t.Year(); y < 0 || y > 9999 {
		return positionMark + strconv.FormatInt(t.UnixMicro(), 10)
	}
	return t.Format(time.RFC3339Nano)
}

// ParsePosition reads what FormatPosition writes. It refuses a time that no
// date of a message can have (firstPosition, endPosition).
func ParsePosition(s string) (time.Time, error) {
	micros, ok := strings.CutPrefix(s, positionMark)
	if !ok {
		return time.Parse(time.RFC3339Nano, s)
	}
	n, err := strconv.ParseInt(micros, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("position: %w", err)
	}
	t := time.UnixMicro(n).UTC()
	if t.Before(firstPosition) || !t.Before(endPosition) {
		return time.Time{}, errors.New("position: time out of range")
	}
	return t, nil
}

// maxOffset is the largest zone offset mail.ParseDate accepts, east or west:
// time.Parse allows 24 for its hours and 60 for its minutes. The offsets of
// zones given by name are smaller.
const maxOffset = 24*time.Hour + 60*time.Minute

// The range of positions: from firstPosition to before endPosition. A list
// is ordered by the date of the Date header, read by mail.ParseDate, or by
// the server's time of archiving where there is none. The header carries a
// year of 0 to 9999 in its own zone, so in UTC the date is outside these
// years by at most maxOffset. TestPositionBounds compares with the parser.
var (
	firstPosition = time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC).Add(-maxOffset)
	endPosition   = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC).Add(maxOffset)
)
