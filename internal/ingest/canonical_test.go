package ingest_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// assertFinds fails the test unless a reader opened from cwd finds the canary
// in the isolated project, and was handed the compartment the sync wrote.
func assertFinds(t *testing.T, fix *fixture, cwd string) {
	t.Helper()

	paths, err := ingest.ResolveReader(fix.home, fix.cfg, cwd)
	if err != nil {
		t.Fatal(err)
	}

	if paths.Isolated == "" || !strings.HasSuffix(paths.Isolated, ".db") {
		t.Fatalf("reader at %q was given no isolated file: %+v", cwd, paths)
	}

	_, err = os.Stat(paths.Isolated)
	if err != nil {
		t.Fatalf("reader at %q was handed %s, which the sync never wrote: %v", cwd, paths.Isolated, err)
	}

	rdr := readerFor(t, fix, cwd)

	for _, project := range []string{"", store.AllProjects} {
		res, err := rdr.Search(context.Background(), searchP(canaryIso, project, ""))
		if err != nil || len(res.Hits) == 0 {
			t.Errorf("reader at %q, project %q: %v, %v; want the canary", cwd, project, res, err)
		}
	}
}

// The transcript records the physical cwd and a CLI's getwd returns the
// logical one; every pairing of spellings must meet in one compartment.
func TestIsolationIsFoundThroughASymlinkedSpelling(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	physical := filepath.Join(base, "real", "proj")
	logical := filepath.Join(base, "link", "proj")

	err = os.MkdirAll(physical, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link"))
	if err != nil {
		t.Fatal(err)
	}

	for _, spelled := range []struct{ name, synced, read string }{
		{"physical, then logical", physical, logical},
		{"logical, then physical", logical, physical},
		{"logical, then logical", logical, logical},
	} {
		t.Run(spelled.name, func(t *testing.T) {
			t.Parallel()

			fix := newFixture(t, physical)

			fix.write(mainRel(sidB), newRec(sidB, spelled.synced, branchMain).prompt("i1", 2, "plan "+canaryIso))
			fix.sync()

			assertFinds(t, fix, spelled.read)
		})
	}
}

func TestIsolationIsFoundThroughACaseVariantSpelling(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	lower := filepath.Join(base, "secretproj")
	upper := filepath.Join(base, "SecretProj")

	err = os.MkdirAll(lower, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Lstat(upper)
	if err != nil {
		t.Skip("the file system is case-sensitive")
	}

	for _, spelled := range []struct{ name, synced, read string }{
		{"lower, then upper", lower, upper},
		{"upper, then lower", upper, lower},
	} {
		t.Run(spelled.name, func(t *testing.T) {
			t.Parallel()

			fix := newFixture(t, lower)

			fix.write(mainRel(sidB), newRec(sidB, spelled.synced, branchMain).prompt("i1", 2, "plan "+canaryIso))
			fix.sync()

			assertFinds(t, fix, spelled.read)
		})
	}
}

// A subagent that shows up in a later run than its main session gets the
// project of the compartment, as it would from a reindex, not the cwd as
// spelled in its records; or a search scoped to the current project misses it.
func TestLaterRunSubagentOfAPlacedRootGetsTheCompartmentsProject(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	physical := filepath.Join(base, "real", "proj")
	logical := filepath.Join(base, "link", "proj")

	err = os.MkdirAll(physical, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link"))
	if err != nil {
		t.Fatal(err)
	}

	fix := newFixture(t, physical)

	fix.write(mainRel(sidB), newRec(sidB, logical, branchMain).prompt("i1", 2, "main "+canaryIso))
	fix.sync()

	agent := newRec(sidB, logical, branchMain)
	fix.write(projDir+"/"+sidB+"/subagents/agent-iso1.jsonl", agent.reply("i3", 4, "agent saw "+canaryIsoB))
	fix.sync()

	for _, cwd := range []string{physical, logical} {
		rdr := readerFor(t, fix, cwd)

		for _, canary := range []string{canaryIso, canaryIsoB} {
			res, err := rdr.Search(context.Background(), searchP(canary, "", ""))
			if err != nil || len(res.Hits) == 0 {
				t.Errorf("reader at %s, default scope: %q not found: %v, %v", cwd, canary, res, err)
			}
		}
	}
}
