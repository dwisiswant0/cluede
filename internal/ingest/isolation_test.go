package ingest_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	canaryIso    = "zq9canaryiso7k2m"
	canaryIsoB   = "zq9canaryisob4x8"
	canaryPre    = "zq9canarypre5h1"
	canaryPost   = "zq9canarypost6j3"
	canaryPublic = "publicwordq1"
)

// readerFor opens a reader the way mcpserver does, from the helper's paths.
func readerFor(t *testing.T, fix *fixture, cwd string) *store.Reader {
	t.Helper()

	paths, err := ingest.ResolveReader(fix.home, fix.cfg, cwd)
	if err != nil {
		t.Fatal(err)
	}

	rdr, err := store.OpenReader(paths.Shared, paths.Isolated, paths.Project)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = rdr.Close() })

	return rdr
}

// indexHolds reports whether the bytes of index files, WAL and SHM included,
// hold needle; comp "" is the shared file.
func indexHolds(t *testing.T, home, comp, needle string) bool {
	t.Helper()

	path, err := store.IndexPath(home, ingest.Stamp(), comp)
	if err != nil {
		t.Fatal(err)
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(path + suffix) //nolint:gosec // test path under t.TempDir
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			t.Fatal(err)
		}

		if bytes.Contains(data, []byte(needle)) {
			return true
		}
	}

	return false
}

func isolationFixture(t *testing.T) *fixture {
	t.Helper()

	fix := newFixture(t, cwdIso)
	pub := newRec(sidA, cwdPub, branchMain)
	iso := newRec(sidB, cwdIso, branchMain)
	agent := newRec(sidB, cwdIso, branchMain)

	fix.write(mainRel(sidA), pub.prompt("p1", 1, canaryPublic+" question"))
	fix.write(mainRel(sidB), iso.prompt("i1", 2, "plan "+canaryIso), title(sidB, "title "+canaryIso),
		iso.call("i2", 3, "tu1", "Read", map[string]any{keyFile: cwdIso + "/" + canaryIso + ".go"}))
	fix.write(projDir+"/"+sidB+"/subagents/agent-iso1.jsonl", agent.reply("i3", 4, "agent saw "+canaryIso))
	fix.sync()

	return fix
}

func TestIsolatedProjectIsUnreachableFromOutside(t *testing.T) {
	t.Parallel()

	fix := isolationFixture(t)

	if indexHolds(t, fix.home, "", canaryIso) {
		t.Fatal("the shared index file holds the isolated project's text")
	}

	rdr := readerFor(t, fix, cwdPub)

	assertNoSearchHits(t, rdr)
	assertNoReadOrList(t, rdr)
	assertQueriesClean(t, rdr)
}

func assertNoSearchHits(t *testing.T, rdr *store.Reader) {
	t.Helper()

	for _, project := range []string{"", store.AllProjects, cwdIso} {
		res, err := rdr.Search(context.Background(), searchP(canaryIso, project, ""))
		if err != nil || len(res.Hits) != 0 {
			t.Errorf("search project %q: %v, %v", project, res, err)
		}
	}

	res, err := rdr.Search(context.Background(), searchP(canaryIso, "", sidB))
	if err != nil || len(res.Hits) != 0 {
		t.Errorf("search by explicit session: %v, %v", res, err)
	}
}

func assertNoReadOrList(t *testing.T, rdr *store.Reader) {
	t.Helper()

	_, err := rdr.Read(context.Background(), readP(sidB))
	if !errors.Is(err, store.ErrNotFound) {
		t.Errorf("read of the isolated session: %v, want ErrNotFound", err)
	}

	list, err := rdr.List(context.Background(), listP(store.AllProjects, true))
	if err != nil || len(list.Sessions) != 1 || list.Sessions[0].ID != sidA {
		t.Errorf("list: %+v, %v", list, err)
	}
}

// assertQueriesClean runs SQL over every table the caller can see.
func assertQueriesClean(t *testing.T, rdr *store.Reader) {
	t.Helper()

	for _, sql := range []string{
		`SELECT id, root_id, project, cwd, title, first_prompt, files_touched FROM sessions`,
		`SELECT session_id, uuid, text, tool_path, tool_command FROM events`,
		`SELECT rowid, text FROM events_fts WHERE events_fts MATCH '` + canaryIso + `'`,
	} {
		res, err := rdr.Query(context.Background(), sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}

		for _, row := range res.Rows {
			for _, cell := range row {
				if strings.Contains(cell.Text, canaryIso) {
					t.Errorf("%s leaked %q", sql, cell.Text)
				}
			}
		}
	}

	_, err := rdr.Query(context.Background(), `SELECT text FROM iso.events`)
	if err == nil {
		t.Error("an outside caller could name the iso schema")
	}
}

