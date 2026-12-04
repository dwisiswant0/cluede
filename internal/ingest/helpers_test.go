package ingest_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config

	"go.dw1.io/cluede/internal/config" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/redact" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Session ids, UUID-shaped and lower case.
const (
	sidA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	sidB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	sidC = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"

	branchMain = "main"
	keyCommand = "command"
	keyFile    = "file_path"
	keyType    = "type"
	keyContent = "content"
	keyRole    = "role"
	keySession = "sessionId"
	roleUser   = "user"

	projDir = "-work-pub"
	cwdPub  = "/work/pub"
	cwdIso  = "/work/iso"
	cwdIsoB = "/work/isob"
)

// baseTime() is the clock zero of the fixtures.
func baseTime() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

// sharedRedactor builds the redactor once for the whole test binary; the
// gitleaks config is slow to load.
var sharedRedactor = sync.OnceValues(redact.New) //nolint:gochecknoglobals // shared test fixture

type fixture struct {
	t        *testing.T
	home     string
	projects string
	now      time.Time
	// mtime is the modification time given to files the fixture writes.
	mtime time.Time
	cfg   config.Config
	syn   *ingest.Syncer
}

// newFixture makes a home and a projects dir in a temp dir. Files are
// written an hour in the past by default, so the archive sees them as idle.
func newFixture(t *testing.T, isolate ...string) *fixture {
	t.Helper()

	return newFixtureIn(t, "home", isolate...)
}

// newFixtureIn is newFixture with the home directory named homeName.
func newFixtureIn(t *testing.T, homeName string, isolate ...string) *fixture {
	t.Helper()

	root := t.TempDir()
	fix := &fixture{
		t: t, home: filepath.Join(root, homeName), projects: filepath.Join(root, "projects"),
		now: baseTime().Add(24 * time.Hour), mtime: time.Time{}, cfg: config.Config{Isolate: isolate}, syn: nil,
	}
	fix.mtime = fix.now.Add(-time.Hour)

	err := os.MkdirAll(filepath.Join(fix.projects, projDir), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	fix.open(fix.cfg)

	return fix
}

// open (re)creates the Syncer with cfg.
func (f *fixture) open(cfg config.Config) {
	f.t.Helper()

	if f.syn != nil {
		_ = f.syn.Close()
	}

	red, err := sharedRedactor()
	if err != nil {
		f.t.Fatal(err)
	}

	f.cfg = cfg

	f.syn, err = ingest.New(ingest.Options{
		Home: f.home, ProjectsDir: f.projects, Config: cfg, Redactor: red, Now: func() time.Time { return f.now },
	})
	if err != nil {
		f.t.Fatal(err)
	}

	f.t.Cleanup(func() { _ = f.syn.Close() })
}

func (f *fixture) path(rel string) string { return filepath.Join(f.projects, filepath.FromSlash(rel)) }

// write replaces a source file, relative to the projects dir.
func (f *fixture) write(rel string, lines ...string) {
	f.t.Helper()

	f.put(rel, joinLines(lines), os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
}

// appendTo adds lines to a source file.
func (f *fixture) appendTo(rel string, lines ...string) {
	f.t.Helper()

	f.put(rel, joinLines(lines), os.O_CREATE|os.O_APPEND|os.O_WRONLY)
}

// appendRaw adds bytes as they are.
func (f *fixture) appendRaw(rel, data string) {
	f.t.Helper()

	f.put(rel, data, os.O_CREATE|os.O_APPEND|os.O_WRONLY)
}

func (f *fixture) put(rel, data string, flag int) {
	f.t.Helper()

	path := f.path(rel)

	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		f.t.Fatal(err)
	}

	file, err := os.OpenFile(path, flag, 0o600) //nolint:gosec // test path under t.TempDir
	if err != nil {
		f.t.Fatal(err)
	}

	_, err = file.WriteString(data)
	if err == nil {
		err = file.Close()
	}

	if err == nil {
		err = os.Chtimes(path, f.mtime, f.mtime)
	}

	if err != nil {
		f.t.Fatal(err)
	}
}

func joinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}

	return strings.Join(lines, "\n") + "\n"
}

func (f *fixture) sync() *ingest.Report {
	f.t.Helper()

	rep, err := f.syn.Sync(f.t.Context(), time.Time{})
	if err != nil {
		f.t.Fatal(err)
	}

	return rep
}

// mainRel is the path of a main session file.
func mainRel(sid string) string { return projDir + "/" + sid + ".jsonl" }

