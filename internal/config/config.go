// Package config resolves cluede's directories and loads the user's
// config.json, which holds the isolation list.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FileName is the config file's name inside the cluede home.
const FileName = "config.json"

// ErrRelativeEntry reports an isolate entry that is not an absolute path.
var ErrRelativeEntry = errors.New("isolate entry is not an absolute path")

// Config is the parsed config.json.
type Config struct {
	// Isolate lists absolute paths. A project whose key equals or sits under
	// one of them is visible only from inside that project.
	Isolate []string `json:"isolate"`
}

// Home returns $CLUEDE_HOME, or ${XDG_DATA_HOME:-~/.local/share}/cluede.
func Home() (string, error) {
	if h := os.Getenv("CLUEDE_HOME"); h != "" {
		abs, err := filepath.Abs(h)
		if err != nil {
			return "", fmt.Errorf("resolve CLUEDE_HOME: %w", err)
		}

		return abs, nil
	}

	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "cluede"), nil
	}

	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve cluede home: %w", err)
	}

	return filepath.Join(userHome, ".local", "share", "cluede"), nil
}

// ClaudeProjectsDir returns $CLAUDE_CONFIG_DIR/projects, or ~/.claude/projects.
func ClaudeProjectsDir() (string, error) {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, "projects"), nil
	}

	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve Claude projects dir: %w", err)
	}

	return filepath.Join(userHome, ".claude", "projects"), nil
}

// Load reads home/config.json. A missing file is an empty config.
//
// Unknown keys are an error: a typo such as "isolated" would otherwise
// silently turn isolation off.
func Load(home string) (Config, error) {
	data, err := readConfigFile(home)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{Isolate: nil}, nil
	}

	if err != nil {
		return Config{Isolate: nil}, err
	}

	path := filepath.Join(home, FileName)

	var cfg Config

	err = json.Unmarshal(data, &cfg, json.RejectUnknownMembers(true))
	if err != nil {
		return Config{Isolate: nil}, fmt.Errorf("%s: %w", path, err)
	}

	userHome, err := os.UserHomeDir()
	if err != nil {
		return Config{Isolate: nil}, fmt.Errorf("%s: expand ~: %w", path, err)
	}

	isolate := make([]string, 0, len(cfg.Isolate))

	for _, entry := range cfg.Isolate {
		expanded := expandTilde(entry, userHome)
		if !filepath.IsAbs(expanded) {
			return Config{Isolate: nil}, fmt.Errorf("%s: %q: %w", path, entry, ErrRelativeEntry)
		}

		isolate = append(isolate, filepath.Clean(expanded))
	}

	slices.Sort(isolate)

	return Config{Isolate: slices.Compact(isolate)}, nil
}

func readConfigFile(home string) ([]byte, error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, fmt.Errorf("open cluede home: %w", err)
	}

	data, readErr := root.ReadFile(FileName)
	closeErr := root.Close()

	if readErr != nil {
		return nil, fmt.Errorf("read %s: %w", FileName, readErr)
	}

	if closeErr != nil {
		return nil, fmt.Errorf("close cluede home: %w", closeErr)
	}

	return data, nil
}

func expandTilde(path, userHome string) string {
	if path == "~" {
		return userHome
	}

	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(userHome, rest)
	}

	return path
}

// CompartmentID names the compartment of an isolated project key: the hash of
// the key's [Canonical] form, so every spelling of one directory names one
// compartment. Each isolated project gets its own, even when one entry covers
// several projects. It does not check that the key is isolated; see
// [Config.Match].
func CompartmentID(projectKey string) string {
	sum := sha256.Sum256([]byte(Canonical(projectKey)))

	return hex.EncodeToString(sum[:6])
}

// Canonical returns the one spelling of path that every spelling of the same
// directory maps to: symlinks resolved, and each name in the case the file
// system stores it, where the file system ignores case. A reader that spells
// a directory through a symlink, or in another case, meets the sync that
// recorded its physical name.
//
// The deepest ancestor that exists is canonicalized and the names below it are
// kept as written, so a path that is gone (a deleted worktree) still maps to
// the same spelling while its parent stays. A relative path is only cleaned.
func Canonical(path string) string {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return path
	}

	var below []string

	for dir := path; ; {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(append([]string{onDiskCase(resolved)}, below...)...)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return path
		}

		below = append([]string{filepath.Base(dir)}, below...)
		dir = parent
	}
}

