package store

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// Errors returned by the writer.
var (
	// ErrVersionMismatch reports an index file built under a different
	// schema [Version]. Build a new index file instead of reusing it.
	ErrVersionMismatch = errors.New("store: index schema version mismatch")
	// ErrEmptyUUID reports an event without a uuid. The dedupe key needs one.
	ErrEmptyUUID = errors.New("store: event has no uuid")
	// ErrInTransaction reports a call that must run outside a transaction.
	ErrInTransaction = errors.New("store: must not run inside a transaction")
	// ErrCheckpointIncomplete reports that wal_checkpoint(TRUNCATE) could not
	// finish, for example because a reader held a snapshot. Deleted text may
	// still sit in the WAL.
	ErrCheckpointIncomplete = errors.New("store: WAL checkpoint did not complete")
	// ErrNoRoot reports a subagent session submitted without its root. Its
	// root_id would default to its own id, and DeleteRoot of the real root
	// would never find it.
	ErrNoRoot = errors.New("store: subagent session has no root")
	// ErrOrphanEvents reports an Update that inserted events for a session
	// that has no sessions row when it ended. DeleteRoot finds events through
	// the sessions table, so such events would survive a purge.
	ErrOrphanEvents = errors.New("store: events inserted without a session row")
)

const (
	writerBusyTimeout = 10 * time.Second
	// privateMode is the mode of index files and their -wal and -shm.
	privateMode = 0o600
	// firstPromptChars bounds sessions.first_prompt; sessions_list cuts it
	// further.
	firstPromptChars = 1000
)

// Writer is the long-lived read-write connection to one index file. It is
// not safe for concurrent use; ingest serializes access under its sync lock.
type Writer struct {
	conn *sqlite3.Conn
	// touched holds the sessions that InsertEvents wrote to during the
	// running Update; nil outside one.
	touched map[string]struct{}
}

// Event is one flattened conversation block, already redacted and chunked.
// The store knows nothing about redaction: every byte it receives is stored.
type Event struct {
	SessionID string
	// UUID is the transcript record's uuid. It must not be empty.
	UUID string
	// Block is the content block's index inside the record.
	Block int
	// Parts holds the text, one entry per chunk. An event without parts is
	// stored as one empty part.
	Parts      []string
	ParentUUID string
	// TS is stored as UTC in a fixed-width RFC 3339 form; the zero time
	// is stored as NULL.
	TS        time.Time
	Kind      string
	Tool      string
	ToolUseID string
	// ToolPath and ToolCommand are the call's file path and Bash command,
	// kept on tool_call events so a tool_result that arrives in a later sync
	// increment can still be redacted against them. Empty means NULL.
	ToolPath, ToolCommand string
	// ToolResultRule is the whole-text redaction rule the call's result
	// gets ("" for none), decided from the call as it was written, before
	// its own text was redacted. Empty means NULL.
	ToolResultRule string
}

// ToolUse is what [Writer.LookupToolUse] returns for an indexed tool_call.
type ToolUse struct {
	Tool, Path, Command string
	// ResultRule is the call's stored [Event.ToolResultRule].
	ResultRule string
}

// Session carries the metadata ingest knows about a session. Zero values
// leave the stored value alone. The store derives n_prompts, n_events,
// started_at, ended_at and first_prompt from the events, because those are
// then a pure function of the stored events whatever order they arrived in.
type Session struct {
	ID string
	// RootID is the main session the session belongs to: its own id for a
	// main session, the parent's for a subagent. Empty means the session is
	// its own root.
	RootID string
	// Kind is "main" or "subagent"; empty means "main" for a new row.
	Kind string
	// ParentID keeps the first non-empty value stored, so a later increment
	// can't change it.
	ParentID  string
	ToolUseID string
	// Cwd, GitBranch and Project describe where the session started. A new
	// value replaces the stored one only if its time (CwdAt, GitBranchAt) is
	// earlier, with a tie going to the smaller value and an unknown (zero)
	// time ranking after every known one. The winner is then the minimum
	// over everything ever submitted, whatever order increments and files
	// arrive in; "last write wins" would make it depend on that order.
	// Project goes with Cwd: when Cwd wins, a non-empty Project replaces the
	// stored one.
	Cwd         string
	CwdAt       time.Time
	GitBranch   string
	GitBranchAt time.Time
	Project     string
	// Title, AgentType and Description are last-write-wins: a non-empty value
	// replaces the stored one. That is order-dependent by design, because the
	// sources carry no timestamp (ai-title records have none), so the caller
	// must feed each from a single ordered source: ingest takes the title
	// from a session's own file in file order, never from a set-aside copy,
	// and the agent type and description from the subagent's one meta.json.
	Title       string
	AgentType   string
	Description string
	// FilesTouched and PRURLs are merged with the stored lists (union,
	// sorted), so increments can be applied in any order.
	FilesTouched []string
	PRURLs       []string
}

