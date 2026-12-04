package archive

import (
	"context"
	"errors"
	"log/slog"

	"github.com/keepia/archive/internal/blobstore"
	"github.com/keepia/archive/internal/store"
)

// ErrReindexRunning is returned by Reindex while another reindex runs.
var ErrReindexRunning = errors.New("reindex already running")

// reindexBatch is the number of messages per transaction. A variable for
// tests.
var reindexBatch = 200

// Reindex extracts the index data (body text, recipients, attachments,
// links between replies) of messages stored by an older version, so search
// and conversations find them. It walks the table once in batches and
// returns how many messages it updated. It is safe to interrupt and rerun,
// and to run while syncs store new messages.
func Reindex(ctx context.Context, st *store.Store, blobs *blobstore.Store, log *slog.Logger) (int, error) {
	unlock, ok, err := st.TryLockReindex(ctx)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrReindexRunning
	}
	defer unlock()

	total, after := 0, store.MessageKey{}
	for {
		pending, err := st.ListUnindexed(ctx, after, reindexBatch)
		if err != nil {
			return total, err
		}
		if len(pending) == 0 {
			return total, nil
		}
		batch := make([]store.Indexed, 0, len(pending))
		for _, m := range pending {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			h, idx, err := extract(blobs, m.Key())
			if err != nil {
				// Keep going: mark it as indexed with empty values so a
				// missing or unreadable file does not block the rest forever.
				log.Warn("cannot read message for indexing", "sha256", m.SHA256, "store", m.Store, "err", err)
			}
			batch = append(batch, store.Indexed{SHA256: m.SHA256, Store: m.Store, IndexData: indexData(h, idx)})
		}
		n, err := st.SetIndexData(ctx, batch)
		if err != nil {
			return total, err
		}
		total += n
		after = pending[len(pending)-1].Key()
		log.Info("reindex progress", "indexed", total)
	}
}
