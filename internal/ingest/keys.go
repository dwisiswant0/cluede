package ingest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"go.dw1.io/cluede/internal/config"     //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// keysFileName is the home-level record of the project key each cwd resolved
// to while it existed.
const keysFileName = "project-keys.json"

const keysPerm = 0o600

var (
	errNullKeys  = errors.New("holds null, not an object")
	errBadRecord = errors.New("not a project record with a key")
)

// projectKeys is the persisted map from a cwd to the project it resolved to.
//
// A project key is read off the filesystem (a .git directory, or a worktree's
// .git file), and the filesystem changes: a worktree is deleted, a repo is
// initialised above a folder. Isolation must not depend on that, so what a
// cwd resolved to while it existed is kept here, in the home and outside any
// index file, which makes it survive a reindex and a version bump. It is
// consulted when the cwd is gone. A record holds the key and, for a worktree
// that no back-reference verified, the main checkout its .git file claimed:
// the claim is what keeps such a worktree isolated once it is gone.
type projectKeys struct {
	path  string
	keys  map[string]transcript.Project
	dirty bool
}

// keyRecord is a project in the keys file when it carries a claim; otherwise
// the file holds the bare key as a string, the form an older binary reads.
type keyRecord struct {
	Key     string `json:"key"`
	Claimed string `json:"claimed,omitempty"`
}

// loadProjectKeys reads home's keys file. A missing file is an empty map. A
// file that can't be read or parsed is an error and never an empty map:
// forgetting the keys could move an isolated session into the shared file.
func loadProjectKeys(home string) (*projectKeys, error) {
	keys := &projectKeys{path: filepath.Join(home, keysFileName), keys: map[string]transcript.Project{}, dirty: false}

	data, err := os.ReadFile(keys.path)
	if errors.Is(err, fs.ErrNotExist) {
		return keys, nil
	}

	if err != nil {
		return nil, fmt.Errorf("ingest: read %s: %w", keysFileName, err)
	}

	var raw map[string]jsontext.Value

	err = json.Unmarshal(data, &raw)
	if err != nil {
		return nil, fmt.Errorf("ingest: %s: %w", keys.path, err)
	}

	// JSON null decodes to a nil map without an error, and the first set
	// would panic.
	if raw == nil {
		return nil, fmt.Errorf("ingest: %s: %w", keys.path, errNullKeys)
	}

	for cwd, value := range raw {
		rec, err := decodeRecord(value)
		if err != nil {
			return nil, fmt.Errorf("ingest: %s: %q: %w", keys.path, cwd, err)
		}

		keys.keys[cwd] = transcript.Project(rec)
	}

	return keys, nil
}

// decodeRecord reads one value of the keys file. Cluede never writes an empty
// key, and a null or empty one would decode to a project that isn't isolated,
// so it is corruption.
func decodeRecord(value jsontext.Value) (keyRecord, error) {
	var rec keyRecord

	var err error

	// Kind is a byte, which the exhaustive linter would make list every
	// JSON kind; a record is a string or an object, and nothing else.
	switch byte(value.Kind()) {
	case '"':
		err = json.Unmarshal(value, &rec.Key)
	case '{':
		err = json.Unmarshal(value, &rec)
	default:
		err = errBadRecord
	}

	if err == nil && rec.Key == "" {
		err = errBadRecord
	}

	return rec, err
}

func (pk *projectKeys) get(cwd string) transcript.Project { return pk.keys[cwd] }

func (pk *projectKeys) set(cwd string, proj transcript.Project) {
	if pk.keys[cwd] != proj {
		pk.keys[cwd] = proj
		pk.dirty = true
	}
}

// save writes the file when something changed: a temp file, fsynced, renamed
// over the old one, then the directory fsynced, so a crash leaves the old
// file or the new one whole.
func (pk *projectKeys) save() error {
	if !pk.dirty {
		return nil
	}

	// A record without a claim is written as the bare key string, the form
	// an older binary reads; only a record with a claim, which it has no
	// notion of, is an object.
	out := make(map[string]any, len(pk.keys))

	for cwd, proj := range pk.keys {
		if proj.Claimed == "" {
			out[cwd] = proj.Key
		} else {
			out[cwd] = keyRecord(proj)
		}
	}

	data, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("ingest: encode %s: %w", keysFileName, err)
	}

	err = writeFileAtomic(pk.path, data)
	if err != nil {
		return fmt.Errorf("ingest: write %s: %w", keysFileName, err)
	}

	pk.dirty = false

	return nil
}

// writeFileAtomic replaces path with data, 0600, durably.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"

	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, keysPerm) //nolint:gosec // inside the cluede home
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}

	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}

	err = errors.Join(err, file.Close())
	if err == nil {
		err = os.Rename(tmp, path)
	}

	if err != nil {
		return errors.Join(fmt.Errorf("replace: %w", err), os.Remove(tmp))
	}

	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	handle, err := os.Open(dir) //nolint:gosec // the cluede home
	if err != nil {
		return fmt.Errorf("open dir: %w", err)
	}

	err = handle.Sync()

	return errors.Join(err, handle.Close())
}

