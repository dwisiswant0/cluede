//go:build unix

package archive_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/archive" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Opening a FIFO for reading blocks until a writer shows up, which would hold
// cluede's sync lock. Sync must refuse it instead.
func TestFIFOSourceIsRejectedWithoutBlocking(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/pipe.txt"
	name := filepath.Join(fix.srcDir, filepath.FromSlash(rel))

	err := os.MkdirAll(filepath.Dir(name), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = syscall.Mkfifo(name, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := fix.a.Sync(rel, fix.idle)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, archive.ErrNotRegular) {
			t.Fatalf("Sync error = %v, want ErrNotRegular", err)
		}
	case <-time.After(3 * time.Second):
		// Release the blocked open so the goroutine can finish.
		writer, err := os.OpenFile(name, os.O_WRONLY, 0) //nolint:gosec // test FIFO under t.TempDir()
		if err == nil {
			_ = writer.Close()
		}

		t.Fatal("Sync blocked opening a FIFO")
	}
}
