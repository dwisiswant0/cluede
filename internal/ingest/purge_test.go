package ingest_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func purgeFixture(t *testing.T) *fixture {
	t.Helper()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)
	fork := newRec(sidB, cwdPub, branchMain)

	fix.write(mainRel(sidA),
		rcd.prompt("u1", 1, "purge me "+canaryPre), rcd.reply("u2", 2, "shared reply"), title(sidA, "doomed"))
	fix.write(projDir+"/"+sidA+"/subagents/agent-p1.jsonl", rcd.reply("s1", 3, "agent text"))
	fix.write(projDir+"/"+sidA+"/tool-results/out.txt", "tool output")
	// A fork that copied the second record.
	fix.write(mainRel(sidB), fork.reply("u2", 2, "shared reply"), fork.prompt("u9", 9, "keep me"))
	fix.sync()

	return fix
}

func writeStale(t *testing.T, fix *fixture) string {
	t.Helper()

	stale := filepath.Join(fix.home, "index.vold.db")

	err := os.WriteFile(stale, []byte(canaryPre), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return stale
}

func assertPreviewExtras(t *testing.T, fix *fixture, rep *ingest.PurgeReport, stale string) {
	t.Helper()

	wantSource := filepath.Join(fix.projects, mainRel(sidA))
	if !contains(rep.SourcePaths, wantSource) {
		t.Errorf("source paths %v lack %s", rep.SourcePaths, wantSource)
	}

	if len(rep.SharedCopies) != 1 || rep.SharedCopies[0].Session != sidB || rep.SharedCopies[0].UUIDs != 1 {
		t.Errorf("shared copies: %+v", rep.SharedCopies)
	}

	if !contains(rep.OtherIndexFiles, stale) {
		t.Errorf("other index files: %v", rep.OtherIndexFiles)
	}
}

func TestPurgePreviewShowsWhatPurgeWillDo(t *testing.T) {
	t.Parallel()

	fix := purgeFixture(t)
	stale := writeStale(t, fix)

	rep, err := fix.syn.PurgePreview(context.Background(), []string{sidA})
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Sessions) != 2 || rep.Sessions[0].ID != sidA && rep.Sessions[1].ID != sidA {
		t.Errorf("sessions: %+v", rep.Sessions)
	}

	if len(rep.ArchiveFiles) < 3 {
		t.Errorf("archive files: %v", rep.ArchiveFiles)
	}

	assertPreviewExtras(t, fix, rep, stale)

	// Nothing changed.
	mustContain(t, fix.dump(), "purge me")

	_, err = os.Stat(stale)
	if err != nil {
		t.Errorf("preview removed %s", stale)
	}
}

func TestPurgeRemovesEverything(t *testing.T) {
	t.Parallel()

	fix := purgeFixture(t)
	stale := writeStale(t, fix)

	rep, err := fix.syn.Purge(context.Background(), []string{sidA})
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Sessions) != 2 || len(rep.SharedCopies) != 1 || len(rep.ArchiveFiles) == 0 {
		t.Errorf("report: %+v", rep)
	}

	dump := fix.dump()
	mustNotContain(t, dump, "purge me", "agent text", "doomed")
	mustContain(t, dump, "keep me", "shared reply") // the fork keeps its own copy

	if homeContains(t, fix.home, canaryPre) {
		t.Error("purged text remains under the home")
	}

	_, err = os.Stat(stale)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the other stamp's index survived: %v", err)
	}
}

func TestPurgeTombstoneHoldsAcrossSyncs(t *testing.T) {
	t.Parallel()

	fix := purgeFixture(t)

	_, err := fix.syn.Purge(context.Background(), []string{sidA})
	if err != nil {
		t.Fatal(err)
	}

	// The source is untouched, and a later sync must not read it again.
	_, err = os.Stat(fix.path(mainRel(sidA)))
	if err != nil {
		t.Fatalf("purge touched the source: %v", err)
	}

	fix.appendTo(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u3", 10, "after the purge"))

	if rep := fix.sync(); !rep.Complete || rep.EventsNew != 0 {
		t.Errorf("sync after purge: %+v", rep)
	}

	mustNotContain(t, fix.dump(), "purge me", "after the purge")

	if homeContains(t, fix.home, "after the purge") {
		t.Error("a purged session was archived again")
	}
}

func TestPurgeRejectsIDsThatAreNotLowerCaseUUIDs(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	for _, id := range []string{"", "../x", "agent-1", "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA", sidA + "/x", sidA[:35]} {
		_, err := fix.syn.Purge(context.Background(), []string{id})
		if !errors.Is(err, ingest.ErrInvalidSessionID) {
			t.Errorf("Purge(%q) = %v, want ErrInvalidSessionID", id, err)
		}
	}
}

// leaveWipeFile copies the shared index to the .wipe name an interrupted
// reindex leaves, with the text of a session still in it.
func leaveWipeFile(t *testing.T, fix *fixture) string {
	t.Helper()

	shared := filepath.Join(fix.home, "index.v"+ingest.Stamp()+".db")

	data, err := os.ReadFile(shared) //nolint:gosec // test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}

	leftover := shared + ".wipe"

	err = os.WriteFile(leftover, data, 0o600) //nolint:gosec // test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}

	return leftover
}

// A file that an interrupted reindex renamed and didn't remove still holds
// text. A purge finishes removing it and so can't report success while the
// purged text is in it.
func TestPurgeFinishesAnInterruptedWipe(t *testing.T) {
	t.Parallel()

	fix := purgeFixture(t)
	leftover := leaveWipeFile(t, fix)

	_, err := fix.syn.Purge(context.Background(), []string{sidA})
	if err != nil {
		t.Fatal(err)
	}

	if homeContains(t, fix.home, canaryPre) {
		t.Error("purged text remains under the home")
	}

	_, err = os.Stat(leftover)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leftover wipe file survived the purge: %v", err)
	}
}

func TestPurgeFailsWhenAnInterruptedWipeCannotBeFinished(t *testing.T) {
	t.Parallel()

	fix := purgeFixture(t)
	leftover := leaveWipeFile(t, fix)

	err := os.Chmod(leftover, 0)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.syn.Purge(context.Background(), []string{sidA})
	if err == nil {
		t.Error("purge reported success with the purged text still in a wipe file")
	}
}

// A sync finishes a leftover wipe file too, so none lingers between purges.
func TestSyncFinishesAnInterruptedWipe(t *testing.T) {
	t.Parallel()

	fix := purgeFixture(t)
	leftover := leaveWipeFile(t, fix)

	fix.sync()

	_, err := os.Stat(leftover)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leftover wipe file survived a sync: %v", err)
	}
}
