package ingest_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func removeIndexes(t *testing.T, home string) {
	t.Helper()

	for _, path := range indexFiles(t, home) {
		err := os.Remove(path)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func removeSources(t *testing.T, fix *fixture) {
	t.Helper()

	entries, err := os.ReadDir(fix.projects)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		err = os.RemoveAll(filepath.Join(fix.projects, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
	}

	err = os.MkdirAll(filepath.Join(fix.projects, projDir), 0o700)
	if err != nil {
		t.Fatal(err)
	}
}

func fullSet(fix *fixture) {
	set := buildOrderSet()
	fix.writeSet(set)
	fix.write(projDir+"/"+sidA+"/tool-results/out.txt", "full persisted output")
}

func TestReindexAfterDeletingSourcesGivesTheSameIndex(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fullSet(fix)
	fix.sync()

	want := fix.dump()

	removeSources(t, fix)

	rep, err := fix.syn.Reindex(context.Background(), time.Time{})
	if err != nil || !rep.Complete {
		t.Fatalf("reindex: %+v, %v", rep, err)
	}

	if got := fix.dump(); got != want {
		t.Errorf("reindexed dump differs:\n--- got\n%s\n--- want\n%s", got, want)
	}
}

func TestFreshIndexReplaysTheArchive(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fullSet(fix)
	fix.sync()

	want := fix.dump()

	// A crash that lost the index, and a source that Claude Code swept.
	removeIndexes(t, fix.home)
	removeSources(t, fix)

	if rep := fix.sync(); !rep.Complete || rep.EventsNew == 0 {
		t.Fatalf("recovery sync: %+v", rep)
	}

	if got := fix.dump(); got != want {
		t.Errorf("recovered dump differs:\n--- got\n%s\n--- want\n%s", got, want)
	}
}

func TestReindexLeavesOtherStampsAlone(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fullSet(fix)
	fix.sync()

	olderIndex(t, fix.home, "old-stamp", time.Time{})

	other := filepath.Join(fix.home, "index.vold-stamp.db")

	_, err := fix.syn.Reindex(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(other)
	if err != nil {
		t.Errorf("reindex touched another stamp's file: %v", err)
	}
}

func TestCutoffExcludesLaterAndUntimestampedLines(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)
	cutoff := baseTime().Add(5 * time.Second)

	fix.write(mainRel(sidA),
		rcd.prompt("u1", 1, "before"),
		rcd.prompt("u2", 5, "exactly at the cutoff"),
		rcd.prompt("u3", 9, "after"),
		title(sidA, "leaky title"))

	rep, err := fix.syn.Sync(context.Background(), cutoff)
	if err != nil || rep.EventsNew != 1 {
		t.Fatalf("cutoff sync: %+v, %v", rep, err)
	}

	// Later syncs respect the recorded cutoff without being told.
	fix.appendTo(mainRel(sidA), rcd.prompt("u4", 20, "much later"), title(sidA, "another title"))
	fix.sync()

	dump := fix.dump()
	mustContain(t, dump, "|before")
	mustNotContain(t, dump, "at the cutoff", "|after", "much later", "leaky title", "another title")

	_, err = fix.syn.Sync(context.Background(), cutoff.Add(time.Hour))
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Errorf("a different cutoff: %v, want ErrCutoffConflict", err)
	}

	// Reindex keeps the recorded cutoff.
	_, err = fix.syn.Reindex(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	mustNotContain(t, fix.dump(), "much later")
}

func TestCutoffCannotBeAddedToAnExistingIndex(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))
	fix.sync()

	_, err := fix.syn.Sync(context.Background(), baseTime())
	if !errors.Is(err, ingest.ErrCutoffConflict) {
		t.Fatalf("err = %v, want ErrCutoffConflict", err)
	}

	_, err = fix.syn.Reindex(context.Background(), baseTime().Add(time.Second))
	if err != nil {
		t.Fatalf("reindex with a cutoff: %v", err)
	}
}

func TestLockContentionReturnsAStaleReport(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))

	done := fix.sync()

	release, ok, err := fix.syn.HoldLock(context.Background())
	if err != nil || !ok {
		t.Fatalf("hold lock: %v, %v", ok, err)
	}

	// Same Syncer: the in-process mutex. Another Syncer on the same home: the
	// file lock.
	other := newFixtureOn(t, fix)

	for name, syn := range map[string]*ingest.Syncer{"same syncer": fix.syn, "other syncer": other} {
		rep, err := syn.Sync(context.Background(), time.Time{})
		if err != nil || !rep.Stale || rep.Complete || !rep.SyncedAt.Equal(done.SyncedAt) {
			t.Errorf("%s: report %+v, err %v", name, rep, err)
		}
	}

	release()

	if rep := fix.sync(); rep.Stale || !rep.Complete {
		t.Errorf("after release: %+v", rep)
	}
}

func TestCancelledSyncReturnsAPartialReport(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rep, err := fix.syn.Sync(ctx, time.Time{})
	if err != nil || rep.Complete || rep.Stale {
		t.Fatalf("cancelled sync: %+v, %v", rep, err)
	}

	if rep := fix.sync(); !rep.Complete || rep.EventsNew != 1 {
		t.Errorf("the next sync should finish the work: %+v", rep)
	}
}

func TestReportCountsUnknownTypesAndBadLines(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(mainRel(sidA), `{"type":"brand-new-record","x":1}`, `not json at all`, rcd.prompt("u1", 1, "ok"))

	rep := fix.sync()
	if rep.UnknownTypes["brand-new-record"] != 1 || rep.BadLines != 1 || rep.EventsNew != 1 {
		t.Errorf("report: %+v", rep)
	}
}
