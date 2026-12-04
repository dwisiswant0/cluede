package store_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

var errBoom = errors.New("boom")

func TestIndexPath(t *testing.T) {
	t.Parallel()

	got, err := store.IndexPath("/h", "s1.p2", "")
	if err != nil || got != "/h/index.vs1.p2.db" {
		t.Errorf("shared = %q, %v", got, err)
	}

	got, err = store.IndexPath("/h", "s1.p2", "ab12")
	if err != nil || got != "/h/index.vs1.p2.iso-ab12.db" {
		t.Errorf("iso = %q, %v", got, err)
	}

	for _, bad := range [][2]string{{"", ""}, {"..", ""}, {"a/b", ""}, {"ok", "../x"}, {"ok", "a b"}, {"ok", ".."}} {
		_, err := store.IndexPath("/h", bad[0], bad[1])
		if !errors.Is(err, store.ErrBadName) {
			t.Errorf("IndexPath(%q, %q): err = %v, want ErrBadName", bad[0], bad[1], err)
		}
	}
}

func TestWriterCreatesPrivateFiles(t *testing.T) {
	t.Parallel()

	_, path := openWriter(t, "a.db")

	for _, suffix := range sidecars() {
		info, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatalf("stat %q: %v", suffix, err)
		}

		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Errorf("%s has mode %v, want no group/other access", filepath.Base(path+suffix), perm)
		}
	}
}

func TestMeta(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	got, found, err := wtr.GetMeta(store.MetaSchema)
	if err != nil || !found || got != store.Version {
		t.Errorf("schema meta = %q, %v, %v", got, found, err)
	}

	_, found, _ = wtr.GetMeta(store.MetaCutoff)
	if found {
		t.Error("unset meta key reported present")
	}

	for _, value := range []string{"2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"} {
		err = wtr.SetMeta(store.MetaCutoff, value)
		if err != nil {
			t.Fatal(err)
		}
	}

	got, _, _ = wtr.GetMeta(store.MetaCutoff)
	if got != "2026-12-02T00:00:00Z" {
		t.Errorf("cutoff = %q", got)
	}
}

func TestReopenChecksTheSchemaVersion(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "a.db")

	err := wtr.SetMeta(store.MetaCutoff, "kept")
	if err != nil {
		t.Fatal(err)
	}

	// Reopening keeps the data and accepts the same version.
	err = wtr.Close()
	if err != nil {
		t.Fatal(err)
	}

	again, err := store.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	got, _, _ := again.GetMeta(store.MetaCutoff)
	if got != "kept" {
		t.Errorf("cutoff after reopen = %q", got)
	}

	err = again.SetMeta(store.MetaSchema, "old")
	if err != nil {
		t.Fatal(err)
	}

	err = again.Close()
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.OpenWriter(path)
	if !errors.Is(err, store.ErrVersionMismatch) {
		t.Errorf("OpenWriter on a foreign schema: err = %v, want ErrVersionMismatch", err)
	}
}

func TestFileState(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	_, found, err := wtr.GetFile("/x")
	if found || err != nil {
		t.Fatalf("missing file: found=%v err=%v", found, err)
	}

	var want store.FileState

	want.Path, want.RootID, want.Gen, want.Offset, want.Size = "/x", "r", 2, 100, 120
	want.MTime, want.HeadSHA, want.TailSHA, want.Past = 5, "h", "t", true

	err = wtr.SetFile(want)
	if err != nil {
		t.Fatal(err)
	}

	want.Offset = 200

	err = wtr.SetFile(want)
	if err != nil {
		t.Fatal(err)
	}

	got, found, err := wtr.GetFile("/x")
	if err != nil || !found || got != want {
		t.Errorf("GetFile = %+v, %v, %v; want %+v", got, found, err, want)
	}
}

// insertAll applies the batches in order and returns the writer and the number
// of events that were new.
func insertAll(t *testing.T, batches ...[]store.Event) (*store.Writer, int) {
	t.Helper()

	wtr, _ := openWriter(t, "o.db")
	total := 0

	for _, batch := range batches {
		inserted, err := wtr.InsertEvents(batch)
		if err != nil {
			t.Fatal(err)
		}

		total += inserted
	}

	return wtr, total
}