// FileState is ingest's tailing bookkeeping for one source file.
type FileState struct {
	Path string
	// RootID is the main session id the file belongs to.
	RootID  string
	Gen     int
	Offset  int64
	Size    int64
	MTime   int64
	HeadSHA string
	TailSHA string
	// Past is true once the file has had a line dated at or after the
	// cutoff, so a stream resumed from Offset starts out past it.
	Past bool
}

// tsLayout is the stored timestamp format. It is RFC 3339 in UTC with
// nanoseconds, but unlike [time.RFC3339Nano] it doesn't trim trailing zeros:
// with trimming, "…:00Z" sorts after "…:00.5Z" as text, and ordering, MIN/MAX
// and since/until comparisons all rely on text order.
const tsLayout = "2006-01-02T15:04:05.000000000Z"

// formatTS returns the stored form of ts, or nil (NULL) for the zero time.
func formatTS(ts time.Time) any {
	if ts.IsZero() {
		return nil
	}

	return ts.UTC().Format(tsLayout)
}

// nullable returns nil (NULL) for an empty string.
func nullable(str string) any {
	if str == "" {
		return nil
	}

	return str
}

// OpenWriter opens, and if needed creates, the index file at path.
//
// Secure delete needs two settings. PRAGMA secure_delete=ON makes SQLite zero
// the pages of deleted rows, but it is per connection and not persisted, so
// it is set here on the only function that opens a read-write connection.
// The FTS5 secure-delete option does the same for the full-text index,
// which SQLite's pragma doesn't reach; it is persisted in the file, so it is
// set once at creation.
func OpenWriter(path string) (*Writer, error) {
	// SQLite creates files with the process umask; create ours 0600 first.
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, privateMode) //nolint:gosec // caller-chosen index path
	if err != nil {
		return nil, fmt.Errorf("create index: %w", err)
	}

	err = file.Close()
	if err != nil {
		return nil, fmt.Errorf("create index: %w", err)
	}

	conn, err := sqlite3.Open(fileURI(path, ""))
	if err != nil {
		return nil, wrap("open index", err)
	}

	writer := &Writer{conn: conn, touched: nil}

	err = writer.setup()
	if err == nil {
		err = restrictSidecars(path)
	}

	if err != nil {
		_ = conn.Close()

		return nil, err
	}

	return writer, nil
}

// restrictSidecars narrows -wal and -shm. The VFS creates them with
// 0666 &^ umask whatever the main file's mode. They persist while the
// connection is open, so narrow them now; the cluede home is 0700 as well,
// which covers the moments before.
func restrictSidecars(path string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		err := os.Chmod(path+suffix, privateMode)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("restrict index: %w", err)
		}
	}

	return nil
}

// Close closes the connection. Closing the last connection checkpoints and
// removes the -wal file.
func (w *Writer) Close() error { return wrap("close", w.conn.Close()) }

// Update runs work in one write transaction, committed when work returns nil.
// Callers size transactions by how much they pass to one Update; the other
// Writer methods also work outside it, each in its own transaction.
//
// An Update that inserted events for a session must also have upserted that
// session before it returns; otherwise it is rolled back with
// [ErrOrphanEvents]. Outside an Update, InsertEvents has no such check: the
// caller owns it.
func (w *Writer) Update(work func() error) error {
	txn, err := w.conn.BeginImmediate()
	if err != nil {
		return wrap("begin", err)
	}

	w.touched = map[string]struct{}{}

	err = work()
	if err == nil {
		err = w.checkTouched()
	}

	w.touched = nil

	txn.End(&err)

	return err
}

