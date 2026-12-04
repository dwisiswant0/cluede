package ingest_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const cutoffFile = "cutoff"

// cutoffFixture syncs a session with one line before and one after a cutoff
// 5 seconds into the fixture clock, with the cutoff given to the first sync.
func cutoffFixture(t *testing.T) (*fixture, time.Time) {
	t.Helper()

	fix := newFixture(t)
	cutoff := baseTime().Add(5 * time.Second)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "before the cutoff"), rcd.prompt("u2", 9, "after the cutoff"))

	_, err := fix.syn.Sync(context.Background(), cutoff)
	if err != nil {
		t.Fatal(err)
	}

	return fix, cutoff
}

func TestCutoffIsKeptInTheHome(t *testing.T) {
	t.Parallel()

	fix, cutoff := cutoffFixture(t)

	data, err := os.ReadFile(filepath.Join(fix.home, cutoffFile))
	if err != nil {
		t.Fatalf("no cutoff file in the home: %v", err)
	}

	got, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	if err != nil || !got.Equal(cutoff) {
		t.Errorf("cutoff file = %q (%v), want %v", data, err, cutoff)
	}

	info, err := os.Stat(filepath.Join(fix.home, cutoffFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("cutoff file mode = %v, %v, want 0600", info.Mode().Perm(), err)
	}
}

func TestCutoffSurvivesANewIndex(t *testing.T) {
	t.Parallel()

	fix, _ := cutoffFixture(t)

	// A version bump starts a new index file; the old ones are not the new
	// stamp's, which looks the same to this binary as no index at all.
	removeIndexes(t, fix.home)

	rep := fix.sync()
	if !rep.Complete {
		t.Fatalf("sync on a new index: %+v", rep)
	}

	dump := fix.dump()
	mustContain(t, dump, "before the cutoff")
	mustNotContain(t, dump, "after the cutoff")
}

func TestCorruptCutoffFileIsAnError(t *testing.T) {
	t.Parallel()

	fix, _ := cutoffFixture(t)
	path := filepath.Join(fix.home, cutoffFile)

	for name, body := range map[string]string{"garbage": "not a time", "empty": ""} {
		err := os.WriteFile(path, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		_, err = fix.syn.Sync(context.Background(), time.Time{})
		if err == nil {
			t.Errorf("%s: sync ignored the cutoff file", name)
		}

		_, err = fix.syn.Reindex(context.Background(), time.Time{})
		if err == nil {
			t.Errorf("%s: reindex ignored the cutoff file", name)
		}
	}

	// A cutoff file that can't be read is the same.
	err := os.Remove(path)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Mkdir(path, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.syn.Sync(context.Background(), time.Time{})
	if err == nil {
		t.Error("a cutoff path that is a directory was ignored")
	}
}

func TestCutoffConflicts(t *testing.T) {
	t.Parallel()

	fix, cutoff := cutoffFixture(t)

	_, err := fix.syn.Sync(context.Background(), cutoff.Add(time.Hour))
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Errorf("another cutoff: %v, want ErrCutoffConflict", err)
	}

	_, err = fix.syn.Sync(context.Background(), cutoff)
	if err != nil {
		t.Errorf("the same cutoff: %v", err)
	}
}

func TestReindexKeepsOrReplacesTheCutoff(t *testing.T) {
	t.Parallel()

	fix, cutoff := cutoffFixture(t)

	reindex(t, fix)
	mustNotContain(t, fix.dump(), "after the cutoff")

	_, err := fix.syn.Reindex(context.Background(), cutoff.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	mustContain(t, fix.dump(), "after the cutoff")

	// The new cutoff is the one that sticks.
	removeIndexes(t, fix.home)
	fix.sync()
	mustContain(t, fix.dump(), "after the cutoff")
}

func TestIndexCutoffIsAdoptedWhenTheHomeHasNone(t *testing.T) {
	t.Parallel()

	fix, _ := cutoffFixture(t)
	path := filepath.Join(fix.home, cutoffFile)

	err := os.Remove(path)
	if err != nil {
		t.Fatal(err)
	}

	fix.sync()

	_, err = os.Stat(path)
	if err != nil {
		t.Errorf("the index's cutoff was not written to the home: %v", err)
	}

	mustNotContain(t, fix.dump(), "after the cutoff")
}

func TestCutoffCannotBeAddedToAnIndexWithEvents(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))
	fix.sync()

	_, err := fix.syn.Sync(context.Background(), baseTime())
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Fatalf("err = %v, want ErrCutoffConflict", err)
	}

	_, err = os.Stat(filepath.Join(fix.home, cutoffFile))
	if err == nil {
		t.Error("a refused cutoff was written to the home")
	}
}

