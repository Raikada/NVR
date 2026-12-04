package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
)

// The SQLite driver stops a running statement when the caller's context
// ends. When that happens just as a query hands back its first row, the
// driver drops the row cursor without closing it. SQLite then keeps the
// stop request standing for as long as that cursor lives, which is for
// as long as the connection does, and every later statement fails with
// "interrupted (9)". The store has one connection, so one request
// abandoned at the wrong moment broke the database until a restart.
//
// steadyConn keeps the driver from ever seeing a context that can end.
// A statement that has started runs to its end; database/sql still
// gives up waiting for the connection, closes rows and rolls back a
// transaction when the caller's context ends.

// steadyConnector opens connections of drv that are not interrupted.
type steadyConnector struct {
	drv driver.Driver
	dsn string
}

// openSteady opens the SQLite database named by dsn.
func openSteady(dsn string) (*sql.DB, error) {
	// sql.Open does not connect; it is only how the registered driver
	// is reached.
	probe, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	drv := probe.Driver()
	_ = probe.Close()
	return sql.OpenDB(steadyConnector{drv: drv, dsn: dsn}), nil
}

func (c steadyConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &steadyConn{Conn: conn}, nil
}

func (c steadyConnector) Driver() driver.Driver { return c.drv }

type steadyConn struct{ driver.Conn }

func (c *steadyConn) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(context.WithoutCancel(ctx))
	}
	return nil
}

func (c *steadyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		return b.BeginTx(context.WithoutCancel(ctx), opts)
	}
	return c.Conn.Begin() //nolint:staticcheck
}

func (c *steadyConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var (
		st  driver.Stmt
		err error
	)
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err = p.PrepareContext(context.WithoutCancel(ctx), query)
	} else {
		st, err = c.Conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &steadyStmt{Stmt: st}, nil
}

func (c *steadyConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *steadyConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return e.ExecContext(context.WithoutCancel(ctx), query, args)
}

func (c *steadyConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return q.QueryContext(context.WithoutCancel(ctx), query, args)
}

type steadyStmt struct{ driver.Stmt }

func (s *steadyStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e, ok := s.Stmt.(driver.StmtExecContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return e.ExecContext(context.WithoutCancel(ctx), args)
}

func (s *steadyStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q, ok := s.Stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return q.QueryContext(context.WithoutCancel(ctx), args)
}
