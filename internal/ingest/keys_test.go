package ingest_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/config" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const keysFile = "project-keys.json"

// worktreeRepo builds, under a resolved temp dir, a repo with a linked
// worktree outside it, the way Claude Code's worktrees look: the worktree's
// .git file names <repo>/.git/worktrees/<name>.
func worktreeRepo(t *testing.T) (string, string) {
	t.Helper()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	repo := filepath.Join(base, "repo")
	tree := filepath.Join(base, "tree")

	for _, dir := range []string{filepath.Join(repo, ".git"), tree} {
		err = os.MkdirAll(dir, 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}

	gitdir := filepath.Join(repo, ".git", "worktrees", "tree")

	err = os.MkdirAll(gitdir, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	// Git writes the worktree's .git file into <gitdir>/gitdir, and the key
	// resolver trusts the worktree only when it finds it there.
	for path, content := range map[string]string{
		filepath.Join(tree, ".git"):     "gitdir: " + gitdir + "\n",
		filepath.Join(gitdir, "gitdir"): filepath.Join(tree, ".git") + "\n",
	} {
		err = os.WriteFile(path, []byte(content), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return repo, tree
}

func reindex(t *testing.T, fix *fixture) *ingest.Report {
	t.Helper()

	rep, err := fix.syn.Reindex(context.Background(), time.Time{})
	if err != nil || !rep.Complete {
		t.Fatalf("reindex: %+v, %v", rep, err)
	}

	return rep
}

func TestIsolationSurvivesTheWorktreeBeingDeleted(t *testing.T) {
	t.Parallel()

	repo, tree := worktreeRepo(t)
	fix := newFixture(t, repo)
	comp := compOf(fix.cfg, repo)
	rcd := newRec(sidA, tree, branchMain)

	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "in the worktree "+canaryIso))

	if rep := fix.sync(); rep.RootsMoved != 0 || !indexHolds(t, fix.home, comp, canaryIso) {
		t.Fatalf("setup: the worktree's session should be in the repo's compartment: %+v", rep)
	}

	err := os.RemoveAll(tree)
	if err != nil {
		t.Fatal(err)
	}

	// Even a record with no cwd at all makes the root re-route.
	fix.appendTo(mainRel(sidA), title(sidA, "a late title"))

	if rep := fix.sync(); rep.RootsMoved != 0 {
		t.Errorf("sync after the worktree was deleted moved the root: %+v", rep)
	}

	reindex(t, fix)

	if indexHolds(t, fix.home, "", canaryIso) || !indexHolds(t, fix.home, comp, canaryIso) {
		t.Error("the session left its compartment after its worktree was deleted")
	}

	assertNoSearchHits(t, readerFor(t, fix, filepath.Join(filepath.Dir(repo), "elsewhere")))
}

func TestIsolationSurvivesGitInitAbove(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	secret := filepath.Join(base, "home", "secret")
	sub := filepath.Join(secret, "sub")

	err = os.MkdirAll(sub, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	fix := newFixture(t, secret)

	fix.write(mainRel(sidA), newRec(sidA, secret, branchMain).prompt("u1", 1, "at the entry "+canaryIso))
	fix.write(mainRel(sidB), newRec(sidB, sub, branchMain).prompt("u2", 2, "below it "+canaryIsoB))
	fix.sync()

	compSub := compOf(fix.cfg, sub)

	// A dotfiles repo above the isolated folder: the folder's live project
	// key is now the home directory.
	err = os.Mkdir(filepath.Join(base, "home", ".git"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	reindex(t, fix)

	for _, canary := range []string{canaryIso, canaryIsoB} {
		if indexHolds(t, fix.home, "", canary) {
			t.Errorf("%s reached the shared file after a git init above the project", canary)
		}
	}

	if !indexHolds(t, fix.home, compSub, canaryIsoB) {
		t.Error("the project's compartment changed, which is the stable name a reader opens")
	}

	paths, err := ingest.ResolveReader(fix.home, fix.cfg, sub)
	if err != nil {
		t.Fatal(err)
	}

	want, err := store.IndexPath(fix.home, ingest.Stamp(), compSub)
	if err != nil {
		t.Fatal(err)
	}

	if paths.Isolated != want {
		t.Errorf("a reader inside the project opens %q, want %q", paths.Isolated, want)
	}

	// The default scope is the current project, so it must be the project the
	// sync gave the session, not the dotfiles repo the folder now resolves to.
	assertCurrentProject(t, fix, sub, sub, sidB)
}

// assertCurrentProject checks that a reader in cwd has project as its current
// project and that a default-scoped list there finds only session.
func assertCurrentProject(t *testing.T, fix *fixture, cwd, project, session string) {
	t.Helper()

	paths, err := ingest.ResolveReader(fix.home, fix.cfg, cwd)
	if err != nil {
		t.Fatal(err)
	}

	if paths.Project != project {
		t.Errorf("current project in %s = %q, want %q", cwd, paths.Project, project)
	}

	res, err := readerFor(t, fix, cwd).List(context.Background(), store.ListParams{
		Project: "", Since: "", Until: "", Parent: "", IncludeSubagents: false, Limit: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(res.Sessions) != 1 || res.Sessions[0].ID != session {
		t.Errorf("default-scoped list in %s = %+v, want only %s", cwd, res.Sessions, session)
	}
}

func TestIsolationHoldsThroughASymlinkedEntry(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	realDir := filepath.Join(base, "real")
	link := filepath.Join(base, "link")

	err = os.Mkdir(realDir, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(realDir, link)
	if err != nil {
		t.Fatal(err)
	}

	fix := newFixture(t, link)

	fix.write(mainRel(sidA), newRec(sidA, realDir, branchMain).prompt("u1", 1, canaryIso))
	fix.sync()

	if indexHolds(t, fix.home, "", canaryIso) {
		t.Error("an entry spelled through a symlink did not isolate the project spelled directly")
	}
}

func TestProjectKeysFile(t *testing.T) {
	t.Parallel()

	repo, tree := worktreeRepo(t)
	fix := newFixture(t, repo)

	fix.write(mainRel(sidA), newRec(sidA, tree, branchMain).prompt("u1", 1, "x"))
	fix.sync()

	path := filepath.Join(fix.home, keysFile)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("no project key was recorded: %v", err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Errorf("%s mode = %v, want 0600", keysFile, info.Mode().Perm())
	}

	reindex(t, fix)

	_, err = os.Stat(path)
	if err != nil {
		t.Errorf("reindex lost the recorded keys: %v", err)
	}

	err = os.WriteFile(path, []byte("{not json"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.syn.Sync(context.Background(), time.Time{})
	if err == nil {
		t.Error("a corrupt keys file was ignored; isolation would fail open")
	}

	_, err = ingest.ResolveReader(fix.home, fix.cfg, repo)
	if err == nil {
		t.Error("a corrupt keys file was ignored by the reader")
	}
}

func TestSessionOfAnIsolatedProjectCarriesTheProjectKey(t *testing.T) {
	t.Parallel()

	fix := newFixture(t, cwdIso)
	rcd := newRec(sidA, cwdPub, branchMain)
	iso := newRec(sidA, cwdIso, branchMain)

	// It starts in a public project and moves into the isolated one.
	fix.write(mainRel(sidA), rcd.prompt("u1", 1, "start "+canaryPre), iso.prompt("u2", 5, "then "+canaryPost))
	fix.sync()

	rdr := readerFor(t, fix, cwdIso)

	res, err := rdr.List(context.Background(), listP("", false))
	if err != nil || len(res.Sessions) != 1 {
		t.Fatalf("default-scoped list from inside the project: %+v, %v", res, err)
	}

	if res.Sessions[0].Project != cwdIso {
		t.Errorf("project = %q, want %q", res.Sessions[0].Project, cwdIso)
	}
}

// A placed root that the keys can no longer place in an isolated project (the
// record is lost and the worktree is gone) stays where it is: sync never
// moves a root from an isolated file to the shared one.
func TestSyncNeverMovesAnIsolatedRootToTheSharedFile(t *testing.T) {
	t.Parallel()

	repo, tree := worktreeRepo(t)
	fix := newFixture(t, repo)
	comp := compOf(fix.cfg, repo)

	fix.write(mainRel(sidA), newRec(sidA, tree, branchMain).prompt("u1", 1, canaryIso))
	fix.sync()

	for _, path := range []string{tree, filepath.Join(fix.home, keysFile)} {
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatal(err)
		}
	}

	fix.appendTo(mainRel(sidA), title(sidA, "late"))

	if rep := fix.sync(); rep.RootsMoved != 0 || !rep.Complete {
		t.Errorf("sync: %+v", rep)
	}

	if indexHolds(t, fix.home, "", canaryIso) || !indexHolds(t, fix.home, comp, canaryIso) {
		t.Error("the root left its isolated file")
	}
}

// A keys file holding JSON null decodes without an error into a nil map, which
// would panic at the first write; it is corruption like any other.
func TestNullKeysFileIsCorruption(t *testing.T) {
	t.Parallel()

	fix := newFixture(t, cwdIso)
	fix.write(mainRel(sidA), newRec(sidA, cwdIso, branchMain).prompt("u1", 1, "x"))
	fix.sync()

	err := os.WriteFile(filepath.Join(fix.home, keysFile), []byte("null"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	fix.appendTo(mainRel(sidA), newRec(sidA, "/work/other", branchMain).prompt("u2", 2, "y"))

	_, err = fix.syn.Sync(context.Background(), time.Time{})
	if err == nil {
		t.Error("a null keys file was accepted")
	}

	_, err = ingest.ResolveReader(fix.home, fix.cfg, cwdIso)
	if err == nil {
		t.Error("a null keys file was accepted by the reader")
	}
}

// A worktree moved with mv still works in git, but the repo's back-reference
// names the old path, so it can't be verified as the repo's. It must stay out
// of the shared index (the repo is isolated) and still see its own sessions;
// a forged .git file must never open the repo's own compartment.
func TestUnverifiedWorktreeOfAnIsolatedRepoStaysIsolated(t *testing.T) {
	t.Parallel()

	repo, tree := worktreeRepo(t)
	moved := moveWorktree(t, tree)
	forged := forgeWorktree(t, repo, moved)

	fix := newFixture(t, repo)

	fix.write(mainRel(sidA), newRec(sidA, moved, branchMain).prompt("u1", 1, "moved "+canaryIso))
	fix.write(mainRel(sidB), newRec(sidB, forged, branchMain).prompt("u2", 2, "forged "+canaryIsoB))
	fix.write(mainRel(sidC), newRec(sidC, repo, branchMain).prompt("u3", 3, "repo "+canaryPre))
	fix.sync()

	for _, canary := range []string{canaryIso, canaryIsoB, canaryPre} {
		if indexHolds(t, fix.home, "", canary) {
			t.Errorf("%s reached the shared index", canary)
		}
	}

	repoComp := compOf(fix.cfg, repo)

	for name, test := range map[string]struct{ comp, canary, other string }{
		"moved worktree": {config.CompartmentID(moved), canaryIso, canaryIsoB},
		"forged file":    {config.CompartmentID(forged), canaryIsoB, canaryIso},
		"the repo":       {repoComp, canaryPre, canaryIsoB},
	} {
		if !indexHolds(t, fix.home, test.comp, test.canary) || indexHolds(t, fix.home, test.comp, test.other) {
			t.Errorf("%s: its compartment doesn't hold exactly its own canary", name)
		}
	}

	if indexHolds(t, fix.home, repoComp, canaryIso) {
		t.Error("a moved worktree opened the repo's compartment")
	}

	// Found from inside, by project "*", and not from an unrelated directory.
	for _, inside := range []string{moved, forged} {
		assertHits(t, readerFor(t, fix, inside), 1)
	}

	assertHits(t, readerFor(t, fix, filepath.Join(filepath.Dir(repo), "elsewhere")), 0)
}

// moveWorktree renames a linked worktree with mv, which git doesn't know
// about, and returns its new path.
func moveWorktree(t *testing.T, tree string) string {
	t.Helper()

	moved := tree + "-moved"

	err := os.Rename(tree, moved)
	if err != nil {
		t.Fatal(err)
	}

	return moved
}

// forgeWorktree makes a directory whose .git file copies the moved worktree's,
// naming a gitdir of repo that doesn't name it back.
func forgeWorktree(t *testing.T, repo, moved string) string {
	t.Helper()

	forged := filepath.Join(filepath.Dir(repo), "forged")

	err := os.Mkdir(forged, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	gitFile, err := os.ReadFile(filepath.Join(moved, ".git")) //nolint:gosec // test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(forged, ".git"), gitFile, 0o600) //nolint:gosec // test path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}

	return forged
}

// assertHits fails unless a search over all projects for any of the fixture's
// words finds want hits.
func assertHits(t *testing.T, rdr *store.Reader, want int) {
	t.Helper()

	res, err := rdr.Search(context.Background(), searchP("moved OR forged OR repo", store.AllProjects, ""))
	if err != nil || len(res.Hits) != want {
		t.Errorf("reader found %d hits, %v; want %d", len(res.Hits), err, want)
	}
}

// A moved worktree that was recorded as isolated stays isolated when it is
// deleted, and after git worktree repair its new sessions join the repo's
// compartment.
func TestMovedWorktreeIsStickyAndRepairRejoinsTheRepo(t *testing.T) {
	t.Parallel()

	repo, tree := worktreeRepo(t)
	moved := moveWorktree(t, tree)
	fix := newFixture(t, repo)

	fix.write(mainRel(sidA), newRec(sidA, moved, branchMain).prompt("u1", 1, "first "+canaryIso))
	fix.sync()

	movedComp, repoComp := config.CompartmentID(moved), compOf(fix.cfg, repo)

	// Repair: git rewrites the back-reference to the new path.
	backRef := filepath.Join(repo, ".git", "worktrees", "tree", "gitdir")

	err := os.WriteFile(backRef, []byte(filepath.Join(moved, ".git")+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	fix.write(mainRel(sidB), newRec(sidB, moved, branchMain).prompt("u2", 2, "second "+canaryIsoB))
	fix.sync()

	// The old session isn't touched, so it stays where it was placed; the new
	// one is the repo's.
	assertHolds(t, fix, canaryIso, movedComp)
	assertHolds(t, fix, canaryIsoB, repoComp)

	// Once the old session has a new record it routes again.
	fix.appendTo(mainRel(sidA), newRec(sidA, moved, branchMain).prompt("u3", 3, "third"))
	fix.sync()

	assertHolds(t, fix, canaryIso, repoComp)
}

// assertHolds fails unless canary is in the compartment comp and nowhere else:
// not in the shared index and not in the other isolated files.
func assertHolds(t *testing.T, fix *fixture, canary, comp string) {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(fix.home, "index.v*"))
	if err != nil {
		t.Fatal(err)
	}

	want, err := store.IndexPath(fix.home, ingest.Stamp(), comp)
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range files {
		data, err := os.ReadFile(path) //nolint:gosec // test path under t.TempDir
		if err != nil {
			t.Fatal(err)
		}

		holds := strings.Contains(string(data), canary)
		if holds != strings.HasPrefix(path, want) {
			t.Errorf("%s in %s: holds = %v, want %v", canary, filepath.Base(path), holds, !holds)
		}
	}
}

func TestUnverifiedWorktreeStaysIsolatedAfterItIsDeleted(t *testing.T) {
	t.Parallel()

	repo, tree := worktreeRepo(t)
	moved := tree + "-moved"

	err := os.Rename(tree, moved)
	if err != nil {
		t.Fatal(err)
	}

	fix := newFixture(t, repo)

	fix.write(mainRel(sidA), newRec(sidA, moved, branchMain).prompt("u1", 1, "first "+canaryIso))
	fix.sync()

	err = os.RemoveAll(moved)
	if err != nil {
		t.Fatal(err)
	}

	fix.write(mainRel(sidB), newRec(sidB, moved, branchMain).prompt("u2", 2, "second "+canaryIsoB))
	reindex(t, fix)

	if indexHolds(t, fix.home, "", canaryIso) || indexHolds(t, fix.home, "", canaryIsoB) {
		t.Error("a deleted unverified worktree reached the shared index")
	}

	if !indexHolds(t, fix.home, config.CompartmentID(moved), canaryIsoB) {
		t.Error("its later session is not in its own compartment")
	}
}

// A record with no key decodes without an error, and a cwd recorded that way
// would lose the sticky key that keeps it isolated; cluede never writes one.
func TestKeysFileRecordsNeedAKey(t *testing.T) {
	t.Parallel()

	fix := newFixture(t, cwdIso)
	fix.write(mainRel(sidA), newRec(sidA, cwdIso, branchMain).prompt("u1", 1, "x"))
	fix.sync()

	path := filepath.Join(fix.home, keysFile)

	for name, content := range map[string]string{
		"null value":     `{"/work/iso": null}`,
		"empty string":   `{"/work/iso": ""}`,
		"empty key":      `{"/work/iso": {"key": ""}}`,
		"missing key":    `{"/work/iso": {"claimed": "/work/iso"}}`,
		"a number":       `{"/work/iso": 7}`,
		"an array":       `{"/work/iso": ["/work/iso"]}`,
		"a good, a null": `{"/work/pub": "/work/pub", "/work/iso": null}`,
	} {
		err := os.WriteFile(path, []byte(content), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		_, err = fix.syn.Sync(context.Background(), time.Time{})
		if err == nil {
			t.Errorf("%s: sync accepted the keys file", name)
		}

		_, err = ingest.ResolveReader(fix.home, fix.cfg, cwdIso)
		if err == nil {
			t.Errorf("%s: the reader accepted the keys file", name)
		}
	}

	// The older form, a bare key, is still read.
	err := os.WriteFile(path, []byte(`{"/work/iso": "/work/iso"}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	fix.sync()
}

// claimFixture is an isolated repo and a forged directory whose .git file
// claims it, which is isolated by the claim alone.
type claimFixture struct {
	repo, forged string
	fix          *fixture
}

func newClaimFixture(t *testing.T) *claimFixture {
	t.Helper()

	repo, tree := worktreeRepo(t)
	forged := forgeWorktree(t, repo, moveWorktree(t, tree))

	return &claimFixture{repo: repo, forged: forged, fix: newFixture(t, repo)}
}

// assertMixedSessionStaysInTheRepo fails unless the session that touched both
// the forged directory and the repo is in the repo's compartment, with its
// forged-side text too; and the forged directory sees only its own sessions.
func (claim *claimFixture) assertMixedSessionStaysInTheRepo(t *testing.T) {
	t.Helper()

	repoComp := compOf(claim.fix.cfg, claim.repo)

	assertHolds(t, claim.fix, canaryIso, repoComp)
	assertHolds(t, claim.fix, canaryIsoB, repoComp)
	assertHolds(t, claim.fix, canaryPre, config.CompartmentID(claim.forged))

	for _, test := range []struct {
		cwd, canary string
		want        int
	}{
		{claim.repo, canaryIso, 1}, {claim.repo, canaryIsoB, 1}, {claim.forged, canaryIso, 0}, {claim.forged, canaryIsoB, 0},
		{claim.forged, canaryPre, 1}, {claim.repo, canaryPre, 0},
	} {
		rdr := readerFor(t, claim.fix, test.cwd)

		res, err := rdr.Search(context.Background(), searchP(test.canary, store.AllProjects, ""))
		if err != nil || len(res.Hits) != test.want {
			t.Errorf("reader at %s searching %s: %d hits, %v; want %d", test.cwd, test.canary, len(res.Hits), err, test.want)
		}
	}
}

// A session that starts in a directory whose .git file only claims an isolated
// repo, then works in the repo, belongs to the repo whichever came first: the
// claim is enough to keep a directory out of the shared index, but it must not
// pull the repo's text out of the repo's compartment.
func TestForgedClaimDoesNotPullTheRepoOutOfItsCompartment(t *testing.T) {
	t.Parallel()

	for name, claimFirst := range map[string]bool{"claim first": true, "repo first": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			claim := newClaimFixture(t)
			forgedSec, repoSec := 1, 2

			if !claimFirst {
				forgedSec, repoSec = 2, 1
			}

			claim.fix.write(mainRel(sidA),
				newRec(sidA, claim.forged, branchMain).prompt("u1", forgedSec, "forged side "+canaryIsoB),
				newRec(sidA, claim.repo, branchMain).prompt("u2", repoSec, "repo side "+canaryIso))
			claim.fix.write(mainRel(sidB), newRec(sidB, claim.forged, branchMain).prompt("u3", 5, "forged only "+canaryPre))
			claim.fix.sync()

			claim.assertMixedSessionStaysInTheRepo(t)
		})
	}
}

func TestForgedFileWrittenAfterPlacementDoesNotMoveTheRoot(t *testing.T) {
	t.Parallel()

	repo, tree := worktreeRepo(t)
	moved := moveWorktree(t, tree)
	fix := newFixture(t, repo)
	forged := filepath.Join(filepath.Dir(repo), "forged")

	fix.write(mainRel(sidA), newRec(sidA, repo, branchMain).prompt("u1", 3, "repo side "+canaryIso))
	fix.sync()

	// The forged file appears only now, and the session gets an earlier-dated
	// record in it.
	forgeWorktree(t, repo, moved)
	fix.appendTo(mainRel(sidA), newRec(sidA, forged, branchMain).prompt("u2", 1, "forged side "+canaryIsoB))

	if rep := fix.sync(); rep.RootsMoved != 0 {
		t.Errorf("the forged record moved the root: %+v", rep)
	}

	assertHolds(t, fix, canaryIso, compOf(fix.cfg, repo))
	assertHolds(t, fix, canaryIsoB, compOf(fix.cfg, repo))
}

// The same mixed session, in whichever order its files and increments are
// read, ends in the same compartment.
func TestMixedClaimSessionIsOrderIndependent(t *testing.T) {
	t.Parallel()

	forgedRec := func(claim *claimFixture) string {
		return newRec(sidA, claim.forged, branchMain).prompt("u1", 1, "forged side "+canaryIsoB)
	}
	repoRec := func(claim *claimFixture) string {
		return newRec(sidA, claim.repo, branchMain).prompt("u2", 2, "repo side "+canaryIso)
	}
	subRel := projDir + "/" + sidA + "/subagents/agent-x.jsonl"

	for name, build := range map[string]func(claim *claimFixture){
		"one file, claim first": func(claim *claimFixture) {
			claim.fix.write(mainRel(sidA), forgedRec(claim), repoRec(claim))
			claim.fix.sync()
		},
		"claim in the subagent, written first": func(claim *claimFixture) {
			claim.fix.write(subRel, forgedRec(claim))
			claim.fix.write(mainRel(sidA), repoRec(claim))
			claim.fix.sync()
		},
		"claim in the subagent, synced second": func(claim *claimFixture) {
			claim.fix.write(mainRel(sidA), repoRec(claim))
			claim.fix.sync()
			claim.fix.write(subRel, forgedRec(claim))
			claim.fix.sync()
		},
		"repo in a later increment": func(claim *claimFixture) {
			claim.fix.write(mainRel(sidA), forgedRec(claim))
			claim.fix.sync()
			claim.fix.appendTo(mainRel(sidA), repoRec(claim))
			claim.fix.sync()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			claim := newClaimFixture(t)
			claim.fix.write(mainRel(sidB), newRec(sidB, claim.forged, branchMain).prompt("u3", 5, "forged only "+canaryPre))
			build(claim)

			claim.assertMixedSessionStaysInTheRepo(t)
		})
	}
}

// An older binary reads the keys file as a map of cwd to key string. Only a
// record that carries a claim, which an older binary knows nothing about, is
// written as an object; every other record stays a bare string, so a running
// older server keeps working. Both forms are read back.
func TestKeysFileKeepsTheOlderFormForPlainRecords(t *testing.T) {
	t.Parallel()

	claim := newClaimFixture(t)

	claim.fix.write(mainRel(sidA), newRec(sidA, claim.forged, branchMain).prompt("u1", 1, "forged "+canaryIsoB))
	claim.fix.write(mainRel(sidB), newRec(sidB, claim.repo, branchMain).prompt("u2", 2, "repo "+canaryIso))
	claim.fix.sync()

	data, err := os.ReadFile(filepath.Join(claim.fix.home, keysFile))
	if err != nil {
		t.Fatal(err)
	}

	var raw map[string]any

	err = json.Unmarshal(data, &raw)
	if err != nil {
		t.Fatal(err)
	}

	if _, plain := raw[claim.repo].(string); !plain {
		t.Errorf("a record without a claim is %T, want a bare string: %s", raw[claim.repo], data)
	}

	if _, object := raw[claim.forged].(map[string]any); !object {
		t.Errorf("a record with a claim is %T, want an object: %s", raw[claim.forged], data)
	}

	// Both forms are read back: a second sync with the file as written keeps
	// both directories where they were.
	claim.fix.appendTo(mainRel(sidA), newRec(sidA, claim.forged, branchMain).prompt("u3", 3, "more"))
	claim.fix.appendTo(mainRel(sidB), newRec(sidB, claim.repo, branchMain).prompt("u4", 4, "more"))

	if rep := claim.fix.sync(); rep.RootsMoved != 0 {
		t.Errorf("a round trip of the keys file moved a root: %+v", rep)
	}
}