const (
	titleA = "canary-title-a"
	titleB = "canary-title-b"
	titleC = "canary-title-c"
	titleD = "canary-title-d"
	titleE = "canary-title-e"
)

// syncWith runs a sync with the cutoff and fails the test on an error.
func (f *fixture) syncWith(cutoff time.Time) {
	f.t.Helper()

	_, err := f.syn.Sync(context.Background(), cutoff)
	if err != nil {
		f.t.Fatal(err)
	}
}

// An undated line (ai-title carries no timestamp) is indexed only when a later
// line of the same file is dated before the cutoff, with nothing dated at or
// after the cutoff in between: the order of an append-only file proves it was
// written before the cutoff.
func TestCutoffIndexesAnUndatedLineOnlyBetweenDatedBeforeLines(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	cutoff := baseTime().Add(5 * time.Second)
	one := newRec(sidA, cwdPub, branchMain)
	two := newRec(sidB, cwdPub, branchMain)

	fix.write(mainRel(sidA),
		title(sidA, titleA), one.prompt("u1", 1, "first"),
		title(sidA, titleB), one.prompt("u2", 2, "second"),
		title(sidA, titleC), one.prompt("u3", 9, "after the cutoff"),
		title(sidA, titleD), one.prompt("u4", 3, "out of order"))
	fix.write(mainRel(sidB), two.prompt("v1", 1, "only"), title(sidB, titleE))
	fix.syncWith(cutoff)

	dump := fix.dump()

	mustContain(t, dump, "|"+titleB+"|")
	// Once a line dated after the cutoff is read, a later line dated before
	// it, as out-of-order clocks write, vouches for nothing.
	mustNotContain(t, dump, titleC, titleD, titleE, "after the cutoff", "out of order")

	for _, canary := range []string{titleC, titleD, titleE} {
		if rawContains(t, fix.home, canary) {
			t.Errorf("%s is in an index file, WAL and SHM included", canary)
		}
	}
}

// A stream resumed past a line dated after the cutoff reads an appended
// undated line, which stays unindexed because nothing dated before the cutoff
// follows it in this run.
func TestCutoffDropsAnUndatedLineAppendedAfterAResume(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	cutoff := baseTime().Add(5 * time.Second)
	one := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), one.prompt("u1", 1, "first"), one.prompt("u2", 9, "after the cutoff"))
	fix.syncWith(cutoff)
	fix.appendTo(mainRel(sidA), title(sidA, titleC))
	fix.syncWith(cutoff)
	fix.appendTo(mainRel(sidA), one.prompt("u3", 10, "later"), title(sidA, titleD))
	fix.syncWith(cutoff)

	mustNotContain(t, fix.dump(), titleC, titleD, "after the cutoff", "later")

	for _, canary := range []string{titleC, titleD} {
		if rawContains(t, fix.home, canary) {
			t.Errorf("%s is in an index file, WAL and SHM included", canary)
		}
	}
}

// A reindex to an earlier cutoff records it before it wipes anything. If the
// wipe fails, or the process dies after it, the next sync must not rebuild
// under the old, later cutoff and index what the earlier one excludes.
func TestReindexWritesTheCutoffBeforeItWipes(t *testing.T) {
	t.Parallel()

	fix, cutoff := cutoffFixture(t)
	earlier := cutoff.Add(-4 * time.Second)

	// A file the wipe can't open makes it fail after the cutoff is settled.
	index := indexFiles(t, fix.home)[0]

	err := os.Chmod(index, 0)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.syn.Reindex(context.Background(), earlier)
	if err == nil {
		t.Fatal("the wipe of an unwritable index file succeeded")
	}

	data, err := os.ReadFile(filepath.Join(fix.home, cutoffFile))
	if err != nil {
		t.Fatal(err)
	}

	got, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	if err != nil || !got.Equal(earlier) {
		t.Errorf("home cutoff after the failed reindex = %q (%v), want %v", data, err, earlier)
	}

	err = os.Chmod(index, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.syn.Sync(context.Background(), time.Time{})
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Errorf("sync over the index built under the later cutoff: %v, want ErrCutoffConflict", err)
	}
}

