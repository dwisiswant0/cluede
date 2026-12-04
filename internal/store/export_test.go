package store

import (
	"strconv"
	"time"

	"github.com/ncruces/go-sqlite3"          //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
	"github.com/ncruces/go-sqlite3/ext/fts5" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// This file gives the external test package the few internals it needs.

// Limits the tests assert against.
const (
	MaxQueryColumns = maxQueryColumns
	NonceLen        = nonceLen
)

// Token is one tokenizer output.
type Token struct {
	Text       string
	Start, End int
}

// Tokenize runs the FTS5 tokenizer on text.
func Tokenize(text string) ([]Token, error) {
	var tokens []Token

	collect := func(_ fts5.TokenFlag, tok string, start, end int) error {
		tokens = append(tokens, Token{Text: tok, Start: start, End: end})

		return nil
	}

	return tokens, wrap("tokenize", tokenizer{}.Tokenize(fts5.TOKENIZE_DOCUMENT, text, "", collect))
}

// Exec runs SQL on the writer's connection.
func (w *Writer) Exec(sql string) error { return wrap("exec", w.conn.Exec(sql)) }

// First returns the first column of the first row of sql as text.
func (w *Writer) First(sql string, args ...any) (string, error) {
	var out string

	_, err := queryRow(w.conn, sql, func(cur *cursor) { out = cur.text() }, args...)

	return out, err
}

// Dump returns every events row as "session|uuid|block|part|text", sorted by
// that key.
func (w *Writer) Dump() ([]string, error) {
	var rows []string

	err := eachRow(w.conn, `SELECT session_id, uuid, block, part, text FROM events
ORDER BY session_id, uuid, block, part`, func(cur *cursor) bool {
		sess, uuid, block, part, text := cur.text(), cur.text(), cur.integer(), cur.integer(), cur.text()
		rows = append(rows, sess+"|"+uuid+"|"+strconv.Itoa(block)+"|"+strconv.Itoa(part)+"|"+text)

		return true
	})

	return rows, err
}

// SetBusyTimeout changes how long the writer waits on locks.
func (w *Writer) SetBusyTimeout(timeout time.Duration) error {
	return wrap("busy timeout", w.conn.BusyTimeout(timeout))
}

// HoldSnapshot starts a read transaction that pins the WAL snapshot, and
// returns the function that ends it. It is for a reader that has opened its
// own connection to the same file.
func (r *Reader) HoldSnapshot() (func() error, error) {
	err := r.read.conn.SetAuthorizer(nil)
	if err != nil {
		return nil, wrap("clear authorizer", err)
	}

	err = r.read.conn.Exec(`BEGIN; SELECT count(*) FROM events`)
	if err != nil {
		return nil, wrap("begin", err)
	}

	return func() error { return wrap("commit", r.read.conn.Exec(`COMMIT`)) }, nil
}

// DenyAllPragmas replaces the agent connection's authorizer with one that also denies the
// data_version pragma, to show the allowance is needed.
func (r *Reader) DenyAllPragmas() error {
	strict := func(
		action sqlite3.AuthorizerActionCode, arg3, arg4, schema, inner string,
	) sqlite3.AuthorizerReturnCode {
		if action == sqlite3.AUTH_PRAGMA {
			return sqlite3.AUTH_DENY
		}

		return authorize(action, arg3, arg4, schema, inner)
	}

	return wrap("set authorizer", r.agent.conn.SetAuthorizer(strict))
}

// Defensive reports whether SQLITE_DBCONFIG_DEFENSIVE is on for both
// connections.
func (r *Reader) Defensive() (bool, error) {
	readOn, err := r.read.conn.Config(sqlite3.DBCONFIG_DEFENSIVE)
	if err != nil {
		return false, wrap("config", err)
	}

	agentOn, err := r.agent.conn.Config(sqlite3.DBCONFIG_DEFENSIVE)

	return readOn && agentOn, wrap("config", err)
}
