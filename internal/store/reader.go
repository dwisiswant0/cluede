package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// Errors returned by the reader.
var (
	// ErrNotFound reports a session or uuid that the reader can't see. A
	// session in an isolated compartment the reader didn't attach looks
	// exactly like a session that doesn't exist.
	ErrNotFound = errors.New("store: not found")
	// ErrEmptyQuery reports an empty search query or SQL statement.
	ErrEmptyQuery = errors.New("store: empty query")
	// ErrBadQuery reports a search query that FTS5 rejects even after each
	// term was quoted.
	ErrBadQuery = errors.New("store: invalid search query")
	// ErrQueryTimeout reports a query that ran past its deadline.
	ErrQueryTimeout = errors.New("store: query timed out")
	// ErrMultiStatement reports SQL with more than one statement.
	ErrMultiStatement = errors.New("store: exactly one SQL statement is allowed")
	// ErrTooManyColumns reports SQL whose result has more columns than the
	// reader will return.
	ErrTooManyColumns = errors.New("store: too many result columns")
	// ErrClosed reports use of a closed reader.
	ErrClosed = errors.New("store: reader is closed")
)

const (
	readerBusyTimeout = 5 * time.Second
	// opTimeout bounds list, search and read. Query has its own, shorter one.
	opTimeout = 10 * time.Second

	mainSchema = "main"
	isoSchema  = "iso"
)

// link is one connection with its own lock and closed flag.
type link struct {
	mu     sync.Mutex
	conn   *sqlite3.Conn
	closed bool
}

// hold locks the connection, or reports [ErrClosed]. The returned function
// unlocks it.
func (l *link) hold() (func(), error) {
	l.mu.Lock()

	if l.closed {
		l.mu.Unlock()

		return nil, ErrClosed
	}

	return l.mu.Unlock, nil
}

// begin locks the connection and installs a fresh deadline on it. The
// returned function removes the deadline and unlocks. Interrupts are sticky:
// once a context is installed it keeps interrupting every later statement on
// the connection, so each call installs its own context and every exit resets
// to context.Background().
func (l *link) begin(ctx context.Context, timeout time.Duration) (context.Context, func(), error) {
	unlock, err := l.hold()
	if err != nil {
		return ctx, nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	l.conn.SetInterrupt(ctx)

	return ctx, func() {
		l.conn.SetInterrupt(context.Background())
		cancel()
		unlock()
	}, nil
}

// shut closes the connection once.
func (l *link) shut() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return nil
	}

	l.closed = true

	return wrap("close", l.conn.Close())
}

// Reader is a read-only view of an index for one caller context: the
// caller's current project and, when that project is isolated, its isolated
// index file. It is safe for concurrent use.
//
// It holds two connections. read serves list, search, read and meta with
// fixed statements and no agent limits, so any stored value can be read.
// agent serves only [Reader.Query]: it runs the agent's SQL under lowered
// limits, so a statement that runs to its deadline or a limit can neither
// hold up nor break the others. Each connection has its own lock.
type Reader struct {
	read    link
	agent   link
	project string
	schemas []string // mainSchema, then isoSchema when attached
}

// OpenReader opens the shared index at mainPath read-only for a caller whose
// current project is project. isoPath is the caller's isolated index file, or
// "" when the caller's project is not isolated. A missing isoPath is treated
// as an empty compartment, but the reader will not notice a file created after
// it was opened.
//
// Isolation is by file, not by row filter. The only way to see an isolated
// project's text is to hold its file, and only a caller inside that project is
// given the path. A row filter would be one forgotten WHERE clause, or one
// agent-written SQL statement, away from leaking; a file that was never
// opened can't leak at all. The attach below therefore happens before the
// authorizer is installed, because the authorizer denies ATTACH, and both
// connections attach the same files.
func OpenReader(mainPath, isoPath, project string) (*Reader, error) {
	_, err := os.Stat(mainPath)
	if err != nil {
		return nil, fmt.Errorf("open index: %w", err)
	}

	isoPath, err = existing(isoPath)
	if err != nil {
		return nil, err
	}

	rdr := new(Reader)
	rdr.project = project
	rdr.schemas = []string{mainSchema}

	if isoPath != "" {
		rdr.schemas = append(rdr.schemas, isoSchema)
	}

	rdr.read.conn, err = openConn(mainPath, isoPath, project, false)
	if err != nil {
		return nil, err
	}

	rdr.agent.conn, err = openConn(mainPath, isoPath, project, true)
	if err != nil {
		_ = rdr.read.conn.Close()

		return nil, err
	}

	return rdr, nil
}

// existing returns path if the file exists, and "" if path is empty or the
// file is missing.
func existing(path string) (string, error) {
	if path == "" {
		return "", nil
	}

	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("attach isolated index: %w", err)
	}

	return path, nil
}

// Close closes both connections and, with them, any attached isolated file.
// It is safe to call twice.
func (r *Reader) Close() error {
	return errors.Join(r.read.shut(), r.agent.shut())
}

// Isolated reports whether an isolated file is attached: one was given and
// existed when the reader opened. A missing file is an empty compartment, and
// is not attached, so its tables don't exist for a query to name.
func (r *Reader) Isolated() bool { return len(r.schemas) > 1 }