// GetMeta returns the meta value for key.
func (w *Writer) GetMeta(key string) (string, bool, error) {
	var value string

	found, err := queryRow(w.conn, `SELECT value FROM meta WHERE key = ?`,
		func(cur *cursor) { value = cur.text() }, key)

	return value, found, err
}

// SetMeta stores value under key.
func (w *Writer) SetMeta(key, value string) error {
	return execStmt(w.conn, `INSERT INTO meta(key, value) VALUES(?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
}

const fileColumns = `path, root_id, gen, offset, size, mtime, head_sha, tail_sha, past`

func scanFile(cur *cursor) FileState {
	var state FileState

	state.Path = cur.text()
	state.RootID = cur.text()
	state.Gen = cur.integer()
	state.Offset = cur.wide()
	state.Size = cur.wide()
	state.MTime = cur.wide()
	state.HeadSHA = cur.text()
	state.TailSHA = cur.text()
	state.Past = cur.integer() != 0

	return state
}

// GetFile returns ingest's tailing state for path.
func (w *Writer) GetFile(path string) (FileState, bool, error) {
	var state FileState

	found, err := queryRow(w.conn, `SELECT `+fileColumns+` FROM files WHERE path = ?`,
		func(cur *cursor) { state = scanFile(cur) }, path)

	return state, found, err
}

// SetFile stores ingest's tailing state for state.Path.
func (w *Writer) SetFile(state FileState) error {
	past := 0
	if state.Past {
		past = 1
	}

	return execStmt(w.conn, `INSERT INTO files(`+fileColumns+`) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(path) DO UPDATE SET root_id = excluded.root_id, gen = excluded.gen, offset = excluded.offset,
  size = excluded.size, mtime = excluded.mtime, head_sha = excluded.head_sha, tail_sha = excluded.tail_sha,
  past = excluded.past`,
		state.Path, state.RootID, state.Gen, state.Offset, state.Size, state.MTime, state.HeadSHA, state.TailSHA,
		past)
}

// FilesForRoot returns the tailing state of every file that belongs to the
// root session, sorted by path.
func (w *Writer) FilesForRoot(rootID string) ([]FileState, error) {
	var files []FileState

	err := eachRow(w.conn, `SELECT `+fileColumns+` FROM files WHERE root_id = ? ORDER BY path`,
		func(cur *cursor) bool {
			files = append(files, scanFile(cur))

			return true
		}, rootID)

	return files, err
}

// AddCwds records working directories seen in the root session's records,
// each with the time it was first seen. A cwd already stored keeps the
// earliest time, so the result doesn't depend on the order increments arrive
// in. A zero time means unknown and never replaces a known one. The rows live
// in whichever index file holds the root, so an isolated project's paths
// never reach the shared file.
func (w *Writer) AddCwds(rootID string, cwds map[string]time.Time) error {
	return inSavepoint(w.conn, func() error {
		for cwd, seen := range cwds {
			err := execStmt(w.conn, `INSERT INTO session_cwds(root_id, cwd, first_seen) VALUES(?, ?, ?)
ON CONFLICT(root_id, cwd) DO UPDATE SET first_seen = CASE
  WHEN excluded.first_seen IS NULL THEN first_seen
  WHEN first_seen IS NULL OR excluded.first_seen < first_seen THEN excluded.first_seen
  ELSE first_seen END`, rootID, cwd, formatTS(seen))
			if err != nil {
				return err
			}
		}

		return nil
	})
}

// Cwds returns the root session's recorded working directories and when each
// was first seen; a cwd with no known time maps to the zero time.
func (w *Writer) Cwds(rootID string) (map[string]time.Time, error) {
	cwds := map[string]time.Time{}

	var parseErr error

	err := eachRow(w.conn, `SELECT cwd, first_seen FROM session_cwds WHERE root_id = ?`, func(cur *cursor) bool {
		cwd, text := cur.text(), cur.text()

		var seen time.Time

		if text != "" {
			seen, parseErr = time.Parse(time.RFC3339Nano, text)
		}

		cwds[cwd] = seen

		return parseErr == nil
	}, rootID)
	if err != nil {
		return nil, err
	}

	if parseErr != nil {
		return nil, fmt.Errorf("store: parse first_seen: %w", parseErr)
	}

	return cwds, nil
}

// HasRoot reports whether this file holds any files or sessions row for the
// root session.
func (w *Writer) HasRoot(rootID string) (bool, error) {
	return queryRow(w.conn, `SELECT 1 FROM files WHERE root_id = ?1
UNION ALL SELECT 1 FROM sessions WHERE root_id = ?1 LIMIT 1`, func(*cursor) {}, rootID)
}

// HasEvents reports whether this file holds any event.
func (w *Writer) HasEvents() (bool, error) {
	return queryRow(w.conn, `SELECT 1 FROM events LIMIT 1`, func(*cursor) {})
}

// ReplaceToolResults overwrites the text of every stored tool_result for
// toolUseID with text, as one part, and reports how many results it changed.
// A result that already is exactly text is left alone, so it is safe to call
// again. ingest uses it when a tool_call that would have redacted the whole
// result is indexed after the result: the result was stored under content
// rules only.
//
// The old rows are deleted, not updated, so the secure-delete settings zero
// the text and its full-text entries (see [OpenWriter]). Their pages stay in
// the WAL until a checkpoint: run [Writer.Checkpoint] after the commit.
func (w *Writer) ReplaceToolResults(toolUseID, text string) (int, error) {
	type result struct {
		session, uuid, parent, tool, ts string
		block, seq                      int
	}

	var stale []result

	err := eachRow(w.conn, `SELECT session_id, uuid, block, seq, parent_uuid, tool, coalesce(ts, '') FROM events
WHERE tool_use_id = ?1 AND kind = 'tool_result' AND part = 0
  AND (text != ?2 OR EXISTS (SELECT 1 FROM events more WHERE more.session_id = events.session_id
        AND more.uuid = events.uuid AND more.block = events.block AND more.part > 0))
ORDER BY session_id, seq`, func(cur *cursor) bool {
		var res result

		res.session, res.uuid, res.block, res.seq = cur.text(), cur.text(), cur.integer(), cur.integer()
		res.parent, res.tool, res.ts = cur.text(), cur.text(), cur.text()
		stale = append(stale, res)

		return true
	}, toolUseID, text)
	if err != nil {
		return 0, err
	}

	err = inSavepoint(w.conn, func() error {
		for _, res := range stale {
			err := execStmt(w.conn, `DELETE FROM events WHERE session_id = ? AND uuid = ? AND block = ?`,
				res.session, res.uuid, res.block)
			if err != nil {
				return err
			}

			err = execStmt(w.conn, `INSERT INTO events(session_id, seq, part, uuid, block, parent_uuid, ts, kind, tool,
  tool_use_id, text, chars) VALUES(?, ?, 0, ?, ?, ?, ?, 'tool_result', ?, ?, ?, ?)`, res.session, res.seq, res.uuid,
				res.block, res.parent, nullable(res.ts), res.tool, toolUseID, text, utf8.RuneCountInString(text))
			if err != nil {
				return err
			}
		}

		return nil
	})

	return len(stale), err
}

// SessionSummary describes one stored session for a purge preview.
type SessionSummary struct {
	ID, Kind, Title string
	NEvents         int
}

// SessionsForRoot lists every session whose root is rootID, the main session
// and its subagents, sorted by id.
func (w *Writer) SessionsForRoot(rootID string) ([]SessionSummary, error) {
	var out []SessionSummary

	err := eachRow(w.conn, `SELECT id, kind, title, n_events FROM sessions WHERE root_id = ? ORDER BY id`,
		func(cur *cursor) bool {
			out = append(out, SessionSummary{ID: cur.text(), Kind: cur.text(), Title: cur.text(), NEvents: cur.integer()})

			return true
		}, rootID)

	return out, err
}

// SharedUUIDSessions returns, for every session outside the root that holds a
// copy of a record uuid also held by a session of the root, the number of
// shared uuids. Continuations and forks copy records into new sessions, so a
// purge of one session can leave the same text in another.
func (w *Writer) SharedUUIDSessions(rootID string) (map[string]int, error) {
	shared := map[string]int{}

	err := eachRow(w.conn, `SELECT o.session_id, count(DISTINCT o.uuid)
FROM events m JOIN events o ON o.uuid = m.uuid
WHERE m.session_id IN (SELECT id FROM sessions WHERE root_id = ?1)
  AND o.session_id NOT IN (SELECT id FROM sessions WHERE root_id = ?1)
GROUP BY o.session_id`, func(cur *cursor) bool {
		shared[cur.text()] = cur.integer()

		return true
	}, rootID)

	return shared, err
}

// LookupToolUse returns the tool name, path and command of the tool_call event
// for toolUseID. ingest falls back to it when the call and its result land in
// different sync increments. If several sessions hold copies of the call, the
// one in the smallest session id wins, so the answer doesn't depend on
// insertion order.
func (w *Writer) LookupToolUse(toolUseID string) (ToolUse, bool, error) {
	var use ToolUse

	found, err := queryRow(w.conn, `SELECT tool, tool_path, tool_command, coalesce(tool_result_rule, '') FROM events
WHERE tool_use_id = ? AND kind = 'tool_call' AND part = 0 ORDER BY session_id, seq LIMIT 1`,
		func(cur *cursor) {
			use.Tool = cur.text()
			use.Path = cur.text()
			use.Command = cur.text()
			use.ResultRule = cur.text()
		}, toolUseID)

	return use, found, err
}

// InsertEvents stores evs and reports how many were new.
//
// Rows are unique per (session_id, uuid, block, part), and an event whose
// (session_id, uuid, block) already exists is skipped whole, so replaying an
// increment, or reparsing a file from zero, changes nothing. The key is
// per session on purpose: a continuation or fork copies earlier records into
// a new file, and each session must keep its full history. Search collapses
// the copies later.
//
// seq is the order of first appearance within a session and is only used for
// navigation; with out-of-order processing it differs between runs, while the
// set of (session, uuid, block, part, text) rows does not. Citations use the
// uuid for that reason.
func (w *Writer) InsertEvents(evs []Event) (int, error) {
	inserted := 0

	err := inSavepoint(w.conn, func() error {
		var err error

		inserted, err = w.insertEvents(evs)

		return err
	})
	if err != nil {
		return 0, err
	}

	return inserted, nil
}

// UpsertSession stores the metadata in sess, then recomputes the counts, time
// span and first prompt from the session's stored events. Call it after
// InsertEvents for the same increment.
func (w *Writer) UpsertSession(sess Session) error {
	if sess.Kind == "subagent" && sess.RootID == "" {
		return fmt.Errorf("%w: %s", ErrNoRoot, sess.ID)
	}

	return inSavepoint(w.conn, func() error {
		merged, err := w.merge(sess)
		if err != nil {
			return err
		}

		err = w.upsertRow(sess, merged)
		if err != nil {
			return err
		}

		return execStmt(w.conn, `UPDATE sessions SET
  (n_events, n_prompts, started_at, ended_at, first_prompt) = (
    SELECT count(*), coalesce(sum(kind = 'prompt'), 0), min(ts), max(ts),
      coalesce((SELECT substr(text, 1, ?) FROM events p
                WHERE p.session_id = sessions.id AND p.kind = 'prompt' AND p.part = 0
                ORDER BY p.ts IS NULL, p.ts, p.uuid, p.block LIMIT 1), '')
    FROM events WHERE session_id = sessions.id AND part = 0)
WHERE id = ?`, firstPromptChars, sess.ID)
	})
}

// DeleteRoot deletes everything this file holds for the root session: every
// session whose root_id is rootID (the main session and its subagents), their
// events, and the root's files and session_cwds rows. It then truncates the
// WAL and returns the deleted session ids, sorted. The deleted text is
// overwritten, not just unlinked: see [OpenWriter] for the two settings that
// make that so. ingest uses it for purge and to move a root to another
// compartment.
//
// A checkpoint can't run inside a transaction, so DeleteRoot returns
// [ErrInTransaction] when called inside [Writer.Update]. It returns
// [ErrCheckpointIncomplete] rather than report success if a reader keeps the
// WAL from being truncated. The delete itself has been committed by then, so
// calling DeleteRoot again retries the checkpoint. ctx ends the checkpoint's
// wait for readers early, as in [Writer.Checkpoint].
func (w *Writer) DeleteRoot(ctx context.Context, rootID string) ([]string, error) {
	if !w.conn.GetAutocommit() {
		return nil, ErrInTransaction
	}

	var deleted []string

	err := w.Update(func() error {
		var err error

		deleted, err = w.deleteRoot(rootID)

		return err
	})
	if err != nil {
		return nil, err
	}

	return deleted, w.checkpoint(ctx)
}

// Checkpoint truncates the WAL, so text deleted earlier isn't left in it. It
// returns [ErrInTransaction] inside [Writer.Update], and
// [ErrCheckpointIncomplete] when a reader keeps the WAL from being truncated.
// A checkpoint waits for readers up to the busy timeout (10 seconds); ctx
// ends the wait early, which is [ErrCheckpointIncomplete] too. ctx applies to
// the checkpoint only: a write is never interrupted.
// [Writer.DeleteRoot] does it after its delete; ingest also calls it for a
// file whose rows were deleted by an earlier call that couldn't finish.
func (w *Writer) Checkpoint(ctx context.Context) error {
	if !w.conn.GetAutocommit() {
		return ErrInTransaction
	}

	return w.checkpoint(ctx)
}

// checkTouched verifies that every session that received events in the
// running Update has a sessions row.
func (w *Writer) checkTouched() error {
	for session := range w.touched {
		found, err := queryRow(w.conn, `SELECT 1 FROM sessions WHERE id = ?`, func(*cursor) {}, session)
		if err != nil {
			return err
		}

		if !found {
			return fmt.Errorf("%w: session %s", ErrOrphanEvents, session)
		}
	}

	return nil
}

func (w *Writer) setup() error {
	err := w.conn.BusyTimeout(writerBusyTimeout)
	if err != nil {
		return wrap("busy timeout", err)
	}

	err = registerFTS5(w.conn)
	if err != nil {
		return err
	}

	err = w.conn.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA secure_delete=ON`)
	if err != nil {
		return wrap("configure index", err)
	}

	return w.ensureSchema()
}

