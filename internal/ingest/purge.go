package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"go.dw1.io/cluede/internal/store"      //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// PurgedSession is a session that a purge removes, or removed, from an index
// file.
type PurgedSession struct {
	ID, Kind, Title string
	Events          int
	// Index is the base name of the index file that held it.
	Index string
}

// SharedCopy is a session outside the purge that holds copies of records of a
// purged session: a continuation or a fork. Purge leaves it alone and reports
// it, so the user can decide. Only sessions in the same index file are found.
type SharedCopy struct {
	Session string
	// Root is the purged session whose records it shares.
	Root string
	// UUIDs is how many record uuids they have in common.
	UUIDs int
}

// PurgeReport is what [Syncer.PurgePreview] says a purge will do and what
// [Syncer.Purge] did.
type PurgeReport struct {
	// Sessions are the main sessions and their subagents in every index file
	// of the current stamp.
	Sessions []PurgedSession
	// ArchiveFiles are the archive files of the sessions, relative to the
	// archive root.
	ArchiveFiles []string
	// SourcePaths are the files under Claude Code's projects directory that
	// purge never touches, as absolute paths. A later sync does not read them
	// again: the tombstone stops it.
	SourcePaths []string
	// PendingCheckpoints are the index files, by base name, whose log an
	// earlier purge or move could not truncate, so deleted text may still be
	// in them. A purge truncates them even when the session it names is
	// already gone, and the command that reruns it finishes the earlier one.
	PendingCheckpoints []string
	// SharedCopies are other sessions that hold copies of the same records.
	SharedCopies []SharedCopy
	// OtherIndexFiles are the index files of other version stamps, with
	// their -wal and -shm, as absolute paths. This binary can't open them,
	// so it can't delete the session's rows from them; they are disposable
	// caches, so Purge securely removes them whole.
	OtherIndexFiles []string
}

// PurgePreview reports what [Syncer.Purge] would do for the root sessions ids,
// without changing anything. It takes the sync lock while it reads the index
// files.
func (s *Syncer) PurgePreview(ctx context.Context, ids []string) (*PurgeReport, error) {
	return s.purge(ctx, ids, false)
}

// Purge deletes the root sessions ids, and their subagents, from the archive
// and from every index file of the current stamp, shared and isolated. It is
// the only thing that deletes archived data, and only the CLI calls it, when
// the user asks.
//
// The order matters. The archive writes the tombstone first, so a sync can
// never read the session again from the source, which purge leaves on disk;
// then the index rows go, with their text overwritten and the WAL truncated.
// A checkpoint that can't finish is retried and then returned as an error,
// never reported as done; running Purge again finishes the job.
//
// Index files of other version stamps may hold the text too, and only their
// own binary can open them, so Purge removes them whole (see
// [PurgeReport.OtherIndexFiles]). A running server of an older binary loses
// its index and has to be restarted.
//
// Each id must be a lower-case UUID.
func (s *Syncer) Purge(ctx context.Context, ids []string) (*PurgeReport, error) {
	return s.purge(ctx, ids, true)
}

func (s *Syncer) purge(ctx context.Context, ids []string, doIt bool) (*PurgeReport, error) {
	for _, target := range ids {
		if !validSessionID(target) {
			return nil, fmt.Errorf("%w: %q", ErrInvalidSessionID, target)
		}
	}

	ids = slices.Compact(slices.Sorted(slices.Values(ids)))

	// With wait set, acquire returns a lock or an error.
	release, _, err := s.acquire(ctx, true)
	if err != nil {
		return nil, err
	}

	defer release()

	if doIt {
		// A file that an interrupted reindex renamed and didn't remove still
		// holds text, and no index name leads to it. Purge can't report
		// success while it does.
		err = s.finishWipes()
		if err != nil {
			return nil, err
		}
	}

	indexes, err := s.openIndexes()
	if err != nil {
		return nil, err
	}

	rep, err := s.collect(ids, indexes)
	if err == nil && doIt {
		err = s.remove(ctx, ids, indexes, rep)

		// What is still pending now, not what was before.
		rep.PendingCheckpoints = nil
		err = errors.Join(err, collectPending(rep, indexes))
	}

	for _, idx := range indexes {
		err = errors.Join(err, idx.wtr.Close())
	}

	return rep, err
}

