package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"runtime"
	"testing"
)

// TestRecoveredConnGoneDecisions (#602, revision 2) covers every arm of
// the recover decision directly, without the racy give-up that the
// unlock's tests cannot force deterministically: the decision suppresses
// a caught panic only when it is a runtime error AND the confirm probe
// reports that database/sql really gave the conn up (Raw answers
// sql.ErrConnDone). A non-runtime panic is re-raised even for a
// given-up conn, and a runtime error is re-raised for a conn that is
// still valid. This file is package store on purpose: it calls
// recoveredConnGone directly.
func TestRecoveredConnGoneDecisions(t *testing.T) {
	// A runtime error, captured the way the unlock's recover sees it.
	var caught any
	func() {
		defer func() { caught = recover() }()
		var i *int
		_ = *i
	}()
	if _, ok := caught.(runtime.Error); !ok {
		t.Fatalf("the probe panic is a %T, want a runtime error", caught)
	}

	newConn := func() *sql.Conn {
		t.Helper()
		db := sql.OpenDB(decisionFakeConnector{})
		t.Cleanup(func() { db.Close() })
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	givenUp := newConn()
	if err := givenUp.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	valid := newConn()
	defer valid.Close()

	cases := []struct {
		name     string
		r        any
		conn     *sql.Conn
		wantGone bool
	}{
		{name: "runtime error on a given-up conn", r: caught, conn: givenUp, wantGone: true},
		{name: "non-runtime panic on a given-up conn", r: "driver bug", conn: givenUp, wantGone: false},
		{name: "runtime error on a valid conn", r: caught, conn: valid, wantGone: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if gone := recoveredConnGone(c.r, c.conn); gone != c.wantGone {
				t.Errorf("recoveredConnGone(%T, conn) = %v, want %v", c.r, gone, c.wantGone)
			}
		})
	}
}

// decisionFakeDriver is the smallest driver whose conn stays valid: the
// decision test never runs a query on it.
type decisionFakeDriver struct{}

func (decisionFakeDriver) Open(string) (driver.Conn, error) { return &decisionFakeConn{}, nil }

type decisionFakeConnector struct{}

func (decisionFakeConnector) Connect(context.Context) (driver.Conn, error) {
	return &decisionFakeConn{}, nil
}
func (decisionFakeConnector) Driver() driver.Driver { return decisionFakeDriver{} }

type decisionFakeConn struct{}

func (c *decisionFakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unimplemented")
}
func (c *decisionFakeConn) Close() error              { return nil }
func (c *decisionFakeConn) Begin() (driver.Tx, error) { return nil, errors.New("unimplemented") }
