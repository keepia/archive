package storetest

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/store"
)

// Waiting leaves the customer groups as an upgrade from 1.8.0 does (#35,
// part 2): every group with accounts waits for its deduplication choice,
// with a group store that its accounts, and those that enter it later,
// write into; every group without accounts is off and open. It rolls
// 00048_store_per_account back (after IntoLegacyStore) and applies it
// again. Call it before messages are saved: their files stay where they
// are.
func Waiting(t testing.TB, st *store.Store, dbURL string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	err = IntoLegacyStore(ctx, conn)
	_ = conn.Close(ctx)
	if err != nil {
		t.Fatal(err)
	}
	DownStoreSplit(t, st)
	if m, err := st.MigrateDown(ctx); err != nil || !strings.Contains(m, "00048_store_per_account") {
		t.Fatalf("down: %q %v", m, err)
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}

// DownStoreSplit rolls back 00049_store_split (#35, part 3), the
// migration above 00048_store_per_account.
func DownStoreSplit(t testing.TB, st *store.Store) {
	t.Helper()
	if m, err := st.MigrateDown(context.Background()); err != nil || !strings.Contains(m, "00049_store_split") {
		t.Fatalf("down: %q %v", m, err)
	}
}