// TestInsertDedupeIsOrderIndependent applies the same increments in two
// orders, with a copied record in two sessions, and requires the same rows by
// (session, uuid, block, part, text). Only seq may differ.
func TestInsertDedupeIsOrderIndependent(t *testing.T) {
	t.Parallel()

	firstBatch := []store.Event{ev("A", uuidU1, kindPrompt, "first", 1), ev("A", uuidU2, kindReply, "second", 2)}
	overlap := []store.Event{ev("A", uuidU2, kindReply, "second", 2), ev("A", "u3", kindReply, "third", 3)}
	// B is a continuation that copies A's u1 and u2.
	cont := []store.Event{
		ev("B", uuidU2, kindReply, "second", 2), ev("B", uuidU1, kindPrompt, "first", 1),
		ev("B", "u4", kindPrompt, "fourth", 4),
	}
	multi := ev("A", "u5", kindToolResult, "", 5)
	multi.Block = 1
	multi.Parts = []string{"p0", "p1", "p2"}

	wtr1, count1 := insertAll(t, firstBatch, overlap, cont, []store.Event{multi})
	wtr2, count2 := insertAll(t, []store.Event{multi}, cont, overlap, firstBatch, firstBatch)

	if count1 != 7 || count2 != 7 {
		t.Errorf("inserted counts = %d, %d; want 7 each (replays insert nothing)", count1, count2)
	}

	dump1, err := wtr1.Dump()
	if err != nil {
		t.Fatal(err)
	}

	dump2, err := wtr2.Dump()
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(dump1, dump2) {
		t.Errorf("row sets differ by order:\n%v\n%v", dump1, dump2)
	}

	if len(dump1) != 9 { // 6 single-part events + 3 parts
		t.Errorf("rows = %d, want 9: %v", len(dump1), dump1)
	}

	// seq is dense and unique per session, as navigation needs.
	for _, wtr := range []*store.Writer{wtr1, wtr2} {
		distinct := first(t, wtr, `SELECT count(DISTINCT seq) FROM events WHERE session_id = 'A'`)
		highest := first(t, wtr, `SELECT max(seq) FROM events WHERE session_id = 'A'`)

		if distinct != "4" || highest != "3" {
			t.Errorf("A has %s distinct seq, max %s; want 4 and 3", distinct, highest)
		}
	}
}

func TestInsertRejectsEmptyUUIDAndRollsBack(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	_, err := wtr.InsertEvents([]store.Event{
		ev(sessionS, uuidU1, kindPrompt, "ok", 1), ev(sessionS, "", kindPrompt, "bad", 2),
	})
	if !errors.Is(err, store.ErrEmptyUUID) {
		t.Fatalf("err = %v, want ErrEmptyUUID", err)
	}

	if got := first(t, wtr, `SELECT count(*) FROM events`); got != "0" {
		t.Errorf("rows after a failed batch = %s, want 0", got)
	}
}

func TestEventColumns(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	call := ev(sessionS, "c1", kindToolCall, "git status", 0)
	call.Tool, call.ToolUseID, call.ToolCommand = toolBash, toolUse1, "git status"
	call.TS = time.Date(2026, 12, 1, 3, 4, 5, 120_000_000, time.FixedZone("x", 7*3600))

	var noTime store.Event

	noTime.SessionID, noTime.UUID, noTime.Kind = sessionS, "c2", kindPrompt // no parts, zero time

	_, err := wtr.InsertEvents([]store.Event{call, noTime})
	if err != nil {
		t.Fatal(err)
	}

	const (
		fromC2 = `FROM events WHERE uuid = 'c2'`
		fromC1 = `FROM events WHERE uuid = 'c1'`
	)

	checks := map[string]string{
		`SELECT ts ` + fromC1:         "2026-11-30T20:04:05.120000000Z",
		`SELECT ts IS NULL ` + fromC2: "1",
		`SELECT count(*) ` + fromC2 + ` AND part = 0 AND text = '' AND chars = 0`: "1",
		`SELECT tool_path IS NULL AND tool_command IS NULL ` + fromC2:             "1",
	}

	for sql, want := range checks {
		if got := first(t, wtr, sql); got != want {
			t.Errorf("%s = %q, want %q", sql, got, want)
		}
	}

	use, found, err := wtr.LookupToolUse(toolUse1)

	var wantUse store.ToolUse

	wantUse.Tool, wantUse.Command = toolBash, "git status"

	if err != nil || !found || use != wantUse {
		t.Errorf("LookupToolUse = %+v, %v, %v", use, found, err)
	}

	_, found, _ = wtr.LookupToolUse("nope")
	if found {
		t.Error("LookupToolUse found an unknown id")
	}
}