// at is the time sec seconds after baseTime().
func at(sec int) string {
	return baseTime().Add(time.Duration(sec) * time.Second).Format("2006-01-02T15:04:05.000Z")
}

// rec builds records of one session.
type rec struct{ sess, cwd, branch string }

func newRec(sess, cwd, branch string) rec { return rec{sess: sess, cwd: cwd, branch: branch} }

func (r rec) base(typ, uuid string, sec int) map[string]any {
	return map[string]any{
		keyType: typ, "uuid": uuid, "timestamp": at(sec), "cwd": r.cwd, "gitBranch": r.branch, keySession: r.sess,
	}
}

func (r rec) prompt(uuid string, sec int, text string) string {
	line := r.base("user", uuid, sec)
	line["message"] = map[string]any{keyRole: roleUser, keyContent: text}

	return marshal(line)
}

func (r rec) reply(uuid string, sec int, text string) string {
	line := r.base("assistant", uuid, sec)
	line["message"] = map[string]any{
		keyRole: "assistant", keyContent: []any{map[string]any{keyType: "text", "text": text}},
	}

	return marshal(line)
}

func (r rec) call(uuid string, sec int, id, tool string, input map[string]any) string {
	line := r.base("assistant", uuid, sec)
	line["message"] = map[string]any{keyRole: "assistant", keyContent: []any{
		map[string]any{keyType: "tool_use", "id": id, "name": tool, "input": input},
	}}

	return marshal(line)
}

func (r rec) result(uuid string, sec int, id, content string) string {
	line := r.base("user", uuid, sec)
	line["message"] = map[string]any{keyRole: roleUser, keyContent: []any{
		map[string]any{keyType: "tool_result", "tool_use_id": id, keyContent: content},
	}}

	return marshal(line)
}

// title is an ai-title record, which has no timestamp.
func title(sid, text string) string {
	return marshal(map[string]any{keyType: "ai-title", "sessionId": sid, "aiTitle": text})
}

func marshal(val any) string {
	data, err := json.Marshal(val)
	if err != nil {
		panic(err)
	}

	return string(data)
}

// dump returns every index file of the current stamp as text, with the
// sessions and the events sorted by their keys and without seq or row ids,
// so two homes that hold the same index dump identically.
func (f *fixture) dump() string {
	f.t.Helper()

	return dumpHome(f.t, f.home)
}

func dumpHome(t *testing.T, home string) string {
	t.Helper()

	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}

	var out strings.Builder

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "index.v"+ingest.Stamp()) || !strings.HasSuffix(name, ".db") {
			continue
		}

		fmt.Fprintf(&out, "== %s\n", strings.TrimPrefix(name, "index.v"+ingest.Stamp()))
		out.WriteString(dumpFile(t, filepath.Join(home, name)))
	}

	return out.String()
}

const (
	sessionsSQL = `SELECT id, root_id, kind, project, parent_id, tool_use_id, cwd, git_branch, title, first_prompt,
  agent_type, description, coalesce(started_at, ''), coalesce(ended_at, ''), n_prompts, n_events, files_touched,
  pr_urls FROM sessions ORDER BY id`
	eventsSQL = `SELECT session_id, uuid, block, part, kind, tool, tool_use_id, coalesce(ts, ''), parent_uuid,
  coalesce(tool_path, '-'), coalesce(tool_command, '-'), text FROM events ORDER BY session_id, uuid, block, part`
)

