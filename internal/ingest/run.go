package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"go.dw1.io/cluede/internal/archive"    //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"      //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// run is the state of one sync, reindex rebuild or replay, held under the
// sync lock. Its writers are not safe for concurrent use, so nothing in a run
// touches them from two goroutines: only redaction fans out, on plain strings.
type run struct {
	s      *Syncer
	ctx    context.Context //nolint:containedctx // a run lives for one call; threading ctx through every method adds noise
	now    time.Time
	cutoff time.Time
	rep    *Report

	// resolver is fresh per run: it caches a cwd's project key, and a
	// directory that gained a .git since the last run should be seen.
	resolver transcript.ProjectResolver
	// keys is the home's record of each cwd's project key; places caches
	// the answer per cwd for this run.
	keys   *projectKeys
	places map[string]cwdPlace

	shared *store.Writer
	isos   map[string]*store.Writer

	roots   map[string]*rootLoc
	byRoot  map[string][]string // root -> indexable source paths found on disk
	purged  map[string]bool
	sources []string // archive.Sources(), loaded on first use
	subMeta map[string]transcript.SubagentMeta
	errs    []error
	// skipped lists the sources whose latest archived generation the replay
	// left out because the source itself holds it, and read the sources that
	// have been indexed to their end in this run; see [run.finishReplay].
	skipped []string
	read    map[string]bool
	// replaced counts the stored results that the running commit replaced.
	replaced int
}

// rootLoc is where one root session lives.
type rootLoc struct {
	id string
	// comp is the compartment of the file that holds the root, or, while a
	// move or a first write is pending, where it will go. "" is the shared
	// file.
	comp string
	// key is the project key that names comp; "" for the shared file, and
	// while it isn't known yet.
	key    string
	placed bool // the file for comp holds rows of this root
	// cwds is every cwd of the root's records with the earliest time it was
	// seen: the input of isolation routing.
	cwds map[string]time.Time
}

func (s *Syncer) newRun(ctx context.Context) *run {
	return &run{
		s: s, ctx: ctx, now: s.now(), cutoff: time.Time{}, rep: newReport(), resolver: transcript.ProjectResolver{},
		keys: nil, places: map[string]cwdPlace{}, shared: nil, isos: map[string]*store.Writer{},
		roots: map[string]*rootLoc{}, byRoot: map[string][]string{}, purged: map[string]bool{}, sources: nil,
		subMeta: map[string]transcript.SubagentMeta{}, errs: nil, skipped: nil, read: map[string]bool{}, replaced: 0,
	}
}

// cancelled reports whether the caller's context has ended.
func (r *run) cancelled() bool { return r.ctx.Err() != nil }

// Sync brings the archive and the index up to date with the projects
// directory. cutoff is optional (the zero time means none): records
// timestamped at or after it are never indexed. The cutoff is kept in the
// home ($CLUEDE_HOME/cutoff) and applies to every later sync, including ones
// that pass none and the one that builds a new index after a version bump. A
// cutoff that differs from it is [ErrCutoffConflict].
//
// Sync takes the sync lock without waiting. A caller that finds it held, by
// another goroutine or another process, gets a report with Stale set and
// SyncedAt from the last complete sync, and no error: serve the current
// index. A sync that the context cancels returns the progress it made with
// Complete false and no error; the next Sync continues from there.
//
// A non-nil report accompanies an error from a failed run, so the caller can
// still show how far it got.
func (s *Syncer) Sync(ctx context.Context, cutoff time.Time) (*Report, error) {
	release, ok, err := s.acquire(ctx, false)
	if err != nil {
		return nil, err
	}

	if !ok {
		return s.staleReport(), nil
	}

	defer release()

	return s.syncLocked(ctx, cutoff)
}

func (s *Syncer) syncLocked(ctx context.Context, cutoff time.Time) (*Report, error) {
	run := s.newRun(ctx)
	start := time.Now()

	// Leftovers of an interrupted wipe go first, so none lingers.
	err := s.finishWipes()
	if err == nil {
		err = run.execute(cutoff)
	}

	err = errors.Join(err, run.closeWriters())
	if err != nil {
		run.rep.Complete = false
	}

	run.rep.Duration = time.Since(start)

	return run.rep, err
}

// staleReport answers a sync that lost the lock.
func (s *Syncer) staleReport() *Report {
	rep := newReport()
	rep.Stale = true
	rep.SyncedAt = s.lastSynced()

	return rep
}

