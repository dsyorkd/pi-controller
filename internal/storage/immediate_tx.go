package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"

	"gorm.io/gorm"
)

// immediatePool starts every write transaction with BEGIN IMMEDIATE.
//
// A transaction that reads first and writes later starts as a reader. If another
// writer commits in between, SQLite refuses the upgrade at once with
// SQLITE_BUSY (or SQLITE_BUSY_SNAPSHOT in WAL mode) and the busy timeout does not
// apply, so joins, token use and cluster creation failed whenever two of them
// overlapped. Taking the write lock at the start makes the second one wait its
// turn, and the busy timeout covers that wait.
//
// The SQLite driver has a _txlock option for this, but it ignores the option
// whenever _time_format is also given, and the timestamps need _time_format.
type immediatePool struct {
	*sql.DB
	// setRelaxed switches a connection to synchronous=NORMAL; tests replace it to
	// make the switch fail after it has taken effect.
	setRelaxed func(ctx context.Context, c *sql.Conn) error
}

func (p *immediatePool) relax(ctx context.Context, c *sql.Conn) error {
	if p.setRelaxed != nil {
		return p.setRelaxed(ctx, c)
	}
	_, err := c.ExecContext(ctx, pragmaNormal)
	return err
}

// BeginTx implements gorm.ConnPoolBeginner.
func (p *immediatePool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	if opts != nil && opts.ReadOnly {
		return p.DB.BeginTx(ctx, opts)
	}
	conn, err := p.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	relaxed := isRelaxed(ctx)
	if relaxed {
		if err := p.relax(ctx, conn); err != nil {
			// The switch may have taken effect before it reported an error, so the
			// connection is reset to FULL, or discarded, never just returned.
			p.release(conn, true)
			return nil, err
		}
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		p.release(conn, relaxed)
		return nil, err
	}
	return &immediateTx{conn: conn, relaxed: relaxed, pool: p}, nil
}

// ExecContext runs a statement outside a transaction. Relaxed ones (see Relaxed)
// run on a connection that is switched to synchronous=NORMAL for the statement.
func (p *immediatePool) ExecContext(ctx context.Context, q string, args ...interface{}) (sql.Result, error) {
	if !isRelaxed(ctx) {
		return p.DB.ExecContext(ctx, q, args...)
	}
	conn, err := p.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if err := p.relax(ctx, conn); err != nil {
		p.release(conn, true)
		return nil, err
	}
	res, err := conn.ExecContext(ctx, q, args...)
	p.release(conn, true)
	return res, err
}

// release returns conn to the pool. A relaxed connection goes back to the pool's
// default (synchronous=FULL) first; if that fails the connection is discarded, so
// a connection left on NORMAL can never serve a write that must reach the disk.
func (p *immediatePool) release(conn *sql.Conn, relaxed bool) {
	if relaxed {
		if _, err := conn.ExecContext(context.Background(), pragmaFull); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}
	_ = conn.Close()
}

// GetDBConn lets gorm hand out the underlying *sql.DB from db.DB().
func (p *immediatePool) GetDBConn() (*sql.DB, error) { return p.DB, nil }

// immediateTx is one open transaction, bound to one pooled connection.
//
// It does not embed *sql.Conn: that would expose BeginTx, and gorm would then try
// to start a transaction inside a transaction instead of a savepoint.
type immediateTx struct {
	conn    *sql.Conn
	relaxed bool
	pool    *immediatePool
}

func (t *immediateTx) PrepareContext(ctx context.Context, q string) (*sql.Stmt, error) {
	return t.conn.PrepareContext(ctx, q)
}

func (t *immediateTx) ExecContext(ctx context.Context, q string, args ...interface{}) (sql.Result, error) {
	return t.conn.ExecContext(ctx, q, args...)
}

func (t *immediateTx) QueryContext(ctx context.Context, q string, args ...interface{}) (*sql.Rows, error) {
	return t.conn.QueryContext(ctx, q, args...)
}

func (t *immediateTx) QueryRowContext(ctx context.Context, q string, args ...interface{}) *sql.Row {
	return t.conn.QueryRowContext(ctx, q, args...)
}

// Commit ends the transaction and returns the connection to the pool.
func (t *immediateTx) Commit() error { return t.finish("COMMIT") }

// Rollback abandons the transaction and returns the connection to the pool.
func (t *immediateTx) Rollback() error { return t.finish("ROLLBACK") }

func (t *immediateTx) finish(stmt string) error {
	// A cancelled request must not leave the transaction open, so the statement
	// runs on a context of its own.
	_, err := t.conn.ExecContext(context.Background(), stmt)
	t.pool.release(t.conn, t.relaxed)
	return err
}
