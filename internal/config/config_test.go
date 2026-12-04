package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.dw1.io/cluede/internal/config" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()

	home := t.TempDir()

	err := os.WriteFile(filepath.Join(home, config.FileName), []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return home
}

func TestLoadMissingFileIsEmpty(t *testing.T) {
	t.Parallel()

	for _, home := range []string{t.TempDir(), filepath.Join(t.TempDir(), "absent")} {
		cfg, err := config.Load(home)
		if err != nil {
			t.Fatal(err)
		}

		if len(cfg.Isolate) != 0 || compartment(cfg, "/any/project") != "" {
			t.Fatalf("got %+v, want empty config", cfg)
		}
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	t.Parallel()

	home := writeConfig(t, `{"isolated": ["/work"]}`)

	_, err := config.Load(home)
	if err == nil {
		t.Fatal("Load accepted a misspelled key; isolation would be silently off")
	}
}

func TestLoadRejectsRelativeEntries(t *testing.T) {
	t.Parallel()

	home := writeConfig(t, `{"isolate": ["work/secret"]}`)

	_, err := config.Load(home)
	if !errors.Is(err, config.ErrRelativeEntry) {
		t.Fatalf("Load error = %v, want ErrRelativeEntry", err)
	}
}

func TestLoadExpandsTildeAndNormalizes(t *testing.T) {
	t.Parallel()

	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	home := writeConfig(t, `{"isolate": ["~/work/", "/b", "/a/./x", "/b"]}`)

	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"/a/x", "/b", filepath.Join(userHome, "work")}
	slices.Sort(want)

	if !slices.Equal(cfg.Isolate, want) {
		t.Fatalf("Isolate = %q, want %q", cfg.Isolate, want)
	}
}

// compartment is the compartment of key under cfg, "" when it is not isolated.
func compartment(cfg config.Config, key string) string {
	if _, ok := cfg.Match(key); !ok {
		return ""
	}

	return config.CompartmentID(key)
}

func TestCompartment(t *testing.T) {
	t.Parallel()

	cfg := config.Config{Isolate: []string{"/work/ktbs"}}

	tests := []struct {
		key      string
		isolated bool
	}{
		{"/work/ktbs", true},
		{"/work/ktbs/api", true},
		{"/work/ktbs/api/", true},
		{"/work/ktbs-public", false},
		{"/work", false},
		{"/home/me/cluede", false},
	}

	for _, tt := range tests {
		got := compartment(cfg, tt.key)
		if (got != "") != tt.isolated {
			t.Errorf("Compartment(%q) = %q, want isolated=%v", tt.key, got, tt.isolated)
		}
	}

	// Each isolated project is its own compartment, even under one entry.
	api, web := compartment(cfg, "/work/ktbs/api"), compartment(cfg, "/work/ktbs/web")
	if api == web {
		t.Fatalf("two projects under one entry share compartment %q", api)
	}

	if compartment(cfg, "/work/ktbs/api/") != api {
		t.Fatal("compartment depends on a trailing slash")
	}
}

func TestIsolationHashTracksTheList(t *testing.T) {
	t.Parallel()

	empty := config.Config{Isolate: nil}.IsolationHash()
	one := config.Config{Isolate: []string{"/a"}}.IsolationHash()
	two := config.Config{Isolate: []string{"/a", "/b"}}.IsolationHash()

	if empty == one || one == two || empty == two {
		t.Fatalf("hashes collide: %s %s %s", empty, one, two)
	}

	if one != (config.Config{Isolate: []string{"/a"}}).IsolationHash() {
		t.Fatal("hash is not deterministic")
	}
}

func TestHome(t *testing.T) {
	t.Setenv("CLUEDE_HOME", "/tmp/cluede-test-home")

	home, err := config.Home()
	if err != nil || home != "/tmp/cluede-test-home" {
		t.Fatalf("Home() = %q, %v", home, err)
	}

	t.Setenv("CLUEDE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "/tmp/xdg")

	home, err = config.Home()
	if err != nil || home != "/tmp/xdg/cluede" {
		t.Fatalf("Home() = %q, %v", home, err)
	}
}

func TestClaudeProjectsDir(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "/tmp/claude-cfg")

	dir, err := config.ClaudeProjectsDir()
	if err != nil || dir != "/tmp/claude-cfg/projects" {
		t.Fatalf("ClaudeProjectsDir() = %q, %v", dir, err)
	}
}

