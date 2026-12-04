package store

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/ncruces/go-sqlite3" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// errBindType reports a statement argument of a type bind doesn't handle.
var errBindType = errors.New("store: unsupported bind argument type")

// wrap adds the operation to an error from the SQLite driver. It keeps the
// chain intact, so errors.Is(err, sqlite3.INTERRUPT) and friends still work.
func wrap(op string, err error) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("store: %s: %w", op, err)
}

// fileURI builds a SQLite URI filename, escaping characters such as ? and #
// that a plain path may contain.
func fileURI(path, rawQuery string) string {
	var uri url.URL

	uri.Scheme = "file"
	uri.Path = path
	uri.RawQuery = rawQuery

	return uri.String()
}

// bind binds args to stmt's parameters in order. It accepts nil (NULL),
// string, int and int64, which is all the store's own statements use.
func bind(stmt *sqlite3.Stmt, args ...any) error {
	for idx, arg := range args {
		var err error

		switch val := arg.(type) {
		case nil:
			err = stmt.BindNull(idx + 1)
		case string:
			err = stmt.BindText(idx+1, val)
		case int:
			err = stmt.BindInt(idx+1, val)
		case int64:
			err = stmt.BindInt64(idx+1, val)
		default:
			return fmt.Errorf("%w: %T", errBindType, arg)
		}

		if err != nil {
			return wrap("bind", err)
		}
	}

	return nil
}

// prepare compiles sql and binds args.
func prepare(conn *sqlite3.Conn, sql string, args ...any) (*sqlite3.Stmt, error) {
	stmt, _, err := conn.Prepare(sql)
	if err != nil {
		return nil, wrap("prepare", err)
	}

	err = bind(stmt, args...)
	if err != nil {
		closeStmt(stmt)

		return nil, err
	}

	return stmt, nil
}

// closeStmt closes a statement that was only read from; there is nothing
// useful to do with a close error.
func closeStmt(stmt *sqlite3.Stmt) { _ = stmt.Close() }

// cursor reads the columns of the current row left to right, so a scan reads
// like the SELECT list and no column index has to be counted.
type cursor struct {
	stmt *sqlite3.Stmt
	idx  int
}

func (cur *cursor) take() int {
	col := cur.idx
	cur.idx++

	return col
}

func (cur *cursor) text() string   { return cur.stmt.ColumnText(cur.take()) }
func (cur *cursor) integer() int   { return cur.stmt.ColumnInt(cur.take()) }
func (cur *cursor) wide() int64    { return cur.stmt.ColumnInt64(cur.take()) }
func (cur *cursor) float() float64 { return cur.stmt.ColumnFloat(cur.take()) }

// eachRow runs a query and calls visit for every row until it returns false.
func eachRow(conn *sqlite3.Conn, sql string, visit func(*cursor) bool, args ...any) error {
	stmt, err := prepare(conn, sql, args...)
	if err != nil {
		return err
	}

	defer closeStmt(stmt)

	for stmt.Step() {
		if !visit(&cursor{stmt: stmt, idx: 0}) {
			return nil
		}
	}

	return wrap("step", stmt.Err())
}

// queryRow runs a query expected to return at most one row and passes it to
// scan. It reports whether a row was found.
func queryRow(conn *sqlite3.Conn, sql string, scan func(*cursor), args ...any) (bool, error) {
	found := false

	err := eachRow(conn, sql, func(cur *cursor) bool {
		scan(cur)

		found = true

		return false
	}, args...)

	return found, err
}

// execStmt runs one statement that returns no rows.
func execStmt(conn *sqlite3.Conn, sql string, args ...any) error {
	stmt, err := prepare(conn, sql, args...)
	if err != nil {
		return err
	}

	defer closeStmt(stmt)

	return wrap("exec", stmt.Exec())
}

// inSavepoint runs fn in a savepoint: a transaction when none is open, a
// nested rollback point inside one. It is released when fn returns nil and
// rolled back otherwise.
func inSavepoint(conn *sqlite3.Conn, fn func() error) error {
	point := conn.Savepoint()
	err := fn()
	point.Release(&err)

	return err
}
