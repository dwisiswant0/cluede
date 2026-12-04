package cli_test

import (
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// markCheckpointPending leaves an index file the way a purge whose checkpoint
// failed does: no rows of the session, and a log that is not truncated.
func markCheckpointPending(t *testing.T, har *harness) {
	t.Helper()

	path, err := store.IndexPath(har.home, ingest.Stamp(), "")
	if err != nil {
		t.Fatal(err)
	}

	wtr, err := store.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	err = wtr.SetMeta("checkpoint_pending", "1")
	if err != nil {
		t.Fatal(err)
	}

	err = wtr.Close()
	if err != nil {
		t.Fatal(err)
	}
}

// Rerunning a purge whose checkpoint failed must not refuse because the
// session is already gone from the index and the archive.
func TestPurgeRerunFinishesAnEarlierPurge(t *testing.T) {
	t.Parallel()

	har := newHarness(t)
	har.seed()

	first := har.run(cmdPurge, "--yes", sidA)
	if first.code != 0 {
		t.Fatalf("first purge: code %d, stderr %q", first.code, first.errOut)
	}

	markCheckpointPending(t, har)

	again := har.run(cmdPurge, "--yes", sidA)
	if again.code != 0 || !strings.Contains(again.out, "Finishing an earlier purge") {
		t.Fatalf("rerun: code %d, stdout %q, stderr %q", again.code, again.out, again.errOut)
	}

	// Once finished, the same command is the usual "nothing to delete".
	done := har.run(cmdPurge, "--yes", sidA)
	if done.code != 1 || !strings.Contains(done.errOut, "no session") {
		t.Errorf("after finishing: code %d, stderr %q", done.code, done.errOut)
	}
}