// olderIndex puts into home an index built under cutoff, named as if another
// version stamp had made it.
func olderIndex(t *testing.T, home, name string, cutoff time.Time) {
	t.Helper()

	other := newFixture(t)
	other.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("o1", 1, "older"))
	other.syncWith(cutoff)

	data, err := os.ReadFile(filepath.Join(other.home, "index.v"+ingest.Stamp()+".db"))
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(home, "index.v"+name+".db"), data, 0o600) //nolint:gosec // test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
}

// homeCutoff reads the cutoff file of home.
func homeCutoff(t *testing.T, home string) time.Time {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(home, cutoffFile)) //nolint:gosec // test path under t.TempDir
	if err != nil {
		t.Fatalf("no cutoff file in the home: %v", err)
	}

	got, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}

	return got
}

// A cutoff that only an older version's index records still counts: a home with
// no cutoff file and a new index must not rebuild past it.
func TestSyncAdoptsTheCutoffOfAnOlderStampsIndex(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	cutoff := baseTime().Add(5 * time.Second)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "before the cutoff"), rcd.prompt("u2", 9, "after the cutoff"))
	olderIndex(t, fix.home, "old-a", cutoff)
	olderIndex(t, fix.home, "old-b", cutoff)
	fix.sync()

	mustContain(t, fix.dump(), "before the cutoff")
	mustNotContain(t, fix.dump(), "after the cutoff")

	if got := homeCutoff(t, fix.home); !got.Equal(cutoff) {
		t.Errorf("home cutoff = %v, want %v", got, cutoff)
	}
}

func TestOlderIndexesThatDisagreeOnTheCutoffConflict(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	cutoff := baseTime().Add(5 * time.Second)

	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))
	olderIndex(t, fix.home, "old-a", cutoff)
	olderIndex(t, fix.home, "old-b", cutoff.Add(time.Hour))

	_, err := fix.syn.Sync(context.Background(), time.Time{})
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Errorf("sync: %v, want ErrCutoffConflict", err)
	}

	_, err = fix.syn.Sync(context.Background(), cutoff)
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Errorf("sync with the first cutoff: %v, want ErrCutoffConflict", err)
	}

	_, err = fix.syn.Reindex(context.Background(), time.Time{})
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Errorf("reindex: %v, want ErrCutoffConflict", err)
	}
}

func TestSyncRefusesACutoffThatDiffersFromAnOlderIndexs(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	cutoff := baseTime().Add(5 * time.Second)

	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))
	olderIndex(t, fix.home, "old-a", cutoff)

	_, err := fix.syn.Sync(context.Background(), cutoff.Add(time.Hour))
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Errorf("sync: %v, want ErrCutoffConflict", err)
	}
}

func TestReindexAdoptsTheCutoffOfAnOlderStampsIndex(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	cutoff := baseTime().Add(5 * time.Second)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "before the cutoff"), rcd.prompt("u2", 9, "after the cutoff"))
	olderIndex(t, fix.home, "old-a", cutoff)
	reindex(t, fix)

	mustNotContain(t, fix.dump(), "after the cutoff")

	if got := homeCutoff(t, fix.home); !got.Equal(cutoff) {
		t.Errorf("home cutoff = %v, want %v", got, cutoff)
	}
}

