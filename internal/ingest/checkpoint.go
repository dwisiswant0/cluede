package ingest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	checkpointRetries = 20
	checkpointBackoff = 100 * time.Millisecond

	// metaCheckpointPending is set in an index file's meta before rows are
	// deleted from it, and cleared once the WAL is truncated. While it is
	// set, deleted text may still be in the file: the delete commits before
	// the checkpoint, and a checkpoint can fail. Every sync and every purge
	// finishes a pending checkpoint first.
	metaCheckpointPending = "checkpoint_pending"
)

// deleteRoot deletes a root from one index file and marks the file as
// needing a checkpoint until the WAL is truncated. The rows are gone after
// the first call even when it returns [store.ErrCheckpointIncomplete]: the
// text may still be in the file, and [finishCheckpoint] completes the job.
func deleteRoot(ctx context.Context, wtr *store.Writer, root string) ([]string, error) {
	err := wtr.SetMeta(metaCheckpointPending, "1")
	if err != nil {
		return nil, fmt.Errorf("ingest: %w", err)
	}

	ids, err := wtr.DeleteRoot(ctx, root)
	if err != nil {
		return ids, fmt.Errorf("ingest: delete session %s: %w", root, err)
	}

	err = wtr.SetMeta(metaCheckpointPending, "0")
	if err != nil {
		return ids, fmt.Errorf("ingest: %w", err)
	}

	return ids, nil
}

// finishCheckpoint truncates the WAL of an index file, retrying while a
// reader holds it until ctx ends, and then clears the pending mark. It is
// safe to call for a file that has nothing pending.
func finishCheckpoint(ctx context.Context, wtr *store.Writer) error {
	var err error

	for range checkpointRetries {
		err = wtr.Checkpoint(ctx)
		if !errors.Is(err, store.ErrCheckpointIncomplete) || ctx.Err() != nil {
			break
		}

		if !sleep(ctx, checkpointBackoff) {
			break
		}
	}

	if err != nil {
		return fmt.Errorf("ingest: truncate the log: %w", err)
	}

	pending, err := checkpointPending(wtr)
	if err != nil || !pending {
		return err
	}

	err = wtr.SetMeta(metaCheckpointPending, "0")
	if err != nil {
		return fmt.Errorf("ingest: %w", err)
	}

	return nil
}

func checkpointPending(wtr *store.Writer) (bool, error) {
	value, found, err := wtr.GetMeta(metaCheckpointPending)
	if err != nil {
		return false, fmt.Errorf("ingest: %w", err)
	}

	return found && value == "1", nil
}

// sleep waits for d and reports false if ctx ended first.
func sleep(ctx context.Context, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// finishPendingCheckpoints runs first in every sync: a purge or a move that
// could not truncate a file's WAL left it marked, and the text it deleted
// may still be in the file. A failure is reported at the end of the run, not
// here, so the rest of the sync still happens.
func (r *run) finishPendingCheckpoints() error {
	comps, err := r.compartmentsToSearch()
	if err != nil {
		return err
	}

	for _, comp := range comps {
		wtr, err := r.writer(comp)
		if err != nil {
			return err
		}

		pending, err := checkpointPending(wtr)
		if err != nil {
			return err
		}

		if pending {
			err = finishCheckpoint(r.ctx, wtr)
			if err != nil {
				r.errs = append(r.errs, err)
			}
		}
	}

	return nil
}
