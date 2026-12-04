package ingest_test

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestReindexParsesEachByteOnce checks that a fresh index reads bytes the
// archive and the source both hold only once, and still replays what only the
// archive holds: a rewritten source's older generation and a deleted source.
func TestReindexParsesEachByteOnce(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	recA := newRec(sidA, cwdPub, branchMain)
	recB := newRec(sidB, cwdPub, branchMain)
	recC := newRec(sidC, cwdPub, branchMain)

	oldA := []string{recA.prompt("a1", 1, "rewritten away"), recA.reply("a2", 2, "old tail")}
	newA := []string{
		recA.prompt("a3", 3, "rewritten in"), recA.reply("a4", 4, "new tail"), recA.reply("a5", 5, "more"),
	}
	onlyB := []string{recB.prompt("b1", 1, "source deleted later")}
	intactC := []string{recC.prompt("c1", 1, "intact"), recC.reply("c2", 2, "still here")}

	fix.write(mainRel(sidA), oldA...)
	fix.write(mainRel(sidB), onlyB...)
	fix.write(mainRel(sidC), intactC...)
	fix.sync()

	fix.write(mainRel(sidA), newA...)
	fix.sync() // archives the rewrite as generation 2

	want := fix.dump()

	err := os.Remove(fix.path(mainRel(sidB)))
	if err != nil {
		t.Fatal(err)
	}

	rep, err := fix.syn.Reindex(context.Background(), time.Time{})
	if err != nil || !rep.Complete {
		t.Fatalf("reindex: %+v, %v", rep, err)
	}

	if got := fix.dump(); got != want {
		t.Errorf("reindexed dump differs:\n--- got\n%s\n--- want\n%s", got, want)
	}

	// A: generation 1 plus the source. B: its only generation. C: the source.
	wantBytes := int64(0)
	for _, lines := range [][]string{oldA, newA, onlyB, intactC} {
		wantBytes += int64(len(joinLines(lines)))
	}

	if rep.BytesRead != wantBytes {
		t.Errorf("BytesRead = %d, want %d", rep.BytesRead, wantBytes)
	}
}

// A generation the replay leaves out because its source holds the same bytes
// is indexed when the source is read. If the source is not read in that run
// (here it was replaced by a symlink, which the sync's walk skips), the
// generation is replayed then, and the replay marker is not set early.
func TestSkippedGenerationIsReplayedWhenTheSourceIsNotRead(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)
	lines := []string{rcd.prompt("u1", 1, "only the archive will hold this "+canaryPre), rcd.reply("u2", 2, "reply")}

	fix.write(mainRel(sidA), lines...)
	fix.sync()

	// The source becomes a symlink to a copy: same bytes, but not a regular
	// file, so the walk of the projects directory doesn't list it.
	copyRel := projDir + "/copy.txt"
	fix.write(copyRel, lines...)

	err := os.Remove(fix.path(mainRel(sidA)))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink("copy.txt", fix.path(mainRel(sidA)))
	if err != nil {
		t.Fatal(err)
	}

	removeIndexes(t, fix.home)

	if rep := fix.sync(); !rep.Complete {
		t.Fatalf("sync on a new index: %+v", rep)
	}

	mustContain(t, fix.dump(), "only the archive will hold this")
}
