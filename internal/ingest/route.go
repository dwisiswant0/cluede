package ingest

import (
	"time"
)

// Isolation routing. A session and its subagents (one root) live in exactly
// one index file: the shared one, or the compartment of an isolated project.
//
// The compartment is the one of the isolated project whose cwd has the
// earliest first-seen timestamp across all the root's records, ties going to
// the lexically smallest project key; "" (shared) when no cwd is in an
// isolated project. A cwd isolated only by a .git file's unverified claim on
// an isolated repo counts only when no cwd is isolated for real. The inputs
// are the set of (cwd, earliest time) pairs of the root's records and, for
// each cwd, the project key recorded for it in the home (see [projectKeys]).
// The pairs are the same whatever order files and increments are processed in. The recorded keys are not: they are what
// the filesystem said when cluede first saw the cwd, which is why a deleted
// worktree still routes to its repo, and a history cluede first sees after
// the worktree is gone can't be linked to the repo.
//
// Each batch recomputes it. When it changes, because a later record shows an
// isolated cwd or an earlier-timestamped one, moveRoot deletes the root from
// the old file (secure delete) and reparses every file of the root into the
// new one. A root never moves from an isolated file to the shared one while
// syncing: only a [Syncer.Reindex] can, after the isolation list changed.
// Isolation is by file, never by a row filter: see store.OpenReader.

// compartmentFor returns the compartment for a root that has seen cwds, and
// the project key that names it.
//
// A cwd isolated for real (its own key or an isolate entry covers it) always
// beats one isolated by an unverified claim alone, whatever the timestamps: a
// forged .git file can make any directory claim an isolated repo, and it must
// not pull a session that also worked in the repo out of the repo's
// compartment. Among cwds of the same strength the earliest wins, so the
// result doesn't depend on the order records are read in.
func (r *run) compartmentFor(cwds map[string]time.Time) (string, string) {
	var (
		best   cwdPlace
		bestAt time.Time
		found  bool
	)

	for cwd, seen := range cwds {
		place := r.placeOf(cwd)
		if place.comp == "" {
			continue
		}

		if !found || beats(place, seen, best, bestAt) {
			best, bestAt, found = place, seen, true
		}
	}

	return best.comp, best.compKey
}

// beats reports whether a cwd's place, first seen at seen, is a better choice
// of compartment than the best so far: a stronger isolation first, then the
// earlier time, then the lexically smaller project key.
func beats(place cwdPlace, seen time.Time, best cwdPlace, bestAt time.Time) bool {
	switch {
	case place.claimOnly != best.claimOnly:
		return !place.claimOnly
	case timeBefore(seen, bestAt):
		return true
	case seen.Equal(bestAt):
		return place.compKey < best.compKey
	}

	return false
}

// timeBefore orders times with the zero time (unknown) last.
func timeBefore(first, second time.Time) bool {
	switch {
	case first.IsZero():
		return false
	case second.IsZero():
		return true
	}

	return first.Before(second)
}

// noteCwds folds cwds into the root's known cwds, keeping the earliest time
// of each.
func (loc *rootLoc) noteCwds(cwds map[string]time.Time) {
	for cwd, seen := range cwds {
		old, known := loc.cwds[cwd]
		if !known || timeBefore(seen, old) {
			loc.cwds[cwd] = seen
		}
	}
}