// An older index that can't be read may hold the cutoff, so it stops a new
// index from being built without one.
func TestUnreadableOlderIndexStopsAnUncutIndex(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))

	err := os.WriteFile(filepath.Join(fix.home, "index.vold.db"), []byte("not a database"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// The remedy named in the error must work for a sync with a cutoff too,
	// which is why it points at reindex.
	for _, cutoff := range []time.Time{{}, baseTime()} {
		_, err = fix.syn.Sync(context.Background(), cutoff)
		if err == nil || !strings.Contains(err.Error(), "cluede reindex --before TIME") {
			t.Errorf("sync with cutoff %v = %v, want an error that names `cluede reindex --before TIME`", cutoff, err)
		}
	}

	_, err = fix.syn.Reindex(context.Background(), baseTime())
	if err != nil {
		t.Errorf("the named remedy, reindex with a cutoff: %v", err)
	}
}

// Once a line dated at or after the cutoff has been read, the file is past the
// cutoff for good: a resume must not forget it, or an undated line and an
// out-of-order line dated before the cutoff, appended later, would be indexed
// while a single pass over the same file indexes neither.
func TestCutoffPastStateSurvivesAResume(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	cutoff := baseTime().Add(5 * time.Second)
	one := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), one.prompt("u1", 1, "first"), one.prompt("u2", 9, "after the cutoff"))
	fix.syncWith(cutoff)
	fix.appendTo(mainRel(sidA), title(sidA, titleC), one.prompt("u3", 2, "out of order"))
	fix.syncWith(cutoff)

	mustNotContain(t, fix.dump(), titleC, "out of order", "after the cutoff")

	if rawContains(t, fix.home, titleC) {
		t.Error("the undated line is in an index file, WAL and SHM included")
	}

	// The same file read in one pass by a fresh index gives the same result.
	single := fix.dump()

	removeIndexes(t, fix.home)
	fix.syncWith(cutoff)

	if got := fix.dump(); got != single {
		t.Errorf("a resumed index differs from a single pass:\n--- resumed\n%s\n--- single\n%s", single, got)
	}
}

// A reindex to an earlier cutoff that fails to remove an isolated file must
// leave the shared index, which records the old cutoff: the next sync then
// refuses, instead of rebuilding the shared file under the new cutoff over an
// isolated file that still serves the lines between the two.
func TestReindexKeepsTheSharedIndexWhenAnIsolatedFileCannotBeRemoved(t *testing.T) {
	t.Parallel()

	fix := newFixture(t, cwdIso)
	cutoff := baseTime().Add(5 * time.Second)
	iso := newRec(sidB, cwdIso, branchMain)

	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("p1", 1, "public"))
	fix.write(mainRel(sidB), iso.prompt("i1", 1, "early"), iso.prompt("i2", 3, "between "+canaryIso))
	fix.syncWith(cutoff.Add(time.Hour))

	isoFile, err := filepath.Glob(filepath.Join(fix.home, "index.v*.iso-*.db"))
	if err != nil || len(isoFile) != 1 {
		t.Fatalf("isolated files = %v, %v", isoFile, err)
	}

	err = os.Chmod(isoFile[0], 0)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.syn.Reindex(context.Background(), cutoff)
	if err == nil {
		t.Fatal("the wipe of an unwritable isolated file succeeded")
	}

	shared := filepath.Join(fix.home, "index.v"+ingest.Stamp()+".db")

	_, err = os.Stat(shared)
	if err != nil {
		t.Fatalf("the shared index was removed after the isolated file failed: %v", err)
	}

	err = os.Chmod(isoFile[0], 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.syn.Sync(context.Background(), time.Time{})
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Errorf("sync after the partial wipe: %v, want ErrCutoffConflict", err)
	}
}

// A home path with glob metacharacters must not hide an older index.
func TestOlderIndexIsFoundInAHomeWithGlobCharacters(t *testing.T) {
	t.Parallel()

	fix := newFixtureIn(t, "h[1]")
	cutoff := baseTime().Add(5 * time.Second)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "before the cutoff"), rcd.prompt("u2", 9, "after the cutoff"))
	olderIndex(t, fix.home, "old-a", cutoff)
	fix.sync()

	mustNotContain(t, fix.dump(), "after the cutoff")
}

