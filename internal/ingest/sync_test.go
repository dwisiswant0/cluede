package ingest_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/config" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func mustContain(t *testing.T, haystack string, needles ...string) {
	t.Helper()

	for _, needle := range needles {
		if !strings.Contains(haystack, needle) {
			t.Errorf("missing %q in:\n%s", needle, haystack)
		}
	}
}

func mustNotContain(t *testing.T, haystack string, needles ...string) {
	t.Helper()

	for _, needle := range needles {
		if strings.Contains(haystack, needle) {
			t.Errorf("unexpected %q in:\n%s", needle, haystack)
		}
	}
}

func TestSyncIndexesAndAppends(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "first question"), rcd.reply("u2", 2, "first answer"))

	rep := fix.sync()
	if !rep.Complete || rep.EventsNew != 2 || rep.FilesIndexed != 1 || rep.FilesArchived != 1 || rep.SyncedAt.IsZero() {
		t.Fatalf("first sync: %+v", rep)
	}

	fix.appendTo(mainRel(sidA), rcd.prompt("u3", 3, "second question"))

	rep = fix.sync()
	if rep.EventsNew != 1 || rep.EventsByKind["prompt"] != 1 {
		t.Fatalf("append sync parsed more than the new line: %+v", rep)
	}

	mustContain(t, fix.dump(), "first question", "first answer", "second question")
}

func TestIdleSyncReadsNothing(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))
	fix.sync()

	rep := fix.sync()
	if rep.BytesRead != 0 || rep.FilesIndexed != 0 || !rep.Complete {
		t.Errorf("idle sync read bytes: %+v", rep)
	}
}

func TestPartialLastLineWaitsForItsNewline(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)
	second := rcd.reply("u2", 2, "half written")

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "whole line"))
	fix.appendRaw(mainRel(sidA), second[:len(second)/2])

	if rep := fix.sync(); rep.EventsNew != 1 {
		t.Fatalf("partial line was indexed: %+v", rep)
	}

	fix.appendRaw(mainRel(sidA), second[len(second)/2:]+"\n")

	if rep := fix.sync(); rep.EventsNew != 1 {
		t.Fatalf("completed line missed: %+v", rep)
	}

	mustContain(t, fix.dump(), "whole line", "half written")
}

func TestTruncateThenAppendKeepsEarlierEvents(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "one"), rcd.reply("u2", 2, "two"), rcd.reply("u3", 3, "three"))
	fix.sync()

	// Claude Code truncated the file after a streaming error and went on.
	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "one"), rcd.reply("u4", 4, "four"))

	rep := fix.sync()
	if rep.EventsNew != 1 {
		t.Fatalf("truncated file: %+v", rep)
	}

	mustContain(t, fix.dump(), "|one", "|two", "|three", "|four")
}

func TestChangedPrefixReparsesFromZero(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "original"), rcd.reply("u2", 2, "keep"))
	fix.sync()

	// Same length or longer, but the first lines differ: the offset can't be
	// trusted.
	fix.write(mainRel(sidA), rcd.prompt("v1", 1, "rewritten"), rcd.reply("u2", 2, "keep"), rcd.reply("v3", 3, "tail"))

	if rep := fix.sync(); rep.EventsNew != 2 {
		t.Fatalf("rewritten file: %+v", rep)
	}

	mustContain(t, fix.dump(), "|original", "|rewritten", "|tail")
}

func TestSetAsideThenNewFile(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "old one"), rcd.reply("u2", 2, "old two"), title(sidA, "old title"))
	fix.sync()

	err := os.Rename(fix.path(mainRel(sidA)), fix.path(mainRel(sidA)+".superseded-20261201"))
	if err != nil {
		t.Fatal(err)
	}

	fix.write(mainRel(sidA), rcd.prompt("u3", 3, "new three"), title(sidA, "new title"))

	rep := fix.sync()
	if !rep.Complete || rep.EventsNew != 1 {
		t.Fatalf("after set-aside: %+v", rep)
	}

	dump := fix.dump()
	mustContain(t, dump, "|old one", "|old two", "|new three", "|new title|")
	mustNotContain(t, dump, "|old title|")
}