// ensureSchema creates the schema in a new file, or checks the stamp of an
// existing one. The check runs under the write lock, so two processes opening
// a new file at once create it once.
func (w *Writer) ensureSchema() error {
	return w.Update(func() error {
		hasMeta, err := queryRow(w.conn, `SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'meta'`,
			func(*cursor) {})
		if err != nil {
			return err
		}

		if hasMeta {
			return w.checkVersion()
		}

		err = w.conn.Exec(schemaSQL)
		if err != nil {
			return wrap("create schema", err)
		}

		err = w.conn.Exec(`INSERT INTO events_fts(events_fts, rank) VALUES('secure-delete', 1)`)
		if err != nil {
			return wrap("enable fts5 secure-delete", err)
		}

		return w.SetMeta(MetaSchema, Version)
	})
}

func (w *Writer) checkVersion() error {
	got, found, err := w.GetMeta(MetaSchema)
	if err != nil {
		return err
	}

	if !found || got != Version {
		return fmt.Errorf("%w: file has %q, binary has %q", ErrVersionMismatch, got, Version)
	}

	return nil
}

// inserter holds the prepared statements of one InsertEvents call.
type inserter struct {
	exists, insert *sqlite3.Stmt
	nextSeq        map[string]int
	touched        map[string]struct{}
	conn           *sqlite3.Conn
}

