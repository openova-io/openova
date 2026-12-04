package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"
)

// pingConn is a connection whose Ping answers err.
type pingConn struct{ err error }

func (pingConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (pingConn) Close() error                        { return nil }
func (pingConn) Begin() (driver.Tx, error)           { return nil, errors.New("not used") }
func (c pingConn) Ping(context.Context) error        { return c.err }

// countingConnector opens pingConns and counts them.
type countingConnector struct {
	opens int
	err   error // of Connect
	ping  error // of every connection's Ping
}

func (c *countingConnector) Connect(context.Context) (driver.Conn, error) {
	c.opens++
	if c.err != nil {
		return nil, c.err
	}
	return pingConn{err: c.ping}, nil
}

func (c *countingConnector) Driver() driver.Driver { return nil }

// TestOpenDBOpensThroughTheConnector: the pool opens its connections with
// the connector it is given (the engine's OpenBao database role, SEC-300)
// and pings one; a refused connection or ping fails OpenDB.
func TestOpenDBOpensThroughTheConnector(t *testing.T) {
	c := &countingConnector{}
	db, err := OpenDB(context.Background(), c, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if c.opens != 1 {
		t.Errorf("%d connections opened, want 1", c.opens)
	}
	refused := errors.New("password authentication failed")
	if _, err := OpenDB(context.Background(), &countingConnector{err: refused}, time.Minute); !errors.Is(err, refused) {
		t.Errorf("a refused connection: %v", err)
	}
	down := errors.New("the database system is starting up")
	if _, err := OpenDB(context.Background(), &countingConnector{ping: down}, time.Minute); !errors.Is(err, down) {
		t.Errorf("a refused ping: %v", err)
	}
}
