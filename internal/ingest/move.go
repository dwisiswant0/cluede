package ingest

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// moveRoot moves a root to another compartment in one locked step: secure
// delete from the old file, then reparse every file of the root, from 0,
// into the new one. A file's inputs are its archived generations and its
// source, so a source that is gone still comes across. The deadline is not
// checked inside a move: stopping halfway would leave a root whose archived
// files nothing would copy later.
func (r *run) moveRoot(loc *rootLoc, target, key string) error {
	inputs, err := r.rootInputs(loc.id)
	if err != nil {
		return err
	}

	old, err := r.writer(loc.comp)
	if err != nil {
		return err
	}

	_, err = deleteRoot(r.ctx, old, loc.id)
	if errors.Is(err, store.ErrCheckpointIncomplete) {
		// The rows are gone and the log still holds their text. The move
		// goes on, because stopping would leave a root whose archived files
		// nothing would copy later, and the next sync truncates the log
		// first.
		r.errs = append(r.errs, err)
	} else if err != nil {
		return err
	}

	loc.comp, loc.key, loc.placed = target, key, false
	loc.cwds = map[string]time.Time{}

	for _, rel := range inputs {
		err = r.reparse(rel)
		if err != nil {
			return err
		}
	}

	r.rep.RootsMoved++

	return nil
}

// reparse feeds one file of a moving root into the pinned target.
func (r *run) reparse(rel string) error {
	err := r.replaySource(rel, true, true)
	if err != nil {
		return err
	}

	inp, ok := inputFor(rel)
	if !ok {
		return nil
	}

	err = r.indexSource(rel, inp, 0, true)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// rootInputs lists the transcript files of a root: the ones on disk and the
// archived ones.
func (r *run) rootInputs(root string) ([]string, error) {
	set := slices.Clone(r.byRoot[root])

	sources, err := r.archiveSources()
	if err != nil {
		return nil, err
	}

	for _, rel := range sources {
		if inp, ok := inputFor(rel); ok && inp.root == root {
			set = append(set, rel)
		}
	}

	slices.Sort(set)

	// Set-aside files last, for the same reason as in discover.
	slices.SortStableFunc(set, func(first, second string) int {
		return setAsideRankOf(first) - setAsideRankOf(second)
	})

	return slices.Compact(set), nil
}

// replaySource parses the archived generations of a source, oldest first.
// Generations are snapshots of the source, not disjoint ranges, and a crash
// can leave the same bytes in two of them; dedupe absorbs that.
//
// With skipCovered, the latest generation is left out while the source still
// begins with all of its bytes, because the source is read too and the same
// lines would be read twice, which doubled the cost of every reindex. A move
// reads the source right after, so nothing more is needed. The first replay of
// a new index reads sources later, in the sync that follows, so it remembers
// what it skipped and [run.finishReplay] checks that the source was read.
// Older generations hold bytes a rewrite removed, and a deleted source has
// nothing else to read, so those are always replayed.
func (r *run) replaySource(rel string, pinned, skipCovered bool) error {
	inp, ok := inputFor(rel)
	if !ok {
		return nil
	}

	purged, err := r.isPurged(inp.root)
	if err != nil {
		return err
	}

	if purged {
		return nil
	}

	gens, err := r.s.arc.Generations(rel)
	if err != nil {
		return fmt.Errorf("ingest: %w", err)
	}

	loc, err := r.root(inp.root)
	if err != nil {
		return err
	}

	if skipCovered {
		covered, err := r.s.arc.Covers(rel)
		if err != nil {
			return fmt.Errorf("ingest: %w", err)
		}

		if covered {
			gens = gens[:len(gens)-1]

			if !pinned {
				r.skipped = append(r.skipped, rel)
			}
		}
	}

	return r.replayGenerations(inp, loc, gens, pinned)
}

func (r *run) replayGenerations(inp *input, loc *rootLoc, gens []int, pinned bool) error {
	for _, gen := range gens {
		if !pinned && r.cancelled() {
			return nil
		}

		out, err := r.replayGeneration(inp, loc, gen, pinned)
		if err != nil {
			return err
		}

		if out != outcomeDone {
			return nil
		}
	}

	return nil
}

func (r *run) replayGeneration(inp *input, loc *rootLoc, gen int, pinned bool) (outcome, error) {
	rdr, err := r.s.arc.Open(inp.rel, gen)
	if err != nil {
		return outcomeDone, fmt.Errorf("ingest: %w", err)
	}

	out, err := r.consume(r.newStream(inp, loc, rdr, 0, pinned))

	return out, errors.Join(err, rdr.Close())
}

func setAsideRankOf(rel string) int {
	inp, _ := inputFor(rel)

	return setAsideRank(inp)
}
