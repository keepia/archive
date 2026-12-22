package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/contentcrypt"
	"github.com/pklnx/archivum/internal/store"
)

// fakeFiller hands out the batches of a backfill and counts the counts.
type fakeFiller struct {
	left    int64
	counts  int
	batches []store.AddressKeysBatchResult
	afters  []int64
	err     error
}

func (f *fakeFiller) CountEnvelopesWithoutAddressKeys(context.Context) (int64, error) {
	f.counts++
	return f.left, nil
}

func (f *fakeFiller) FillEnvelopeAddressKeys(_ context.Context, after int64, _ int) (store.AddressKeysBatchResult, error) {
	f.afters = append(f.afters, after)
	if f.err != nil {
		return store.AddressKeysBatchResult{Next: after}, f.err
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	return b, nil
}

// TestAddressKeyBackfillHandler (pklnx/archivum#128, part 1): the first
// run counts once; each batch continues with its cursor, the estimate
// lowered by what the batch passed (never below 0) and the skipped
// envelopes added, which are logged by location only; a batch that finds
// nothing ends the job; an error (content keys not open) is retried with
// the payload unchanged; an unreadable cursor starts again. Counter-
// proofs: lower left by Written instead of Seen: fails at "left"; count
// on every run (drop the nil check): fails at "counted once".
func TestAddressKeyBackfillHandler(t *testing.T) {
	var logs bytes.Buffer
	f := &fakeFiller{left: 5, batches: []store.AddressKeysBatchResult{
		{Next: 40, Seen: 3, Written: 1, Skipped: []int64{17}},
		{Next: 90, Seen: 4, Written: 4},
		{Done: true, Next: 90},
	}}
	b := &addressKeyBackfill{store: f, log: slog.New(slog.NewTextHandler(&logs, nil)), batch: 3}
	ctx := context.Background()
	payload := func(err error) store.AddressKeysCursor {
		t.Helper()
		var c *continueError
		if !errors.As(err, &c) {
			t.Fatalf("not continued: %v", err)
		}
		var cur store.AddressKeysCursor
		if err := json.Unmarshal(c.payload, &cur); err != nil || cur.Left == nil {
			t.Fatalf("payload %s: %v", c.payload, err)
		}
		return cur
	}
	cur := payload(b.run(ctx, Job{Payload: json.RawMessage(`{}`)}))
	if cur.After != 40 || *cur.Left != 2 || cur.Skipped != 1 {
		t.Errorf("left after the first batch: %+v (left %d)", cur, *cur.Left)
	}
	if !strings.Contains(logs.String(), `msg="address keys: sealed envelope does not open; skipped (see verify)" location=17`) {
		t.Errorf("log: %s", logs.String())
	}
	p, _ := json.Marshal(cur)
	cur = payload(b.run(ctx, Job{Payload: p}))
	if cur.After != 90 || *cur.Left != 0 || cur.Skipped != 1 {
		t.Errorf("left after the second batch: %+v (left %d)", cur, *cur.Left)
	}
	p, _ = json.Marshal(cur)
	if err := b.run(ctx, Job{Payload: p}); err != nil {
		t.Errorf("done: %v", err)
	}
	if f.counts != 1 || len(f.afters) != 3 || f.afters[1] != 40 || f.afters[2] != 90 {
		t.Errorf("counted once: %d counts, afters %v", f.counts, f.afters)
	}

	f.err = contentcrypt.ErrKeysNotOpen
	if err := b.run(ctx, Job{Payload: p}); !errors.Is(err, contentcrypt.ErrKeysNotOpen) {
		t.Errorf("keys not open: %v", err)
	}
	f.err = nil
	f.batches = []store.AddressKeysBatchResult{{Done: true}}
	f.afters = nil
	if err := b.run(ctx, Job{Payload: json.RawMessage(`{"after": "x"}`)}); err != nil || f.counts != 2 || f.afters[0] != 0 {
		t.Errorf("unreadable cursor: %v, %d counts, afters %v", err, f.counts, f.afters)
	}
}
