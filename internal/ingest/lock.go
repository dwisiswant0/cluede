package ingest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	lockPerm     = 0o600
	lockPollWait = 50 * time.Millisecond
)

// acquire takes the sync lock: the in-process mutex, then flock on
// home/sync.lock, which also excludes other processes. With wait false it
// gives up at once and reports ok=false; with wait true it polls until the
// context ends. release must be called exactly once when ok.
func (s *Syncer) acquire(ctx context.Context, wait bool) (func(), bool, error) {
	for {
		if s.mu.TryLock() {
			file, got, err := tryFlock(filepath.Join(s.home, lockFileName))
			if err != nil {
				s.mu.Unlock()

				return nil, false, err
			}

			if got {
				return func() {
					_ = file.Close() // closing drops the flock
					s.mu.Unlock()
				}, true, nil
			}

			s.mu.Unlock()
		}

		if !wait {
			return nil, false, nil
		}

		select {
		case <-ctx.Done():
			return nil, false, fmt.Errorf("ingest: wait for sync lock: %w", ctx.Err())
		case <-time.After(lockPollWait):
		}
	}
}

// tryFlock opens the lock file and tries a non-blocking exclusive flock. It
// returns the open file when the lock is held.
func tryFlock(path string) (*os.File, bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, lockPerm) //nolint:gosec // path is inside the cluede home
	if err != nil {
		return nil, false, fmt.Errorf("ingest: open lock: %w", err)
	}

	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		closeErr := file.Close()
		if closeErr != nil {
			return nil, false, fmt.Errorf("ingest: close lock: %w", closeErr)
		}

		return nil, false, nil
	}

	if err != nil {
		return nil, false, errors.Join(fmt.Errorf("ingest: lock: %w", err), file.Close())
	}

	return file, true, nil
}
