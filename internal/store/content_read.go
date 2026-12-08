package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/keepia/archive/internal/contentcrypt"
	"github.com/keepia/archive/internal/store/db"
)

// The readers of content encryption (#22, part 1c): every reader of
// message rows and envelopes except search opens the sealed values of the
// rows it returns and shows the same as for a plaintext row. A reader that
// meets a sealed value without the content keys (SetContentKeys) fails
// with contentcrypt.ErrKeysNotOpen; it never skips the row or shows a
// field empty. Errors name the table, column and row or location of the
// value, never its content. Search, snippets of a query and conversations
// by tags are in content_search.go, legal holds in content_holds.go (#50).

// rowContent is the content of a message row a reader read: nil for a
// plaintext row (crypt_version 0), whose columns the reader shows as
// they are; for a sealed row its opened sealed_meta.
func (s *Store) rowContent(version int16, store int64, sha string, sealed []byte) (*messageContent, error) {
	if version == 0 {
		return nil, nil
	}
	sha = strings.TrimRight(sha, " ")
	if sealed == nil {
		return nil, fmt.Errorf("message %s in store %d: sealed row without sealed_meta", sha, store)
	}
	c, err := openMessageContent(s.contentKeys.Load(), store, sha, sealed)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// subjectFrom is the subject and From of a row as a reader shows them.
func (s *Store) subjectFrom(version int16, store int64, sha string, sealed []byte, subject, from *string) (string, string, error) {
	c, err := s.rowContent(version, store, sha, sealed)
	if err != nil {
		return "", "", err
	}
	if c != nil {
		return c.Subject, c.From, nil
	}
	return deref(subject), deref(from), nil
}

// envelopeOf is the content of an envelope a reader read: nil for a
// plaintext envelope; for a sealed one its opened record.
func (s *Store) envelopeOf(version int16, location int64, sealed []byte) (*envelopeContent, error) {
	if version == 0 {
		return nil, nil
	}
	b, err := contentcrypt.EnvelopeBinding("sealed", location)
	if err != nil {
		return nil, err
	}
	if sealed == nil {
		return nil, fmt.Errorf("%s: sealed envelope without its value", b)
	}
	plain, err := s.contentKeys.Load().Open(b, sealed)
	if err != nil {
		return nil, err
	}
	c, err := decodeEnvelopeContent(plain)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", b, err)
	}
	return &c, nil
}

// messageIDTags returns the tags of ids under every open content key: a
// sealed row is found by the tag of its Message-ID (fill matching). Without
// open content keys no tag can be computed; that is an error if the
// account's rows may be sealed (its content encryption is not off), so a
// matcher never misses a sealed row it cannot see. state reads that state.
func (s *Store) messageIDTags(ctx context.Context, ids []string, state func(context.Context) (string, error)) ([]string, error) {
	keys := s.contentKeys.Load()
	kids := keys.IDs()
	if len(kids) == 0 {
		st, err := state(ctx)
		if err != nil {
			return nil, err
		}
		if st != ContentOff {
			return nil, fmt.Errorf("matching Message-IDs in an account whose content encryption is %s: %w", st, contentcrypt.ErrKeysNotOpen)
		}
		return []string{}, nil
	}
	tags := make([]string, 0, len(ids)*len(kids))
	for _, id := range kids {
		x, err := keys.Indexer(id)
		if err != nil {
			return nil, err
		}
		for _, m := range ids {
			tags = append(tags, x.Tag(m))
		}
	}
	return tags, nil
}

// orZero is *p, or the zero value for nil: the crypt_version of an
// envelope or row read through an outer join.
func orZero[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// accountState reads the content encryption state of an account.
func accountState(q *db.Queries, account int64) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		st, err := q.AccountContentEncryption(ctx, account)
		if err != nil {
			return "", fmt.Errorf("content encryption of account %d: %w", account, err)
		}
		return st, nil
	}
}
