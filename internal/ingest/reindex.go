package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const zeroChunk = 1 << 20

// errUnreadableIndex is an index file that may hold the cutoff but can't be
// read. The remedies are in the text because the caller can act on them.
var errUnreadableIndex = errors.New("ingest: index can't be read, and may hold the cutoff; " +
	"delete it, or run `cluede reindex --before TIME`, to go on")

// Reindex rebuilds the index from the archive and the source. It waits for
// the sync lock, securely removes every index file of the current version
// stamp, the shared one and every isolated one, then builds a new index: the
// archived generations of every source first, oldest first, then the normal
// sync over the sources. It records the current isolation hash, so it is the
// way out of [ErrIsolationChanged].
//
// Index files of other stamps are left alone, so a running server of an older
// binary keeps working. The home's cutoff is kept unless cutoff is given,
// which replaces it. A Reindex that the context cancels leaves a partial index;
// run Sync to finish it.
//
// A server that has the old files open sees them zeroed and fails until it
// reopens them.
func (s *Syncer) Reindex(ctx context.Context, cutoff time.Time) (*Report, error) {
	// With wait set, acquire returns a lock or an error.
	release, _, err := s.acquire(ctx, true)
	if err != nil {
		return nil, err
	}

	defer release()

	cutoff, err = s.reindexCutoff(cutoff)
	if err != nil {
		return nil, err
	}

	// The cutoff is recorded before anything is wiped. Done the other way
	// round, a failed write or a crash between the two leaves no index and
	// the old cutoff, and the next sync would rebuild under it: under a
	// later cutoff that indexes the records between the two. Done this way,
	// the worst case is an old index under a new cutoff, which the next
	// sync refuses with [ErrCutoffConflict].
	if !cutoff.IsZero() {
		err = writeHomeCutoff(s.home, cutoff)
		if err != nil {
			return nil, err
		}
	}

	err = s.wipeIndexes()
	if err != nil {
		return nil, err
	}

	return s.syncLocked(ctx, cutoff)
}

// reindexCutoff returns the cutoff the rebuilt index uses: the one given, else
// the home's. A cutoff only an index file knows, of this version stamp or an
// older one, is adopted. The home's file
// is checked first, so an unreadable one fails the reindex before it wipes
// anything.
func (s *Syncer) reindexCutoff(given time.Time) (time.Time, error) {
	home, found, err := readHomeCutoff(s.home)
	if err != nil {
		return time.Time{}, err
	}

	switch {
	case !given.IsZero():
		return given, nil
	case found:
		return home, nil
	}

	cutoff, _, err := s.recordedCutoff("")

	return cutoff, err
}

// recordedCutoff reads the cutoff recorded by the shared index files in the
// home, of every version stamp, except skip. The files must agree: found is
// true with their common cutoff, and a disagreement is [ErrCutoffConflict].
// A file with no cutoff says nothing.
//
// A file that can't be opened is an error that names it, whatever its stamp:
// it may hold the only record of the cutoff, and building without one would
// index what the cutoff keeps out.
func (s *Syncer) recordedCutoff(skip string) (time.Time, bool, error) {
	entries, err := os.ReadDir(s.home)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("ingest: list home: %w", err)
	}

	var cutoffs []time.Time

	for _, entry := range entries {
		name := entry.Name()

		isShared := strings.HasPrefix(name, "index.v") && strings.HasSuffix(name, ".db") && !strings.Contains(name, ".iso-")
		if !isShared || entry.IsDir() {
			continue
		}

		path := filepath.Join(s.home, name)
		if path == skip {
			continue
		}

		stored, has, err := readIndexCutoff(path)
		if err != nil {
			return time.Time{}, false, err
		}

		if has {
			cutoffs = append(cutoffs, stored)
		}
	}

	return agreedCutoff(cutoffs)
}

// agreedCutoff returns the one cutoff the list holds, which must agree.
func agreedCutoff(cutoffs []time.Time) (time.Time, bool, error) {
	if len(cutoffs) == 0 {
		return time.Time{}, false, nil
	}

	for _, other := range cutoffs[1:] {
		if !other.Equal(cutoffs[0]) {
			return time.Time{}, false, ErrCutoffConflict
		}
	}

	return cutoffs[0], true, nil
}