func (w *Writer) insertEvents(evs []Event) (int, error) {
	exists, err := prepare(w.conn, `SELECT 1 FROM events WHERE session_id = ? AND uuid = ? AND block = ? LIMIT 1`)
	if err != nil {
		return 0, err
	}

	defer closeStmt(exists)

	insert, err := prepare(w.conn, `INSERT INTO events(session_id, seq, part, uuid, block, parent_uuid, ts, kind, tool,
  tool_use_id, tool_path, tool_command, tool_result_rule, text, chars)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(session_id, uuid, block, part) DO NOTHING`)
	if err != nil {
		return 0, err
	}

	defer closeStmt(insert)

	ins := inserter{exists: exists, insert: insert, nextSeq: map[string]int{}, touched: w.touched, conn: w.conn}
	inserted := 0

	for idx := range evs {
		added, err := ins.add(&evs[idx])
		if err != nil {
			return 0, err
		}

		if added {
			inserted++
		}
	}

	return inserted, nil
}

// add inserts one event unless its (session, uuid, block) is already stored.
func (ins *inserter) add(event *Event) (bool, error) {
	if event.UUID == "" {
		return false, fmt.Errorf("%w: session %s", ErrEmptyUUID, event.SessionID)
	}

	dup, err := ins.has(event)
	if err != nil || dup {
		return false, err
	}

	if ins.touched != nil {
		ins.touched[event.SessionID] = struct{}{}
	}

	seq, err := ins.seqFor(event.SessionID)
	if err != nil {
		return false, err
	}

	parts := event.Parts
	if len(parts) == 0 {
		parts = []string{""}
	}

	for part, text := range parts {
		err = ins.insertPart(event, seq, part, text)
		if err != nil {
			return false, err
		}
	}

	return true, nil
}

