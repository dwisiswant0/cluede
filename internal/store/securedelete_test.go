package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// leaks reports which of the index file, its -wal and its -shm contain
// needle. A missing file counts as absent.
func leaks(t *testing.T, path, needle string) []string {
	t.Helper()

	var found []string

	for _, suffix := range sidecars() {
		data, present := readIndexFile(t, path+suffix)
		if present && bytes.Contains(data, []byte(needle)) {
			found = append(found, "db"+suffix)
		}
	}

	return found
}

const (
	wordCanary = "zqcanaryv7k2m9x4"
	longCanary = "zqlongcanary5w8n3p1"
	metaCanary = "zqmetacanary2h6j0r"
	cmdCanary  = "zqcmdcanary9d4f8s"
)

// plantCanaries fills a writer with a session to keep and a root "gone" whose
// rows hold the canaries in several shapes: a token, a long multi-part text
// that spills into overflow pages, metadata, bookkeeping rows and a tool
// command. It commits several times, so the canaries sit in more than one
// FTS5 segment.
func plantCanaries(t *testing.T, wtr *store.Writer) {
	t.Helper()

	for round := range 4 {
		keep := make([]store.Event, 0, 60)

		for idx := range 60 {
			text := fmt.Sprintf("keep this filler words number%d alpha beta gamma", idx)
			keep = append(keep, ev("keep", fmt.Sprintf("k%d-%d", round, idx), kindReply, text, idx))
		}

		seed(t, wtr, sess("keep", "/keep"), keep...)

		gone := sess("gone", "/gone/"+metaCanary)
		gone.Title = "title " + metaCanary
		gone.FilesTouched = []string{"/f/" + metaCanary}

		call := ev("gone", fmt.Sprintf("g%db", round), kindToolCall, "", round)
		call.Tool, call.ToolUseID = toolBash, fmt.Sprintf("t%d", round)
		call.ToolCommand, call.ToolPath = "curl "+cmdCanary, "/p/"+cmdCanary
		call.Parts = []string{
			strings.Repeat("lorem ipsum ", 700) + longCanary + strings.Repeat(" dolor sit ", 700), "second " + longCanary,
		}

		prompt := fmt.Sprintf("password is %s keep it safe %d", wordCanary, round)

		seed(t, wtr, gone, ev("gone", fmt.Sprintf("g%da", round), kindPrompt, prompt, round), call)
	}

	var state store.FileState

	state.Path, state.RootID = "/src/"+metaCanary+".jsonl", "gone"

	err := wtr.SetFile(state)
	if err != nil {
		t.Fatal(err)
	}

	err = wtr.AddCwds("gone", map[string]time.Time{"/cwd/" + metaCanary: at(1)})
	if err != nil {
		t.Fatal(err)
	}
}

func allCanaries() []string { return []string{wordCanary, longCanary, metaCanary, cmdCanary} }

// TestDeleteRootLeavesNoCanaryBytes deletes the root and scans the raw db,
// -wal and -shm, open and closed.
func TestDeleteRootLeavesNoCanaryBytes(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "sd.db")
	plantCanaries(t, wtr)

	// Flush so the canaries are in the db file, not only the WAL, and check
	// the scan can see them: a negative control.
	err := wtr.Checkpoint(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	for _, canary := range allCanaries() {
		if found := leaks(t, path, canary); !slices.Contains(found, "db") {
			t.Fatalf("control: %s not in the db file before delete", canary)
		}
	}

	_, err = wtr.DeleteRoot(t.Context(), "gone")
	if err != nil {
		t.Fatal(err)
	}

	requireNoCanaries(t, path, "while open")

	if got := first(t, wtr, `SELECT count(*) FROM events_fts WHERE events_fts MATCH 'filler'`); got != "240" {
		t.Errorf("surviving rows = %s, want 240", got)
	}

	err = wtr.Exec(`INSERT INTO events_fts(events_fts, rank) VALUES('integrity-check', 1)`)
	if err != nil {
		t.Errorf("fts5 integrity-check after delete: %v", err)
	}

	err = wtr.Close()
	if err != nil {
		t.Fatal(err)
	}

	requireNoCanaries(t, path, "after close")
}

func requireNoCanaries(t *testing.T, path, when string) {
	t.Helper()

	for _, canary := range allCanaries() {
		if found := leaks(t, path, canary); len(found) > 0 {
			t.Errorf("%s survived DeleteRoot %s: %v", canary, when, found)
		}
	}
}

