package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"go.dw1.io/cluede/internal/config" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// freshnessSync is how long list, search, read and sql sync before they
// answer. It matches the MCP tools' deadline.
const freshnessSync = 2 * time.Second

// setup is where cluede's files and Claude Code's transcripts are.
type setup struct {
	home, projects string
	cfg            config.Config
}

// setup resolves the home, the projects directory and the config. The
// Getenv in [Env] wins over the process environment so tests need no
// t.Setenv.
func (a *app) setup() (setup, error) {
	var set setup

	home, err := a.home()
	if err != nil {
		return set, err
	}

	projects, err := a.projectsDir()
	if err != nil {
		return set, err
	}

	cfg, err := config.Load(home)
	if err != nil {
		return set, fmt.Errorf("load config: %w", err)
	}

	return setup{home: home, projects: projects, cfg: cfg}, nil
}

func (a *app) home() (string, error) {
	if dir := a.env.Getenv("CLUEDE_HOME"); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", fmt.Errorf("resolve CLUEDE_HOME: %w", err)
		}

		return abs, nil
	}

	home, err := config.Home()
	if err != nil {
		return "", fmt.Errorf("resolve cluede home: %w", err)
	}

	return home, nil
}

func (a *app) projectsDir() (string, error) {
	if dir := a.env.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "projects"), nil
	}

	dir, err := config.ClaudeProjectsDir()
	if err != nil {
		return "", fmt.Errorf("resolve projects dir: %w", err)
	}

	return dir, nil
}

func (a *app) syncer(set setup) (*ingest.Syncer, error) {
	syn, err := ingest.New(ingest.Options{
		Home: set.home, ProjectsDir: set.projects, Config: set.cfg, Redactor: a.env.Redactor, Now: nil,
	})
	if err != nil {
		return nil, fmt.Errorf("open syncer: %w", err)
	}

	return syn, nil
}

// openSyncer is setup followed by syncer, for commands that only write.
func (a *app) openSyncer() (*ingest.Syncer, setup, error) {
	set, err := a.setup()
	if err != nil {
		return nil, set, err
	}

	syn, err := a.syncer(set)

	return syn, set, err
}

// openReader syncs briefly, then opens the index for the current project.
//
// It checks that an index exists and matches the config before syncing:
// a sync would create a missing index, and the first sync is a backfill that
// belongs to "cluede sync", not to a 2 second query. The reader is resolved
// again after the sync, because a sync can create the isolated file of the
// current project, and a reader doesn't notice a file created after it was
// opened.
//
// A sync that fails or runs out of time is not fatal: the index is served as
// it is, with Stale set.
func (a *app) openReader(ctx context.Context, set setup) (*store.Reader, store.Meta, error) {
	var meta store.Meta

	_, err := ingest.ResolveReader(set.home, set.cfg, a.env.Dir)
	if err != nil {
		return nil, meta, fmt.Errorf("resolve index: %w", err)
	}

	meta.Stale = !a.quickSync(ctx, set)

	paths, err := ingest.ResolveReader(set.home, set.cfg, a.env.Dir)
	if err != nil {
		return nil, meta, fmt.Errorf("resolve index: %w", err)
	}

	rdr, err := store.OpenReader(paths.Shared, paths.Isolated, paths.Project)
	if err != nil {
		return nil, meta, fmt.Errorf("open index: %w", err)
	}

	meta.SyncedAt = ingest.SyncedAt(rdr)

	return rdr, meta, nil
}

// quickSync runs a sync for at most [freshnessSync] and reports whether it
// brought the index fully up to date.
func (a *app) quickSync(ctx context.Context, set setup) bool {
	syn, err := a.syncer(set)
	if err != nil {
		sayf(a.env.Stderr, "cluede: warning: serving the index without syncing: %v", err)

		return false
	}

	defer func() { _ = syn.Close() }()

	ctx, cancel := context.WithTimeout(ctx, freshnessSync)
	defer cancel()

	rep, err := syn.Sync(ctx, time.Time{})
	if err != nil {
		sayf(a.env.Stderr, "cluede: warning: sync failed, serving the index as it is: %v", err)

		return false
	}

	return rep.Complete && !rep.Stale
}

// setupError says what the user does about an error from opening the index,
// and prints it.
func (a *app) setupError(err error) int {
	switch {
	case errors.Is(err, ingest.ErrNoIndex):
		return a.fail("there is no index yet. Run \"cluede sync\" first.")
	case errors.Is(err, ingest.ErrIsolationChanged):
		return a.fail("the isolation list changed since the index was built. Run \"cluede reindex\".")
	default:
		return a.fail("%v", err)
	}
}