func TestLookupToolUseIsDeterministicAcrossCopies(t *testing.T) {
	t.Parallel()

	for _, order := range [][]string{{"A", "B"}, {"B", "A"}} {
		wtr, _ := openWriter(t, "a.db")

		for _, session := range order {
			call := ev(session, "c1", kindToolCall, "x", 0)
			call.Tool, call.ToolUseID, call.ToolPath = "Read", "tu", "/from/"+session

			_, err := wtr.InsertEvents([]store.Event{call})
			if err != nil {
				t.Fatal(err)
			}
		}

		use, _, _ := wtr.LookupToolUse("tu")
		if use.Path != "/from/A" {
			t.Errorf("order %v: path = %q, want /from/A", order, use.Path)
		}
	}
}

func TestUpsertSessionDerivesStatsAndMerges(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	// The later increment arrives first.
	later := sess(sessionS, projectP)
	later.Title, later.FilesTouched, later.PRURLs = "t1", []string{"b.go", "a.go"}, []string{"u2"}
	seed(t, wtr, later, ev(sessionS, "u3", kindPrompt, "late prompt", 30), ev(sessionS, "u4", kindReply, "r", 40))

	earlier := sess(sessionS, "")
	earlier.Cwd, earlier.FilesTouched, earlier.PRURLs = "/p/sub", []string{"a.go", "c.go"}, []string{"u1"}
	seed(t, wtr, earlier,
		ev(sessionS, uuidU1, kindPrompt, "the first prompt", 10), ev(sessionS, uuidU1, kindPrompt, "the first prompt", 10),
		ev(sessionS, uuidU2, kindReply, "r", 20))

	want := map[string]string{
		"n_events": "4", "n_prompts": "2", "started_at": "2026-12-01T10:00:10.000000000Z",
		"ended_at": "2026-12-01T10:00:40.000000000Z", "first_prompt": "the first prompt", "project": projectP,
		"cwd": "/p/sub", "title": "t1", "kind": kindMainStr, "files_touched": `["a.go","b.go","c.go"]`,
		"pr_urls": `["u1","u2"]`,
	}

	for col, wantVal := range want {
		if got := first(t, wtr, `SELECT `+col+` FROM sessions WHERE id = 's'`); got != wantVal {
			t.Errorf("%s = %q, want %q", col, got, wantVal)
		}
	}

	// Empty fields don't clobber stored values; non-empty ones replace them.
	retitle := sess(sessionS, "")
	retitle.Title = "t2"
	seed(t, wtr, retitle)

	got := first(t, wtr, `SELECT title || project FROM sessions WHERE id = 's'`)
	if got != "t2/p" {
		t.Errorf("title+project = %q, want %q", got, "t2/p")
	}
}

func TestRootIDDefaultsAndSticks(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	seed(t, wtr, sess("m", ""))
	seed(t, wtr, subagent("a1", "m", ""))
	seed(t, wtr, sess("a1", "")) // a later increment without the root keeps it

	got := first(t, wtr, `SELECT group_concat(id || '>' || root_id || ':' || kind)
FROM (SELECT id, root_id, kind FROM sessions ORDER BY id)`)
	if got != "a1>m:subagent,m>m:main" {
		t.Errorf("sessions = %q", got)
	}
}

