package store

import (
	"context"
	"fmt"

	"github.com/keepia/archive/internal/store/db"
)

// Attachment text per location (#539, part 2). A location shows its
// message's attachment text in search only when its attachment_text_ok is
// true (migration 00044), which holds when
//
//   - an extraction started after the location existed: the job
//     attachment_text reads the message's locations whose flag is false at
//     its start and sets it on them in the transaction that stores the
//     texts (SaveAttachmentTexts), or
//   - when the location was inserted, its customer group (that of the
//     account's owner; 0 for accounts without an owner) already had a
//     location of the message with the flag true, or the message has no
//     attachment.
//
// Nothing else sets it, and a move of a user or account to another group
// carries it with the location. Every save that inserts a location with
// the flag false queues the message's job in the same transaction, at
// PriorityNew and with RequeueIfRunning: a run that started before the
// location existed runs once more. The repair (RepairAttachmentText)
// queues the job for every location the invariant misses, such as those a
// process before 1.6.0 writes with the column's default false.

// attachmentText decides the flag of the locations one save inserts. It
// is built inside the save's transaction after lockAccountGroup, so the
// group cannot change until the commit.
type attachmentText struct {
	// stores names, per hash, the store of the copy the save writes to:
	// the account's store, or the store of a row it holds (#35).
	stores map[string]int64
	// known holds, for the hashes whose message row existed before the
	// save, whether a new location may show the text at once.
	known map[string]bool
	// queued holds the hashes whose job this save queued.
	queued map[string]bool
}

// newAttachmentText probes the batch's copies: one primary key lookup per
// copy for whether its row exists and has an attachment, and, for those
// that have one, one fenced probe of the group's own folders
// (GroupAttachmentTextOK). The probe never looks up a hash over the whole
// archive, so its cost does not depend on other groups. Copies new to
// their store need no probe.
func newAttachmentText(ctx context.Context, q *db.Queries, g accountGroup, keys []MessageKey) (*attachmentText, error) {
	a := &attachmentText{stores: map[string]int64{}, known: map[string]bool{}, queued: map[string]bool{}}
	if len(keys) == 0 {
		return a, nil
	}
	for _, k := range keys {
		a.stores[k.SHA256] = k.Store
	}
	stores, shas := splitKeys(keys)
	rows, err := q.MessagesWithAttachment(ctx, db.MessagesWithAttachmentParams{Shas: shas, Stores: stores})
	if err != nil {
		return nil, fmt.Errorf("messages with attachment: %w", err)
	}
	var probe []MessageKey
	for _, r := range rows {
		a.known[r.Sha256] = !r.HasAttachment
		if r.HasAttachment {
			probe = append(probe, MessageKey{Store: a.stores[r.Sha256], SHA256: r.Sha256})
		}
	}
	if len(probe) == 0 {
		return a, nil
	}
	ps, ph := splitKeys(probe)
	ok, err := q.GroupAttachmentTextOK(ctx, db.GroupAttachmentTextOKParams{Shas: ph, Stores: ps, GroupID: g.key()})
	if err != nil {
		return nil, fmt.Errorf("group attachment text: %w", err)
	}
	for _, sha := range ok {
		a.known[sha] = true
	}
	return a, nil
}

// flag returns the flag of a new location of m, whose insert returned
// inserted. A message whose row existed before the save takes the probe's
// answer. One that this save inserted shows its text at once only without
// an attachment. One inserted meanwhile by another writer (inserted 0 and
// unknown) is decided conservatively: false.
func (a *attachmentText) flag(m *MessageMeta, inserted int64) bool {
	if ok, found := a.known[m.SHA256]; found {
		return ok
	}
	return inserted == 1 && !m.HasAttachment
}

// inserted queues, in the save's transaction, the job of a message whose
// location the save inserted with the flag false, once per message: at
// PriorityNew, and with RequeueIfRunning, so that a run that started
// before the location existed runs once more.
func (a *attachmentText) inserted(ctx context.Context, q *db.Queries, sha string, ok bool) error {
	if ok || a.queued[sha] {
		return nil
	}
	a.queued[sha] = true
	j := attachmentTextJob(MessageKey{Store: a.stores[sha], SHA256: sha}, PriorityNew)
	j.RequeueIfRunning = true
	_, err := enqueueJobs(ctx, q, []NewJob{j}, false)
	return err
}

// queueCopies queues the job of the messages whose copies a save inserted
// with the flag false (ConvertLegacyFillBatch decides it in SQL).
func queueCopies(ctx context.Context, q *db.Queries, keys []MessageKey) error {
	if len(keys) == 0 {
		return nil
	}
	jobs := make([]NewJob, len(keys))
	for i, k := range keys {
		jobs[i] = attachmentTextJob(k, PriorityNew)
		jobs[i].RequeueIfRunning = true
	}
	_, err := enqueueJobs(ctx, q, jobs, false)
	return err
}
