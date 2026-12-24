package archive

import (
	"context"
	"errors"
	"fmt"

	"github.com/pklnx/archivum/internal/blobcrypt"
	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
)

// ContentKeyError refuses a start: a content key (#22) does not unwrap
// with the keyring the archive key opened. It names the key's id and the
// data key it is wrapped under, never a key.
type ContentKeyError struct {
	ID  uint16
	Err error
}

func (e *ContentKeyError) Error() string {
	return fmt.Sprintf("content key %d cannot be opened: %v; the sealed content of encrypted accounts cannot be read without it", e.ID, e.Err)
}

func (e *ContentKeyError) Unwrap() error { return e.Err }

// errKeyringNotOpen: content keys exist, but no keyring is open.
var errKeyringNotOpen = errors.New("no keyring is open (encryption at rest is off, or no archive key is configured)")

// OpenContentKeys unwraps every content key that is not retired with the
// data keys of ring, the keyring the archive key opened. Without content
// keys it returns an empty set, also without a keyring. A key that does
// not unwrap fails with a *ContentKeyError.
func OpenContentKeys(ctx context.Context, st *store.Store, ring *blobcrypt.Keyring) (*contentcrypt.Keys, error) {
	live, err := st.LiveContentKeys(ctx)
	if err != nil {
		return nil, err
	}
	keys := contentcrypt.NewKeys()
	for _, k := range live {
		ck, err := unwrapContentKey(ring, k)
		if err != nil {
			return nil, &ContentKeyError{ID: k.ID, Err: err}
		}
		err = keys.Add(k.ID, ck)
		clear(ck)
		if err != nil {
			return nil, &ContentKeyError{ID: k.ID, Err: err}
		}
	}
	return keys, nil
}

// unwrapContentKey unwraps k with the data key of ring it names.
func unwrapContentKey(ring *blobcrypt.Keyring, k store.ContentKey) ([]byte, error) {
	if ring == nil || !ring.Opened() {
		return nil, errKeyringNotOpen
	}
	dk, ok := ring.DataKey(k.DataKeyID)
	if !ok {
		return nil, fmt.Errorf("it is wrapped under data key %08x, which the keyring does not hold", k.DataKeyID)
	}
	defer clear(dk)
	return contentcrypt.UnwrapKey(dk, contentcrypt.Wrap{ArchiveID: ring.ArchiveID(), ContentKeyID: k.ID, DataKeyID: k.DataKeyID}, k.Wrapped)
}

// EnsureContentKey returns the id of the current content key, creating
// one wrapped under ring's current data key when none is live. Switching
// an account on (part 3) needs it, and so needs encryption at rest.
func EnsureContentKey(ctx context.Context, st *store.Store, ring *blobcrypt.Keyring) (uint16, error) {
	if ring == nil || !ring.Opened() {
		return 0, errKeyringNotOpen
	}
	id, _, err := st.EnsureContentKey(ctx, contentKeyWrap(ring))
	return id, err
}

// contentKeyWrap creates a content key and wraps it under the keyring's
// current data key.
func contentKeyWrap(ring *blobcrypt.Keyring) store.ContentKeyWrap {
	return func(id uint16) (store.WrappedContentKey, error) {
		dkID, dk, err := ring.Current()
		if err != nil {
			return store.WrappedContentKey{}, err
		}
		defer clear(dk)
		ck, err := contentcrypt.NewContentKey()
		if err != nil {
			return store.WrappedContentKey{}, err
		}
		wrapped, err := contentcrypt.WrapKey(dk, contentcrypt.Wrap{ArchiveID: ring.ArchiveID(), ContentKeyID: id, DataKeyID: dkID}, ck)
		if err != nil {
			clear(ck)
			return store.WrappedContentKey{}, err
		}
		return store.WrappedContentKey{DataKeyID: dkID, Wrapped: wrapped, Key: ck}, nil // the store clears the key
	}
}

// SwitchContentEncryption switches an account's content encryption on or
// off (store.SwitchContentEncryption). Switching on creates the first
// content key, wrapped with the opened keyring, when none is live. It
// needs encryption at rest on (store.AtRestNotOnError), which the store
// reads in the switch's transaction: a keyring that opens is not enough,
// as the keyring file stays after `encryption disable`.
func SwitchContentEncryption(ctx context.Context, st *store.Store, ring *blobcrypt.Keyring, accountID int64, on bool) (store.ContentSwitch, error) {
	var wrap store.ContentKeyWrap
	if on && ring != nil && ring.Opened() {
		wrap = contentKeyWrap(ring)
	}
	return st.SwitchContentEncryption(ctx, accountID, on, wrap)
}

// rekeyContentKeys is the content keys' part of `encryption rekey`
// (store.RekeyContentKeys), before the old data keys are deleted: a new
// content key under ring's current data key, users' own tags and notes
// sealed under it, the reseal of the encrypted accounts queued, every other live key wrapped under the current data
// key, and the old keys no row names retired. A key that does not unwrap
// stops it with a *ContentKeyError, before anything is deleted.
func rekeyContentKeys(ctx context.Context, st *store.Store, ring *blobcrypt.Keyring) (store.ContentKeysRekeyed, error) {
	curID, cur, err := ring.Current()
	if err != nil {
		return store.ContentKeysRekeyed{}, err
	}
	defer clear(cur)
	return st.RekeyContentKeys(ctx, curID, contentKeyWrap(ring), func(k store.ContentKey) (store.WrappedContentKey, bool, error) {
		ck, err := unwrapContentKey(ring, k)
		if k.DataKeyID == curID {
			return store.WrappedContentKey{Key: ck}, false, nil
		}
		if err != nil {
			return store.WrappedContentKey{}, false, &ContentKeyError{ID: k.ID, Err: err}
		}
		wrapped, err := contentcrypt.WrapKey(cur, contentcrypt.Wrap{ArchiveID: ring.ArchiveID(), ContentKeyID: k.ID, DataKeyID: curID}, ck)
		return store.WrappedContentKey{DataKeyID: curID, Wrapped: wrapped, Key: ck}, err == nil, err
	})
}

// ContentKeyWrapFor returns the function that creates a content key
// wrapped under ring's current data key, for the web server's switch on
// and group default (#22, part 3b); nil without an opened keyring, so
// that creating the first key is refused (store.ErrNoContentKey).
func ContentKeyWrapFor(ring *blobcrypt.Keyring) store.ContentKeyWrap {
	if ring == nil || !ring.Opened() {
		return nil
	}
	return contentKeyWrap(ring)
}