// covered reports whether an isolate entry covers the project: its key, or
// the main checkout its .git file claimed. A claim that no back-reference
// verified (a forged file, or a worktree moved with mv) isn't trusted to put
// the directory in that repo's project, but it is enough to keep it out of
// the shared index.
func covered(cfg config.Config, proj transcript.Project) bool {
	_, byKey := cfg.Match(proj.Key)
	if byKey || proj.Claimed == "" {
		return byKey
	}

	_, byClaim := cfg.Match(proj.Claimed)

	return byClaim
}

// isolation decides which compartment a cwd belongs to, and under which
// project key. A cwd is isolated, so a failure to resolve one of these fails
// closed, if any of these is covered by an isolate entry:
//   - recorded, the project it resolved to while it existed, or live, the
//     project the filesystem gives it now, by the project's key;
//   - the cwd itself, which covers a folder inside an isolated folder whose
//     key resolved somewhere outside it, such as a dotfiles repo above;
//   - the main checkout a .git file claimed (recorded, then live), which no
//     back-reference verified.
//
// The compartment is named by the first of these that covers, in that order,
// or, when only the cwd is, by the longest entry that covers it. The name is
// the hash of the key's canonical spelling, and the returned key is that
// spelling too: a symlinked or differently cased spelling of one directory,
// which [config.Config.Match] already treats as covered, must reach the
// compartment the sync wrote, from either side. A claim names the compartment
// of the directory's own key, never the claimed repo's: a forged .git file
// can't open the repo's compartment. claimOnly is true for that last case,
// the weakest: a directory isolated by a claim alone is kept out of the shared
// index, but a session that also worked somewhere covered for real belongs
// there (see [run.compartmentFor]). comp is "" for the shared index.
func isolation(cfg config.Config, cwd string, recorded, live transcript.Project) (string, string, bool) {
	for _, candidate := range [...]transcript.Project{recorded, live} {
		if _, ok := cfg.Match(candidate.Key); ok {
			key := config.Canonical(candidate.Key)

			return config.CompartmentID(key), key, false
		}
	}

	entry, ok := cfg.Match(cwd)
	if ok {
		key := config.Canonical(entry)

		return config.CompartmentID(key), key, false
	}

	for _, candidate := range [...]transcript.Project{recorded, live} {
		if candidate.Claimed == "" {
			continue
		}

		if _, ok := cfg.Match(candidate.Claimed); ok {
			key := config.Canonical(candidate.Key)

			return config.CompartmentID(key), key, true
		}
	}

	return "", "", false
}

// cwdExists reports whether cwd is an absolute path that exists now.
func cwdExists(cwd string) bool {
	if !filepath.IsAbs(cwd) {
		return false
	}

	_, err := os.Lstat(cwd)

	return err == nil
}

// cwdPlace is where one cwd belongs.
type cwdPlace struct {
	// key is the project key to index the cwd under.
	key string
	// comp is the compartment, "" for shared; compKey is the project key
	// that names it.
	comp, compKey string
	// claimOnly is true when the cwd is isolated by an unverified claim alone.
	claimOnly bool
}

// placeOf resolves a cwd, once per run. While the cwd exists its live key is
// recorded; once it is gone the recorded key is used. A recorded key that is
// isolated is kept when the live one no longer is (see [isolation]).
func (r *run) placeOf(cwd string) cwdPlace {
	if place, ok := r.places[cwd]; ok {
		return place
	}

	live := r.resolver.Resolve(cwd)

	place, record := placeFor(r.s.cfg, cwd, r.keys.get(cwd), live)
	if record {
		r.keys.set(cwd, live)
	}

	r.places[cwd] = place

	return place
}

// placeFor decides where cwd belongs from the project recorded for it and its
// live project. record reports whether the live project is to be recorded: it
// is while the cwd exists, except that an isolated recorded project is kept
// when the live one is no longer isolated.
func placeFor(cfg config.Config, cwd string, recorded, live transcript.Project) (cwdPlace, bool) {
	record := false

	if cwdExists(cwd) {
		if recorded.Key == "" || !covered(cfg, recorded) || covered(cfg, live) {
			recorded, record = live, true
		}
	}

	place := cwdPlace{key: cmpFirst(recorded.Key, live.Key), comp: "", compKey: "", claimOnly: false}
	place.comp, place.compKey, place.claimOnly = isolation(cfg, cwd, recorded, live)

	return place, record
}

// project is the project key that sessions placed here get: the isolated
// project's key inside a compartment, otherwise the cwd's own key.
func (p cwdPlace) project() string {
	if p.comp != "" {
		return p.compKey
	}

	return p.key
}

func cmpFirst(first, second string) string {
	if first != "" {
		return first
	}

	return second
}

// readerPlace is placeOf for a caller that must not write: the reader's
// answer comes from the same recorded keys and the same rule, so it opens the
// compartment the sync wrote.
func readerPlace(home string, cfg config.Config, cwd string) (cwdPlace, error) {
	keys, err := loadProjectKeys(home)
	if err != nil {
		return cwdPlace{key: "", comp: "", compKey: "", claimOnly: false}, err
	}

	var resolver transcript.ProjectResolver

	place, _ := placeFor(cfg, cwd, keys.get(cwd), resolver.Resolve(cwd))

	return place, nil
}
