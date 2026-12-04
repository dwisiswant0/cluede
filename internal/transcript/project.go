package transcript

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// maxGitFileSize bounds the read of a .git file, which holds one line.
const maxGitFileSize = 4096

// Project is what a working directory resolves to.
type Project struct {
	// Key is the project key.
	Key string
	// Claimed is the main checkout that a worktree-shaped .git file named
	// but that no back-reference verified, or "". The file is text anyone
	// can write, and a real worktree that was moved with mv rather than
	// git worktree move looks the same, so the claim proves nothing and the
	// directory is its own project (Key). A caller that must not let such a
	// directory into a shared place can still ask whether Claimed is
	// protected.
	Claimed string
}

// ProjectResolver maps a cwd to its project key. The zero value is ready to
// use and safe for concurrent use. It caches per cwd for its lifetime, so a
// directory that gains or loses a .git later keeps its first answer.
type ProjectResolver struct {
	mu    sync.Mutex
	cache map[string]Project
}

// Key returns the project key for cwd; see [ProjectResolver.Resolve].
func (r *ProjectResolver) Key(cwd string) string { return r.Resolve(cwd).Key }

// Resolve returns the project for cwd, in pure Go with no git process:
//   - the first ancestor (or cwd itself) with a .git directory is the key;
//   - a .git file that reads "gitdir: <main>/.git/worktrees/<name>" makes the
//     main checkout <main> the key, so all worktrees of a repo share one
//     project, provided <main>/.git/worktrees/<name>/gitdir names that .git
//     file back; a .git file that isn't backed that way is its own project,
//     and reports <main> as Claimed;
//   - ancestors are checked even when they no longer exist, so a deleted
//     directory inside a repo keys to that repo;
//   - with no .git on any ancestor, the key is the cleaned cwd.
//
// An empty cwd has an empty key.
func (r *ProjectResolver) Resolve(cwd string) Project {
	r.mu.Lock()
	proj, cached := r.cache[cwd]
	r.mu.Unlock()

	if cached {
		return proj
	}

	proj = resolveProject(cwd)

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cache == nil {
		r.cache = map[string]Project{}
	}

	r.cache[cwd] = proj

	return proj
}

func resolveProject(cwd string) Project {
	if !filepath.IsAbs(cwd) {
		return Project{Key: cwd, Claimed: ""}
	}

	clean := filepath.Clean(cwd)

	// Ancestors are checked whether or not they still exist: a deleted
	// worktree inside a repo still belongs to that repo.
	for dir := clean; ; {
		info, err := os.Lstat(filepath.Join(dir, ".git"))

		switch {
		case err != nil:
		case info.IsDir():
			return Project{Key: dir, Claimed: ""}
		case info.Mode().IsRegular():
			return mainCheckout(dir)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return Project{Key: clean, Claimed: ""}
		}

		dir = parent
	}
}

// mainCheckout resolves the .git file in dir. Anything that isn't a linked
// worktree (a submodule, an unreadable file) is its own project.
//
// A .git file is text anyone can write, and the project key decides which
// compartment a reader is handed, so "gitdir: <main>/.git/worktrees/x" alone
// proves nothing. A real linked worktree has a back-reference: git writes the
// path of the worktree's .git file into <gitdir>/gitdir. The worktree counts
// only when that names this very .git file. When it doesn't, the directory is
// its own project and <main> is reported as the claim.
func mainCheckout(dir string) Project {
	own := Project{Key: dir, Claimed: ""}
	gitFile := filepath.Join(dir, ".git")

	data, ok := readBounded(gitFile)
	if !ok {
		return own
	}

	gitdir, found := strings.CutPrefix(strings.TrimSpace(data), "gitdir:")
	if !found {
		return own
	}

	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}

	gitdir = filepath.Clean(gitdir)
	worktrees := string(filepath.Separator) + "worktrees" + string(filepath.Separator)

	mainGit, _, found := strings.CutLast(gitdir, worktrees)
	if !found || filepath.Base(mainGit) != ".git" {
		return own
	}

	if !backReferences(gitdir, gitFile) {
		own.Claimed = filepath.Dir(mainGit)

		return own
	}

	return Project{Key: filepath.Dir(mainGit), Claimed: ""}
}

// backReferences reports whether <gitdir>/gitdir names gitFile. The name is
// absolute, or relative to gitdir, and is compared as a file, so a symlinked
// spelling or another case of the same path still matches.
func backReferences(gitdir, gitFile string) bool {
	data, ok := readBounded(filepath.Join(gitdir, "gitdir"))
	if !ok {
		return false
	}

	named := strings.TrimSpace(data)
	if !filepath.IsAbs(named) {
		named = filepath.Join(gitdir, named)
	}

	want, err := os.Stat(gitFile)
	if err != nil {
		return false
	}

	got, err := os.Stat(named)

	return err == nil && os.SameFile(got, want)
}

// readBounded reads a small regular file of at most maxGitFileSize bytes. ok
// is false when it can't be read or isn't a regular file.
//
// Some of the paths read here are named by a .git file, which anyone can
// write, so the file is checked before and after it is opened, and opened
// without blocking: opening a FIFO waits for a writer, which would hang the
// caller (the sync, holding its lock), and a device or a symlink to one has
// effects of its own.
func readBounded(path string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}

	flags := os.O_RDONLY | syscall.O_NONBLOCK

	file, err := os.OpenFile(path, flags, 0) //nolint:gosec // checked regular above, bounded below
	if err != nil {
		return "", false
	}

	defer func() { _ = file.Close() }()

	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}

	data, err := io.ReadAll(io.LimitReader(file, maxGitFileSize))

	return string(data), err == nil
}
