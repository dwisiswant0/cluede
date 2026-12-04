package ingest

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const memoryDir = "memory"

// input describes a transcript file: whose events it holds and how it is
// treated.
type input struct {
	rel     string // path under the projects dir, "<proj>/<name>"
	proj    string
	root    string // the main session id; a subagent's parent
	session string // the session the events belong to
	kind    string // "main" or "subagent"
	// setAside marks a copy Claude Code moved aside. It holds the same
	// session's records, but it never sets the title or the parent: those
	// come from the main file only, so they don't depend on which file was
	// read last.
	setAside bool
}

const (
	kindMain     = "main"
	kindSubagent = "subagent"
)

// inputFor classifies rel, a path under the projects dir. ok is false for
// files that are archived but not indexed.
func inputFor(rel string) (*input, bool) {
	proj, rest, found := strings.Cut(rel, "/")
	if !found {
		return nil, false
	}

	info := transcript.ClassifyPath(rest)

	switch info.Kind {
	case transcript.PathMain:
		return &input{
			rel: rel, proj: proj, root: info.SessionID, session: info.SessionID, kind: kindMain, setAside: false,
		}, true
	case transcript.PathSetAside:
		return &input{
			rel: rel, proj: proj, root: info.SessionID, session: info.SessionID, kind: kindMain, setAside: true,
		}, true
	case transcript.PathSubagent:
		return &input{
			rel: rel, proj: proj, root: info.ParentID, session: info.SessionID, kind: kindSubagent, setAside: false,
		}, true
	case transcript.PathNone:
	}

	return nil, false
}

// metaRel is the subagent's meta file next to its transcript.
func (inp *input) metaRel() string { return strings.TrimSuffix(inp.rel, ".jsonl") + ".meta.json" }

// setAsideRank is 1 for a set-aside file, which is read after the others.
func setAsideRank(inp *input) int {
	if inp != nil && inp.setAside {
		return 1
	}

	return 0
}

// entry is one regular file found under the projects dir.
type entry struct {
	rel   string
	mtime time.Time
	inp   *input // nil for files that are archived only
}

// discover lists every regular file under <proj>/ except memory/**, newest
// first, and records the indexable ones per root. Sessions with a tombstone
// are left out of the index (the archive refuses them on its own).
func (r *run) discover() ([]*entry, error) {
	entries, err := r.walkProjects()
	if err != nil {
		return nil, err
	}

	// Set-aside files go after everything else, then newest first, so a
	// deadline-limited sync reaches the live sessions before the backlog. A
	// set-aside file holds results whose call is in the main file; reading
	// the call first is what lets the result be redacted by it.
	slices.SortFunc(entries, func(first, second *entry) int {
		if c := setAsideRank(first.inp) - setAsideRank(second.inp); c != 0 {
			return c
		}

		if c := second.mtime.Compare(first.mtime); c != 0 {
			return c
		}

		return strings.Compare(first.rel, second.rel)
	})

	for _, file := range entries {
		if file.inp == nil {
			continue
		}

		purged, err := r.isPurged(file.inp.root)
		if err != nil {
			return nil, err
		}

		if purged {
			file.inp = nil

			continue
		}

		r.byRoot[file.inp.root] = append(r.byRoot[file.inp.root], file.rel)
	}

	return entries, nil
}

func (r *run) walkProjects() ([]*entry, error) {
	var entries []*entry

	err := fs.WalkDir(r.s.projects.FS(), ".", func(rel string, dirEntry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if dirEntry.IsDir() {
			if path := strings.Split(rel, "/"); len(path) == 2 && path[1] == memoryDir {
				return fs.SkipDir
			}

			return nil
		}

		if !dirEntry.Type().IsRegular() || !strings.Contains(rel, "/") {
			return nil
		}

		info, err := dirEntry.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", rel, err)
		}

		inp, _ := inputFor(rel)
		entries = append(entries, &entry{rel: rel, mtime: info.ModTime(), inp: inp})

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ingest: walk projects dir: %w", err)
	}

	return entries, nil
}

// isPurged reports whether the root has a tombstone. An unreadable
// tombstone directory is an error, never "not purged": that would index a
// session the user purged.
func (r *run) isPurged(root string) (bool, error) {
	if purged, known := r.purged[root]; known {
		return purged, nil
	}

	purged, err := r.s.arc.IsPurged(root)
	if err != nil {
		return false, fmt.Errorf("ingest: %w", err)
	}

	r.purged[root] = purged

	return purged, nil
}
