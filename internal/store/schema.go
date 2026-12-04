package store

// Version identifies the index layout and the tokenizer rules. ingest folds
// it into the version stamp that names the index file, so a change here
// starts a new index.v<N>.db instead of reusing an incompatible one.
const Version = "s2t3"

// Keys of the meta table that the store itself and its callers agree on.
const (
	// MetaSchema holds [Version]; [OpenWriter] refuses a file stamped with
	// a different value.
	MetaSchema = "schema"
	// MetaStamp holds the full version stamp (schema, parser, tokenizer and
	// redaction versions) the file was built under.
	MetaStamp = "stamp"
	// MetaIsolationHash holds the hash of the isolation config the file was
	// built under.
	MetaIsolationHash = "isolation_hash"
	// MetaCutoff holds the --before cutoff, an RFC 3339 timestamp.
	MetaCutoff = "cutoff"
)

// schemaSQL is run once, in one transaction, on a new index file. The
// events_fts triggers keep the external-content FTS5 table in sync; the delete
// trigger feeds FTS5 the old text so its entries can be removed and, with
// secure-delete, overwritten. Events are never updated in place.
//
// The agent sees sessions, events and events_fts through sessions_query.
// files, session_cwds and meta are ingest bookkeeping; the reader's
// authorizer denies agent SQL reads of files and session_cwds.
const schemaSQL = `
CREATE TABLE sessions(
  id TEXT PRIMARY KEY,
  root_id TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'main',
  project TEXT NOT NULL DEFAULT '',
  parent_id TEXT NOT NULL DEFAULT '',
  tool_use_id TEXT NOT NULL DEFAULT '',
  cwd TEXT NOT NULL DEFAULT '',
  cwd_at TEXT,
  git_branch TEXT NOT NULL DEFAULT '',
  git_branch_at TEXT,
  title TEXT NOT NULL DEFAULT '',
  first_prompt TEXT NOT NULL DEFAULT '',
  agent_type TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  started_at TEXT,
  ended_at TEXT,
  n_prompts INT NOT NULL DEFAULT 0,
  n_events INT NOT NULL DEFAULT 0,
  files_touched TEXT NOT NULL DEFAULT '[]',
  pr_urls TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX sessions_project ON sessions(project);
CREATE INDEX sessions_parent ON sessions(parent_id);
CREATE INDEX sessions_root ON sessions(root_id);

CREATE TABLE events(
  id INTEGER PRIMARY KEY,
  session_id TEXT NOT NULL,
  seq INT NOT NULL,
  part INT NOT NULL,
  uuid TEXT NOT NULL,
  block INT NOT NULL,
  parent_uuid TEXT NOT NULL DEFAULT '',
  ts TEXT,
  kind TEXT NOT NULL DEFAULT '',
  tool TEXT NOT NULL DEFAULT '',
  tool_use_id TEXT NOT NULL DEFAULT '',
  tool_path TEXT,
  tool_command TEXT,
  tool_result_rule TEXT,
  text TEXT NOT NULL DEFAULT '',
  chars INT NOT NULL DEFAULT 0,
  UNIQUE(session_id, uuid, block, part),
  UNIQUE(session_id, seq, part)
);
CREATE INDEX events_tool_call ON events(tool_use_id) WHERE kind = 'tool_call';
CREATE INDEX events_tool_result ON events(tool_use_id) WHERE kind = 'tool_result';

CREATE VIRTUAL TABLE events_fts USING fts5(
  text, content='events', content_rowid='id', tokenize='cluede'
);
CREATE TRIGGER events_ai AFTER INSERT ON events BEGIN
  INSERT INTO events_fts(rowid, text) VALUES (new.id, new.text);
END;
CREATE TRIGGER events_ad AFTER DELETE ON events BEGIN
  INSERT INTO events_fts(events_fts, rowid, text) VALUES ('delete', old.id, old.text);
END;

CREATE TABLE files(
  path TEXT PRIMARY KEY,
  root_id TEXT NOT NULL,
  gen INT NOT NULL,
  offset INT NOT NULL,
  size INT NOT NULL,
  mtime INT NOT NULL,
  head_sha TEXT NOT NULL,
  tail_sha TEXT NOT NULL,
  past INT NOT NULL DEFAULT 0
);

CREATE INDEX files_root ON files(root_id);

CREATE TABLE session_cwds(
  root_id TEXT NOT NULL,
  cwd TEXT NOT NULL,
  first_seen TEXT,
  PRIMARY KEY(root_id, cwd)
);

CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

// AgentSchema is the schema text for the sessions_query tool description. It
// lists what the agent can query, not the internal tables.
const AgentSchema = `sessions(id,
  root_id /* the main session id; same as id for main sessions */,
  kind /* main|subagent */, project, parent_id, tool_use_id, cwd,
  cwd_at /* when the session's earliest cwd was first seen */,
  git_branch, git_branch_at /* when git_branch was first seen */, title,
  first_prompt, agent_type, description, started_at, ended_at, n_prompts, n_events,
  files_touched /* JSON array */, pr_urls /* JSON array */)
events(id, session_id, seq, part, uuid, block, parent_uuid, ts,
  kind /* prompt|reply|thinking|tool_call|tool_result|compact_summary|compaction */,
  tool, tool_use_id, tool_path /* tool_call only, else NULL */, tool_command /* tool_call only, else NULL */,
  tool_result_rule /* tool_call only: the whole-text rule its result gets, else NULL */,
  text, chars)
events_fts(text)  -- full-text index over events.text; use it like this:
  SELECT e.uuid FROM events_fts JOIN events e ON e.id = events_fts.rowid
  WHERE events_fts MATCH '...' ORDER BY bm25(events_fts)
current_project() returns the caller's current project key.
Timestamps are UTC, fixed width: 2006-01-02T15:04:05.000000000Z.`