func TestUpdateRollsBack(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	err := wtr.Update(func() error {
		_, err := wtr.InsertEvents([]store.Event{ev(sessionS, "u", kindPrompt, "x", 1)})
		if err != nil {
			return err //nolint:wrapcheck // test helper
		}

		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v", err)
	}

	if got := first(t, wtr, `SELECT count(*) FROM events`); got != "0" {
		t.Errorf("rows after rollback = %s", got)
	}
}

func TestCwdsKeepEarliest(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	var zero time.Time

	for _, batch := range []map[string]time.Time{
		{"/a": at(50), "/b": zero},
		{"/a": at(10), "/b": at(5)}, // earlier wins; a known time replaces unknown
		{"/a": at(30), "/b": zero},  // later or unknown never replaces
	} {
		err := wtr.AddCwds("r", batch)
		if err != nil {
			t.Fatal(err)
		}
	}

	got, err := wtr.Cwds("r")
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 2 || !got["/a"].Equal(at(10)) || !got["/b"].Equal(at(5)) {
		t.Errorf("Cwds = %v", got)
	}

	err = wtr.AddCwds("r", map[string]time.Time{"/unknown": zero})
	if err != nil {
		t.Fatal(err)
	}

	got, _ = wtr.Cwds("r")
	if !got["/unknown"].IsZero() || len(got) != 3 {
		t.Errorf("Cwds with unknown = %v", got)
	}
}

func TestHasRootAndFilesForRoot(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	found, err := wtr.HasRoot("r")
	if found || err != nil {
		t.Fatalf("HasRoot on empty = %v, %v", found, err)
	}

	var state store.FileState

	state.Path, state.RootID = "/f", "r"

	err = wtr.SetFile(state)
	if err != nil {
		t.Fatal(err)
	}

	found, _ = wtr.HasRoot("r")
	if !found {
		t.Error("HasRoot after SetFile = false")
	}

	files, err := wtr.FilesForRoot("r")
	if err != nil || len(files) != 1 || files[0].Path != "/f" {
		t.Errorf("FilesForRoot = %v, %v", files, err)
	}
}

func TestAgentSchemaNamesEveryAgentColumn(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	schema := store.AgentSchema

	for _, table := range []string{"sessions", "events"} {
		cols := first(t, wtr, `SELECT group_concat(name) FROM pragma_table_info('`+table+`')`)

		for col := range strings.SplitSeq(cols, ",") {
			if !strings.Contains(schema, col) {
				t.Errorf("AgentSchema doesn't mention %s.%s", table, col)
			}
		}
	}

	for _, internal := range []string{"files(", "session_cwds"} {
		if strings.Contains(schema, internal) {
			t.Errorf("AgentSchema mentions internal table %s", internal)
		}
	}
}

// Cwd, git branch and project are the minimum over every increment, so the
// order the increments arrive in doesn't change them.
func TestSessionStartFieldsAreOrderIndependent(t *testing.T) {
	t.Parallel()

	type start struct {
		cwd, branch, project string
		sec                  int
	}

	starts := []start{{"/p/b", "br-b", "/p", 20}, {"/p/a", "br-a", "/p", 10}, {"/q/z", "br-z", "/q", 10}}

	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 0, 2}} {
		wtr, _ := openWriter(t, "a.db")

		for _, idx := range order {
			inc := sess(sessionS, starts[idx].project)
			inc.Cwd, inc.CwdAt = starts[idx].cwd, at(starts[idx].sec)
			inc.GitBranch, inc.GitBranchAt = starts[idx].branch, at(starts[idx].sec)
			seed(t, wtr, inc)
		}

		// at(10) is a tie between /p/a and /q/z; the smaller value wins.
		got := first(t, wtr, `SELECT cwd || ' ' || git_branch || ' ' || project FROM sessions WHERE id = 's'`)
		if got != "/p/a br-a /p" {
			t.Errorf("order %v: got %q", order, got)
		}
	}
}

func TestParentIDKeepsTheFirstValue(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	for _, parent := range []string{"p1", "", "p2"} {
		inc := sess(sessionS, "")
		inc.ParentID = parent
		seed(t, wtr, inc)
	}

	if got := first(t, wtr, `SELECT parent_id FROM sessions WHERE id = 's'`); got != "p1" {
		t.Errorf("parent_id = %q, want p1", got)
	}
}

func TestSessionsForRootAndSharedUUIDs(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	main := sess("m", projectP)
	main.Title = "main title"
	seed(t, wtr, main, ev("m", "u1", kindPrompt, "a", 1), ev("m", "u2", kindReply, "b", 2))
	seed(t, wtr, subagent("a1", "m", projectP), ev("a1", "u3", kindReply, "c", 3))
	seed(t, wtr, sess("fork", projectP), ev("fork", "u1", kindPrompt, "a", 1), ev("fork", "u2", kindReply, "b", 2),
		ev("fork", "u9", kindReply, "own", 5))

	got, err := wtr.SessionsForRoot("m")
	if err != nil {
		t.Fatal(err)
	}

	want := []store.SessionSummary{
		{ID: "a1", Kind: kindSubagent, Title: "", NEvents: 1},
		{ID: "m", Kind: kindMainStr, Title: "main title", NEvents: 2},
	}
	if !slices.Equal(got, want) {
		t.Errorf("SessionsForRoot = %+v, want %+v", got, want)
	}

	shared, err := wtr.SharedUUIDSessions("m")
	if err != nil {
		t.Fatal(err)
	}

	if len(shared) != 1 || shared["fork"] != 2 {
		t.Errorf("SharedUUIDSessions = %v, want fork:2", shared)
	}
}