// Project returns the caller's current project key.
func (r *Reader) Project() string { return r.project }

// Meta returns the meta value for key from the shared index.
func (r *Reader) Meta(key string) (string, bool, error) {
	unlock, err := r.read.hold()
	if err != nil {
		return "", false, err
	}

	defer unlock()

	var value string

	found, err := queryRow(r.read.conn, `SELECT value FROM main.meta WHERE key = ?`,
		func(cur *cursor) { value = cur.text() }, key)

	return value, found, err
}

// openConn opens one connection in a fixed order: extensions and functions
// first, then the ATTACH, then hardening, and the authorizer last so it can
// deny ATTACH. The agent connection also gets the agent limits and the linear
// replacements for the quadratic string functions.
func openConn(mainPath, isoPath, project string, agent bool) (*sqlite3.Conn, error) {
	conn, err := sqlite3.OpenFlags(fileURI(mainPath, "mode=ro"), sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
	if err != nil {
		return nil, wrap("open index", err)
	}

	err = setup(conn, isoPath, project, agent)
	if err != nil {
		_ = conn.Close()

		return nil, err
	}

	return conn, nil
}

func setup(conn *sqlite3.Conn, isoPath, project string, agent bool) error {
	err := conn.BusyTimeout(readerBusyTimeout)
	if err != nil {
		return wrap("busy timeout", err)
	}

	err = registerFTS5(conn)
	if err != nil {
		return err
	}

	err = conn.CreateFunction("current_project", 0, sqlite3.INNOCUOUS, func(ctx sqlite3.Context, _ ...sqlite3.Value) {
		ctx.ResultText(project)
	})
	if err != nil {
		return wrap("create current_project", err)
	}

	if agent {
		err = registerLinearFuncs(conn)
		if err != nil {
			return err
		}
	}

	err = attach(conn, isoPath)
	if err != nil {
		return err
	}

	_, err = conn.Config(sqlite3.DBCONFIG_DEFENSIVE, true)
	if err != nil {
		return wrap("defensive mode", err)
	}

	if agent {
		for _, limit := range queryLimits() {
			conn.Limit(limit.category, limit.value)
		}
	}

	return wrap("set authorizer", conn.SetAuthorizer(authorize))
}

// attach attaches the isolated file, if there is one.
func attach(conn *sqlite3.Conn, isoPath string) error {
	if isoPath == "" {
		return nil
	}

	err := conn.Exec("ATTACH " + sqlite3.Quote(fileURI(isoPath, "mode=ro")) + " AS " + isoSchema)

	return wrap("attach isolated index", err)
}

// limitSetting is one sqlite3_limit to apply to the reader's connection.
type limitSetting struct {
	category sqlite3.LimitCategory
	value    int
}

// Limits on what one agent statement may do. There is no LIMIT_COLUMN: it
// also caps table definitions, so a schema that grew a column would stop
// loading. [Reader.Query] checks the result width itself.
const (
	limitSQLLength   = 100_000
	limitLength      = 1 << 20
	limitExprDepth   = 50
	limitCompound    = 10
	limitVDBEOps     = 25_000
	limitFunctionArg = 8
	limitLikePattern = 100
	limitAttached    = 1
)

func queryLimits() []limitSetting {
	return []limitSetting{
		{sqlite3.LIMIT_SQL_LENGTH, limitSQLLength},
		{sqlite3.LIMIT_LENGTH, limitLength},
		{sqlite3.LIMIT_EXPR_DEPTH, limitExprDepth},
		{sqlite3.LIMIT_COMPOUND_SELECT, limitCompound},
		{sqlite3.LIMIT_VDBE_OP, limitVDBEOps},
		{sqlite3.LIMIT_FUNCTION_ARG, limitFunctionArg},
		{sqlite3.LIMIT_LIKE_PATTERN_LENGTH, limitLikePattern},
		{sqlite3.LIMIT_ATTACHED, limitAttached},
	}
}

// authorize allows read-only SELECTs and nothing else.
//
// FTS5 runs "PRAGMA data_version" internally while it evaluates a MATCH, and
// without it every MATCH fails under the authorizer. So that one pragma is
// allowed, in its read form only (no argument): setting data_version, or any
// other pragma, stays denied.
func authorize(action sqlite3.AuthorizerActionCode, arg3, arg4, _, _ string) sqlite3.AuthorizerReturnCode {
	if action == sqlite3.AUTH_PRAGMA && arg3 == "data_version" && arg4 == "" {
		return sqlite3.AUTH_OK
	}

	// ingest bookkeeping, of no use to an agent; denying it keeps source
	// file paths and working directories out of query results.
	if action == sqlite3.AUTH_READ && slices.Contains([]string{"files", "session_cwds"}, arg3) {
		return sqlite3.AUTH_DENY
	}

	if slices.Contains(readActions(), action) {
		return sqlite3.AUTH_OK
	}

	return sqlite3.AUTH_DENY
}

func readActions() []sqlite3.AuthorizerActionCode {
	return []sqlite3.AuthorizerActionCode{
		sqlite3.AUTH_SELECT, sqlite3.AUTH_READ, sqlite3.AUTH_FUNCTION, sqlite3.AUTH_RECURSIVE,
	}
}