// lastSynced reads synced_at from the shared index, or returns the zero time
// when there is none yet.
func (s *Syncer) lastSynced() time.Time {
	path, err := s.indexPath("")
	if err != nil {
		return time.Time{}
	}

	rdr, err := store.OpenReader(path, "", "")
	if err != nil {
		return time.Time{}
	}

	defer func() { _ = rdr.Close() }()

	return SyncedAt(rdr)
}

// execute is one pass: open the index, replay the archive into a new index,
// then archive and tail every source file.
func (r *run) execute(cutoff time.Time) error {
	var err error

	r.keys, err = loadProjectKeys(r.s.home)
	if err != nil {
		return err
	}

	err = r.openShared(cutoff)
	if err != nil {
		return err
	}

	r.rep.Complete = true

	err = r.finishPendingCheckpoints()
	if err != nil {
		return err
	}

	err = r.catchUp()
	if err != nil {
		return err
	}

	err = r.keys.save()
	if err != nil {
		return err
	}

	r.rep.Complete = r.rep.Complete && !r.cancelled() && len(r.errs) == 0
	if r.rep.Complete {
		r.rep.SyncedAt = time.Now().UTC()

		err = r.shared.SetMeta(MetaSyncedAt, r.rep.SyncedAt.Format(time.RFC3339Nano))
		if err != nil {
			return fmt.Errorf("ingest: %w", err)
		}
	}

	return errors.Join(r.errs...)
}

// catchUp replays the archive into a new index, then reads the sources.
func (r *run) catchUp() error {
	replayed, err := r.replayIfNeeded()
	if err != nil {
		return err
	}

	if !r.cancelled() {
		err = r.syncSources()
		if err != nil {
			return err
		}
	}

	if replayed {
		return r.finishReplay()
	}

	return nil
}

// openShared opens the shared index and settles the cutoff and the isolation
// list it was built under. A new index records both: the isolation hash
// because an index built under another isolation list may hold text in the
// wrong file, and the cutoff because it is what a later check compares the
// home's cutoff with.
func (r *run) openShared(arg time.Time) error {
	path, err := r.s.indexPath("")
	if err != nil {
		return err
	}

	home, homeFound, err := readHomeCutoff(r.s.home)
	if err != nil {
		return err
	}

	wtr, err := store.OpenWriter(path)
	if err != nil {
		return fmt.Errorf("ingest: %w", err)
	}

	r.shared = wtr

	var adopted bool

	err = wtr.Update(func() error {
		var err error

		r.cutoff, adopted, err = r.checkShared(arg, home, homeFound)

		return err
	})
	if err != nil {
		return fmt.Errorf("ingest: open index: %w", err)
	}

	if adopted {
		return writeHomeCutoff(r.s.home, r.cutoff)
	}

	return nil
}

// checkShared returns the cutoff this run uses. arg is the one the caller
// passed (zero for none) and home the one in the home's cutoff file, if any.
//
// The home's cutoff is the one that counts, and it must agree with the
// index's: records at or after a cutoff can't be removed from an index that
// already holds them, so a cutoff can only be chosen when the index is
// created, or by [Syncer.Reindex]. adopted is true when the home needs its
// cutoff file written: a first cutoff, or an index's cutoff with no file.
func (r *run) checkShared(arg, home time.Time, homeFound bool) (time.Time, bool, error) {
	wtr := r.shared

	hash, found, err := wtr.GetMeta(store.MetaIsolationHash)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("ingest: %w", err)
	}

	if homeFound && !arg.IsZero() && !arg.Equal(home) {
		return time.Time{}, false, ErrCutoffConflict
	}

	if !found {
		cutoff, adopted, err := r.newIndexCutoff(arg, home, homeFound)
		if err != nil {
			return time.Time{}, false, err
		}

		return cutoff, adopted, r.recordNew(cutoff)
	}

	if hash != r.s.cfg.IsolationHash() {
		return time.Time{}, false, ErrIsolationChanged
	}

	return r.existingCutoff(arg, home, homeFound)
}

// newIndexCutoff settles the cutoff of an index that was just created. With
// no cutoff file in the home, an index of another version stamp may still
// record one: the rebuild must not index past it, so it is adopted, and it is
// an error for the caller's cutoff to differ from it.
func (r *run) newIndexCutoff(arg, home time.Time, homeFound bool) (time.Time, bool, error) {
	if homeFound {
		return home, false, nil
	}

	path, err := r.s.indexPath("")
	if err != nil {
		return time.Time{}, false, err
	}

	older, found, err := r.s.recordedCutoff(path)
	if err != nil {
		return time.Time{}, false, err
	}

	switch {
	case found && !arg.IsZero() && !arg.Equal(older):
		return time.Time{}, false, ErrCutoffConflict
	case found:
		return older, true, nil
	}

	return arg, !arg.IsZero(), nil
}