func TestIsolatedProjectIsFoundFromInside(t *testing.T) {
	t.Parallel()

	fix := isolationFixture(t)
	ctx := context.Background()

	rdr := readerFor(t, fix, cwdIso)

	res, err := rdr.Search(ctx, searchP(canaryIso, store.AllProjects, ""))
	if err != nil || len(res.Hits) < 3 {
		t.Fatalf("search from inside: %+v, %v", res, err)
	}

	read, err := rdr.Read(ctx, readP(sidB))
	if err != nil || len(read.Rows) == 0 {
		t.Errorf("read from inside: %+v, %v", read, err)
	}

	subagent, err := rdr.Read(ctx, readP("iso1"))
	if err != nil || len(subagent.Rows) != 1 {
		t.Errorf("subagent read from inside: %+v, %v", subagent, err)
	}

	if !indexHolds(t, fix.home, compOf(fix.cfg, cwdIso), canaryIso) {
		t.Error("the isolated file doesn't hold its own text")
	}
}

func TestSessionMovesWhenItEntersAnIsolatedProject(t *testing.T) {
	t.Parallel()

	fix := newFixture(t, cwdIso)
	pub := newRec(sidA, cwdPub, branchMain)
	iso := newRec(sidA, cwdIso, branchMain)

	fix.write(mainRel(sidA), pub.prompt("u1", 1, "before the cd "+canaryPre))

	if rep := fix.sync(); rep.RootsMoved != 0 || !indexHolds(t, fix.home, "", canaryPre) {
		t.Fatalf("setup: the first increment should be in the shared file: %+v", rep)
	}

	fix.appendTo(mainRel(sidA), iso.prompt("u2", 5, "after the cd "+canaryPost))

	rep := fix.sync()
	if rep.RootsMoved != 1 || !rep.Complete {
		t.Fatalf("second sync: %+v", rep)
	}

	comp := compOf(fix.cfg, cwdIso)

	for _, canary := range []string{canaryPre, canaryPost} {
		if indexHolds(t, fix.home, "", canary) {
			t.Errorf("shared file bytes still hold %q", canary)
		}

		if !indexHolds(t, fix.home, comp, canary) {
			t.Errorf("isolated file lacks %q", canary)
		}
	}

	assertMovedSessionVisibility(t, fix)
}

// assertMovedSessionVisibility checks that from outside the moved session is
// gone, and from inside it is whole.
func assertMovedSessionVisibility(t *testing.T, fix *fixture) {
	t.Helper()

	outside := readerFor(t, fix, cwdPub)

	list, err := outside.List(context.Background(), listP(store.AllProjects, false))
	if err != nil || len(list.Sessions) != 0 {
		t.Errorf("outside list: %+v, %v", list, err)
	}

	inside := readerFor(t, fix, cwdIso)

	res, err := inside.Search(context.Background(), searchP(canaryPre, store.AllProjects, ""))
	if err != nil || len(res.Hits) != 1 {
		t.Errorf("inside search for the pre-cd text: %+v, %v", res, err)
	}
}

// TestSessionTouchingTwoIsolatedProjectsLandsInOne checks the routing rule:
// the earliest-timestamped isolated cwd wins, in either processing order.
func TestSessionTouchingTwoIsolatedProjectsLandsInOne(t *testing.T) {
	t.Parallel()

	firstRec := newRec(sidA, cwdIso, branchMain)   // earlier
	secondRec := newRec(sidA, cwdIsoB, branchMain) // later
	agentRel := projDir + "/" + sidA + "/subagents/agent-x1.jsonl"

	scenarios := map[string]func(*fixture){
		"main has the earlier cwd, files in order": func(f *fixture) {
			f.write(mainRel(sidA), firstRec.prompt("u1", 1, canaryIso))
			f.write(agentRel, secondRec.reply("a1", 9, canaryIsoB))
			f.touch(mainRel(sidA), 0)
			f.touch(agentRel, time.Minute)
			f.sync()
		},
		"main has the earlier cwd, subagent first": func(f *fixture) {
			f.write(mainRel(sidA), firstRec.prompt("u1", 1, canaryIso))
			f.write(agentRel, secondRec.reply("a1", 9, canaryIsoB))
			f.touch(agentRel, 0)
			f.touch(mainRel(sidA), time.Minute)
			f.sync()
		},
		"increments, later cwd first": func(f *fixture) {
			f.write(agentRel, secondRec.reply("a1", 9, canaryIsoB))
			f.sync()
			f.write(mainRel(sidA), firstRec.prompt("u1", 1, canaryIso))
			f.sync()
		},
		"increments, earlier cwd first": func(f *fixture) {
			f.write(mainRel(sidA), firstRec.prompt("u1", 1, canaryIso))
			f.sync()
			f.write(agentRel, secondRec.reply("a1", 9, canaryIsoB))
			f.sync()
		},
	}

	for name, run := range scenarios {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fix := newFixture(t, cwdIso, cwdIsoB)
			run(fix)

			compA, compB := compOf(fix.cfg, cwdIso), compOf(fix.cfg, cwdIsoB)

			for _, canary := range []string{canaryIso, canaryIsoB} {
				if indexHolds(t, fix.home, "", canary) || indexHolds(t, fix.home, compB, canary) {
					t.Errorf("%q is outside the earliest project's file", canary)
				}

				if !indexHolds(t, fix.home, compA, canary) {
					t.Errorf("%q missing from the earliest project's file", canary)
				}
			}
		})
	}
}

