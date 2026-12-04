package ingest_test

import (
	"path/filepath"
	"testing"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func TestSyncedAtReadsTheLastCompleteSync(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "hello"))

	rep := fix.sync()

	paths, err := ingest.ResolveReader(fix.home, fix.cfg, cwdPub)
	if err != nil {
		t.Fatal(err)
	}

	rdr, err := store.OpenReader(paths.Shared, "", cwdPub)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = rdr.Close() })

	if got := ingest.SyncedAt(rdr); got.IsZero() || !got.Equal(rep.SyncedAt) {
		t.Errorf("SyncedAt = %v, want the report's %v", got, rep.SyncedAt)
	}
}

func TestSyncedAtIsZeroForAnIndexNeverSynced(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "index.db")

	wtr, err := store.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}

	err = wtr.Close()
	if err != nil {
		t.Fatal(err)
	}

	rdr, err := store.OpenReader(path, "", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = rdr.Close() })

	if got := ingest.SyncedAt(rdr); !got.IsZero() {
		t.Errorf("SyncedAt = %v, want zero", got)
	}
}