// With no home cutoff file, an unreadable current index may hold the only
// record of the cutoff, so a reindex without one stops, names the file, and
// removes nothing.
func TestReindexStopsOnAnUnreadableIndexThatMayHoldTheCutoff(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))
	fix.sync()

	shared := filepath.Join(fix.home, "index.v"+ingest.Stamp()+".db")

	err := os.WriteFile(shared, []byte("garbage, not a database"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.syn.Reindex(context.Background(), time.Time{})
	if err == nil || !strings.Contains(err.Error(), shared) {
		t.Fatalf("reindex = %v, want an error that names %s", err, shared)
	}

	_, statErr := os.Stat(shared)
	if statErr != nil {
		t.Errorf("the unreadable index was removed: %v", statErr)
	}

	// Giving a cutoff resolves it.
	_, err = fix.syn.Reindex(context.Background(), baseTime().Add(time.Hour))
	if err != nil {
		t.Errorf("reindex with a cutoff: %v", err)
	}
}

// Undated lines still waiting at the end of the file are not consumed: the
// next increment reads them again, so a file synced in two steps indexes what
// one pass over the whole file does.
func TestCutoffUndatedLinesAtTheEndAreReadAgainOnTheNextSync(t *testing.T) {
	t.Parallel()

	cutoff := baseTime().Add(5 * time.Second)
	one := newRec(sidA, cwdPub, branchMain)

	for name, tail := range map[string]string{
		"a line dated before the cutoff": one.prompt("u2", 2, "second"),
		"a line dated after the cutoff":  one.prompt("u2", 9, "after the cutoff"),
	} {
		first := []string{one.prompt("u1", 1, "first"), title(sidA, titleB)}
		whole := slices.Concat(first, []string{tail})

		stepped := newFixture(t)
		stepped.write(mainRel(sidA), first...)
		stepped.syncWith(cutoff)
		stepped.appendTo(mainRel(sidA), tail)
		stepped.syncWith(cutoff)

		single := newFixture(t)
		single.write(mainRel(sidA), whole...)
		single.syncWith(cutoff)

		if got, want := stepped.dump(), single.dump(); got != want {
			t.Errorf("%s: two steps differ from one pass:\n--- two steps\n%s\n--- one pass\n%s", name, got, want)
		}
	}
}

// A reindex that stops half way through overwriting an index file leaves a
// file that is neither readable nor safe to leave. The file is renamed out of
// the index names before it is overwritten, so it breaks nothing, and the next
// reindex finishes removing it.
func TestInterruptedWipeLeavesNothingThatBreaksAndIsFinishedByTheNextReindex(t *testing.T) {
	t.Parallel()

	fix, _ := cutoffFixture(t)
	shared := filepath.Join(fix.home, "index.v"+ingest.Stamp()+".db")

	// What an interruption leaves: the index renamed, and half of it zeroed.
	data, err := os.ReadFile(shared) //nolint:gosec // test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}

	clear(data[:len(data)/2])

	leftover := shared + ".wipe"

	err = os.WriteFile(leftover, data, 0o600) //nolint:gosec // test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		err = os.Remove(shared + suffix)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	// The leftover is no index: neither a sync nor the cutoff scan trips on it.
	_, err = fix.syn.Sync(context.Background(), time.Time{})
	if err != nil {
		t.Fatalf("sync with a leftover wipe file: %v", err)
	}

	_, err = fix.syn.Reindex(context.Background(), time.Time{})
	if err != nil {
		t.Fatalf("reindex with a leftover wipe file: %v", err)
	}

	_, err = os.Stat(leftover)
	if err == nil {
		t.Error("the leftover wipe file survived the reindex")
	}
}

// An unchanged file that ends in undated lines is not read again on every
// sync: the cutoff and the stream's state are fixed, so re-reading the same
// bytes can't change a decision. An append still re-reads the held lines, which
// the saved offset stays in front of.
func TestUnchangedFileWithAnUndatedTailIsSkipped(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	cutoff := baseTime().Add(5 * time.Second)
	one := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), one.prompt("u1", 1, "first"), title(sidA, titleB))
	fix.syncWith(cutoff)

	for range 3 {
		rep, err := fix.syn.Sync(context.Background(), cutoff)
		if err != nil || rep.FilesIndexed != 0 || rep.EventsNew != 0 {
			t.Fatalf("sync of an unchanged file: %+v, %v; want 0 files indexed", rep, err)
		}
	}

	mustNotContain(t, fix.dump(), titleB)

	fix.appendTo(mainRel(sidA), one.prompt("u2", 2, "second"))
	fix.syncWith(cutoff)
	mustContain(t, fix.dump(), "|"+titleB+"|")
}
