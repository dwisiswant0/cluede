package ingest

import (
	"fmt"
	"os"

	"go.dw1.io/cluede/internal/config" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// ReaderPaths are the index files a caller opens with [store.OpenReader].
type ReaderPaths struct {
	// Shared is the shared index.
	Shared string
	// Isolated is the isolated file of the caller's project, or "" when the
	// project is not isolated. The file may not exist yet if nothing of that
	// project has been indexed; a reader doesn't notice a file created after
	// it was opened.
	Isolated string
	// Project is the caller's current project: the project key that the
	// sync gives sessions from the caller's directory. Inside an isolated
	// project it is that project's key, even where the directory's own key
	// lies outside it.
	Project string
}

// ResolveReader returns the index files for a caller whose working directory
// is cwd (a project key works too, but a subdirectory of an isolated folder
// is only found from the directory itself), after checking that the shared index exists for this
// binary's version stamp and was built under the current isolation config.
// It is the one place that decides which compartment a caller may see:
// isolation is by which file the reader is handed, so nothing else may open
// an isolated file for a caller. The decision is the one the sync made: it
// uses the project keys recorded in the home (see [projectKeys]), and it is an
// error when they can't be read.
//
// It returns [ErrNoIndex] before the first sync and [ErrIsolationChanged]
// after the isolation list changed, until [Syncer.Reindex] runs.
func ResolveReader(home string, cfg config.Config, cwd string) (ReaderPaths, error) {
	var paths ReaderPaths

	shared, err := store.IndexPath(home, Stamp(), "")
	if err != nil {
		return paths, fmt.Errorf("ingest: %w", err)
	}

	_, err = os.Stat(shared)
	if os.IsNotExist(err) {
		return paths, ErrNoIndex
	}

	if err != nil {
		return paths, fmt.Errorf("ingest: %w", err)
	}

	err = checkIsolationHash(shared, cfg)
	if err != nil {
		return paths, err
	}

	paths.Shared = shared

	place, err := readerPlace(home, cfg, cwd)
	if err != nil {
		return ReaderPaths{}, err
	}

	paths.Project = place.project()

	if place.comp != "" {
		paths.Isolated, err = store.IndexPath(home, Stamp(), place.comp)
		if err != nil {
			return ReaderPaths{}, fmt.Errorf("ingest: %w", err)
		}
	}

	return paths, nil
}

func checkIsolationHash(shared string, cfg config.Config) error {
	rdr, err := store.OpenReader(shared, "", "")
	if err != nil {
		return fmt.Errorf("ingest: %w", err)
	}

	hash, found, err := rdr.Meta(store.MetaIsolationHash)
	closeErr := rdr.Close()

	switch {
	case err != nil:
		return fmt.Errorf("ingest: %w", err)
	case closeErr != nil:
		return fmt.Errorf("ingest: %w", closeErr)
	case !found:
		return ErrNoIndex
	case hash != cfg.IsolationHash():
		return ErrIsolationChanged
	}

	return nil
}
