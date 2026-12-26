package attachtext

import (
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"github.com/pklnx/archivum/internal/mime"
)

// plainText returns the text of a text or HTML attachment and its status.
// go-message has already decoded a declared charset to UTF-8; text without
// a charset that is not valid UTF-8 is read as Windows-1252, which is what
// German spreadsheet exports usually are. waited is how long an HTML
// attachment waited for its turn to be converted (mime.HTMLToText).
func plainText(data []byte, charset string, html bool, maxText int) (text string, status Status, waited time.Duration) {
	s := string(data)
	if charset == "" && !utf8.ValidString(s) {
		if dec, err := charmap.Windows1252.NewDecoder().String(s); err == nil {
			s = dec
		}
	}
	s = cleanText(s)
	if html {
		start := now()
		s = mime.HTMLToTextTurn(s, func() { waited = now().Sub(start) })
	}
	switch {
	case strings.TrimSpace(s) == "":
		return "", StatusNoText, waited
	case len(s) > maxText:
		return truncateText(s, maxText), StatusTruncated, waited
	}
	return s, StatusOK, waited
}
