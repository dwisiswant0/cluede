package ingest_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	fullOutput = "FULL-OUTPUT-LINE one\nFULL-OUTPUT-LINE two"
	preview    = "PREVIEW-ONLY-TEXT"
)

// persistedResult is the wrapper Claude Code leaves in the transcript.
func persistedResult(path string) string {
	return "<persisted-output>\nOutput too large (50.0KB). Full output saved to: " + path +
		"\n\nPreview (first 2KB):\n" + preview + "\n...\n</persisted-output>"
}

func persistedFixture(t *testing.T, refPath func(projects string) string) *fixture {
	t.Helper()

	fix := newFixture(t)
	rcd := newRec(sidA, cwdPub, branchMain)

	fix.write(projDir+"/"+sidA+"/tool-results/own.txt", fullOutput)
	fix.write(projDir+"/"+sidB+"/tool-results/other.txt", "OTHER-SESSION-SECRET")
	fix.write(mainRel(sidA),
		rcd.call("c1", 1, "tu1", "Bash", map[string]any{keyCommand: "make"}),
		rcd.result("r1", 2, "tu1", persistedResult(refPath(fix.projects))))

	return fix
}

func resultText(t *testing.T, fix *fixture) string {
	t.Helper()

	return openDump(t, fix.home).joinedText("r1")
}

func TestPersistedOutputComesFromTheSourceThenTheArchive(t *testing.T) {
	t.Parallel()

	fix := persistedFixture(t, func(projects string) string {
		return filepath.Join(projects, projDir, sidA, "tool-results", "own.txt")
	})
	fix.sync()

	mustContain(t, resultText(t, fix), "FULL-OUTPUT-LINE two")
	mustNotContain(t, resultText(t, fix), preview)

	// The sweep deleted the source and the index is rebuilt from the archive.
	removeSources(t, fix)

	_, err := fix.syn.Reindex(context.Background(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	mustContain(t, resultText(t, fix), "FULL-OUTPUT-LINE two")
}

func TestPersistedOutputOutsideTheSessionStaysAPreview(t *testing.T) {
	t.Parallel()

	outside := filepath.Join(t.TempDir(), "x", "tool-results", "out.txt")

	err := os.MkdirAll(filepath.Dir(outside), 0o700)
	if err == nil {
		err = os.WriteFile(outside, []byte("OUTSIDE-PROJECTS-DIR"), 0o600)
	}

	if err != nil {
		t.Fatal(err)
	}

	for name, ref := range map[string]func(string) string{
		"outside the projects dir": func(string) string { return outside },
		"another session's file": func(projects string) string {
			return filepath.Join(projects, projDir, sidB, "tool-results", "other.txt")
		},
		"dot-dot escape": func(projects string) string {
			return filepath.Join(projects, projDir, sidA, "tool-results", "..", "..", sidB, "tool-results", "other.txt")
		},
		"missing file": func(projects string) string {
			return filepath.Join(projects, projDir, sidA, "tool-results", "nope.txt")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fix := persistedFixture(t, ref)
			fix.sync()

			text := resultText(t, fix)
			mustContain(t, text, preview)
			mustNotContain(t, text, "OUTSIDE-PROJECTS-DIR", "OTHER-SESSION-SECRET", "FULL-OUTPUT")
		})
	}
}

func TestHomeAndFilePermissions(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdPub, branchMain).prompt("u1", 1, "x"))
	fix.sync()

	info, err := os.Stat(fix.home)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("home mode = %v, %v", info, err)
	}

	for _, path := range append(indexFiles(t, fix.home), filepath.Join(fix.home, "sync.lock")) {
		info, err = os.Stat(path)
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: mode %v, %v", filepath.Base(path), info, err)
		}
	}

	if !strings.HasPrefix(filepath.Base(indexFiles(t, fix.home)[0]), "index.v") {
		t.Error("unexpected index file name")
	}
}

const oversize = 65 << 20 // over the 64 MiB limit on a persisted file

func TestOversizedPersistedOutputStaysAPreview(t *testing.T) {
	t.Parallel()

	fix := persistedFixture(t, func(projects string) string {
		return filepath.Join(projects, projDir, sidA, "tool-results", "own.txt")
	})
	fix.put(projDir+"/"+sidA+"/tool-results/own.txt", "BIG-OUTPUT"+strings.Repeat("x", oversize),
		os.O_CREATE|os.O_TRUNC|os.O_WRONLY)

	// Read from the source.
	fix.sync()
	mustContain(t, resultText(t, fix), preview)
	mustNotContain(t, resultText(t, fix), "BIG-OUTPUT")

	// Read from the archive once the sweep has deleted the source.
	removeSources(t, fix)

	rep, err := fix.syn.Reindex(context.Background(), time.Time{})
	if err != nil || !rep.Complete {
		t.Fatalf("reindex: %+v, %v", rep, err)
	}

	mustContain(t, resultText(t, fix), preview)
	mustNotContain(t, resultText(t, fix), "BIG-OUTPUT")
}

// A subagent's meta file that is not a usable file costs the subagent its
// description and nothing else.
func TestUnusableSubagentMetaOnlyCostsTheDescription(t *testing.T) {
	t.Parallel()

	metaRel := projDir + "/" + sidA + "/subagents/agent-p1.meta.json"

	for name, setup := range map[string]func(*fixture){
		"a directory": func(fix *fixture) {
			err := os.MkdirAll(fix.path(metaRel), 0o700)
			if err != nil {
				fix.t.Fatal(err)
			}
		},
		"over 64 MiB": func(fix *fixture) {
			fix.put(metaRel, `{"description":"`+strings.Repeat("d", oversize)+`"}`, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
		},
	} {
		fix := newFixture(t)
		rcd := newRec(sidA, cwdPub, branchMain)

		fix.write(mainRel(sidA), rcd.prompt("u1", 1, "main"))
		fix.write(projDir+"/"+sidA+"/subagents/agent-p1.jsonl", rcd.reply("s1", 2, "the agent spoke"))
		setup(fix)

		rep, err := fix.syn.Sync(context.Background(), time.Time{})
		if err != nil || !rep.Complete {
			t.Fatalf("%s: sync: %+v, %v", name, rep, err)
		}

		mustContain(t, fix.dump(), "the agent spoke")
	}
}
