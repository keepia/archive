package store

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/pklnx/archivum/internal/contentcrypt"
)

// Loading the content keys again (#22, part 3a). A serve or worker opens
// the live content keys at its start (archive.OpenAtRest). The first
// switch on of an account creates the first key in another process
// (./archivum account encrypt), and a running process must then seal and open
// with it without a restart: the store loads the keys again, through the
// loader OpenAtRest set, when it needs a key it does not have.

// ContentKeyLoader opens the live content keys again (archive.OpenContentKeys
// with the opened keyring).
type ContentKeyLoader func(ctx context.Context) (*contentcrypt.Keys, error)

// contentReloadTimeout bounds a load: it runs inside a reader or writer
// that has no context of its own at that point.
const contentReloadTimeout = 30 * time.Second

// contentReloadPause is the least time between two loads for the same
// missing key: a value under a key that is gone for good (verify reports
// it) does not make every reader query the keys.
const contentReloadPause = time.Second

type contentReload struct {
	mu     sync.Mutex
	loader ContentKeyLoader
	// tried is when a load for a missing key id last ran (0: any key).
	tried map[uint16]time.Time
}

// SetContentKeyLoader sets how the store opens the content keys again
// when it needs one it does not have; nil turns that off.
func (s *Store) SetContentKeyLoader(l ContentKeyLoader) {
	s.keyReload.mu.Lock()
	defer s.keyReload.mu.Unlock()
	s.keyReload.loader = l
	s.keyReload.tried = nil
}

// ReloadContentKeys opens the live content keys again with the loader
// and makes them the store's. Without a loader it does nothing.
func (s *Store) ReloadContentKeys(ctx context.Context) error {
	s.keyReload.mu.Lock()
	defer s.keyReload.mu.Unlock()
	return s.reloadLocked(ctx)
}

func (s *Store) reloadLocked(ctx context.Context) error {
	if s.keyReload.loader == nil {
		return nil
	}
	k, err := s.keyReload.loader(ctx)
	if err != nil {
		return err
	}
	s.contentKeys.Store(k)
	return nil
}

// keysWith returns the open content keys, loaded again first when they
// lack key id (0: when there is none at all). A failed load leaves the
// keys as they were; the caller then fails as without the key.
func (s *Store) keysWith(id uint16) *contentcrypt.Keys {
	if hasKey(s.contentKeys.Load(), id) {
		return s.contentKeys.Load()
	}
	s.keyReload.mu.Lock()
	defer s.keyReload.mu.Unlock()
	if hasKey(s.contentKeys.Load(), id) || s.keyReload.loader == nil {
		return s.contentKeys.Load()
	}
	if t, ok := s.keyReload.tried[id]; ok && time.Since(t) < contentReloadPause {
		return s.contentKeys.Load()
	}
	if s.keyReload.tried == nil {
		s.keyReload.tried = map[uint16]time.Time{}
	}
	s.keyReload.tried[id] = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), contentReloadTimeout)
	defer cancel()
	_ = s.reloadLocked(ctx)
	return s.contentKeys.Load()
}

// keysFor returns the open content keys for opening a sealed value: with
// the key it was sealed under, if it can be loaded.
func (s *Store) keysFor(sealed []byte) *contentcrypt.Keys {
	id, err := contentcrypt.KeyID(sealed)
	if err != nil {
		return s.contentKeys.Load()
	}
	return s.keysWith(id)
}

func hasKey(k *contentcrypt.Keys, id uint16) bool {
	ids := k.IDs()
	if id == 0 {
		return len(ids) > 0
	}
	return slices.Contains(ids, id)
}
