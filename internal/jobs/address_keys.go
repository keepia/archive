package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/pklnx/archivum/internal/store"
)

// addressKeyFiller is the part of the store the backfill of envelope
// address keys uses (store.Store; tests use it directly).
type addressKeyFiller interface {
	CountEnvelopesWithoutAddressKeys(ctx context.Context) (int64, error)
	FillEnvelopeAddressKeys(ctx context.Context, after int64, limit int) (store.AddressKeysBatchResult, error)
}

// AddressKeyKinds is the job kind of the envelope address keys
// (pklnx/archivum#128, part 1): store.JobEnvelopeAddressKeys, queued by
// migration 00058.
func AddressKeyKinds(st *store.Store, log *slog.Logger) []Kind {
	if log == nil {
		log = slog.Default()
	}
	b := &addressKeyBackfill{store: st, log: log, batch: store.AddressKeysBatch}
	return []Kind{{Name: store.JobEnvelopeAddressKeys, MaxAttempts: store.AddressKeysMaxAttempts, Handler: b.run}}
}

// addressKeyBackfill gives the envelopes written before 00058 their
// keys, a batch at a time, with its cursor in the job's payload
// (store.AddressKeysCursor). At its first run it counts the envelopes
// without keys once; each batch lowers that estimate by what it passed.
// A sealed envelope that does not open is skipped, counted in the cursor
// and logged by its location; while the content keys are not open the
// batch fails and the job retries from the same cursor.
type addressKeyBackfill struct {
	store addressKeyFiller
	log   *slog.Logger
	batch int
}

func (b *addressKeyBackfill) run(ctx context.Context, j Job) error {
	var cur store.AddressKeysCursor
	if len(j.Payload) > 0 {
		if err := json.Unmarshal(j.Payload, &cur); err != nil {
			// A cursor this version cannot read: start again; envelopes
			// with keys are passed over.
			b.log.Warn("address keys: unreadable cursor; starting again", "job", j.ID, "err", err)
			cur = store.AddressKeysCursor{}
		}
	}
	if cur.Left == nil {
		n, err := b.store.CountEnvelopesWithoutAddressKeys(ctx)
		if err != nil {
			return err
		}
		cur.Left = &n
		b.log.Info("address keys: envelopes without keys, filled in the background", "envelopes", n)
	}
	res, err := b.store.FillEnvelopeAddressKeys(ctx, cur.After, b.batch)
	if err != nil {
		return err
	}
	for _, loc := range res.Skipped {
		// The location only: never content.
		b.log.Warn("address keys: sealed envelope does not open; skipped (see verify)", "location", loc)
	}
	if res.Done {
		b.log.Info("address keys: done", "skipped", cur.Skipped)
		return nil
	}
	left := max(*cur.Left-res.Seen, 0)
	cur.After, cur.Left, cur.Skipped = res.Next, &left, cur.Skipped+int64(len(res.Skipped))
	payload, err := json.Marshal(cur)
	if err != nil {
		return fmt.Errorf("address keys cursor: %w", err)
	}
	return Continue(payload)
}