func (ins *inserter) has(event *Event) (bool, error) {
	err := bind(ins.exists, event.SessionID, event.UUID, event.Block)
	if err != nil {
		return false, err
	}

	found := ins.exists.Step()

	err = ins.exists.Err()
	if err != nil {
		return false, wrap("check event", err)
	}

	return found, wrap("check event", ins.exists.Reset())
}

// seqFor returns the next seq for the session and reserves it.
func (ins *inserter) seqFor(sessionID string) (int, error) {
	seq, known := ins.nextSeq[sessionID]
	if !known {
		_, err := queryRow(ins.conn, `SELECT coalesce(max(seq) + 1, 0) FROM events WHERE session_id = ?`,
			func(cur *cursor) { seq = cur.integer() }, sessionID)
		if err != nil {
			return 0, err
		}
	}

	ins.nextSeq[sessionID] = seq + 1

	return seq, nil
}

func (ins *inserter) insertPart(event *Event, seq, part int, text string) error {
	err := bind(ins.insert, event.SessionID, seq, part, event.UUID, event.Block, event.ParentUUID,
		formatTS(event.TS), event.Kind, event.Tool, event.ToolUseID, nullable(event.ToolPath),
		nullable(event.ToolCommand), nullable(event.ToolResultRule), text, utf8.RuneCountInString(text))
	if err != nil {
		return err
	}

	return wrap("insert event", ins.insert.Exec())
}

