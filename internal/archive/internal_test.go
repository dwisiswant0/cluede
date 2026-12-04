package archive

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A source that stops short of the length the caller expects must not leave a
// generation behind, committed or temporary.
func TestCommitGenerationChecksLengthBeforeCommitting(t *testing.T) {
	t.Parallel()

	base := t.TempDir()

	err := os.Mkdir(filepath.Join(base, "src"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	arch, err := New(filepath.Join(base, "src"), filepath.Join(base, "arc"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = arch.Close() })

	var none sidecar

	_, err = arch.commitGeneration("proj/s.jsonl", strings.NewReader("short\n"), 100, 0, none)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want io.ErrUnexpectedEOF", err)
	}

	err = filepath.WalkDir(filepath.Join(base, "arc"), func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			t.Errorf("file left behind: %s", name)
		}

		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