func TestUpsertRejectsSubagentWithoutRoot(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	orphan := sess("a1", projectP)
	orphan.Kind = kindSubagent // no RootID: DeleteRoot could never find it

	err := wtr.UpsertSession(orphan)
	if !errors.Is(err, store.ErrNoRoot) {
		t.Fatalf("err = %v, want ErrNoRoot", err)
	}

	if got := first(t, wtr, `SELECT count(*) FROM sessions`); got != "0" {
		t.Errorf("rows after rejected upsert = %s", got)
	}
}

func TestUpdateRejectsEventsWithoutSessionRow(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	err := wtr.Update(func() error {
		_, err := wtr.InsertEvents([]store.Event{ev("ghost", "u1", kindPrompt, "text", 1)})

		return err //nolint:wrapcheck // test helper
	})
	if !errors.Is(err, store.ErrOrphanEvents) {
		t.Fatalf("err = %v, want ErrOrphanEvents", err)
	}

	if got := first(t, wtr, `SELECT count(*) FROM events`); got != "0" {
		t.Errorf("events committed without a session row: %s", got)
	}

	// With its row in the same Update the batch is accepted.
	seed(t, wtr, sess("ghost", projectP), ev("ghost", "u1", kindPrompt, "text", 1))
}

func TestDeleteRootLeavesNothingOfTheRoot(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	seed(t, wtr, sess("m", projectP), ev("m", "u1", kindPrompt, "gonecanary", 1))
	seed(t, wtr, subagent("a1", "m", projectP), ev("a1", "u2", kindReply, "gonecanary too", 2))
	seed(t, wtr, sess("other", projectP), ev("other", "u3", kindReply, "stays", 3))

	_, err := wtr.DeleteRoot(t.Context(), "m")
	if err != nil {
		t.Fatal(err)
	}

	for _, sql := range []string{
		`SELECT count(*) FROM events WHERE session_id IN ('m', 'a1')`,
		`SELECT count(*) FROM events WHERE session_id NOT IN (SELECT id FROM sessions)`,
		`SELECT count(*) FROM events_fts WHERE events_fts MATCH 'gonecanary'`,
	} {
		if got := first(t, wtr, sql); got != "0" {
			t.Errorf("%s = %s", sql, got)
		}
	}

	if got := first(t, wtr, `SELECT count(*) FROM events`); got != "1" {
		t.Errorf("events = %s, want the other session's only", got)
	}
}

func TestFirstPromptPrefersAKnownTimestamp(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	undated := ev(sessionS, "u0", kindPrompt, "undated", 0)
	undated.TS = time.Time{}

	seed(t, wtr, sess(sessionS, projectP), undated, ev(sessionS, uuidU1, kindPrompt, "dated", 5))

	if got := first(t, wtr, `SELECT first_prompt FROM sessions WHERE id = 's'`); got != "dated" {
		t.Errorf("first_prompt = %q, want the earliest dated prompt", got)
	}
}

func TestListEntriesWithInvalidUTF8AreStored(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	bad := sess(sessionS, projectP)
	bad.FilesTouched = []string{"/p/\xff.go"}
	bad.PRURLs = []string{"https://x/\xfe"}

	seed(t, wtr, bad, ev(sessionS, uuidU1, kindPrompt, "x", 1))
	seed(t, wtr, bad, ev(sessionS, uuidU2, kindPrompt, "y", 2)) // a later increment merges with the stored list

	if got := first(t, wtr, `SELECT files_touched FROM sessions WHERE id = 's'`); !strings.Contains(got, "/p/") {
		t.Errorf("files_touched = %q", got)
	}
}

