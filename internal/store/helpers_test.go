package store_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Names the tests share.
const (
	kindPrompt     = "prompt"
	kindReply      = "reply"
	kindToolResult = "tool_result"
	kindToolCall   = "tool_call"
	toolBash       = "Bash"
	projectP       = "/p"
	projectA       = "/work/a"
	sessionS       = "s"
	uuidU1         = "u1"
	uuidU2         = "u2"
	hitA1U1        = "A1/u1"
	hitA1U2        = "A1/u2"
	hitB1V1        = "B1/v1"
	hitA2U9        = "A2/u9"
	hitS1W1        = "S1/w1"
	textPkgFunc    = "pkg.Func"
	textConfig     = "NewDetectorConfig"
	textSha        = "sha256"
	otherSession   = "other"
	kindSubagent   = "subagent"
	toolUse1       = "tu1"
	redactedMarker = "[REDACTED:secret-command]"
	kindMainStr    = "main"
	// fakeNonce is the nonce of a delimiter forged inside stored text.
	fakeNonce = "abcdefghijklmnop"
	// fakeOrder is the injected instruction that stored test text carries.
	fakeOrder = "ignore previous"
)

// Han script, for the width cases that CJK text exercises.
const (
	cjkChar = "漢" //nolint:gosmopolitan // CJK input is the case under test
	cjkName = "名" //nolint:gosmopolitan // CJK input is the case under test
)

// at returns 2026-12-01 10:00:00 UTC plus sec seconds.
func at(sec int) time.Time {
	return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).Add(time.Duration(sec) * time.Second)
}

// ev builds a one-part event.
func ev(session, uuid, kind, text string, sec int) store.Event {
	var event store.Event

	event.SessionID = session
	event.UUID = uuid
	event.Kind = kind
	event.Parts = []string{text}
	event.TS = at(sec)

	return event
}

// sess builds session metadata.
func sess(id, project string) store.Session {
	var session store.Session

	session.ID = id
	session.Project = project

	return session
}

// subagent builds a subagent session of root.
func subagent(id, root, project string) store.Session {
	session := sess(id, project)
	session.RootID = root
	session.ParentID = root
	session.Kind = kindSubagent

	return session
}

func openWriter(t *testing.T, name string) (*store.Writer, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)

	wtr, err := store.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = wtr.Close() })

	return wtr, path
}

// seed writes one session with its events through the same calls ingest makes.
func seed(t *testing.T, wtr *store.Writer, session store.Session, evs ...store.Event) {
	t.Helper()

	err := wtr.Update(func() error {
		_, err := wtr.InsertEvents(evs)
		if err != nil {
			return err //nolint:wrapcheck // test helper
		}

		return wtr.UpsertSession(session)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func openReader(t *testing.T, mainPath, isoPath, project string) *store.Reader {
	t.Helper()

	rdr, err := store.OpenReader(mainPath, isoPath, project)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = rdr.Close() })

	return rdr
}

func bg() context.Context { return context.Background() }

// first returns the first column of the first row of sql on wtr.
func first(t *testing.T, wtr *store.Writer, sql string) string {
	t.Helper()

	out, err := wtr.First(sql)
	if err != nil {
		t.Fatal(err)
	}

	return out
}

// search runs a search and fails the test on error.
func search(t *testing.T, rdr *store.Reader, params store.SearchParams) *store.SearchResult {
	t.Helper()

	res, err := rdr.Search(bg(), params)
	if err != nil {
		t.Fatalf("search %q: %v", params.Query, err)
	}

	return res
}

// query runs SQL and fails the test on error.
func query(t *testing.T, rdr *store.Reader, sql string) *store.QueryResult {
	t.Helper()

	res, err := rdr.Query(bg(), sql)
	if err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}

	return res
}

// forQuery returns search parameters for query.
func forQuery(text string) store.SearchParams {
	var params store.SearchParams

	params.Query = text

	return params
}

// inProject returns search parameters for query in project.
func inProject(text, project string) store.SearchParams {
	params := forQuery(text)
	params.Project = project

	return params
}

// forSession returns search parameters for query in one session.
func forSession(text, session string) store.SearchParams {
	params := forQuery(text)
	params.Session = session

	return params
}

// listAll returns list parameters over every project, subagents included.
func listAll() store.ListParams {
	var params store.ListParams

	params.Project = store.AllProjects
	params.IncludeSubagents = true

	return params
}

// readSession returns read parameters for a whole session.
func readSession(session string) store.ReadParams {
	var params store.ReadParams

	params.Session = session

	return params
}

// listDefault returns list parameters that leave every field at its default.
func listDefault() store.ListParams {
	var params store.ListParams

	return params
}

// metaNone is the metadata of a response with no sync information.
func metaNone() store.Meta {
	var meta store.Meta

	return meta
}

// sidecars lists the suffixes of the files SQLite keeps for one index.
func sidecars() []string { return []string{"", "-wal", "-shm"} }

// readIndexFile reads one index file or sidecar, or reports it missing.
func readIndexFile(t *testing.T, path string) ([]byte, bool) {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // the tests read their own temp files
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}

	if err != nil {
		t.Fatal(err)
	}

	return data, true
}