// TestSecureDeleteNegativeControl shows the canary does stay behind when
// neither secure-delete setting is on, so the test above can fail.
func TestSecureDeleteNegativeControl(t *testing.T) {
	t.Parallel()

	const canary = "zqnegcontrol3b7c1"

	wtr, path := openWriter(t, "nc.db")
	seed(t, wtr, sess("gone", ""), ev("gone", "u", kindPrompt, "password "+canary, 1))

	for _, sql := range []string{
		`PRAGMA secure_delete=OFF`,
		`INSERT INTO events_fts(events_fts, rank) VALUES('secure-delete', 0)`,
	} {
		err := wtr.Exec(sql)
		if err != nil {
			t.Fatal(err)
		}
	}

	err := wtr.Checkpoint(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	_, err = wtr.DeleteRoot(t.Context(), "gone")
	if err != nil {
		t.Fatal(err)
	}

	if found := leaks(t, path, canary); len(found) == 0 {
		t.Error("canary vanished without secure delete; the scan can't detect leaks")
	}
}

func TestBothSecureDeleteKnobsAreOnByDefault(t *testing.T) {
	t.Parallel()

	wtr, _ := openWriter(t, "k.db")

	if got := first(t, wtr, `PRAGMA secure_delete`); got != "1" {
		t.Errorf("PRAGMA secure_delete = %s, want 1", got)
	}

	if got := first(t, wtr, `SELECT v FROM events_fts_config WHERE k = 'secure-delete'`); got != "1" {
		t.Errorf("fts5 secure-delete = %q, want 1", got)
	}
}

const rootMain = "main1"

// rootFixture holds two roots: rootMain with two subagents, and otherSession.
func rootFixture(t *testing.T) *store.Writer {
	t.Helper()

	wtr, _ := openWriter(t, "a.db")

	seed(t, wtr, sess(rootMain, projectP), ev(rootMain, uuidU1, kindPrompt, "delete alpha", 1))
	seed(t, wtr, subagent("sub1", rootMain, ""), ev("sub1", uuidU1, kindReply, "subagent alpha", 2))
	seed(t, wtr, subagent("sub2", rootMain, ""), ev("sub2", uuidU1, kindReply, "nested alpha", 3))
	seed(t, wtr, sess(otherSession, projectP), ev(otherSession, uuidU1, kindPrompt, "alpha stays", 4))

	for path, root := range map[string]string{"/a": rootMain, "/b": rootMain, "/c": otherSession} {
		var state store.FileState

		state.Path, state.RootID = path, root

		err := wtr.SetFile(state)
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, root := range []string{rootMain, otherSession} {
		err := wtr.AddCwds(root, map[string]time.Time{"/x": at(1)})
		if err != nil {
			t.Fatal(err)
		}
	}

	return wtr
}

func TestDeleteRootRefusesToRunInsideUpdate(t *testing.T) {
	t.Parallel()

	wtr := rootFixture(t)

	err := wtr.Update(func() error {
		_, err := wtr.DeleteRoot(t.Context(), rootMain)

		return err //nolint:wrapcheck // the test inspects the sentinel
	})
	if !errors.Is(err, store.ErrInTransaction) {
		t.Fatalf("DeleteRoot inside Update: err = %v, want ErrInTransaction", err)
	}
}

func TestDeleteRootRemovesSubagentsAndBookkeeping(t *testing.T) {
	t.Parallel()

	wtr := rootFixture(t)

	deleted, err := wtr.DeleteRoot(t.Context(), rootMain)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Join(deleted, ",") != rootMain+",sub1,sub2" {
		t.Errorf("deleted = %v", deleted)
	}

	left := map[string]string{
		`SELECT group_concat(id) FROM sessions`:                          otherSession,
		`SELECT group_concat(path) FROM files`:                           "/c",
		`SELECT group_concat(root_id) FROM session_cwds`:                 otherSession,
		`SELECT count(*) FROM events_fts WHERE events_fts MATCH 'alpha'`: "1",
	}

	for sql, want := range left {
		if got := first(t, wtr, sql); got != want {
			t.Errorf("%s = %q, want %q", sql, got, want)
		}
	}

	for root, want := range map[string]bool{rootMain: false, otherSession: true} {
		found, err := wtr.HasRoot(root)
		if err != nil || found != want {
			t.Errorf("HasRoot(%s) = %v, %v; want %v", root, found, err, want)
		}
	}

	err = wtr.Exec(`INSERT INTO events_fts(events_fts, rank) VALUES('integrity-check', 1)`)
	if err != nil {
		t.Errorf("fts5 integrity-check: %v", err)
	}
}

// TestDeleteRootFailsLoudlyWhenAReaderBlocksTheCheckpoint holds a read
// transaction open on another connection so the WAL can't be truncated.
func TestDeleteRootFailsLoudlyWhenAReaderBlocksTheCheckpoint(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "cp.db")
	seed(t, wtr, sess("gone", ""), ev("gone", "u", kindPrompt, "text", 1))

	release, err := openReader(t, path, "", projectP).HoldSnapshot()
	if err != nil {
		t.Fatal(err)
	}

	// New writes land in the WAL after the reader's snapshot, so a TRUNCATE
	// checkpoint can't finish.
	seed(t, wtr, sess("later", ""), ev("later", "u", kindPrompt, "newer", 2))

	err = wtr.SetBusyTimeout(200 * time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}

	_, err = wtr.DeleteRoot(t.Context(), "gone")
	if !errors.Is(err, store.ErrCheckpointIncomplete) {
		t.Fatalf("err = %v, want ErrCheckpointIncomplete", err)
	}

	// Once the reader lets go, the same call completes.
	err = release()
	if err != nil {
		t.Fatal(err)
	}

	_, err = wtr.DeleteRoot(t.Context(), "gone")
	if err != nil {
		t.Errorf("after the reader released its snapshot: %v", err)
	}
}

// A checkpoint that a reader blocks must stop when its context ends, not wait
// out the 10 second busy timeout.
func TestCheckpointContextEndsTheWaitForAReader(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "cp.db")
	seed(t, wtr, sess("gone", ""), ev("gone", "u", kindPrompt, "text", 1))

	release, err := openReader(t, path, "", projectP).HoldSnapshot()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = release() })

	seed(t, wtr, sess("later", ""), ev("later", "u", kindPrompt, "newer", 2))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()

	err = wtr.Checkpoint(ctx)
	if !errors.Is(err, store.ErrCheckpointIncomplete) {
		t.Fatalf("err = %v, want ErrCheckpointIncomplete", err)
	}

	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the checkpoint waited %v past its context", took)
	}

	// The interrupt is not sticky: later work on the connection runs.
	seed(t, wtr, sess("after", ""), ev("after", "u", kindPrompt, "still works", 3))
}
