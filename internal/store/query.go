package store

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// sessions_query limits.
const (
	QueryTimeout = 5 * time.Second
	MaxQueryRows = 200
	// MaxQueryChars bounds the serialized size of a query result, frames
	// included.
	MaxQueryChars = 30_000
	// MaxCellChars cuts one SQL cell, counted in UTF-16 units. With
	// maxQueryColumns columns it keeps even the first row under both
	// MaxQueryChars and the token ceiling, so a result is never empty just
	// because its rows are wide.
	MaxCellChars    = 900
	maxQueryColumns = 20

	// maxQueryTokens is the token ceiling of the rows of a result; it leaves
	// the rest of [MaxResponseTokens] for the header and footer.
	maxQueryTokens = 20_000

	maxColumnNameChars = 60
	// rowOverhead is the "- " prefix and the line break of a rendered row.
	rowOverhead   = 3
	cellSeparator = " | "
)

// Cell is one SQL result value.
type Cell struct {
	// Text is the value as text: the string itself for TEXT, "NULL" for
	// NULL, a number's decimal form, or "[blob N bytes]" for a blob.
	Text string
	// Quoted is true for TEXT values, which are historical text and so are
	// framed when rendered. Numbers, NULL and blob placeholders are not.
	Quoted bool
	// Cut is the number of UTF-16 units dropped to fit [MaxCellChars].
	Cut int
}

// QueryResult is the answer to [Reader.Query].
type QueryResult struct {
	Columns []string
	Rows    [][]Cell
	// Truncated reports that the row or size cap stopped the result.
	Truncated bool
}

// Query runs one read-only SQL statement on the agent connection. The
// authorizer installed at open decides what is read-only; Query adds a
// deadline of [QueryTimeout], and stops at [MaxQueryRows] rows or
// [MaxQueryChars] serialized characters.
func (r *Reader) Query(ctx context.Context, sql string) (*QueryResult, error) {
	ctx, done, err := r.agent.begin(ctx, QueryTimeout)
	if err != nil {
		return nil, err
	}

	defer done()

	stmt, tail, err := r.agent.conn.Prepare(sql)
	if err != nil {
		return nil, interrupted(ctx, wrap("prepare", err))
	}

	// Comments and bare semicolons prepare to no statement at all.
	if stmt == nil {
		return nil, ErrEmptyQuery
	}

	defer closeStmt(stmt)

	if strings.Trim(tail, " \t\r\n;") != "" {
		return nil, ErrMultiStatement
	}

	if stmt.ColumnCount() > maxQueryColumns {
		return nil, ErrTooManyColumns
	}

	res, err := collect(stmt)
	if err != nil {
		return nil, interrupted(ctx, err)
	}

	return res, nil
}

// collect steps the statement to its end, or to the first cap.
func collect(stmt *sqlite3.Stmt) (*QueryResult, error) {
	res := new(QueryResult)

	res.Columns = make([]string, stmt.ColumnCount())
	for idx := range res.Columns {
		res.Columns[idx] = clean(stmt.ColumnName(idx), maxColumnNameChars)
	}

	var used tally

	limit := caps{units: MaxQueryChars, tokens: maxQueryTokens}

	for stmt.Step() {
		row, cost := readRow(stmt, len(res.Columns))

		next := used.plus(cost)
		if len(res.Rows) >= MaxQueryRows || !limit.allows(next) {
			res.Truncated = true

			break
		}

		used = next

		res.Rows = append(res.Rows, row)
	}

	return res, wrap("query", stmt.Err())
}

// readRow reads the current row and returns it with its serialized cost.
func readRow(stmt *sqlite3.Stmt, width int) ([]Cell, tally) {
	row := make([]Cell, width)
	cost := tally{units: rowOverhead, ascii: rowOverhead, wide: 0}

	for idx := range row {
		row[idx] = readCell(stmt, idx)
		cost = cost.plus(cellCost(row[idx]))
	}

	return row, cost
}

func readCell(stmt *sqlite3.Stmt, col int) Cell {
	var cell Cell

	switch stmt.ColumnType(col) {
	case sqlite3.TEXT:
		text := strings.ToValidUTF8(stmt.ColumnText(col), "\uFFFD")
		cell.Text = truncate(text, MaxCellChars)
		cell.Quoted = true
		cell.Cut = units(text) - units(cell.Text)
	case sqlite3.BLOB:
		cell.Text = "[blob " + strconv.Itoa(len(stmt.ColumnRawBlob(col))) + " bytes]"
	case sqlite3.NULL:
		cell.Text = "NULL"
	case sqlite3.INTEGER, sqlite3.FLOAT:
		cell.Text = stmt.ColumnText(col)
	}

	return cell
}

// cellCost is a cell's serialized size in the framed format: its text, the
// frame around a quoted value, a cut marker, and the separator.
func cellCost(cell Cell) tally {
	cost := measure(cell.Text)

	cost.ascii += len(cellSeparator)
	cost.units += len(cellSeparator)

	if cell.Quoted {
		cost.ascii += frameOverhead
		cost.units += frameOverhead
	}

	if cell.Cut > 0 {
		cost.add(cutMarker(cell.Cut))
	}

	return cost
}