// existingCutoff settles the cutoff of an index that already exists.
func (r *run) existingCutoff(arg, home time.Time, homeFound bool) (time.Time, bool, error) {
	stored, found, err := r.indexCutoff()
	if err != nil {
		return time.Time{}, false, err
	}

	switch {
	case homeFound && found && stored.Equal(home):
		return home, false, nil
	case homeFound:
		// The index was built under another cutoff, or none.
		return time.Time{}, false, ErrCutoffConflict
	case found:
		// An index with a cutoff and a home with none: the home adopts it.
		if !arg.IsZero() && !arg.Equal(stored) {
			return time.Time{}, false, ErrCutoffConflict
		}

		return stored, true, nil
	case arg.IsZero():
		return time.Time{}, false, nil
	}

	return r.firstCutoff(arg)
}

// indexCutoff reads the cutoff recorded in the open shared index.
func (r *run) indexCutoff() (time.Time, bool, error) {
	text, found, err := r.shared.GetMeta(store.MetaCutoff)
	if err != nil || !found {
		return time.Time{}, false, wrapIngest(err)
	}

	stored, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("ingest: index cutoff %q: %w", text, err)
	}

	return stored, true, nil
}

// firstCutoff gives an existing index with no cutoff its first one, which is
// only allowed while it holds no events.
func (r *run) firstCutoff(arg time.Time) (time.Time, bool, error) {
	has, err := r.shared.HasEvents()
	if err != nil {
		return time.Time{}, false, fmt.Errorf("ingest: %w", err)
	}

	comps, err := r.s.existingCompartments()
	if err != nil {
		return time.Time{}, false, err
	}

	if has || len(comps) > 0 {
		return time.Time{}, false, ErrCutoffConflict
	}

	err = r.shared.SetMeta(store.MetaCutoff, arg.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return time.Time{}, false, fmt.Errorf("ingest: %w", err)
	}

	return arg, true, nil
}

// recordNew stamps a new index with what it is built under.
func (r *run) recordNew(cutoff time.Time) error {
	for key, value := range map[string]string{
		store.MetaStamp:         r.s.stamp,
		store.MetaIsolationHash: r.s.cfg.IsolationHash(),
	} {
		err := r.shared.SetMeta(key, value)
		if err != nil {
			return fmt.Errorf("ingest: %w", err)
		}
	}

	if cutoff.IsZero() {
		return nil
	}

	err := r.shared.SetMeta(store.MetaCutoff, cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("ingest: %w", err)
	}

	return nil
}

// closeWriters closes the shared writer and every compartment's.
func (r *run) closeWriters() error {
	var errs []error

	for _, wtr := range r.isos {
		errs = append(errs, wtr.Close())
	}

	if r.shared != nil {
		errs = append(errs, r.shared.Close())
	}

	return errors.Join(errs...)
}

// writer returns the writer for a compartment, opening an isolated file on
// first use.
func (r *run) writer(comp string) (*store.Writer, error) {
	if comp == "" {
		return r.shared, nil
	}

	if wtr, ok := r.isos[comp]; ok {
		return wtr, nil
	}

	path, err := r.s.indexPath(comp)
	if err != nil {
		return nil, err
	}

	wtr, err := store.OpenWriter(path)
	if err != nil {
		return nil, fmt.Errorf("ingest: %w", err)
	}

	r.isos[comp] = wtr

	_, found, err := wtr.GetMeta(store.MetaStamp)
	if err == nil && !found {
		err = wtr.SetMeta(store.MetaStamp, r.s.stamp)
	}

	if err != nil {
		return nil, fmt.Errorf("ingest: %w", err)
	}

	return wtr, nil
}

// existingCompartments lists the isolated index files of this stamp that are
// on disk, as compartment ids.
func (s *Syncer) existingCompartments() ([]string, error) {
	prefix, err := s.indexPath("") // index.v<stamp>.db
	if err != nil {
		return nil, err
	}

	prefix = strings.TrimSuffix(prefix, ".db") + ".iso-"

	entries, err := os.ReadDir(s.home)
	if err != nil {
		return nil, fmt.Errorf("ingest: list home: %w", err)
	}

	var comps []string

	for _, entry := range entries {
		path := s.home + string(os.PathSeparator) + entry.Name()
		if rest, found := strings.CutPrefix(path, prefix); found {
			if comp, isDB := strings.CutSuffix(rest, ".db"); isDB && comp != "" {
				comps = append(comps, comp)
			}
		}
	}

	slices.Sort(comps)

	return comps, nil
}

