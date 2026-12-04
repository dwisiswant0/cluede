//go:build unix

package transcript_test

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// The .git file chooses which path is opened as the gitdir's back-reference,
// so it must not make the resolver open a FIFO, which blocks until a writer
// shows up, or any other file that isn't a regular one.
func TestResolveDoesNotOpenNonRegularFiles(t *testing.T) {
	t.Parallel()

	tree := newProjectTree(t)
	repo := tree.mkdir("repo")
	gitdir := filepath.Join(repo, ".git", "worktrees", "evil")

	tree.mkdir("repo", ".git", "worktrees", "evil")

	err := syscall.Mkfifo(filepath.Join(gitdir, "gitdir"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	evil := tree.mkdir("evil")
	tree.write(filepath.Join(evil, ".git"), "gitdir: "+gitdir+"\n")

	// A .git file that is itself a FIFO.
	pipe := tree.mkdir("pipe")

	err = syscall.Mkfifo(filepath.Join(pipe, ".git"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	for name, test := range map[string]struct {
		cwd  string
		want transcript.Project
	}{
		// The claim is still reported: an unverifiable worktree isn't trusted
		// to be the repo's, but it mustn't be taken for a plain directory.
		"back-reference": {evil, transcript.Project{Key: evil, Claimed: repo}},
		".git file":      {pipe, transcript.Project{Key: pipe, Claimed: ""}},
	} {
		cwd := test.cwd
		done := make(chan transcript.Project, 1)

		go func() {
			var resolver transcript.ProjectResolver

			done <- resolver.Resolve(cwd)
		}()

		select {
		case got := <-done:
			if got != test.want {
				t.Errorf("%s: Resolve = %+v, want %+v", name, got, test.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: Resolve blocked on a FIFO", name)
		}
	}
}