// linkedDirs returns a real directory and a symlink to it, both under one
// resolved temp dir.
func linkedDirs(t *testing.T) (string, string) {
	t.Helper()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	realDir := filepath.Join(base, "real")
	link := filepath.Join(base, "link")

	err = os.Mkdir(realDir, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(realDir, link)
	if err != nil {
		t.Fatal(err)
	}

	return realDir, link
}

func TestMatchFollowsSymlinks(t *testing.T) {
	t.Parallel()

	realDir, link := linkedDirs(t)
	sub := filepath.Join(realDir, "proj")

	err := os.Mkdir(sub, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	for name, test := range map[string]struct{ entry, path string }{
		"entry is the link, path is real":       {link, sub},
		"entry is real, path is through link":   {realDir, filepath.Join(link, "proj")},
		"entry is the link, path is through it": {link, filepath.Join(link, "proj")},
		"path no longer exists, real":           {link, filepath.Join(realDir, "gone", "deep")},
		"path no longer exists, through link":   {realDir, filepath.Join(link, "gone", "deep")},
	} {
		cfg := config.Config{Isolate: []string{test.entry}}

		if compartment(cfg, test.path) == "" {
			t.Errorf("%s: %q is not covered by %q", name, test.path, test.entry)
		}
	}

	outside := config.Config{Isolate: []string{link}}
	if compartment(outside, realDir+"-other") != "" || compartment(outside, filepath.Dir(realDir)) != "" {
		t.Error("a sibling or a parent of the entry is covered")
	}
}

func TestMatchIgnoresCaseWhereTheFilesystemDoes(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	entry := filepath.Join(base, "Secret")

	err = os.Mkdir(entry, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	swapped := filepath.Join(base, "sECRET")

	_, err = os.Stat(swapped)
	if err != nil {
		t.Skip("case-sensitive filesystem")
	}

	cfg := config.Config{Isolate: []string{entry}}
	if compartment(cfg, filepath.Join(swapped, "proj")) == "" {
		t.Error("a differently cased spelling of an existing entry is not covered")
	}
}

func TestMatchComparesNamesWhenTheEntryIsGone(t *testing.T) {
	t.Parallel()

	cfg := config.Config{Isolate: []string{"/nonexistent/Secret"}}

	if compartment(cfg, "/nonexistent/Secret/p") == "" {
		t.Error("the byte comparison no longer works for a missing entry")
	}

	if compartment(cfg, "/nonexistent/secret/p") != "" {
		t.Error("a missing entry matched case-insensitively")
	}
}

func TestMatchReturnsTheLongestEntry(t *testing.T) {
	t.Parallel()

	cfg := config.Config{Isolate: []string{"/work/a", "/work/a/b"}}

	entry, found := cfg.Match("/work/a/b/c")
	if !found || entry != "/work/a/b" {
		t.Errorf("Match = %q, %v, want /work/a/b", entry, found)
	}

	_, found = cfg.Match("relative/a")
	if found {
		t.Error("a relative path matched")
	}
}

func TestIsolationHashIgnoresWhatEntriesResolveTo(t *testing.T) {
	t.Parallel()

	_, link := linkedDirs(t)

	before := config.Config{Isolate: []string{link}}.IsolationHash()

	err := os.Remove(link)
	if err != nil {
		t.Fatal(err)
	}

	if after := (config.Config{Isolate: []string{link}}).IsolationHash(); after != before {
		t.Error("the hash follows the filesystem, not the file")
	}
}

func TestCanonicalIsOneSpellingForALinkedDirectory(t *testing.T) {
	t.Parallel()

	realDir, link := linkedDirs(t)

	err := os.Mkdir(filepath.Join(realDir, "proj"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	physical, logical := filepath.Join(realDir, "proj"), filepath.Join(link, "proj")

	if got := config.Canonical(logical); got != physical {
		t.Errorf("Canonical(%q) = %q, want %q", logical, got, physical)
	}

	if config.CompartmentID(logical) != config.CompartmentID(physical) {
		t.Error("two spellings of one directory name two compartments")
	}

	// A path that is gone keeps the names below the deepest ancestor that
	// exists, so it maps to the same spelling through either route.
	gone := filepath.Join("gone", "deep")
	if got, want := config.Canonical(filepath.Join(link, gone)), filepath.Join(realDir, gone); got != want {
		t.Errorf("Canonical of a missing path = %q, want %q", got, want)
	}

	if config.Canonical("rel/dir/../x") != "rel/x" {
		t.Error("a relative path is more than cleaned")
	}
}

func TestCanonicalUsesTheCaseTheFilesystemStores(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	stored := filepath.Join(base, "Secret", "Proj")

	err = os.MkdirAll(stored, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	swapped := filepath.Join(base, "sECRET", "pROJ")

	_, err = os.Stat(swapped)
	if err != nil {
		t.Skip("case-sensitive filesystem")
	}

	if got := config.Canonical(swapped); got != stored {
		t.Errorf("Canonical(%q) = %q, want %q", swapped, got, stored)
	}

	if config.CompartmentID(swapped) != config.CompartmentID(stored) {
		t.Error("two cases of one directory name two compartments")
	}
}

func TestCanonicalUsesTheStoredNormalizationForm(t *testing.T) {
	t.Parallel()

	for name, forms := range map[string]struct{ decomposed, composed string }{
		"cased letters": {"cafe\u0301", "caf\u00e9"},
		"hangul":        {"\u1112\u1161\u11ab", "\ud55c"},
		"kana":          {"\u304b\u3099", "\u304c"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			decomposed := filepath.Join(base, forms.decomposed) // NFD, as APFS stores it
			composed := filepath.Join(base, forms.composed)     // NFC, as a CLI may spell it

			err = os.Mkdir(decomposed, 0o700)
			if err != nil {
				t.Fatal(err)
			}

			_, err = os.Stat(composed)
			if err != nil {
				t.Skip("the filesystem tells the two forms apart")
			}

			if config.Canonical(composed) != config.Canonical(decomposed) {
				t.Errorf("Canonical(%q) = %q, Canonical(%q) = %q; want one spelling",
					composed, config.Canonical(composed), decomposed, config.Canonical(decomposed))
			}

			if config.CompartmentID(composed) != config.CompartmentID(decomposed) {
				t.Error("two normalization forms of one directory name two compartments")
			}
		})
	}
}
