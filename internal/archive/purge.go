package archive

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

const (
	uuidPattern = "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"
	minNested   = 3 // <proj>/<sid>/<file>
)

// isSessionID reports whether str has the 8-4-4-4-12 shape of a Claude Code
// session id, in lower-case hex. The fixed shape keeps Purge exact: an id
// cannot hold a separator or be a prefix of another id, and a stray file such
// as history.jsonl is never mistaken for a session. Lower case only, because
// ids are matched against file names byte for byte; accepting "AB…" would let
// Purge write a tombstone that removes nothing, or, on a case-insensitive
// file system, block the session "ab…" without removing its data.
func isSessionID(str string) bool {
	if len(str) != len(uuidPattern) {
		return false
	}

	for i := range len(str) {
		if !matchesPattern(uuidPattern[i], str[i]) {
			return false
		}
	}

	return true
}

// matchesPattern reports whether char fits the pattern byte: '-' for '-',
// a lower-case hex digit for anything else.
func matchesPattern(pattern, char byte) bool {
	if pattern == '-' {
		return char == '-'
	}

	return char >= '0' && char <= '9' || char >= 'a' && char <= 'f'
}

// sessionOf returns the session that a path owns, or "" if it belongs to
// none. segs is the split <proj>/... path.
//
//	<proj>/<sid>.jsonl, <sid>.jsonl.superseded-*, <sid>.orphaned-*.jsonl
//	<proj>/<sid>/**   (subagents, tool-results, workflow files)
//
// Archive-side suffixes (.g<N>.gz, .json, .tmp) follow the source name, so the
// same rule classifies source paths and archive paths.
func sessionOf(segs []string) string {
	name := segs[1]
	if len(segs) < minNested {
		name, _, _ = strings.Cut(name, ".")
	}

	if isSessionID(name) {
		return name
	}

	return ""
}

func (a *Archive) sessionPurged(segs []string) (bool, error) {
	sid := sessionOf(segs)
	if sid == "" {
		return false, nil
	}

	return a.IsPurged(sid)
}

// IsPurged reports whether sessionID has a tombstone. Ingest skips such
// sessions entirely; [Archive.Sync] refuses their files.
//
// An error means the answer is unknown, not "no": a tombstone directory that
// cannot be read must stop the caller from archiving the session again.
func (a *Archive) IsPurged(sessionID string) (bool, error) {
	if !isSessionID(sessionID) {
		return false, nil
	}

	_, err := a.arc.Stat(path.Join(purgedDir, sessionID))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("check tombstone of %s: %w", sessionID, err)
	}

	return true, nil
}

// SessionFiles lists the archive-relative paths of every file that belongs to
// sessionID, in every project directory: exactly what [Archive.Purge] would
// remove. It changes nothing.
func (a *Archive) SessionFiles(sessionID string) ([]string, error) {
	if !isSessionID(sessionID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidSession, sessionID)
	}

	projects, err := a.projectDirs()
	if err != nil {
		return nil, err
	}

	var files []string

	for _, proj := range projects {
		found, err := a.sessionFilesIn(proj, sessionID)
		if err != nil {
			return nil, err
		}

		files = append(files, found...)
	}

	return files, nil
}

// projectDirs lists the project directories in the archive.
func (a *Archive) projectDirs() ([]string, error) {
	entries, err := fs.ReadDir(a.arc.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("list archive: %w", err)
	}

	var projects []string

	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != purgedDir {
			projects = append(projects, entry.Name())
		}
	}

	return projects, nil
}

// sessionFilesIn lists the archive-relative paths of files in project proj
// that belong to sessionID.
func (a *Archive) sessionFilesIn(proj, sessionID string) ([]string, error) {
	var files []string

	err := fs.WalkDir(a.arc.FS(), proj, func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && sessionOf(strings.Split(name, "/")) == sessionID {
			files = append(files, name)
		}

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", proj, err)
	}

	return files, nil
}

// Purge deletes every archive file and sidecar that belongs to sessionID, in
// every project directory, and returns the archive-relative paths it
// removed. It is the only operation that deletes archived data. Purging a
// session that has nothing archived still writes the tombstone. It is safe
// to repeat, and a failed Purge can be run again to finish. Removals are
// fsynced before it returns.
//
// The tombstone is written, and made durable, before anything is deleted.
// The source files stay on disk, so a Sync that ran between the deletion and
// the tombstone, or after a crash between them, would archive the session
// again and undo the purge. With the tombstone first, a crash leaves a
// tombstone and some leftover files, and running Purge again finishes the
// job.
func (a *Archive) Purge(sessionID string) ([]string, error) {
	if !isSessionID(sessionID) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidSession, sessionID)
	}

	err := a.writeTombstone(sessionID)
	if err != nil {
		return nil, err
	}

	files, err := a.SessionFiles(sessionID)
	if err != nil {
		return nil, err
	}

	removed, errs := a.removeFiles(files)

	projects, err := a.projectDirs()
	if err != nil {
		return removed, errors.Join(append(errs, err)...)
	}

	for _, proj := range projects {
		errs = append(errs, a.removeSessionDir(proj, sessionID))
	}

	return removed, errors.Join(errs...)
}

// removeFiles removes the named files and fsyncs the directories they were
// in. It returns the ones it removed.
func (a *Archive) removeFiles(files []string) ([]string, []error) {
	var (
		removed []string
		errs    []error
		dirs    []string
	)

	for _, name := range files {
		err := a.arc.Remove(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", name, err))

			continue
		}

		removed = append(removed, name)

		if !slices.Contains(dirs, path.Dir(name)) {
			dirs = append(dirs, path.Dir(name))
		}
	}

	for _, dir := range dirs {
		errs = append(errs, a.syncDir(dir))
	}

	return removed, errs
}

// removeSessionDir drops the emptied <proj>/<sid>/ tree and fsyncs proj. A
// file left in it is the session's own, from a failed Remove that is already
// reported.
func (a *Archive) removeSessionDir(proj, sessionID string) error {
	dir := path.Join(proj, sessionID)

	_, err := a.arc.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("check %s: %w", dir, err)
	}

	err = a.arc.RemoveAll(dir)
	if err != nil {
		return fmt.Errorf("remove %s: %w", dir, err)
	}

	return a.syncDir(proj)
}

// writeTombstone creates purged/<sid> and fsyncs it and its directories.
func (a *Archive) writeTombstone(sessionID string) error {
	err := mkdirAllSynced(a.arc, purgedDir)
	if err != nil {
		return err
	}

	file, err := a.arc.OpenFile(path.Join(purgedDir, sessionID), os.O_WRONLY|os.O_CREATE, filePerm)
	if err != nil {
		return fmt.Errorf("create tombstone: %w", err)
	}

	err = errors.Join(file.Sync(), file.Close())
	if err != nil {
		return fmt.Errorf("sync tombstone: %w", err)
	}

	return a.syncDir(purgedDir)
}
