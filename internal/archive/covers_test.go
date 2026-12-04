package archive_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.dw1.io/cluede/internal/archive" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func (fix *fixture) covers(rel string) bool {
	fix.t.Helper()

	got, err := fix.a.Covers(rel)
	if err != nil {
		fix.t.Fatalf("Covers(%s): %v", rel, err)
	}

	return got
}

func TestCovers(t *testing.T) {
	t.Parallel()

	t.Run("source matches the latest generation", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)

		fix.write(mainRel, lines("a-", 5))
		fix.sync(mainRel, fix.idle)

		if !fix.covers(mainRel) {
			t.Error("an archived, unchanged source is not covered")
		}
	})

	t.Run("source grew after archiving", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)

		fix.write(mainRel, lines("a-", 5))
		fix.sync(mainRel, fix.idle)
		fix.appendMain("later\n")

		if !fix.covers(mainRel) {
			t.Error("a source that only grew is not covered")
		}
	})

	t.Run("whole-file copy", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)
		rel := proj + "/out.txt"

		fix.write(rel, "content")
		fix.sync(rel, fix.busy)

		if !fix.covers(rel) {
			t.Error("an unchanged whole-file copy is not covered")
		}

		fix.write(rel, "changed")

		if fix.covers(rel) {
			t.Error("a rewritten whole-file copy is covered")
		}
	})
}

func TestCoversFalse(t *testing.T) {
	t.Parallel()

	t.Run("source rewritten", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)

		fix.write(mainRel, lines("a-", 5))
		fix.sync(mainRel, fix.idle)
		fix.write(mainRel, lines("b-", 5))

		if fix.covers(mainRel) {
			t.Error("a source whose prefix changed is covered")
		}
	})

	t.Run("source shrank", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)

		fix.write(mainRel, lines("a-", 5))
		fix.sync(mainRel, fix.idle)
		fix.write(mainRel, "a-0\n")

		if fix.covers(mainRel) {
			t.Error("a source shorter than the archived prefix is covered")
		}
	})

	t.Run("source deleted", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)

		fix.write(mainRel, lines("a-", 5))
		fix.sync(mainRel, fix.idle)

		err := os.Remove(filepath.Join(fix.srcDir, filepath.FromSlash(mainRel)))
		if err != nil {
			t.Fatal(err)
		}

		if fix.covers(mainRel) {
			t.Error("a deleted source is covered")
		}
	})
}

func TestCoversUntrustedArchive(t *testing.T) {
	t.Parallel()

	t.Run("never archived", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)

		fix.write(mainRel, lines("a-", 5))

		if fix.covers(mainRel) {
			t.Error("a source with no archive is covered")
		}
	})

	t.Run("damaged generation", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)

		fix.write(mainRel, lines("a-", 20))
		fix.sync(mainRel, fix.idle)
		fix.write(mainRel, lines("b-", 21))
		fix.sync(mainRel, fix.idle)
		fix.damage(mainRel, 2, 12)

		if fix.covers(mainRel) {
			t.Error("a source is covered by a generation of the wrong size")
		}
	})

	t.Run("newer generation than the sidecar", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)

		fix.write(mainRel, lines("a-", 5))
		fix.sync(mainRel, fix.idle)

		// A crash orphan: a generation the sidecar never committed.
		err := os.WriteFile(fix.arcPath(genFile(mainRel, 2)), gzMember(t, "z\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		if fix.covers(mainRel) {
			t.Error("a source is covered although the latest generation is uncommitted")
		}
	})
}

func TestCoversRejectsInvalidPaths(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	_, err := fix.a.Covers("../x")
	if !errors.Is(err, archive.ErrInvalidPath) {
		t.Errorf("Covers(../x) = %v, want ErrInvalidPath", err)
	}
}
