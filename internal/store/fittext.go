package store

import (
	"context"
	"slices"
	"strings"

	"github.com/pklnx/archivum/internal/store/db"
)

// PostgreSQL refuses a tsvector over 1,048,575 bytes (SQLSTATE 54000), and a
// text within the 256 KiB the archive indexes can give more: tens of
// thousands of different hyphenated words with endings. Every write of a body
// or an attachment text asks first, before its transaction, and shortens the
// text until it fits (fitText), so that one message never fails a batch, a
// delivery or a job.

const (
	// maxLexemeBytes bounds the lexemes of a text, with 5 bytes each for the
	// padding, the count and the first position. The rest up to 1,048,575 is
	// for the further positions (at most 32,764), for subject and sender (at
	// most 54,000), and for other stemmers in a later PostgreSQL, which
	// computes the column again on a restore.
	maxLexemeBytes = 900_000
	// alwaysFits is a length whose lexemes stay below maxLexemeBytes. This is
	// measured, not proven: the bound is 13.7 bytes of lexemes per byte of
	// text, and the densest texts found give 7.3 (TestAlwaysFits).
	alwaysFits = 64 << 10
	// fitCheckers is how many checks of one Store run at a time (fitText).
	fitCheckers = 1
)

// fitText returns the start of text, for nearly every message all of it,
// that PostgreSQL can index, and whether it was cut. It uses the statement of
// the sealed rows, whose terms are those of the generated search columns.
//
// A part of a text can have more lexemes than the whole, since the parser
// skips what is inside a tag, so each shortened text is checked itself.
func (s *Store) fitText(ctx context.Context, text string) (fit string, cut bool, err error) {
	for len(text) > alwaysFits {
		ok, err := s.indexable(ctx, text)
		if err != nil {
			return "", false, err
		}
		if ok {
			break
		}
		text, cut = shorten(text), true
	}
	return text, cut, nil
}

// indexable asks PostgreSQL whether text fits the search index. One check
// runs at a time, and the others wait without a connection: a check can take
// seconds, and checks side by side would take the pool from everything else.
func (s *Store) indexable(ctx context.Context, text string) (bool, error) {
	release, err := waitSlot(ctx, s.fitWait, &s.fitParked)
	if err != nil {
		return false, err
	}
	defer release()
	if fn := s.fitCheck.Load(); fn != nil {
		(*fn)()
	}
	lex, err := contentLexemes(ctx, s.q, []lexemeInput{{body: text}})
	if state, ok := SQLState(err); ok && state == stateTooLong {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	n := 0
	for _, l := range lex[0] {
		n += len(l) + 5
	}
	return n <= maxLexemeBytes, nil
}

// stateTooLong is program_limit_exceeded: "string is too long for tsvector".
const stateTooLong = "54000"

// shorten cuts an eighth off s, at a blank if one is near.
func shorten(s string) string {
	s = truncateUTF8(s, len(s)-len(s)/8)
	if i := strings.LastIndexAny(s, " \n"); i > max(0, len(s)-2048) {
		s = s[:i]
	}
	return s
}

// OnFitCheck sets fn, which runs at the start of each check of a text
// against the search index. For tests, also of other packages.
func (s *Store) OnFitCheck(fn func()) { s.fitCheck.Store(&fn) }

// FitCheckWaiters returns how many checks wait for the one that runs,
// without a connection. For tests and diagnostics.
func (s *Store) FitCheckWaiters() int { return int(s.fitParked.Load()) }

// FitBody shortens the body of m to what PostgreSQL can index and marks m,
// so that a save of m or of a copy does not check it again. Saves call it
// themselves; a caller that saves one message for several accounts calls it
// before it copies m.
func (s *Store) FitBody(ctx context.Context, m *MessageMeta) error {
	if m.fits {
		return nil
	}
	body, _, err := s.fitText(ctx, m.BodyText)
	if err != nil {
		return err
	}
	m.BodyText, m.fits = body, true
	return nil
}

// fitMessages returns a copy of metas whose bodies PostgreSQL can index.
func (s *Store) fitMessages(ctx context.Context, metas []MessageMeta) ([]MessageMeta, error) {
	out := slices.Clone(metas)
	for i := range out {
		if out[i].Known {
			// Its row is not written, but PostgreSQL would compute the
			// search column before it sees that the row exists. Should the
			// row be gone, insertedCopy refuses the save, so the empty text
			// is never stored.
			out[i].BodyText = ""
			continue
		}
		if err := s.FitBody(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// fitIndexed is fitMessages for a reindex.
func (s *Store) fitIndexed(ctx context.Context, batch []Indexed) ([]Indexed, error) {
	out := slices.Clone(batch)
	for i := range out {
		var err error
		if out[i].BodyText, _, err = s.fitText(ctx, out[i].BodyText); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// fitAttachments returns a copy of texts that PostgreSQL can index; a
// shortened one gets the status truncated.
func (s *Store) fitAttachments(ctx context.Context, texts []AttachmentText) ([]AttachmentText, error) {
	out := slices.Clone(texts)
	for i := range out {
		text, cut, err := s.fitText(ctx, out[i].Text)
		if err != nil {
			return nil, err
		}
		if cut {
			out[i].Text, out[i].Status = text, "truncated"
		}
	}
	return out, nil
}

// officeCuts returns, by part, the cuts addOffice will need of texts that
// are longer than what the copy has left of AttachmentMaxBytes, each checked:
// a cut can have more lexemes than the whole. It reads the usage before the
// transaction; addOffice reads it again and falls back to alwaysFits if less
// is left by then.
func (s *Store) officeCuts(ctx context.Context, k MessageKey, texts []AttachmentText) (map[int]string, error) {
	if !slices.ContainsFunc(texts, func(t AttachmentText) bool { return t.Office && len(t.Text) > alwaysFits }) {
		return nil, nil
	}
	use, err := s.q.AttachmentTextUsage(ctx, db.AttachmentTextUsageParams{StoreID: k.Store, Sha256: k.SHA256})
	if err != nil {
		return nil, err
	}
	cuts := map[int]string{}
	bytes := use.TextBytes
	for _, t := range texts {
		left := AttachmentMaxBytes - bytes
		if left <= 0 {
			break
		}
		if !t.Office || slices.Contains(use.Parts, int32(t.Part)) { //nolint:gosec // a part number
			continue // addOffice keeps a row that is there, and use counts it
		}
		text := t.Text
		if int64(len(text)) > left {
			if text, _, err = s.fitText(ctx, truncateUTF8(text, int(left))); err != nil {
				return nil, err
			}
			cuts[t.Part] = text
		}
		bytes += int64(len(text))
	}
	return cuts, nil
}
