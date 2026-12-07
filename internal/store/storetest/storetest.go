// Package storetest provides a throwaway PostgreSQL database for tests.
package storetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/keepia/archive/internal/store"
)

// EnvURL names the variable holding a PostgreSQL URL with CREATEDB rights.
const EnvURL = "TEST_DATABASE_URL"

// New creates a fresh, migrated database that is dropped when the test ends.
// The test is skipped if TEST_DATABASE_URL is not set.
func New(t *testing.T) *store.Store {
	t.Helper()
	st, _ := NewWithURL(t)
	return st
}

// NewWithURL is like New and also returns the database URL, for tests that
// need to set up state the store API cannot create.
func NewWithURL(t *testing.T) (*store.Store, string) {
	t.Helper()
	dbURL := NewUnmigrated(t)
	ctx := context.Background()
	st, err := store.Open(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	// Registered after the drop, so it runs before it.
	t.Cleanup(st.Close)
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st, dbURL
}

// NewUnmigrated creates a fresh, empty database without the schema and
// returns its URL. It is dropped when the test ends, after every cleanup
// registered later (stores opened on it close first). The test is skipped
// if TEST_DATABASE_URL is not set.
func NewUnmigrated(t *testing.T) string {
	t.Helper()
	base := os.Getenv(EnvURL)
	if base == "" {
		t.Skip(EnvURL + " not set; skipping database test")
	}
	ctx := context.Background()

	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	name := "mailarchive_test_" + hex.EncodeToString(suffix)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})

	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// SimulateAlpineDatabase makes the test database at dbURL look like one
// created by the postgres:18-alpine image (musl), which records no collation
// version, while the server (glibc) reports one. It needs a superuser and a
// server that reports a collation version for the database; the test is
// skipped otherwise.
func SimulateAlpineDatabase(t *testing.T, dbURL string) {
	t.Helper()
	ctx := context.Background()
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	name := u.Path[1:]
	admin, err := pgx.Connect(ctx, os.Getenv(EnvURL))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = admin.Close(ctx) }()
	var super bool
	if err := admin.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil {
		t.Fatal(err)
	}
	if !super {
		t.Skip("the test role is no superuser: cannot clear datcollversion")
	}
	var provider string
	var actual *string
	if err := admin.QueryRow(ctx, `SELECT datlocprovider::text, pg_database_collation_actual_version(oid) FROM pg_database WHERE datname = $1`, name).
		Scan(&provider, &actual); err != nil {
		t.Fatal(err)
	}
	if provider != "c" || actual == nil {
		t.Skipf("the test database uses locale provider %q and reports no collation version; the test needs a glibc locale such as en_US.UTF-8", provider)
	}
	if _, err := admin.Exec(ctx, `UPDATE pg_database SET datcollversion = NULL WHERE datname = $1`, name); err != nil {
		t.Fatalf("clear datcollversion: %v", err)
	}
}

// WithMaxConns returns dbURL with a pool of at most n connections, for
// tests of how the store copes with a small pool.
func WithMaxConns(t *testing.T, dbURL string, n int) string {
	t.Helper()
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("pool_max_conns", strconv.Itoa(n))
	u.RawQuery = q.Encode()
	return u.String()
}

// WithApplicationName returns dbURL with the connections' application_name
// set to name, so that a test can find them in pg_stat_activity.
func WithApplicationName(t *testing.T, dbURL, name string) string {
	t.Helper()
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("application_name", name)
	u.RawQuery = q.Encode()
	return u.String()
}

// OtherDatabaseSession opens a session with application_name app in a
// throwaway database of its own, not the test's, and closes it when the test
// ends. A test that terminates backends by application_name on the shared
// server uses it to show that it spares sessions of other databases:
// Ping fails once the session was terminated.
func OtherDatabaseSession(t *testing.T, app string) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	// Not WithApplicationName: its query string turns a space of the name
	// into a plus sign.
	cfg, err := pgx.ParseConfig(NewUnmigrated(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["application_name"] = app
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	return conn
}

// Viewer returns the accounts userID may read (store.ViewerScope), for
// reads in tests.
func Viewer(t testing.TB, st *store.Store, userID int64) store.Scope {
	t.Helper()
	sc, err := st.ViewerScope(context.Background(), userID)
	if err != nil {
		t.Fatalf("viewer scope of user %d: %v", userID, err)
	}
	return sc
}

// OwnAccount is Viewer narrowed to the user's own account of this name.
func OwnAccount(t testing.TB, st *store.Store, userID int64, name string) store.Scope {
	t.Helper()
	return Viewer(t, st, userID).OwnAccount(name)
}

// ShiftGrant moves an auditor grant's validity window by d (#393), for
// tests of expired and future grants: activity is computed in SQL with
// now(). The trigger that keeps a grant's start fixed is off for the
// update only.
func ShiftGrant(t testing.TB, dbURL string, grantID int64, d time.Duration) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`ALTER TABLE auditor_grants DISABLE TRIGGER auditor_grants_same_group`, nil},
		{`UPDATE auditor_grants SET starts_at = starts_at + $2::interval, ends_at = ends_at + $2::interval WHERE id = $1`,
			[]any{grantID, fmt.Sprintf("%d microseconds", d.Microseconds())}},
		{`ALTER TABLE auditor_grants ENABLE TRIGGER auditor_grants_same_group`, nil},
	} {
		if _, err := tx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("shift grant %d: %v", grantID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