func dumpFile(t *testing.T, path string) string {
	t.Helper()

	conn, err := sqlite3.OpenFlags("file:"+path+"?mode=ro", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	var out strings.Builder

	for _, query := range []struct {
		sql  string
		cols int
	}{{sessionsSQL, 18}, {eventsSQL, 12}} {
		stmt, _, err := conn.Prepare(query.sql)
		if err != nil {
			t.Fatal(err)
		}

		for stmt.Step() {
			cells := make([]string, query.cols)
			for idx := range cells {
				cells[idx] = stmt.ColumnText(idx)
			}

			out.WriteString(strings.Join(cells, "|") + "\n")
		}

		err = stmt.Err()
		if err == nil {
			err = stmt.Close()
		}

		if err != nil {
			t.Fatal(err)
		}
	}

	return out.String()
}

// indexFiles lists every index file under home, with -wal and -shm.
func indexFiles(t *testing.T, home string) []string {
	t.Helper()

	matches, err := filepath.Glob(filepath.Join(home, "index.v*"))
	if err != nil {
		t.Fatal(err)
	}

	return matches
}

// rawContains reports whether any index file, WAL and SHM included, holds
// needle.
func rawContains(t *testing.T, home, needle string) bool {
	t.Helper()

	for _, path := range indexFiles(t, home) {
		data, err := os.ReadFile(path) //nolint:gosec // test path under t.TempDir
		if err != nil {
			t.Fatal(err)
		}

		if bytes.Contains(data, []byte(needle)) {
			return true
		}
	}

	return false
}

// homeContains scans every file under home, decompressing the archive's
// gzip files, for needle.
func homeContains(t *testing.T, home, needle string) bool {
	t.Helper()

	found := false

	err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		data, err := os.ReadFile(path) //nolint:gosec // test path under t.TempDir
		if err != nil {
			return err //nolint:wrapcheck // test helper
		}

		if strings.HasSuffix(path, ".gz") {
			data = gunzip(t, data)
		}

		found = found || bytes.Contains(data, []byte(needle))

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return found
}

func gunzip(t *testing.T, data []byte) []byte {
	t.Helper()

	rdr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	out, err := io.ReadAll(rdr)
	if err != nil {
		t.Fatal(err)
	}

	return out
}

// archiveText returns all decompressed archive content as one string.
func archiveText(t *testing.T, home string) string {
	t.Helper()

	var out strings.Builder

	err := filepath.WalkDir(filepath.Join(home, "archive"), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".gz") {
			data, readErr := os.ReadFile(path) //nolint:gosec // test path under t.TempDir
			if readErr != nil {
				return readErr //nolint:wrapcheck // test helper
			}

			out.Write(gunzip(t, data))
		}

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	return out.String()
}

func contains(list []string, want string) bool { return slices.Contains(list, want) }

func utf8Valid(text string) bool { return utf8.ValidString(text) }

// dumpConn reads event text back for the chunking test.
type dumpConn struct {
	t    *testing.T
	conn *sqlite3.Conn
}

func openDump(t *testing.T, home string) *dumpConn {
	t.Helper()

	shared := filepath.Join(home, "index.v"+ingest.Stamp()+".db")

	conn, err := sqlite3.OpenFlags("file:"+shared+"?mode=ro", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return &dumpConn{t: t, conn: conn}
}

func (d *dumpConn) joinedText(uuid string) string {
	d.t.Helper()

	stmt, _, err := d.conn.Prepare(`SELECT text FROM events WHERE uuid = ? ORDER BY part`)
	if err != nil {
		d.t.Fatal(err)
	}

	defer func() { _ = stmt.Close() }()

	err = stmt.BindText(1, uuid)
	if err != nil {
		d.t.Fatal(err)
	}

	var out strings.Builder

	for stmt.Step() {
		out.WriteString(stmt.ColumnText(0))
	}

	return out.String()
}

func (d *dumpConn) parts(uuid string) int {
	d.t.Helper()

	stmt, _, err := d.conn.Prepare(`SELECT count(*) FROM events WHERE uuid = ?`)
	if err != nil {
		d.t.Fatal(err)
	}

	defer func() { _ = stmt.Close() }()

	err = stmt.BindText(1, uuid)
	if err != nil {
		d.t.Fatal(err)
	}

	stmt.Step()

	return stmt.ColumnInt(0)
}

// newFixtureOn returns a second Syncer on the same home and projects dir.
func newFixtureOn(t *testing.T, fix *fixture) *ingest.Syncer {
	t.Helper()

	red, err := sharedRedactor()
	if err != nil {
		t.Fatal(err)
	}

	syn, err := ingest.New(ingest.Options{
		Home: fix.home, ProjectsDir: fix.projects, Config: fix.cfg, Redactor: red, Now: func() time.Time { return fix.now },
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = syn.Close() })

	return syn
}

func searchP(query, project, session string) store.SearchParams {
	var params store.SearchParams

	params.Query, params.Project, params.Session = query, project, session

	return params
}

func readP(session string) store.ReadParams {
	var params store.ReadParams

	params.Session = session

	return params
}

func listP(project string, subagents bool) store.ListParams {
	var params store.ListParams

	params.Project, params.IncludeSubagents = project, subagents

	return params
}

// compOf is the compartment of an isolated project key, "" when cfg doesn't
// isolate it.
func compOf(cfg config.Config, key string) string {
	if _, ok := cfg.Match(key); !ok {
		return ""
	}

	return config.CompartmentID(key)
}
