package ingest

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	"go.dw1.io/cluede/internal/store"      //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// maxPersisted bounds one tool-results file read into memory. A bigger file
// is treated as missing, so its 2 KB preview stays in the index.
const maxPersisted = 64 << 20

// persistedReader returns the ReadPersisted function for one file's parser.
//
// Claude Code replaces a large tool result in the transcript with a 2 KB
// preview and a path to <proj>/<sid>/tool-results/<name>.txt, and the sweep
// deletes that file together with the session. So the index takes the full
// output from the file while it exists, and from the archive after it is
// gone, which makes a reindex give the same text as the first sync.
//
// The path comes from tool output, which an attacker can shape, so it is
// confined twice. It must resolve, through [os.Root], inside the projects
// directory, so ".." and symlinks can't leave it. And it must lie in the
// session's own directory: a transcript that named another session's
// tool-results file would otherwise copy that session's text, possibly from
// an isolated project, into this session's index file.
func (r *run) persistedReader(inp *input) func(string) (string, bool) {
	prefix := inp.proj + "/" + inp.root + "/"

	return func(abs string) (string, bool) {
		rel, ok := r.s.relToProjects(abs)
		if !ok || !strings.HasPrefix(rel, prefix) {
			return "", false
		}

		data, err := r.s.readProjectFile(rel)
		if err != nil {
			return "", false
		}

		return string(data), true
	}
}

// relToProjects converts an absolute path to a slash path relative to the
// projects directory, or reports that it is outside it. The directory is also
// tried with symlinks resolved, because Claude Code may have recorded either
// spelling.
func (s *Syncer) relToProjects(abs string) (string, bool) {
	if !filepath.IsAbs(abs) {
		return "", false
	}

	bases := []string{s.projectsDir}

	resolved, err := filepath.EvalSymlinks(s.projectsDir)
	if err == nil && resolved != s.projectsDir {
		bases = append(bases, resolved)
	}

	for _, base := range bases {
		rel, err := filepath.Rel(base, filepath.Clean(abs))
		if err == nil && filepath.IsLocal(rel) {
			return path.Clean(filepath.ToSlash(rel)), true
		}
	}

	return "", false
}

// errUnusable reports a file that is not read: not a regular file, or over
// [maxPersisted].
var errUnusable = errors.New("ingest: file is not a usable size or type")

// readProjectFile reads a file under the projects directory, from the source
// while it exists and from the archive after it is gone. At most [maxPersisted]
// bytes are read either way, so a huge file costs no more memory than the
// limit. It returns [fs.ErrNotExist] when neither has the file and
// [errUnusable] for one that is not a regular file or is too big.
func (s *Syncer) readProjectFile(rel string) ([]byte, error) {
	data, err := s.readSource(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return s.readArchived(rel)
	}

	return data, err
}

// readSource reads a regular file under the projects directory, confined to
// it by [os.Root].
func (s *Syncer) readSource(rel string) ([]byte, error) {
	info, err := s.projects.Stat(rel)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", rel, err)
	}

	if !info.Mode().IsRegular() || info.Size() > maxPersisted {
		return nil, errUnusable
	}

	file, err := s.projects.Open(rel)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", rel, err)
	}

	defer func() { _ = file.Close() }() // read-only

	return readBounded(file, rel)
}

// readArchived reads the newest archived generation of rel.
func (s *Syncer) readArchived(rel string) ([]byte, error) {
	gens, err := s.arc.Generations(rel)
	if err != nil {
		return nil, fmt.Errorf("list archived %s: %w", rel, err)
	}

	if len(gens) == 0 {
		return nil, fmt.Errorf("archived %s: %w", rel, fs.ErrNotExist)
	}

	rdr, err := s.arc.Open(rel, gens[len(gens)-1])
	if err != nil {
		return nil, fmt.Errorf("open archived %s: %w", rel, err)
	}

	data, err := readBounded(rdr, rel)

	return data, errors.Join(err, rdr.Close())
}

// readBounded reads rdr to its end, or stops at [maxPersisted] and returns
// [errUnusable] if there is more.
func readBounded(rdr io.Reader, name string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(rdr, maxPersisted+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}

	if len(data) > maxPersisted {
		return nil, errUnusable
	}

	return data, nil
}

// addSubagentMeta fills the subagent fields of sess from agent-<id>.meta.json
// next to the transcript, read from the source or, once that is gone, from the
// archive.
func (r *run) addSubagentMeta(sess *store.Session, inp *input) error {
	meta, ok := r.subMeta[inp.rel]
	if !ok {
		var err error

		meta, err = r.readSubagentMeta(inp.metaRel())
		if err != nil {
			return err
		}

		r.subMeta[inp.rel] = meta
	}

	sess.AgentType = r.plain(meta.AgentType)
	sess.Description = r.plain(meta.Description)
	sess.ToolUseID = meta.ToolUseID

	return nil
}

func (r *run) readSubagentMeta(rel string) (transcript.SubagentMeta, error) {
	var none transcript.SubagentMeta

	data, err := r.s.readProjectFile(rel)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errUnusable) {
		return none, nil
	}

	if err != nil {
		return none, fmt.Errorf("ingest: %w", err)
	}

	meta, err := transcript.ParseSubagentMeta(data)
	if err != nil {
		return none, nil //nolint:nilerr // a malformed meta file only costs the description
	}

	return meta, nil
}
