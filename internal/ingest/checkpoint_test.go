package ingest_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// holdSnapshot opens a read transaction on an index file and keeps it open,
// which stops a TRUNCATE checkpoint of rows written after it. The returned
// function ends it.
func holdSnapshot(t *testing.T, home, comp string) func() {
	t.Helper()

	path, err := store.IndexPath(home, ingest.Stamp(), comp)
	if err != nil {
		t.Fatal(err)
	}

	conn, err := sqlite3.OpenFlags("file:"+path+"?mode=ro", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
	if err != nil {
		t.Fatal(err)
	}

	err = conn.Exec(`BEGIN; SELECT count(*) FROM events`)
	if err != nil {
		t.Fatal(err)
	}

	var once bool

	release := func() {
		if once {
			return
		}

		once = true

		_ = conn.Exec(`COMMIT`)
		_ = conn.Close()
	}

	t.Cleanup(release)

	return release
}

func TestPurgeCanBeFinishedAfterAFailedCheckpoint(t *testing.T) {
	t.Parallel()

	fix := purgeFixture(t)
	release := holdSnapshot(t, fix.home, "")

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, err := fix.syn.Purge(ctx, []string{sidA})
	if !errors.Is(err, store.ErrCheckpointIncomplete) {
		t.Fatalf("purge with a blocked checkpoint: %v, want ErrCheckpointIncomplete", err)
	}

	if !indexHolds(t, fix.home, "", canaryPre) {
		t.Fatal("setup: the text should still be in the file while the checkpoint is blocked")
	}

	release()

	// The session is gone from the index and the archive; the log is not.
	plan, err := fix.syn.PurgePreview(context.Background(), []string{sidA})
	if err != nil {
		t.Fatal(err)
	}

	if len(plan.Sessions) != 0 || len(plan.PendingCheckpoints) != 1 {
		t.Fatalf("preview of the unfinished purge: %+v", plan)
	}

	rep, err := fix.syn.Purge(context.Background(), []string{sidA})
	if err != nil || len(rep.PendingCheckpoints) != 0 {
		t.Fatalf("finishing purge: %+v, %v", rep, err)
	}

	if indexHolds(t, fix.home, "", canaryPre) || homeContains(t, fix.home, canaryPre) {
		t.Error("the text is still under the home after the purge was finished")
	}
}

func TestPurgeCheckpointsAFileWithNoRowsLeft(t *testing.T) {
	t.Parallel()

	fix := purgeFixture(t)
	release := holdSnapshot(t, fix.home, "")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	_, _ = fix.syn.Purge(ctx, []string{sidA})

	release()

	// A second purge of the same id finds no rows. It must still truncate.
	_, err := fix.syn.Purge(context.Background(), []string{sidA})
	if err != nil {
		t.Fatal(err)
	}

	if indexHolds(t, fix.home, "", canaryPre) {
		t.Error("a purge that found no rows skipped the checkpoint")
	}
}

func TestFailedMoveIsFinishedByTheNextSync(t *testing.T) {
	t.Parallel()

	fix := newFixture(t, cwdIso)
	pub := newRec(sidA, cwdPub, branchMain)
	iso := newRec(sidA, cwdIso, branchMain)

	fix.write(mainRel(sidA), pub.prompt("u1", 1, "before the cd "+canaryPre))
	fix.sync()

	release := holdSnapshot(t, fix.home, "")

	fix.appendTo(mainRel(sidA), iso.prompt("u2", 5, "after the cd "+canaryPost))

	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()

	start := time.Now()

	rep, err := fix.syn.Sync(ctx, time.Time{})
	if !errors.Is(err, store.ErrCheckpointIncomplete) {
		t.Fatalf("sync with a blocked checkpoint: %v, want ErrCheckpointIncomplete", err)
	}

	// The busy timeout is 10 seconds; the deadline must end the wait.
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the sync waited %v with a 700ms deadline", took)
	}

	if rep == nil || rep.Complete || rep.RootsMoved != 1 {
		t.Errorf("report: %+v", rep)
	}

	assertMoveCompleted(t, fix)

	release()

	if rep = fix.sync(); !rep.Complete || rep.RootsMoved != 0 {
		t.Errorf("next sync: %+v", rep)
	}

	if got := pendingFiles(t, fix); len(got) != 0 {
		t.Errorf("pending checkpoints after the next sync = %v, want none", got)
	}

	if indexHolds(t, fix.home, "", canaryPre) {
		t.Error("the next sync did not truncate the log that still held the moved text")
	}
}

// assertMoveCompleted checks a move whose checkpoint failed: nothing is lost
// from the isolated file, and the old file is marked as owing a checkpoint.
func assertMoveCompleted(t *testing.T, fix *fixture) {
	t.Helper()

	comp := compOf(fix.cfg, cwdIso)
	for _, canary := range []string{canaryPre, canaryPost} {
		if !indexHolds(t, fix.home, comp, canary) {
			t.Errorf("isolated file lacks %q after the failed move", canary)
		}
	}

	if got := pendingFiles(t, fix); len(got) != 1 {
		t.Errorf("pending checkpoints after the failed move = %v, want the shared file", got)
	}
}

// pendingFiles lists the index files that still owe a checkpoint, as a purge
// preview reports them.
func pendingFiles(t *testing.T, fix *fixture) []string {
	t.Helper()

	plan, err := fix.syn.PurgePreview(context.Background(), []string{sidC})
	if err != nil {
		t.Fatal(err)
	}

	return plan.PendingCheckpoints
}