func TestBelowThresholdArchivesOnlyWhenIdle(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.mtime = fix.now // still being written
	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "live"))

	rep := fix.sync()
	if rep.EventsNew != 1 || rep.FilesArchived != 0 {
		t.Fatalf("live file: %+v", rep)
	}

	_, err := os.Stat(filepath.Join(fix.home, "archive", projDir))
	if err == nil {
		t.Error("archive written for a live file below the threshold")
	}

	fix.now = fix.now.Add(11 * time.Minute)

	rep = fix.sync()
	if rep.FilesArchived != 1 || rep.EventsNew != 0 {
		t.Fatalf("idle file: %+v", rep)
	}

	mustContain(t, archiveText(t, fix.home), "live")
}

func TestSubagentSession(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	main := newRec(sidA, cwdPub, branchMain)
	agent := newRec(sidA, cwdPub, branchMain)
	rel := projDir + "/" + sidA + "/subagents/agent-a1b2c3.jsonl"

	fix.write(mainRel(sidA), main.prompt("u1", 1, "spawn"))
	fix.write(rel, agent.prompt("s1", 2, "research"), title(sidA, "ignored agent title"))
	fix.write(strings.TrimSuffix(rel, ".jsonl")+".meta.json",
		`{"agentType":"reviewer","description":"Review the change","toolUseId":"toolu_agent1"}`)

	fix.sync()

	mustContain(t, fix.dump(), "a1b2c3|"+sidA+"|subagent|"+cwdPub+"|"+sidA+"|toolu_agent1|", "reviewer|Review the change|")
}

func TestLongTextIsChunkedAfterRedaction(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)
	big := strings.Repeat("line of output\n", 3000)

	fix.write(mainRel(sidA), rcd.call("c1", 1, "tu1", "Bash", map[string]any{keyCommand: "make"}),
		rcd.result("r1", 2, "tu1", big))
	fix.sync()

	conn := openDump(t, fix.home)
	if got := conn.joinedText("r1"); got != big {
		t.Errorf("parts don't join to the text: %d vs %d bytes", len(got), len(big))
	}

	if parts := conn.parts("r1"); parts < 5 {
		t.Errorf("parts = %d, want the 45 KB text split near 8 KiB", parts)
	}
}

func TestChunkSplitsAtNewlinesThenRunes(t *testing.T) {
	t.Parallel()

	short := strings.Repeat("x", 16<<10)
	if parts := ingest.Chunk(short); len(parts) != 1 {
		t.Errorf("text at the limit split into %d parts", len(parts))
	}

	lines := strings.Repeat("0123456789\n", 3000)

	parts := ingest.Chunk(lines)
	if strings.Join(parts, "") != lines || len(parts) < 4 {
		t.Fatalf("lossless split failed: %d parts", len(parts))
	}

	for _, part := range parts[:len(parts)-1] {
		if len(part) > 8<<10 || !strings.HasSuffix(part, "\n") {
			t.Errorf("part of %d bytes doesn't end at a newline", len(part))
		}
	}

	noNewline := strings.Repeat("é", 20_000) // two bytes per rune
	for _, part := range ingest.Chunk(noNewline) {
		if !utf8Valid(part) {
			t.Fatal("a part cuts a rune in half")
		}
	}

	if strings.Join(ingest.Chunk(noNewline), "") != noNewline {
		t.Error("rune split is lossy")
	}
}

func TestSyncWithoutProjectsDirFails(t *testing.T) {
	t.Parallel()

	_, err := ingest.New(ingest.Options{
		Home: filepath.Join(t.TempDir(), "home"), ProjectsDir: filepath.Join(t.TempDir(), "missing"),
		Config: config.Config{Isolate: nil}, Redactor: nil, Now: nil,
	})
	if err == nil {
		t.Fatal("New accepted a missing projects dir")
	}
}

func TestFailedSyncIsNotComplete(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads files whatever their mode")
	}

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))

	err := os.Chmod(fix.path(mainRel(sidA)), 0)
	if err != nil {
		t.Fatal(err)
	}

	rep, err := fix.syn.Sync(t.Context(), time.Time{})
	if err == nil {
		t.Fatal("sync of an unreadable file succeeded")
	}

	if rep == nil || rep.Complete {
		t.Errorf("a failed sync reports Complete: %+v", rep)
	}
}