// merged is the session's stored fields combined with an increment's.
type merged struct {
	files, prs, project string
	cwd, cwdAt          string
	branch, branchAt    string
}

// merge reads the stored row, if any, and returns the values to write.
func (w *Writer) merge(sess Session) (merged, error) {
	var old merged

	_, err := queryRow(w.conn, `SELECT files_touched, pr_urls, project, cwd, coalesce(cwd_at, ''), git_branch,
  coalesce(git_branch_at, '') FROM sessions WHERE id = ?`, func(cur *cursor) {
		old.files, old.prs, old.project = cur.text(), cur.text(), cur.text()
		old.cwd, old.cwdAt, old.branch, old.branchAt = cur.text(), cur.text(), cur.text(), cur.text()
	}, sess.ID)
	if err != nil {
		return merged{}, err
	}

	out := old

	out.files, err = mergeList(old.files, sess.FilesTouched)
	if err != nil {
		return merged{}, err
	}

	out.prs, err = mergeList(old.prs, sess.PRURLs)
	if err != nil {
		return merged{}, err
	}

	if at := tsText(sess.CwdAt); earlierWins(at, sess.Cwd, old.cwdAt, old.cwd) {
		out.cwd, out.cwdAt = sess.Cwd, at

		if sess.Project != "" {
			out.project = sess.Project
		}
	} else if old.project == "" {
		out.project = sess.Project
	}

	if at := tsText(sess.GitBranchAt); earlierWins(at, sess.GitBranch, old.branchAt, old.branch) {
		out.branch, out.branchAt = sess.GitBranch, at
	}

	return out, nil
}

// tsText is the stored text of ts, or "" for the zero time.
func tsText(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}

	return ts.UTC().Format(tsLayout)
}

// earlierWins reports whether the candidate (newAt, val) beats the stored
// (oldAt, oldVal): the earlier time wins, an unknown time ("") ranks after
// every known one, and equal times go to the smaller value. An empty
// candidate never wins; any candidate beats an empty stored value.
func earlierWins(newAt, val, oldAt, oldVal string) bool {
	switch {
	case val == "":
		return false
	case oldVal == "":
		return true
	case newAt == oldAt:
		return val < oldVal
	case newAt == "":
		return false
	case oldAt == "":
		return true
	}

	return newAt < oldAt
}