// onDiskCase rewrites every name in an existing, symlink-free absolute path
// to the case the file system stores. A name is looked up only when the
// file system ignores case for it, which shows as its case-swapped spelling
// being the same file: on a case-sensitive file system no directory is read.
func onDiskCase(path string) string {
	volume := filepath.VolumeName(path)
	rest := strings.TrimPrefix(path, volume)
	cur := volume + string(filepath.Separator)

	for name := range strings.SplitSeq(strings.Trim(rest, string(filepath.Separator)), string(filepath.Separator)) {
		if name == "" {
			continue
		}

		cur = filepath.Join(cur, storedName(cur, name))
	}

	return cur
}

// storedName returns the name under which dir stores the entry spelled name.
//
// An ASCII name is looked up only when the file system ignores its case, which
// shows as its case-swapped spelling being the same file; on a case-sensitive
// file system no directory is read. A name with a non-ASCII rune is always
// looked up, because a file system may ignore Unicode normalization (NFC
// against NFD) whether or not it ignores case, and a script without case, such
// as Hangul or kana, has no swapped spelling to test.
func storedName(dir, name string) string {
	ascii := isASCII(name)
	if ascii && swapCase(name) == name {
		return name
	}

	want, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return name
	}

	if ascii {
		other, err := os.Lstat(filepath.Join(dir, swapCase(name)))
		if err != nil || !os.SameFile(want, other) {
			return name
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return name
	}

	return matchingEntry(dir, entries, name, want)
}

func isASCII(name string) bool {
	for _, char := range name {
		if char >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

// matchingEntry returns the entry of dir that is the file want, preferring one
// whose name differs from name only in case. A file system that also ignores
// Unicode normalization (NFC against NFD) needs the identity scan over every
// entry.
func matchingEntry(dir string, entries []os.DirEntry, name string, want os.FileInfo) string {
	for _, byCase := range []bool{true, false} {
		for _, entry := range entries {
			if byCase && !strings.EqualFold(entry.Name(), name) {
				continue
			}

			info, err := os.Lstat(filepath.Join(dir, entry.Name()))
			if err == nil && os.SameFile(info, want) {
				return entry.Name()
			}
		}
	}

	return name
}

func swapCase(name string) string {
	return strings.Map(func(char rune) rune {
		switch {
		case unicode.IsUpper(char):
			return unicode.ToLower(char)
		case unicode.IsLower(char):
			return unicode.ToUpper(char)
		}

		return char
	}, name)
}

// Match returns the isolate entry that covers path: the longest entry that
// path equals or sits under, and false when none does. A relative path is
// never covered.
//
// An entry covers a path by name, or, when the entry exists, by identity: the
// entry's symlink-resolved name covers it too, and so does an entry that is
// the same file ([os.SameFile]) as the path or one of its existing ancestors.
// The identity test is what lets an entry written as /tmp/x cover a path
// spelled /private/tmp/x, or two spellings of one name on a case-insensitive
// filesystem. Match only says whether and by which entry a path is covered;
// the compartment is named by [CompartmentID], which hashes the [Canonical]
// spelling of the project key. An entry that no longer exists can only be
// compared by name.
func (c Config) Match(path string) (string, bool) {
	if !filepath.IsAbs(path) {
		return "", false
	}

	path = filepath.Clean(path)

	var best string

	found := false

	for _, entry := range c.Isolate {
		if !covers(path, entry) {
			continue
		}

		if !found || len(entry) > len(best) || (len(entry) == len(best) && entry < best) {
			best, found = entry, true
		}
	}

	return best, found
}

// covers reports whether path equals entry or sits under it, by name or by
// identity.
func covers(path, entry string) bool {
	if within(path, entry) {
		return true
	}

	resolved, err := filepath.EvalSymlinks(entry)
	if err != nil {
		return false
	}

	return within(path, resolved) || sameAsAncestor(path, entry)
}

// sameAsAncestor reports whether entry is the same file as path or an
// existing ancestor of it.
func sameAsAncestor(path, entry string) bool {
	want, err := os.Stat(entry)
	if err != nil {
		return false
	}

	for dir := path; ; {
		info, err := os.Stat(dir)
		if err == nil && os.SameFile(info, want) {
			return true
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}

		dir = parent
	}
}

// within reports whether path equals dir or sits under it.
func within(path, dir string) bool {
	if path == dir {
		return true
	}

	if dir == string(filepath.Separator) {
		return filepath.IsAbs(path)
	}

	return strings.HasPrefix(path, dir+string(filepath.Separator))
}

// IsolationHash identifies the isolation list. The index stores it, and a
// mismatch means the index was built under a different list and must be
// rebuilt before use.
func (c Config) IsolationHash() string {
	sum := sha256.Sum256([]byte(strings.Join(c.Isolate, "\n")))

	return hex.EncodeToString(sum[:8])
}
