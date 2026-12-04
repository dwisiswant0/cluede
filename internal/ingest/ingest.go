// Package ingest turns Claude Code's projects directory into cluede's
// archive and search index.
//
// A [Syncer.Sync] walks the projects directory, copies every file into the
// verbatim archive, and tails each transcript from the byte offset it reached
// last time, flattening, redacting and chunking the new lines into the index.
// [Syncer.Reindex] rebuilds the index from the archive and the source.
// [Syncer.Purge] deletes a session everywhere, by hand only.
//
// The index is a pure function of (archive and source files, versions,
// config): the order files and increments are processed in must not change
// what ends up in it. The rules that keep that true are written down where
// they apply: dedupe in the store, the session fields in [store.Session], and
// isolation routing in route.go.
package ingest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.dw1.io/cluede/internal/archive"    //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/config"     //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/redact"     //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"      //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Version changes whenever ingest's own rules change what the index holds
// for the same input: chunk sizes, the session field rules, routing. It is
// part of the version stamp.
const Version = 5

// Meta keys that ingest adds to the shared index, next to the store's own.
const (
	// MetaSyncedAt holds the RFC 3339 time the last complete sync finished.
	MetaSyncedAt = "synced_at"
	// metaReplayed is set once the archive has been replayed into the index.
	metaReplayed = "archive_replayed"
)

const (
	homePerm     = 0o700
	lockFileName = "sync.lock"
	archiveDir   = "archive"
)

// Errors returned by ingest.
var (
	// ErrIsolationChanged reports an index built under a different isolation
	// list. Run [Syncer.Reindex] before syncing or reading again.
	ErrIsolationChanged = errors.New("ingest: isolation config changed since the index was built; run reindex")
	// ErrNoIndex reports that the shared index doesn't exist yet or was never
	// completed. Run a sync first.
	ErrNoIndex = errors.New("ingest: no index yet; run sync")
	// ErrCutoffConflict reports a cutoff that differs from the home's, or one
	// given for an index that already holds data, or an index built under
	// another cutoff than the home's. Records at or after a cutoff can't be
	// removed from an existing index, so the cutoff can only be chosen when
	// the index is created: use [Syncer.Reindex].
	ErrCutoffConflict = errors.New("ingest: cutoff differs from the index's; run reindex to change it")
	// ErrInvalidSessionID reports a purge target that is not a lower-case
	// UUID.
	ErrInvalidSessionID = errors.New("ingest: session id must be a lower-case UUID")
)

// Options configures a [Syncer].
type Options struct {
	// Home is the cluede home: index files, archive and lock live in it.
	Home string
	// ProjectsDir is Claude Code's projects directory; it must exist.
	ProjectsDir string
	// Config is the loaded config.json.
	Config config.Config
	// Redactor is shared between syncers because building it is slow. Nil
	// builds one.
	Redactor *redact.Redactor
	// Now is the clock; nil means [time.Now]. The archive's idle rule uses it.
	Now func() time.Time
}

// Syncer syncs one cluede home with one projects directory. One Syncer can be
// used from several goroutines, but only one of them syncs at a time; the
// others get a stale report, see [Syncer.Sync].
type Syncer struct {
	home        string
	projectsDir string
	cfg         config.Config
	red         *redact.Redactor
	arc         *archive.Archive
	projects    *os.Root
	now         func() time.Time
	stamp       string

	// mu admits one sync per Syncer; the file lock admits one per home across
	// processes.
	mu sync.Mutex
}

// Stamp returns the version stamp that names this binary's index files. It
// joins the store, parser, redaction and ingest versions, so a change to any
// of them starts a new index.
func Stamp() string {
	return fmt.Sprintf("%s-p%d-r%d-i%d", store.Version, transcript.ParserVersion, redact.Version, Version)
}

// New prepares a Syncer. It creates the home (0700) and the archive, and
// opens the projects directory.
func New(opts Options) (*Syncer, error) {
	home, err := filepath.Abs(opts.Home)
	if err != nil {
		return nil, fmt.Errorf("ingest: resolve home: %w", err)
	}

	projectsDir, err := filepath.Abs(opts.ProjectsDir)
	if err != nil {
		return nil, fmt.Errorf("ingest: resolve projects dir: %w", err)
	}

	err = ensureHome(home)
	if err != nil {
		return nil, err
	}

	red := opts.Redactor
	if red == nil {
		red, err = redact.New()
		if err != nil {
			return nil, fmt.Errorf("ingest: build redactor: %w", err)
		}
	}

	arc, err := archive.New(projectsDir, filepath.Join(home, archiveDir))
	if err != nil {
		return nil, fmt.Errorf("ingest: %w", err)
	}

	projects, err := os.OpenRoot(projectsDir)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("ingest: open projects dir: %w", err), arc.Close())
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}

	return &Syncer{
		home: home, projectsDir: projectsDir, cfg: opts.Config, red: red, arc: arc, projects: projects,
		now: now, stamp: Stamp(), mu: sync.Mutex{},
	}, nil
}

// Close releases the archive and the projects directory.
func (s *Syncer) Close() error { return errors.Join(s.arc.Close(), s.projects.Close()) }

// ensureHome creates the home directory with mode 0700 and narrows an
// existing one: the index and archive hold transcripts.
func ensureHome(home string) error {
	err := os.MkdirAll(home, homePerm)
	if err != nil {
		return fmt.Errorf("ingest: create home: %w", err)
	}

	err = os.Chmod(home, homePerm)
	if err != nil {
		return fmt.Errorf("ingest: restrict home: %w", err)
	}

	return nil
}

func (s *Syncer) indexPath(compartment string) (string, error) {
	path, err := store.IndexPath(s.home, s.stamp, compartment)
	if err != nil {
		return "", fmt.Errorf("ingest: %w", err)
	}

	return path, nil
}