// root finds where a root session lives: the shared file, else an existing
// isolated one. An unknown root is not placed yet.
func (r *run) root(sessionID string) (*rootLoc, error) {
	if state, ok := r.roots[sessionID]; ok {
		return state, nil
	}

	state := &rootLoc{id: sessionID, comp: "", key: "", placed: false, cwds: map[string]time.Time{}}

	comps, err := r.compartmentsToSearch()
	if err != nil {
		return nil, err
	}

	for _, comp := range comps {
		wtr, err := r.writer(comp)
		if err != nil {
			return nil, err
		}

		has, err := wtr.HasRoot(sessionID)
		if err != nil {
			return nil, fmt.Errorf("ingest: %w", err)
		}

		if !has {
			continue
		}

		state.comp, state.placed = comp, true

		state.cwds, err = wtr.Cwds(sessionID)
		if err != nil {
			return nil, fmt.Errorf("ingest: %w", err)
		}

		break
	}

	r.roots[sessionID] = state

	return state, nil
}

// compartmentsToSearch is "" (shared) first, then every isolated file on
// disk. The shared file answers most lookups, so the isolated ones are only
// opened for a root it doesn't hold.
func (r *run) compartmentsToSearch() ([]string, error) {
	existing, err := r.s.existingCompartments()
	if err != nil {
		return nil, err
	}

	return append([]string{""}, existing...), nil
}

// archiveSources returns the archived source paths, loaded once per run.
func (r *run) archiveSources() ([]string, error) {
	if r.sources == nil {
		sources, err := r.s.arc.Sources()
		if err != nil {
			return nil, fmt.Errorf("ingest: %w", err)
		}

		r.sources = append([]string{}, sources...)
	}

	return r.sources, nil
}

// syncSources archives every file, then tails the transcripts.
func (r *run) syncSources() error {
	entries, err := r.discover()
	if err != nil {
		return err
	}

	for _, file := range entries {
		if r.cancelled() {
			return nil
		}

		r.rep.FilesSeen++

		gen := r.archiveFile(file)

		if file.inp == nil {
			continue
		}

		err = r.indexSource(file.rel, file.inp, gen, false)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	return nil
}

// archiveFile copies the file into the archive before it is indexed, so the
// bytes are safe whatever the index does with them. An archive error is
// recorded and does not stop the sync: the index is derived, and the next
// sync tries the archive again.
func (r *run) archiveFile(file *entry) int {
	res, err := r.s.arc.Sync(file.rel, r.now)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("ingest: archive %s: %w", file.rel, err))

		return 0
	}

	if res.Action == archive.ActionAppended || res.Action == archive.ActionNewGeneration {
		r.rep.FilesArchived++
	}

	return res.Gen
}

// replayIfNeeded rebuilds a new index from the archive. The index is a
// function of the archive and the source, and a source file may be gone, so a
// fresh index (a new version stamp, or after a reindex) starts from the
// archive, oldest generation first. It reports whether the replay ran to its
// end; the marker that says so is set by [run.finishReplay], after the
// sources have been read, because a generation the replay skipped is only
// indexed when its source is. An interrupted replay restarts; replaying is
// idempotent.
func (r *run) replayIfNeeded() (bool, error) {
	_, done, err := r.shared.GetMeta(metaReplayed)
	if err != nil {
		return false, fmt.Errorf("ingest: %w", err)
	}

	if done {
		return false, nil
	}

	sources, err := r.archiveSources()
	if err != nil {
		return false, err
	}

	for _, rel := range sources {
		if r.cancelled() {
			r.rep.Complete = false

			return false, nil
		}

		err = r.replaySource(rel, false, true)
		if err != nil {
			return false, err
		}
	}

	return true, nil
}

// finishReplay sets the replay marker. A source whose latest generation the
// replay skipped, because the source holds those bytes, has to have been
// read since: a run that stopped early, or a source that was swept or became
// unreadable in between, leaves its generation unindexed, and a marker set
// now would never bring it back. So such a generation is replayed now, and the
// marker waits for a run that is not cut short.
func (r *run) finishReplay() error {
	if r.cancelled() {
		return nil
	}

	for _, rel := range r.skipped {
		if r.read[rel] {
			continue
		}

		err := r.replaySource(rel, false, false)
		if err != nil {
			return err
		}
	}

	if r.cancelled() {
		return nil
	}

	err := r.shared.SetMeta(metaReplayed, "1")
	if err != nil {
		return fmt.Errorf("ingest: %w", err)
	}

	return nil
}