// validSessionID accepts the lower-case UUID form the archive requires. The
// classifier accepts exactly the UUID shape, so a path-like or short id can't
// pass.
func validSessionID(target string) bool {
	return target == strings.ToLower(target) && transcript.ClassifyPath(target+".jsonl").Kind == transcript.PathMain
}

// index is an open index file.
type index struct {
	name string
	comp string
	wtr  *store.Writer
}

// openIndexes opens the index files of this stamp that exist; it never
// creates one.
func (s *Syncer) openIndexes() ([]index, error) {
	comps, err := s.existingCompartments()
	if err != nil {
		return nil, err
	}

	shared, err := s.indexPath("")
	if err != nil {
		return nil, err
	}

	_, err = os.Lstat(shared)
	if err == nil {
		comps = append([]string{""}, comps...)
	}

	var indexes []index

	for _, comp := range comps {
		path, err := s.indexPath(comp)
		if err != nil {
			return nil, errors.Join(err, closeIndexes(indexes))
		}

		wtr, err := store.OpenWriter(path)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("ingest: %w", err), closeIndexes(indexes))
		}

		indexes = append(indexes, index{name: pathBase(path), comp: comp, wtr: wtr})
	}

	return indexes, nil
}

func closeIndexes(indexes []index) error {
	errs := make([]error, 0, len(indexes))

	for _, idx := range indexes {
		errs = append(errs, idx.wtr.Close())
	}

	return errors.Join(errs...)
}

func pathBase(p string) string {
	return path.Base(strings.ReplaceAll(p, string(os.PathSeparator), "/"))
}

// collect gathers what a purge of ids covers.
func (s *Syncer) collect(ids []string, indexes []index) (*PurgeReport, error) {
	rep := new(PurgeReport)

	for _, target := range ids {
		files, err := s.arc.SessionFiles(target)
		if err != nil {
			return nil, fmt.Errorf("ingest: %w", err)
		}

		rep.ArchiveFiles = append(rep.ArchiveFiles, files...)

		for _, idx := range indexes {
			err = collectIndex(rep, idx, target)
			if err != nil {
				return nil, err
			}
		}
	}

	err := collectPending(rep, indexes)
	if err != nil {
		return nil, err
	}

	rep.SourcePaths, err = s.sourcePaths(ids)
	if err != nil {
		return nil, err
	}

	rep.OtherIndexFiles, err = s.otherIndexFiles()

	slices.Sort(rep.ArchiveFiles)

	return rep, err
}

// collectPending lists the index files that an earlier purge or move left
// with a log it couldn't truncate.
func collectPending(rep *PurgeReport, indexes []index) error {
	for _, idx := range indexes {
		pending, err := checkpointPending(idx.wtr)
		if err != nil {
			return err
		}

		if pending {
			rep.PendingCheckpoints = append(rep.PendingCheckpoints, idx.name)
		}
	}

	return nil
}

func collectIndex(rep *PurgeReport, idx index, root string) error {
	has, err := idx.wtr.HasRoot(root)
	if err != nil || !has {
		return wrapIngest(err)
	}

	sessions, err := idx.wtr.SessionsForRoot(root)
	if err != nil {
		return wrapIngest(err)
	}

	for _, sess := range sessions {
		rep.Sessions = append(rep.Sessions, PurgedSession{
			ID: sess.ID, Kind: sess.Kind, Title: sess.Title, Events: sess.NEvents, Index: idx.name,
		})
	}

	shared, err := idx.wtr.SharedUUIDSessions(root)
	if err != nil {
		return wrapIngest(err)
	}

	for session, count := range shared {
		rep.SharedCopies = append(rep.SharedCopies, SharedCopy{Session: session, Root: root, UUIDs: count})
	}

	slices.SortFunc(rep.SharedCopies, func(a, b SharedCopy) int {
		return strings.Compare(a.Root+"/"+a.Session, b.Root+"/"+b.Session)
	})

	return nil
}

