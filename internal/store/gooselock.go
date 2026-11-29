package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3/lock"
)

// GooseLockHolder is the session that holds goose's lock while Migrate or
// MigrateDown waits for it.
type GooseLockHolder struct {
	// PID is the holder's backend process ID, 0 if the lock was released
	// before it could be looked up.
	PID int64
	// State is the holder's state in pg_stat_activity ("active", "idle",
	// ...), empty if this role may not see it (a session of another role).
	State string
	// ActiveFor is how long the holder's current statement has run; it is
	// set only when State is "active".
	ActiveFor time.Duration
}

// gooseLocker is goose's session lock (lock.DefaultLockID, a single bigint
// advisory lock) on the connection that runs the migrations, the same lock
// as goose's own Postgres session locker, so it excludes older binaries
// too. Unlike goose's, which retries silently for 5 minutes and then fails,
// it calls onWait once with the holder and then waits without a time limit;
// cancelling the context (Ctrl-C) ends the wait.
//
// Usually the holder is a statement of an earlier migrate that was killed:
// the server runs it to its end, or until it notices that the client is
// gone (see ForMigrations), and holds the lock until then. The command
// lock (LockMigrations) does not cover this, because PostgreSQL released
// it at once with the killed command's own connection.
//
// Known limit: statements of a killed migrate outside goose's lock (the
// index rebuild, the audit log partitions, the password upgrade) are not
// waited for. Once the command lock is free, a new command can run next to
// such a statement; ForMigrations shortens that window to about 10 s.
type gooseLocker struct {
	onWait func(GooseLockHolder)
}

var _ lock.SessionLocker = gooseLocker{}

// gooseLockHolderQuery finds the session that holds the advisory lock $1
// (a single bigint key: classid holds its upper and objid its lower 32
// bits, objsubid is 1) in the current database. state and query_start are
// NULL for a session of another role (and query is "<insufficient
// privilege>", which is never read). It is a variable for a test only.
var gooseLockHolderQuery = `SELECT l.pid, a.state,
		EXTRACT(epoch FROM clock_timestamp() - a.query_start)::float8
	FROM pg_locks l LEFT JOIN pg_stat_activity a ON a.pid = l.pid
	WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
	  AND l.classid::bigint = $1::bigint >> 32 AND l.objid::bigint = $1::bigint & 4294967295
	  AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
	LIMIT 1`

// SessionLock takes goose's lock on conn. If another session holds it, it
// calls onWait with that session and waits for the lock. The lookup of the
// holder only feeds the message: if it fails, onWait gets an empty holder
// and the wait goes on, unless ctx has ended.
//
// On an error it closes the connection instead of giving it back to the
// pool: the lock may have been taken before the error, and a cancelled
// wait must not leave a backend queued for the lock after the command
// exits (closeAndWaitCleanup, #255). If ctx ended before a query was sent,
// the error may be a bare driver.ErrBadConn without ctx's error (see
// discardConn); withMigrations adds ctx's error for the caller. A conn
// that database/sql has given up is not closed here and may still hold
// goose's lock; withMigrations frees it (closeMigrationPool, #269).
func (l gooseLocker) SessionLock(ctx context.Context, conn *sql.Conn) error {
	var ok bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", lock.DefaultLockID).Scan(&ok); err != nil {
		discardConn(context.WithoutCancel(ctx), conn)
		return fmt.Errorf("take goose's migration lock: %w", err)
	}
	if ok {
		return nil
	}
	if l.onWait != nil {
		h, err := gooseLockHolder(ctx, conn)
		if err != nil && ctx.Err() != nil {
			// Cancelled (Ctrl-C): end here, with the cleanup of a
			// cancelled query.
			discardConn(context.WithoutCancel(ctx), conn)
			return fmt.Errorf("look up the holder of goose's migration lock: %w", err)
		}
		if err != nil {
			h = GooseLockHolder{} // wait anyway, without the holder's details
		}
		l.onWait(h)
	}
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lock.DefaultLockID); err != nil {
		discardConn(context.WithoutCancel(ctx), conn)
		return fmt.Errorf("wait for goose's migration lock: %w", err)
	}
	return nil
}

// SessionUnlock releases goose's lock on conn. If that fails, it closes
// the connection, which releases the lock, instead of giving it back to
// the pool with the lock. When database/sql has already given conn up,
// the close does nothing and the connection may be back in goose's pool
// with the lock; withMigrations frees it when it closes that pool
// (closeMigrationPool, #269).
//
// Every definitive "connection gone" signal yields the same result:
// nil (#602). A conn that database/sql has given up needs no unlock —
// its session is gone, and the server releases the lock with it; a conn
// that lives on in goose's pool is freed by withMigrations — and which
// signal sees the give-up first (the probe, the unlock query failing
// with sql.ErrConnDone, or a confirmed-gone panic) is a scheduler
// detail. Everything uncertain keeps the error above: other query
// errors close the conn (discardConn) and are reported. So a cancelled
// migrate (Ctrl-C) ends with the context's error, not a panic and not
// an unlock complaint (#602).
func (gooseLocker) SessionUnlock(ctx context.Context, conn *sql.Conn) error {
	ok, gone, err := unlockGooseSession(ctx, conn)
	switch {
	case gone:
		return nil
	case err == nil && !ok:
		err = errors.New("the lock was not held")
	}
	if err != nil {
		discardConn(context.WithoutCancel(ctx), conn)
		return fmt.Errorf("release goose's migration lock: %w", err)
	}
	return nil
}