// readIndexCutoff reads the cutoff recorded in one index file, read-only.
func readIndexCutoff(path string) (time.Time, bool, error) {
	rdr, err := store.OpenReader(path, "", "")
	if err != nil {
		return time.Time{}, false, fmt.Errorf("%w: %s: %w", errUnreadableIndex, path, err)
	}

	text, found, err := rdr.Meta(store.MetaCutoff)

	err = errors.Join(err, rdr.Close())
	if err != nil {
		return time.Time{}, false, fmt.Errorf("%w: %s: %w", errUnreadableIndex, path, err)
	}

	if !found {
		return time.Time{}, false, nil
	}

	cutoff, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("ingest: index cutoff %q in %s: %w", text, path, err)
	}

	return cutoff, true, nil
}

// indexFiles lists the index files of this stamp that exist, in the order to
// remove them: every isolated file first, the shared one last, and each file's
// -wal and -shm before it.
//
// The shared index records the cutoff the isolated files were built under, so
// it is the sentinel: while it exists, a sync under another cutoff is refused
// ([ErrCutoffConflict]). Removing it last means a wipe that stops half way
// never leaves isolated files that a rebuilt shared index would trust.
func (s *Syncer) indexFiles() ([]string, error) {
	comps, err := s.existingCompartments()
	if err != nil {
		return nil, err
	}

	var files []string

	for _, comp := range append(comps, "") {
		path, err := s.indexPath(comp)
		if err != nil {
			return nil, err
		}

		for _, suffix := range []string{"-wal", "-shm", ""} {
			_, err = os.Lstat(path + suffix)
			if err == nil {
				files = append(files, path+suffix)
			}
		}
	}

	return files, nil
}

// wipeSuffix marks a file that is being overwritten and removed. It is not an
// index name (those end in .db, -wal or -shm), so nothing that looks for
// indexes, a reader, a writer or the scan for a recorded cutoff, ever opens it.
const wipeSuffix = ".wipe"

// wipeIndexes securely removes every index file of this stamp, in the order
// of [Syncer.indexFiles], and stops at the first failure. It first finishes
// any file that an earlier wipe renamed and didn't get to remove. A sync and a
// purge finish them too.
func (s *Syncer) wipeIndexes() error {
	err := s.finishWipes()
	if err != nil {
		return err
	}

	files, err := s.indexFiles()
	if err != nil {
		return err
	}

	for _, path := range files {
		err = secureRemove(path)
		if err != nil {
			return err
		}
	}

	return nil
}

// finishWipes removes the files of this stamp that an interrupted wipe
// renamed with [wipeSuffix] before overwriting them.
func (s *Syncer) finishWipes() error {
	entries, err := os.ReadDir(s.home)
	if err != nil {
		return fmt.Errorf("ingest: list home: %w", err)
	}

	prefix := "index.v" + s.stamp + "."

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, wipeSuffix) {
			continue
		}

		err = secureRemove(filepath.Join(s.home, name))
		if err != nil {
			return err
		}
	}

	return nil
}

// secureRemove overwrites a file with zeros, syncs it, and removes it. The file
// is renamed with [wipeSuffix] once it is open for writing and before the
// first byte is overwritten: a wipe that stops half way then leaves a file
// that no index lookup matches, which the next sync, reindex or purge
// finishes ([Syncer.finishWipes]), and not a half-zeroed index that blocks
// every sync. It is best effort: on an SSD, or a
// copy-on-write file system such as APFS, the overwrite can land in new blocks
// and leave the old ones behind, so the guarantee is only as strong as the
// file system's. The deletes in the index itself (secure_delete, FTS5
// secure-delete) are the same kind of best effort.
func secureRemove(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0) //nolint:gosec // path is an index file inside the cluede home
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("ingest: open %s: %w", path, err)
	}

	if !strings.HasSuffix(path, wipeSuffix) {
		err = os.Rename(path, path+wipeSuffix)
		if err == nil {
			// The rename must reach the disk before the first byte is
			// overwritten, or a power loss could bring the half-zeroed file
			// back under its index name.
			err = syncDir(filepath.Dir(path))
		}

		if err != nil {
			return errors.Join(fmt.Errorf("ingest: rename %s: %w", path, err), file.Close())
		}

		path += wipeSuffix
	}

	err = zeroFill(file)

	err = errors.Join(err, file.Sync(), file.Close())
	if err != nil {
		return fmt.Errorf("ingest: overwrite %s: %w", path, err)
	}

	err = os.Remove(path)
	if err != nil {
		return fmt.Errorf("ingest: remove %s: %w", path, err)
	}

	return nil
}

func zeroFill(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat: %w", err)
	}

	zeros := make([]byte, zeroChunk)

	for left := info.Size(); left > 0; {
		n, err := file.Write(zeros[:min(int64(len(zeros)), left)])
		if err != nil {
			return fmt.Errorf("write: %w", err)
		}

		left -= int64(n)
	}

	return nil
}
