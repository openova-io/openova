package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/lib/pq"

	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

// line is the connection to the database, which breaks at the next commit as
// breaks says: after the database has committed, or before.
type line struct {
	driver.Connector
	breaks  string
	started bool // the database answers as another server from now on
}

func (l *line) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := l.Connector.Connect(ctx)
	return &lineConn{c, l}, err
}

type lineConn struct {
	driver.Conn
	line *line
}

func (c *lineConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
	return &lineTx{tx, c.line}, err
}

func (c *lineConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c *lineConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.line.started {
		query = strings.Replace(query, "pg_postmaster_start_time()::text", "'later'", 1)
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

type lineTx struct {
	driver.Tx
	line *line
}

func (tx *lineTx) Commit() error {
	how := tx.line.breaks
	tx.line.breaks = ""
	switch how {
	case "after the commit":
		return errors.Join(tx.Tx.Commit(), io.ErrUnexpectedEOF)
	case "before the commit":
		return errors.Join(tx.Rollback(), io.ErrUnexpectedEOF)
	case "and the database starts again":
		tx.line.started = true
		return errors.Join(tx.Tx.Commit(), io.ErrUnexpectedEOF)
	}
	return tx.Tx.Commit()
}

// The answer to a commit is lost. The change is neither written twice nor told
// as done when it is not.
func TestACommitWithoutAnAnswer(t *testing.T) {
	for _, breaks := range []string{"after the commit", "before the commit", "and the database starts again"} {
		t.Run(breaks, func(t *testing.T) {
			address := storetest.Database(t)
			connector, err := pq.NewConnector(address)
			must(t, err)
			l := &line{Connector: connector}
			db := sql.OpenDB(l)
			t.Cleanup(func() { _ = db.Close() })
			s := store.NewTables(db)
			must(t, s.CreateSchema(t.Context()))
			o := organization(t, s, "active")

			l.breaks = breaks
			tries := 0
			_, err = s.Change(t.Context(), o.ID, store.Change{
				Edit: func(o *store.Tenant) error { o.Apps = append(o.Apps, "app-1"); return nil },
				Announce: func(ctx context.Context, out store.Events, o *store.Tenant) error {
					tries++
					return event(ctx, out, "tenant.app_install_requested", o)
				},
			})
			want := 1
			switch breaks {
			case "before the commit":
				want = 2
				must(t, err)
			case "after the commit":
				must(t, err)
			default:
				if !errors.Is(err, store.ErrAnotherChange) || errors.Is(err, store.ErrStillChanging) {
					t.Errorf("the change answered %v, want that nobody knows", err)
				}
			}
			expect(t, "the attempts", tries, want)
			got, err := s.GetTenant(t.Context(), o.ID)
			must(t, err)
			expect(t, "the applications", got.Apps, []string{"app-1"})
			expect(t, "the events", column(t, db, `SELECT count(*) FROM event_outbox`), []string{"1"})
		})
	}
}
