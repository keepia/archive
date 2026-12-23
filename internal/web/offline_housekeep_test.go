package web

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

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