// mergeList returns the sorted union of the stored JSON array and add, as a
// JSON array. A malformed stored list is not worth failing a sync over; the
// merge rewrites it.
func mergeList(stored string, add []string) (string, error) {
	var old []string

	_ = json.Unmarshal([]byte(stored), &old)

	// The entries come from untrusted transcripts and JSON can't hold invalid
	// UTF-8; one bad path must not wedge the session's ingest.
	clean := make([]string, len(add))
	for idx, entry := range add {
		clean[idx] = strings.ToValidUTF8(entry, "\uFFFD")
	}

	merged := slices.Sorted(slices.Values(slices.Concat(old, clean)))
	merged = slices.Compact(merged)

	if merged == nil {
		merged = []string{}
	}

	out, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("store: encode list: %w", err)
	}

	return string(out), nil
}

func (w *Writer) upsertRow(sess Session, mrg merged) error {
	// An empty Kind or RootID defaults for a new row but must not overwrite
	// a stored one, so the conflict clause binds the caller's raw values.
	// project, cwd and git_branch arrive already merged; see [Session].
	return execStmt(w.conn, `INSERT INTO sessions(id, root_id, kind, project, parent_id, tool_use_id, cwd, cwd_at,
  git_branch, git_branch_at, title, agent_type, description, files_touched, pr_urls)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
  root_id = coalesce(nullif(?, ''), root_id),
  kind = coalesce(nullif(?, ''), kind),
  project = excluded.project,
  parent_id = CASE WHEN parent_id = '' THEN excluded.parent_id ELSE parent_id END,
  tool_use_id = coalesce(nullif(excluded.tool_use_id, ''), tool_use_id),
  cwd = excluded.cwd,
  cwd_at = excluded.cwd_at,
  git_branch = excluded.git_branch,
  git_branch_at = excluded.git_branch_at,
  title = coalesce(nullif(excluded.title, ''), title),
  agent_type = coalesce(nullif(excluded.agent_type, ''), agent_type),
  description = coalesce(nullif(excluded.description, ''), description),
  files_touched = excluded.files_touched,
  pr_urls = excluded.pr_urls`,
		sess.ID, cmp.Or(sess.RootID, sess.ID), cmp.Or(sess.Kind, "main"), mrg.project, sess.ParentID, sess.ToolUseID,
		mrg.cwd, nullable(mrg.cwdAt), mrg.branch, nullable(mrg.branchAt), sess.Title, sess.AgentType, sess.Description,
		mrg.files, mrg.prs, sess.RootID, sess.Kind)
}

func (w *Writer) deleteRoot(rootID string) ([]string, error) {
	var ids []string

	err := eachRow(w.conn, `SELECT id FROM sessions WHERE root_id = ? ORDER BY id`, func(cur *cursor) bool {
		ids = append(ids, cur.text())

		return true
	}, rootID)
	if err != nil {
		return nil, err
	}

	for _, stmt := range []string{
		`DELETE FROM events WHERE session_id IN (SELECT id FROM sessions WHERE root_id = ?)`,
		`DELETE FROM sessions WHERE root_id = ?`,
		`DELETE FROM files WHERE root_id = ?`,
		`DELETE FROM session_cwds WHERE root_id = ?`,
	} {
		err = execStmt(w.conn, stmt, rootID)
		if err != nil {
			return nil, err
		}
	}

	return ids, nil
}

// checkpoint truncates the WAL so deleted text isn't left in it. A
// TRUNCATE checkpoint waits on the busy timeout for readers; if it still
// can't finish, the error is returned instead of a silent success.
func (w *Writer) checkpoint(ctx context.Context) error {
	defer w.conn.SetInterrupt(w.conn.SetInterrupt(ctx)) // interrupts are sticky: put the old one back

	logFrames, doneFrames, err := w.conn.WALCheckpoint("main", sqlite3.CHECKPOINT_TRUNCATE)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCheckpointIncomplete, err)
	}

	if logFrames != doneFrames {
		return fmt.Errorf("%w: checkpointed %d of %d frames", ErrCheckpointIncomplete, doneFrames, logFrames)
	}

	return nil
}