func TestHasEventsAndCheckpoint(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	has, err := wtr.HasEvents()
	if err != nil || has {
		t.Fatalf("HasEvents on an empty file = %v, %v", has, err)
	}

	seed(t, wtr, sess("m", projectP), ev("m", "u1", kindPrompt, "text", 1))

	has, err = wtr.HasEvents()
	if err != nil || !has {
		t.Fatalf("HasEvents = %v, %v", has, err)
	}

	err = wtr.Checkpoint(t.Context())
	if err != nil {
		t.Errorf("Checkpoint: %v", err)
	}

	err = wtr.Update(func() error { return wtr.Checkpoint(t.Context()) })
	if !errors.Is(err, store.ErrInTransaction) {
		t.Errorf("Checkpoint inside Update = %v, want ErrInTransaction", err)
	}
}

func TestToolResultRuleIsStoredWithTheCallAndLookedUp(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "a.db")

	call := ev("m", "c1", "tool_call", "env", 1)
	call.Tool, call.ToolUseID, call.ToolCommand, call.ToolResultRule = toolBash, toolUse1, "env", "secret-command"

	plain := ev("m", "c2", "tool_call", "ls", 2)
	plain.Tool, plain.ToolUseID, plain.ToolCommand = toolBash, "tu2", "ls"

	seed(t, wtr, sess("m", projectP), call, plain)

	use, found, err := wtr.LookupToolUse(toolUse1)
	if err != nil || !found || use.ResultRule != "secret-command" {
		t.Errorf("LookupToolUse(tu1) = %+v, %v, %v", use, found, err)
	}

	use, _, _ = wtr.LookupToolUse("tu2")
	if use.ResultRule != "" {
		t.Errorf("LookupToolUse(tu2).ResultRule = %q, want empty", use.ResultRule)
	}

	if got := first(t, wtr, `SELECT tool_result_rule IS NULL FROM events WHERE uuid = 'c2'`); got != "1" {
		t.Errorf("a call with no verdict stores %q, want NULL", got)
	}
}

func TestReplaceToolResultsOverwritesTheStoredText(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "a.db")

	result := ev("m", "r1", "tool_result", "", 2)
	result.ToolUseID = toolUse1
	result.Parts = []string{"first part resultcanary", "second part resultcanary"}

	other := ev("m", "r2", "tool_result", "left alone", 3)
	other.ToolUseID = "tu2"

	seed(t, wtr, sess("m", projectP), ev("m", "u1", kindPrompt, "hello", 1), result, other)

	var replaced int

	err := wtr.Update(func() error {
		var err error

		replaced, err = wtr.ReplaceToolResults(toolUse1, redactedMarker)

		return err //nolint:wrapcheck // test helper
	})
	if err != nil || replaced != 1 {
		t.Fatalf("ReplaceToolResults = %d, %v, want 1", replaced, err)
	}

	for sql, want := range map[string]string{
		`SELECT count(*) FROM events WHERE uuid = 'r1'`:                                       "1",
		`SELECT text FROM events WHERE uuid = 'r1'`:                                           redactedMarker,
		`SELECT chars FROM events WHERE uuid = 'r1'`:                                          "25",
		`SELECT count(*) FROM events_fts WHERE events_fts MATCH 'resultcanary'`:               "0",
		`SELECT count(*) FROM events_fts WHERE events_fts MATCH 'redacted'`:                   "1",
		`SELECT text FROM events WHERE uuid = 'r2'`:                                           "left alone",
		`SELECT n_events FROM sessions WHERE id = 'm'`:                                        "3",
		`SELECT count(*) FROM events WHERE kind = 'tool_result' AND part = 0 AND uuid = 'r1'`: "1",
	} {
		if got := first(t, wtr, sql); got != want {
			t.Errorf("%s = %q, want %q", sql, got, want)
		}
	}

	// Doing it again changes nothing.
	err = wtr.Update(func() error {
		var err error

		replaced, err = wtr.ReplaceToolResults(toolUse1, redactedMarker)

		return err //nolint:wrapcheck // test helper
	})
	if err != nil || replaced != 0 {
		t.Errorf("second ReplaceToolResults = %d, %v, want 0", replaced, err)
	}

	err = wtr.Checkpoint(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if found := leaks(t, path, "resultcanary"); len(found) != 0 {
		t.Errorf("the replaced text is still in %v", found)
	}
}