// unlockGooseSession probes conn and runs goose's unlock query. ok is
// pg_advisory_unlock's result, gone reports a definitive signal that
// database/sql gave conn up (#602): the probe's Raw answered
// sql.ErrConnDone, or the query did, or a caught panic was confirmed
// gone (recoveredConnGone). Which one fires first is a scheduler
// detail; all of them mean there is nothing to unlock: the session dies
// with the connection, and withMigrations frees goose's pool anyway
// (closeMigrationPool).
//
// The probe is a plain Raw under this function's recover, not the
// guarded connGivenUp: when the probe itself passes through the
// grabConn window, its panic must reach the recover, which then
// confirms and suppresses it — a guard here would swallow the panic and
// the unlock would report an error for a conn that is gone (the plan
// review of revision 1 caught that). The window exists because the
// rollback of a cancelled migration's transaction closes the *sql.Conn
// on database/sql's own goroutine (Tx.awaitDone, started by BeginTx,
// closes it through the release it got from grabConn), concurrent with
// this call; grabConn checks done before it locks closemu and returns
// dc inside, so the give-up can fall in between and grabConn hands out
// a nil driver connection, on which database/sql panics (Go 1.27
// sql.go, queryDC).
//
// A caught panic is that state only when the follow-up probe confirms
// the give-up (recoveredConnGone); anything else — a panic that is not
// a runtime error, or a runtime error of database/sql or the driver on
// a conn that is still valid — is re-raised, so the unlock hides no
// bug.
func unlockGooseSession(ctx context.Context, conn *sql.Conn) (ok, gone bool, err error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if !recoveredConnGone(r, conn) {
			panic(r)
		}
		ok, gone, err = false, true, nil
	}()
	if errors.Is(conn.Raw(func(any) error { return nil }), sql.ErrConnDone) {
		return false, true, nil
	}
	err = conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock($1)", lock.DefaultLockID).Scan(&ok)
	if errors.Is(err, sql.ErrConnDone) {
		// The give-up landed after the probe, under the query: the
		// same gone signal.
		return false, true, nil
	}
	return ok, false, err
}

// recoveredConnGone reports whether the panic r, caught in
// unlockGooseSession, is the closed-conn state of #602: it must be a
// runtime error, and the give-up must really have completed — the
// follow-up probe must confirm it (connGivenUp). In the interleaving
// that panics, close has completed before the nil dereference, so the
// probe reports ErrConnDone by then.
func recoveredConnGone(r any, conn *sql.Conn) bool {
	if _, isRuntime := r.(runtime.Error); !isRuntime {
		return false
	}
	return connGivenUp(conn)
}

// connGivenUp reports whether database/sql has given conn up: Raw with
// a no-op callback returns sql.ErrConnDone for such a conn (see
// discardConn). It is reserved for the confirmation in
// recoveredConnGone — the initial probe in unlockGooseSession must not
// use it: this guard would swallow the probe's own window panic, and
// the unlock would report an error for a conn that is gone (the plan
// review of revision 1 caught that). The guard exists because the
// confirmation's Raw can itself pass through the grabConn window; a
// panic during the confirmation counts as not given up, so the caller
// re-raises the panic it is deciding about.
func connGivenUp(conn *sql.Conn) (givenUp bool) {
	defer func() {
		if recover() != nil {
			givenUp = false
		}
	}()
	return errors.Is(conn.Raw(func(any) error { return nil }), sql.ErrConnDone)
}

// gooseLockHolder looks up the session that holds goose's lock.
func gooseLockHolder(ctx context.Context, conn *sql.Conn) (GooseLockHolder, error) {
	var (
		h      GooseLockHolder
		state  sql.NullString
		active sql.NullFloat64
	)
	err := conn.QueryRowContext(ctx, gooseLockHolderQuery, lock.DefaultLockID).Scan(&h.PID, &state, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return GooseLockHolder{}, nil // released meanwhile
	}
	if err != nil {
		return GooseLockHolder{}, err
	}
	h.State = state.String
	if h.State == "active" && active.Valid {
		h.ActiveFor = time.Duration(active.Float64 * float64(time.Second))
	}
	return h, nil
}

// discardConn closes the pool connection behind conn and waits until pgx
// has finished closing it (closeAndWaitCleanup). The pool drops a closed
// connection when goose gives it back.
//
// It does nothing when database/sql has already given conn up itself
// (Raw then returns sql.ErrConnDone). The stdlib driver returns a bare
// driver.ErrBadConn, and database/sql then gives the conn up, in two
// cases:
//
//   - The pgx connection is already closed (for example after a cancelled
//     query). Such a connection holds no lock any more once the server
//     sees it closed, pgx has already started its own close (cancel
//     request included) in the background, and the pool's destructor
//     waits for that cleanup when the store is closed.
//   - ctx ended after pgx started the query but before it sent it (#268):
//     pgconn's context-already-done error is safe to retry, and the
//     driver turns it into driver.ErrBadConn. This reaches SessionLock's
//     try-lock, holder lookup and wait. Nothing was sent, so no backend
//     waits for the lock, and on these paths this session does not hold
//     goose's lock. The pgx connection stays open and goes back to the
//     pool (OpenDBFromPool's close is a release). On SessionUnlock's path,
//     or on a query of goose after SessionLock, it may still hold goose's
//     lock. That pool is goose's own (withMigrations), and its teardown
//     frees the lock (closeMigrationPool, #269).
func discardConn(ctx context.Context, conn *sql.Conn) {
	_ = conn.Raw(func(driverConn any) error {
		if c, ok := driverConn.(*stdlib.Conn); ok {
			closeAndWaitCleanup(ctx, c.Conn())
		}
		return nil
	})
}
