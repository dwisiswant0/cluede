package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func queryFixture(t *testing.T) *store.Reader {
	t.Helper()

	wtr, path := openWriter(t, "q.db")

	titled := sess(sessionS, projectP)
	titled.Title = "a title"
	seed(t, wtr, titled,
		ev(sessionS, uuidU1, kindReply, "the walrus sat on the quay", 1),
		ev(sessionS, uuidU2, kindPrompt, "and the carpenter", 2))

	return openReader(t, path, "", projectP)
}

func allowedSQL() []string {
	return []string{
		`SELECT snippet(events_fts, 0, '[', ']', '…', 8), bm25(events_fts) FROM events_fts
WHERE events_fts MATCH 'walrus' ORDER BY bm25(events_fts)`,
		`SELECT e.uuid FROM events_fts JOIN events e ON e.id = events_fts.rowid WHERE events_fts MATCH 'carpenter'`,
		`PRAGMA data_version`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<5) SELECT sum(x) FROM c`,
		`SELECT current_project()`,
		`SELECT count(*) FROM events WHERE current_project() = '/p'`,
		`SELECT value FROM meta WHERE key = 'schema'`,
		`SELECT name FROM sqlite_schema WHERE type = 'table'`,
		`EXPLAIN SELECT 1`,
	}
}

func deniedSQL() []string {
	return []string{
		`ATTACH 'file:/tmp/x.db' AS x`,
		`ATTACH DATABASE ':memory:' AS m`,
		`DETACH iso`,
		`DETACH DATABASE main`,
		`PRAGMA data_version=5`,
		`PRAGMA data_version(5)`,
		`PRAGMA journal_mode`,
		`PRAGMA query_only=0`,
		`PRAGMA writable_schema=1`,
		`PRAGMA table_info(events)`,
		`PRAGMA secure_delete`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`INSERT INTO events(session_id, seq, part, uuid, block, text) VALUES('x', 0, 0, 'u', 0, 'x')`,
		`UPDATE events SET text='x'`,
		`UPDATE sessions SET title='x'`,
		`DELETE FROM events`,
		`DELETE FROM sessions`,
		`CREATE TABLE t(a)`,
		`CREATE TEMP TABLE t(a)`,
		`CREATE VIEW v AS SELECT 1`,
		`CREATE TRIGGER g AFTER INSERT ON events BEGIN SELECT 1; END`,
		`DROP TABLE events`,
		`ALTER TABLE events ADD COLUMN z`,
		`CREATE VIRTUAL TABLE v USING fts5(a)`,
		`INSERT INTO events_fts(events_fts) VALUES('rebuild')`,
		`INSERT INTO events_fts(events_fts, rank) VALUES('secure-delete', 0)`,
		`REINDEX`,
		`ANALYZE`,
		`BEGIN`,
		`SAVEPOINT s`,
		`VACUUM`,
		`VACUUM INTO '/tmp/cluede-store-test-vacuum.db'`,
		`SELECT load_extension('/tmp/x.so')`,
		`SELECT load_extension('/tmp/x.so', 'entry')`,
		`SELECT * FROM pragma_table_info('events')`,
		`SELECT * FROM pragma_database_list`,
		`SELECT * FROM files`,
		`SELECT count(*) FROM files`,
		`SELECT * FROM session_cwds`,
		`SELECT count(*) FROM main.session_cwds`,
	}
}

// TestAuthorizerAllowsReads and TestAuthorizerDenials are the sessions_query
// sandbox: MATCH, bm25 and snippet must work, and every statement the agent
// might try to change or escape the database must fail.
func TestAuthorizerAllowsReads(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	for _, sql := range allowedSQL() {
		_, err := rdr.Query(bg(), sql)
		if err != nil {
			t.Errorf("denied but must work: %s: %v", sql, err)
		}
	}
}

func TestAuthorizerDenials(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	for _, sql := range deniedSQL() {
		_, err := rdr.Query(bg(), sql)
		if err == nil {
			t.Errorf("NOT DENIED: %s", sql)
		}
	}

	_, err := rdr.Query(bg(), `SELECT 1; SELECT 2`)
	if !errors.Is(err, store.ErrMultiStatement) {
		t.Errorf("two statements: err = %v", err)
	}

	_, err = rdr.Query(bg(), `  `)
	if !errors.Is(err, store.ErrEmptyQuery) {
		t.Errorf("empty: err = %v", err)
	}

	// The data is untouched and the connection still works.
	if res := query(t, rdr, `SELECT count(*) FROM events`); res.Rows[0][0].Text != "2" {
		t.Errorf("after denials: %+v", res)
	}
}

// TestAuthorizerDenialsWithIsolatedFile repeats the key denials with a file
// attached, because the attach itself must not make DETACH, ATTACH or writes
// to the attached schema possible.
func TestAuthorizerDenialsWithIsolatedFile(t *testing.T) {
	t.Parallel()

	mainPath, isoPath := isoFixture(t)
	rdr := openReader(t, mainPath, isoPath, projectISO)

	for _, sql := range []string{
		`ATTACH 'file:/tmp/other.db' AS other`,
		`DETACH iso`,
		`DETACH DATABASE iso`,
		`INSERT INTO iso.events(session_id, seq, part, uuid, block, text) VALUES('x', 0, 0, 'u', 0, 'x')`,
		`DELETE FROM iso.events`,
		`SELECT * FROM iso.files`,
		`SELECT * FROM iso.session_cwds`,
	} {
		_, err := rdr.Query(bg(), sql)
		if err == nil {
			t.Errorf("NOT DENIED: %s", sql)
		}
	}

	res := query(t, rdr, `SELECT count(*) FROM iso.events_fts WHERE events_fts MATCH 'secret'`)
	if res.Rows[0][0].Text != "1" {
		t.Errorf("MATCH on iso.events_fts: %+v", res)
	}
}

// TestDataVersionAllowanceIsRequired shows that the PRAGMA data_version
// exception is load-bearing: without it MATCH fails under the authorizer.
func TestDataVersionAllowanceIsRequired(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	err := rdr.DenyAllPragmas()
	if err != nil {
		t.Fatal(err)
	}

	_, err = rdr.Query(bg(), `SELECT count(*) FROM events_fts WHERE events_fts MATCH 'walrus'`)
	if err == nil {
		t.Error("MATCH worked with every PRAGMA denied; the data_version allowance isn't needed")
	}
}

const runaway = `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c`

func TestQueryTimeoutIsNotSticky(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)
	start := time.Now()

	_, err := rdr.Query(bg(), runaway)
	if !errors.Is(err, store.ErrQueryTimeout) {
		t.Fatalf("err = %v, want ErrQueryTimeout", err)
	}

	elapsed := time.Since(start)
	if elapsed < store.QueryTimeout-time.Second || elapsed > store.QueryTimeout+3*time.Second {
		t.Errorf("stopped after %v, want about %v", elapsed, store.QueryTimeout)
	}

	// A fresh deadline is installed per call, and the stale one is gone.
	for range 2 {
		if res := query(t, rdr, `SELECT 1`); res.Rows[0][0].Text != "1" {
			t.Fatalf("next query: %+v", res)
		}
	}

	// The other operations aren't left with the dead context either.
	_, err = rdr.List(bg(), listDefault())
	if err != nil {
		t.Errorf("list after timeout: %v", err)
	}
}

func TestQueryHonorsCallerCancellation(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	ctx, cancel := context.WithCancel(bg())
	time.AfterFunc(100*time.Millisecond, cancel)

	_, err := rdr.Query(ctx, runaway)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestQueryRowCap(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	res := query(t, rdr, `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 1000) SELECT x FROM c`)
	if len(res.Rows) != store.MaxQueryRows || !res.Truncated {
		t.Errorf("rows=%d truncated=%v", len(res.Rows), res.Truncated)
	}

	res = query(t, rdr, `SELECT 1 UNION ALL SELECT 2`)
	if len(res.Rows) != 2 || res.Truncated {
		t.Errorf("small result: rows=%d truncated=%v", len(res.Rows), res.Truncated)
	}
}

// TestQueryWorstCaseSerializedSize feeds the widest, fullest rows the limits
// allow and requires the rendered response to stay under the caps.
func TestQueryWorstCaseSerializedSize(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	const wideCell = 5000

	cols := make([]string, store.MaxQueryColumns)
	for idx := range cols {
		cols[idx] = fmt.Sprintf("replace(hex(zeroblob(%d)), '00', 'é') AS c%d", wideCell, idx)
	}

	res := query(t, rdr, `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 300) SELECT `+
		strings.Join(cols, ", ")+` FROM c`)
	if len(res.Rows) == 0 || !res.Truncated {
		t.Fatalf("rows=%d truncated=%v; want some rows and truncation", len(res.Rows), res.Truncated)
	}

	if got := res.Rows[0][0].Cut; got != wideCell-store.MaxCellChars {
		t.Errorf("cut = %d", got)
	}

	for _, format := range []store.Format{store.Framed, store.Plain} {
		var meta store.Meta

		out := res.Render(format, meta)
		if got := len([]rune(out)); got > store.MaxQueryChars+2000 {
			t.Errorf("format %d: query response is %d chars, want about %d at most", format, got, store.MaxQueryChars)
		}
	}

	// One column more than the limit is rejected.
	_, err := rdr.Query(bg(), `SELECT `+strings.TrimSuffix(strings.Repeat("1,", store.MaxQueryColumns+1), ","))
	if err == nil {
		t.Error("column limit not enforced")
	}
}

func TestQueryCellKinds(t *testing.T) {
	t.Parallel()

	res := query(t, queryFixture(t), `SELECT 'txt', 7, 1.5, NULL, x'0102', 'NULL'`)

	cell := func(text string, quoted bool) store.Cell {
		var out store.Cell

		out.Text, out.Quoted = text, quoted

		return out
	}

	want := []store.Cell{
		cell("txt", true), cell("7", false), cell("1.5", false), cell("NULL", false), cell("[blob 2 bytes]", false),
		cell("NULL", true),
	}

	for idx, got := range res.Rows[0] {
		if got != want[idx] {
			t.Errorf("cell %d = %+v, want %+v", idx, got, want[idx])
		}
	}
}

func TestLimitsEnforced(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	limited := map[string]string{
		"LIMIT_LENGTH":              `SELECT length(zeroblob(2000000))`,
		"LIMIT_COMPOUND_SELECT":     `SELECT 1 ` + strings.Repeat(`UNION SELECT 1 `, 12),
		"LIMIT_EXPR_DEPTH":          `SELECT 1` + strings.Repeat("+1", 80),
		"LIMIT_FUNCTION_ARG":        `SELECT max(1,2,3,4,5,6,7,8,9,10)`,
		"LIMIT_SQL_LENGTH":          `SELECT '` + strings.Repeat("x", 120_000) + `'`,
		"LIMIT_LIKE_PATTERN_LENGTH": `SELECT 'a' LIKE '` + strings.Repeat("a", 200) + `'`,
	}

	for name, sql := range limited {
		_, err := rdr.Query(bg(), sql)
		if err == nil {
			t.Errorf("%s: not enforced", name)
		}
	}

	on, err := rdr.Defensive()
	if err != nil || !on {
		t.Errorf("DEFENSIVE = %v, %v", on, err)
	}
}

func TestMetaOnReader(t *testing.T) {
	t.Parallel()

	value, found, err := queryFixture(t).Meta(store.MetaSchema)
	if err != nil || !found || value != store.Version {
		t.Errorf("Meta = %q, %v, %v", value, found, err)
	}
}

func TestListOnReader(t *testing.T) {
	t.Parallel()

	rdr := queryFixture(t)

	list, err := rdr.List(bg(), listDefault())
	if err != nil || len(list.Sessions) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}

	row := list.Sessions[0]
	if row.ID != sessionS || row.NEvents != 2 || row.NPrompts != 1 || row.FirstPrompt != "and the carpenter" ||
		row.Title != "a title" {
		t.Errorf("row = %+v", row)
	}
}
