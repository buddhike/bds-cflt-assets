package history

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"
)

// hangDriver is a database whose queries never answer until their context ends: a table stuck behind a lock
// or a connection that died without telling anyone.
type hangDriver struct{}

func (hangDriver) Connect(context.Context) (driver.Conn, error) { return hangConn{}, nil }
func (hangDriver) Driver() driver.Driver                        { return nil }

type hangConn struct{}

func (hangConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (hangConn) Close() error                        { return nil }
func (hangConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }
func (hangConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// CountRows runs three queries at the end of a load, which the caller's context alone would let hang for
// as long as it lives: each has the statement limit, as a batch does.
func TestCountRowsGivesEachQueryAStatementTimeout(t *testing.T) {
	old := StatementTimeout
	StatementTimeout = 40 * time.Millisecond
	t.Cleanup(func() { StatementTimeout = old })
	db := sql.OpenDB(hangDriver{})
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithCancel(context.Background()) // no deadline of its own; the watchdog ends a hang
	defer cancel()
	done := make(chan error, 1)
	began := time.Now()
	go func() { _, err := NewMySQL(db).CountRows(ctx, 10, 10, 10); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("CountRows against a database that does not answer: %v, want a deadline", err)
		}
		if took := time.Since(began); took > 2*time.Second {
			t.Fatalf("CountRows took %v with a statement limit of 40ms", took)
		}
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("CountRows hung: its queries have no limit of their own")
	}
}
