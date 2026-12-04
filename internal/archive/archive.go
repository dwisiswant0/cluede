// Package archive is cluede's L2 source of truth: verbatim, gzip-compressed
// copies of everything under Claude Code's projects directory except
// <proj>/memory/**.
//
// The archive never loses bytes. The only operation that deletes archived
// data is [Archive.Purge]; Sync removes only the temp names it created itself.
// A source that disappears or shrinks leaves the archive as it was.
//
// Layout, with <rel> the source path relative to the projects directory:
//
//	<archiveRoot>/<rel>.g<N>.gz    generation N >= 1
//	<archiveRoot>/<rel>.json       sidecar for the current generation
//	<archiveRoot>/purged/<sid>     tombstone (empty file)
//
// A generation file holds one or more gzip members; [Archive.Open] reads them
// back as one stream. Directories are 0700 and files 0600.
//
// The caller owns the walk over the source tree and calls [Archive.Sync] once
// per file. An Archive is not safe for concurrent use: cluede's sync lock
// admits one writer at a time, and Sync, Purge and the read methods rely on
// that.
package archive

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// IdleAfter is how long a .jsonl source must go unmodified before Sync
	// archives it regardless of how little is pending.
	IdleAfter = 10 * time.Minute
	// PendingThreshold is the number of unarchived bytes at which Sync
	// archives a .jsonl source even though it is still being written.
	PendingThreshold = 4 << 20

	dirPerm  = 0o700
	filePerm = 0o600

	purgedDir  = "purged"
	memoryDir  = "memory"
	jsonlExt   = ".jsonl"
	gzExt      = ".gz"
	sidecarExt = ".json"
	tmpExt     = ".tmp"
)

var (
	// ErrInvalidPath reports a relative path that is not a clean,
	// slash-separated <proj>/<file> path, or that would collide with the
	// archive's own layout.
	ErrInvalidPath = errors.New("invalid archive path")
	// ErrInvalidSession reports a session id that is not UUID-shaped.
	ErrInvalidSession = errors.New("invalid session id")
	// ErrNotRegular reports a source that is not a regular file.
	ErrNotRegular = errors.New("source is not a regular file")
)

// Action says what [Archive.Sync] did.
type Action int

const (
	// ActionSkipped means the file is not archived: it is under memory/ or
	// belongs to a purged session.
	ActionSkipped Action = iota
	// ActionUnchanged means nothing new needed archiving, or the source is
	// gone.
	ActionUnchanged
	// ActionDeferred means a .jsonl source has unarchived data, but it is
	// still active and below [PendingThreshold].
	ActionDeferred
	// ActionAppended means a new gzip member was appended to the current
	// generation.
	ActionAppended
	// ActionNewGeneration means the whole source was written as a new
	// generation file, the first one included.
	ActionNewGeneration
)

// Result is the outcome of [Archive.Sync].
type Result struct {
	Action Action
	// Gen is the current generation after the call; 0 if nothing has been
	// archived for the file.
	Gen int
}

// Archive reads the source tree and writes the archive tree. Both roots are
// [os.Root]s, so a crafted relative path cannot reach outside them.
type Archive struct {
	src *os.Root
	arc *os.Root
}

// New opens sourceRoot, which must exist, and archiveRoot, which is created
// with mode 0700 if missing.
func New(sourceRoot, archiveRoot string) (*Archive, error) {
	src, err := os.OpenRoot(sourceRoot)
	if err != nil {
		return nil, fmt.Errorf("open source root: %w", err)
	}

	err = createRoot(archiveRoot)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create archive root: %w", err), src.Close())
	}

	arc, err := os.OpenRoot(archiveRoot)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open archive root: %w", err), src.Close())
	}

	return &Archive{src: src, arc: arc}, nil
}

// createRoot creates dir, and any missing parents, with their directory
// entries made durable.
func createRoot(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", dir, err)
	}

	existing := abs

	for {
		_, err = os.Stat(existing)
		if err == nil {
			break
		}

		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(existing) == existing {
			return fmt.Errorf("stat %s: %w", existing, err)
		}

		existing = filepath.Dir(existing)
	}

	rel, err := filepath.Rel(existing, abs)
	if err != nil || rel == "." {
		return err //nolint:wrapcheck // Rel only fails for paths that Abs already made consistent
	}

	root, err := os.OpenRoot(existing)
	if err != nil {
		return fmt.Errorf("open %s: %w", existing, err)
	}

	return errors.Join(mkdirAllSynced(root, filepath.ToSlash(rel)), root.Close())
}