func TestCompartmentsHoldOnlyTheirOwnCanaries(t *testing.T) {
	t.Parallel()

	fix := newFixture(t, cwdIso, cwdIsoB)

	fix.write(mainRel(sidA), newRec(sidA, cwdIso, "m").prompt("a", 1, canaryIso))
	fix.write(mainRel(sidB), newRec(sidB, cwdIsoB, "m").prompt("b", 1, canaryIsoB))
	fix.sync()

	compA, compB := compOf(fix.cfg, cwdIso), compOf(fix.cfg, cwdIsoB)

	for _, test := range []struct {
		comp, canary string
		want         bool
	}{
		{compA, canaryIso, true}, {compA, canaryIsoB, false},
		{compB, canaryIsoB, true}, {compB, canaryIso, false},
		{"", canaryIso, false}, {"", canaryIsoB, false},
	} {
		if got := indexHolds(t, fix.home, test.comp, test.canary); got != test.want {
			t.Errorf("file %q holds %q = %v, want %v", test.comp, test.canary, got, test.want)
		}
	}
}

func TestConfigChangeRefusesUntilReindex(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	fix.write(mainRel(sidA), newRec(sidA, cwdIso, "m").prompt("a", 1, canaryIso))
	fix.sync()

	if !indexHolds(t, fix.home, "", canaryIso) {
		t.Fatal("setup: without isolation the text is in the shared file")
	}

	changed := fix.cfg
	changed.Isolate = []string{cwdIso}

	fix.open(changed)

	_, err := fix.syn.Sync(context.Background(), time.Time{})
	if !errors.Is(err, ingest.ErrIsolationChanged) {
		t.Fatalf("sync after a config change: %v", err)
	}

	_, err = ingest.ResolveReader(fix.home, changed, cwdPub)
	if !errors.Is(err, ingest.ErrIsolationChanged) {
		t.Fatalf("reader setup after a config change: %v", err)
	}

	rep, err := fix.syn.Reindex(context.Background(), time.Time{})
	if err != nil || !rep.Complete {
		t.Fatalf("reindex: %+v, %v", rep, err)
	}

	if indexHolds(t, fix.home, "", canaryIso) || !indexHolds(t, fix.home, compOf(changed, cwdIso), canaryIso) {
		t.Error("after the reindex the text should be only in the isolated file")
	}

	_, err = ingest.ResolveReader(fix.home, changed, cwdPub)
	if err != nil {
		t.Errorf("reader setup after reindex: %v", err)
	}

	fix.sync()
}

// A record whose timestamp is missing or unparseable still says where the
// session was: its isolated cwd must route the session.
func TestCwdOnAnUndatedRecordStillIsolates(t *testing.T) {
	t.Parallel()

	for name, stamp := range map[string]any{"missing": nil, "unparseable": "2026-12-01 12:00:00"} {
		fix := newFixture(t, cwdIso)
		line := map[string]any{
			keyType: roleUser, "uuid": "u1", "cwd": cwdIso, keySession: sidA,
			"message": map[string]any{keyRole: roleUser, keyContent: "undated " + canaryIso},
		}

		if stamp != nil {
			line["timestamp"] = stamp
		}

		fix.write(mainRel(sidA), marshal(line))

		if rep := fix.sync(); rep.EventsNew != 1 {
			t.Fatalf("%s: %+v", name, rep)
		}

		if indexHolds(t, fix.home, "", canaryIso) || !indexHolds(t, fix.home, compOf(fix.cfg, cwdIso), canaryIso) {
			t.Errorf("%s: the undated record's isolated cwd did not isolate the session", name)
		}
	}
}
