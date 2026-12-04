package ingest

import "context"

// Chunk exposes the splitter to the external tests.
func Chunk(text string) []string { return chunk(text) }

// HoldLock takes the sync lock the way Sync does and returns its release, for
// the lock contention tests.
func (s *Syncer) HoldLock(ctx context.Context) (func(), bool, error) { return s.acquire(ctx, false) }