// Close releases both roots.
func (a *Archive) Close() error {
	return errors.Join(a.src.Close(), a.arc.Close())
}

// Sync archives the source file rel, a slash-separated path relative to the
// source root. now is the clock for the idle rule.
//
// A .jsonl file is append-only in practice, so it is archived incrementally
// and only once it is idle or [PendingThreshold] bytes are pending. Every
// other file is copied whole, once per distinct content, without waiting.
// A missing source is not an error and changes nothing.
func (a *Archive) Sync(rel string, now time.Time) (Result, error) {
	segs, err := splitRel(rel)
	if err != nil {
		return Result{}, err
	}

	if segs[1] == memoryDir {
		return Result{Action: ActionSkipped, Gen: 0}, nil
	}

	purged, err := a.sessionPurged(segs)
	if err != nil {
		return Result{}, err
	}

	if purged {
		return Result{Action: ActionSkipped, Gen: 0}, nil
	}

	src, info, err := a.openRegular(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return Result{Action: ActionUnchanged, Gen: a.loadSidecar(rel).Gen}, nil
	}

	if err != nil {
		return Result{}, err
	}

	defer func() { _ = src.Close() }() // read-only; nothing to lose on a failed close

	prior := a.loadSidecar(rel)
	if strings.HasSuffix(rel, jsonlExt) {
		return a.syncAppendOnly(rel, src, info, prior, now)
	}

	return a.syncWhole(rel, src, info, prior)
}

// openRegular opens the source file rel for reading. It refuses anything but
// a regular file before it opens, because opening a FIFO for reading blocks
// until a writer appears, and Sync runs under cluede's sync lock. The open
// itself is non-blocking and the file is checked again afterwards, since the
// path can change between the first check and the open.
func (a *Archive) openRegular(rel string) (*os.File, fs.FileInfo, error) {
	info, err := a.src.Stat(rel)
	if err != nil {
		return nil, nil, fmt.Errorf("stat source %s: %w", rel, err)
	}

	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, rel)
	}

	src, err := a.src.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open source %s: %w", rel, err)
	}

	info, err = src.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%w: %s", ErrNotRegular, rel)
	}

	if err != nil {
		return nil, nil, errors.Join(err, src.Close())
	}

	return src, info, nil
}

// splitRel validates rel and returns its segments. rel must have at least a
// project and a file segment, and must not start in the tombstone directory.
func splitRel(rel string) ([]string, error) {
	segs := strings.Split(rel, "/")
	if !fs.ValidPath(rel) || len(segs) < 2 || segs[0] == purgedDir {
		return nil, fmt.Errorf("%w: %q", ErrInvalidPath, rel)
	}

	return segs, nil
}

// genName is the archive path of generation gen of rel, always
// <rel>.g<N>.gz, generation 1 included. A uniform suffix is what keeps the
// names of different sources apart: a source p/x.g2 (generation 1,
// p/x.g2.g1.gz) can never share a name with generation 2 of p/x (p/x.g2.gz).
func genName(rel string, gen int) string {
	return fmt.Sprintf("%s.g%d%s", rel, gen, gzExt)
}

func sidecarName(rel string) string { return rel + sidecarExt }

// mkdirParent creates the archive directory that holds name.
func (a *Archive) mkdirParent(name string) error {
	return mkdirAllSynced(a.arc, path.Dir(name))
}

// syncDir fsyncs an archive directory so renames, links and removals in it
// survive a crash.
func (a *Archive) syncDir(dir string) error {
	return syncDirIn(a.arc, dir)
}

func syncDirIn(root *os.Root, dir string) error {
	handle, err := root.Open(dir)
	if err != nil {
		return fmt.Errorf("open dir %s: %w", dir, err)
	}

	return errors.Join(handle.Sync(), handle.Close())
}

// mkdirAllSynced creates dir under root, then fsyncs the parent of every
// directory it created, so the new directory entries survive a crash. The
// caller syncs dir itself when it adds files to it.
func mkdirAllSynced(root *os.Root, dir string) error {
	var created []string

	for cur := dir; cur != "."; cur = path.Dir(cur) {
		_, err := root.Stat(cur)
		if err == nil {
			break
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("stat %s: %w", cur, err)
		}

		created = append(created, cur)
	}

	if len(created) == 0 {
		return nil
	}

	err := root.MkdirAll(dir, dirPerm)
	if err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}

	for _, cur := range created {
		err = syncDirIn(root, path.Dir(cur))
		if err != nil {
			return err
		}
	}

	return nil
}