func wrapIngest(err error) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("ingest: %w", err)
}

// remove does the purge: the archive first, then every index file. rep's
// Sessions and ArchiveFiles are replaced by what was actually removed.
//
// Every index file is checkpointed, whether or not it held rows: a file that
// an earlier purge emptied but could not checkpoint has no rows left to find,
// and its log still holds the text.
func (s *Syncer) remove(ctx context.Context, ids []string, indexes []index, rep *PurgeReport) error {
	planned := map[string]PurgedSession{}
	for _, sess := range rep.Sessions {
		planned[sess.Index+"/"+sess.ID] = sess
	}

	rep.Sessions, rep.ArchiveFiles = nil, nil

	errs := make([]error, 0, len(ids)+len(indexes)*(len(ids)+1))

	for _, target := range ids {
		// The tombstone is written before anything else is deleted.
		removed, err := s.arc.Purge(target)
		rep.ArchiveFiles = append(rep.ArchiveFiles, removed...)

		errs = append(errs, wrapIngest(err))
	}

	slices.Sort(rep.ArchiveFiles)

	for _, idx := range indexes {
		errs = append(errs, removeFromIndex(ctx, idx, ids, planned, rep))
	}

	for _, path := range rep.OtherIndexFiles {
		errs = append(errs, secureRemove(path))
	}

	return errors.Join(errs...)
}

// removeFromIndex deletes the sessions from one index file and truncates its
// log.
func removeFromIndex(
	ctx context.Context, idx index, ids []string, planned map[string]PurgedSession, rep *PurgeReport,
) error {
	var errs []error

	for _, target := range ids {
		has, err := idx.wtr.HasRoot(target)
		if err != nil || !has {
			errs = append(errs, wrapIngest(err))

			continue
		}

		deleted, err := deleteRoot(ctx, idx.wtr, target)
		if err != nil && !errors.Is(err, store.ErrCheckpointIncomplete) {
			errs = append(errs, err)
		}

		for _, sid := range deleted {
			rep.Sessions = append(rep.Sessions, planned[idx.name+"/"+sid])
		}
	}

	errs = append(errs, finishCheckpoint(ctx, idx.wtr))

	return errors.Join(errs...)
}

// otherIndexFiles lists the index files in the home that don't belong to this
// binary's stamp, -wal and -shm included.
func (s *Syncer) otherIndexFiles() ([]string, error) {
	entries, err := os.ReadDir(s.home)
	if err != nil {
		return nil, fmt.Errorf("ingest: list home: %w", err)
	}

	current := "index.v" + s.stamp

	var files []string

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "index.v") || !entry.Type().IsRegular() {
			continue
		}

		// A wipe file of this stamp isn't an index of ours, whatever it is
		// named after: the preview lists it, and a purge removes it first.
		if rest, ours := strings.CutPrefix(name, current); ours && !strings.HasSuffix(name, wipeSuffix) &&
			(strings.HasPrefix(rest, ".db") || strings.HasPrefix(rest, ".iso-")) {
			continue
		}

		files = append(files, filepath.Join(s.home, name))
	}

	return files, nil
}

// sourcePaths lists the files under the projects dir that belong to the
// sessions.
func (s *Syncer) sourcePaths(ids []string) ([]string, error) {
	var paths []string

	err := fs.WalkDir(s.projects.FS(), ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !entry.Type().IsRegular() {
			return err
		}

		_, rest, found := strings.Cut(rel, "/")
		if found && slices.Contains(ids, sessionOfRest(rest)) {
			paths = append(paths, path.Join(strings.ReplaceAll(s.projectsDir, string(os.PathSeparator), "/"), rel))
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ingest: walk projects dir: %w", err)
	}

	slices.Sort(paths)

	return paths, nil
}

// sessionOfRest names the session a path under <proj>/ belongs to, whether
// it is a transcript, a set-aside copy, or inside <sid>/.
func sessionOfRest(rest string) string {
	first, more, nested := strings.Cut(rest, "/")
	if nested && more != "" {
		return first
	}

	name, _, _ := strings.Cut(first, ".")

	return name
}
