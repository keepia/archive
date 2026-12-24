package web

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pklnx/archivum/internal/store"
	"github.com/pklnx/archivum/internal/testwait"
)

// TestHousekeepingPrunesOfflineChanges: the hourly housekeeping deletes
// the entries of the offline change log older than 70 days and keeps
// younger ones. Counter-proof: leave PruneOfflineChanges out of housekeep.
func TestHousekeepingPrunesOfflineChanges(t *testing.T) {
	f := newOAuthFlowFixture(t)
	f.exec(`INSERT INTO offline_changes (kind, account_id, location_id, at)
		VALUES (1, 1, 1, now() - interval '71 days'), (1, 1, 2, now() - interval '69 days')`)
	ctx, cancel := context.WithTimeout(f.ctx, testwait.Limit(t))
	defer cancel()
	conn, err := pgx.Connect(ctx, f.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(f.ctx) }()
	// Until every transaction the server had open has ended: other tests
	// share it, and an open one holds the entries back.
	for ended := false; !ended; {
		if err := conn.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot()) > max(xid) FROM offline_changes`).Scan(&ended); err != nil {
			t.Fatal(err)
		}
	}
	f.server.housekeep(ctx)
	var left string
	if err := conn.QueryRow(ctx, `SELECT coalesce(string_agg(location_id::text, ','), '') FROM offline_changes WHERE location_id < 3 AND account_id = 1`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != "2" {
		t.Fatalf("entries left of locations %q, want 2", left)
	}
}

// TestHousekeepingFeedStalled: the hourly housekeeping warns while an open
// transaction holds back a change of more than 15 minutes, with the time
// alone, and not once it has ended. Counter-proofs: leave the check out of
// housekeep; warn whatever the time.
func TestHousekeepingFeedStalled(t *testing.T) {
	w := newOfflineWorld(t)
	fo := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	ctx := context.Background()
	// pass is the log of a housekeeping while a change of that age waits.
	pass := func(age string) string {
		c, err := pgx.Connect(ctx, w.dbURL)
		w.must(err)
		defer func() { _ = c.Close(ctx) }()
		tx, err := c.Begin(ctx)
		w.must(err)
		_, err = tx.Exec(ctx, `SELECT pg_current_xact_id()`)
		w.must(err)
		w.save(fo, 1)
		w.sql(`UPDATE offline_changes SET at = now() - $1::text::interval`, age)
		before := len(w.logs.String())
		w.server.housekeep(ctx)
		line := w.logs.String()[before:]
		w.must(tx.Rollback(ctx))
		w.settled()
		return line
	}
	const text = "offline copies is held back"
	if s := pass("2 hours"); strings.Count(s, text) != 1 || !strings.Contains(s, "waiting=2h0m") {
		t.Errorf("a feed held back for 2 hours: %s", s)
	}
	if s := pass("1 minute"); strings.Contains(s, text) {
		t.Errorf("a feed held back for a minute: %s", s)
	}
	w.sql(`UPDATE offline_changes SET at = now() - interval '2 hours'`)
	w.settled()
	before := len(w.logs.String())
	w.server.housekeep(ctx)
	if s := w.logs.String()[before:]; strings.Contains(s, text) {
		t.Errorf("no open transaction: %s", s)
	}
}

// TestHousekeepingSweepsAnnotations: the hourly housekeeping deletes tags
// and notes on messages that their user no longer sees, keeps the others,
// and logs the number alone. Counter-proof: leave SweepAnnotations out of
// housekeep.
func TestHousekeepingSweepsAnnotations(t *testing.T) {
	w := newOfflineWorld(t)
	ctx := context.Background()
	fo := w.folder(w.imapAccount("mail", w.alice).ID, "INBOX")
	gone := w.save(fo, 1)
	w.save(fo, 2)
	var shas []string
	for n := range 2 {
		sha := fmt.Sprintf("0f%062x", n+1)
		shas = append(shas, sha)
		_, err := w.st.ChangeAnnotations(ctx, w.alice.ID, []store.AnnotationChange{{SHA256: sha, AddTags: []string{"secret"}}})
		w.must(err)
	}
	w.server.housekeep(ctx)
	if log := w.logs.String(); strings.Contains(log, "tags and notes") {
		t.Errorf("nothing to delete, and the log has it:\n%s", log)
	}
	w.sql(`DELETE FROM message_locations WHERE id = $1`, gone)
	w.server.housekeep(ctx)
	var left string
	w.must(w.c.QueryRow(ctx, `SELECT string_agg(sha256, ',') FROM message_annotations`).Scan(&left))
	if left != shas[1] {
		t.Errorf("entries left on %q, want %q", left, shas[1])
	}
	log := w.logs.String()
	if !strings.Contains(log, `"deleted tags and notes on messages their users no longer see" count=1`) || strings.Contains(log, shas[0]) || strings.Contains(log, "secret") {
		t.Errorf("the log:\n%s", log)
	}
}
