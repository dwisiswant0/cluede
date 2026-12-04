package mcpserver

import (
	"context"
	"time"
)

const (
	// syncInterval is how long after one sync finishes the next tool call
	// syncs again.
	syncInterval = 15 * time.Second
	// syncDeadline bounds the sync that runs before a tool call. ingest
	// checks it between commits and returns what it finished, so the call
	// waits at most this long for fresh data.
	syncDeadline = 2 * time.Second
)

// refresh syncs before a tool call when the last sync finished more than
// [syncInterval] ago, and reports whether the index may be behind.
func (s *Server) refresh(ctx context.Context) bool {
	s.mu.Lock()
	due := s.last.IsZero() || s.opts.Now().Sub(s.last) > syncInterval
	s.mu.Unlock()

	if due && s.begin() {
		defer s.wg.Done()

		ctx, cancel := context.WithTimeout(ctx, syncDeadline)
		defer cancel()

		s.sync(ctx)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.stale
}

// sync runs one sync and records how it went. The caller counts it in s.wg.
//
// A sync that lost the lock to another process or goroutine did nothing, so
// it leaves last alone and the next call tries again; the other sync is
// bringing the index up to date. A sync that ran out of time, or failed,
// counts as finished, so a backlog costs one deadline per interval, not one
// per call, and it marks the index as behind until a sync completes.
func (s *Server) sync(ctx context.Context) {
	rep, err := s.run(ctx)
	if err != nil {
		s.opts.Logger.Error("cluede: sync failed", "error", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if rep != nil && rep.Stale {
		s.stale = true

		return
	}

	s.last = s.opts.Now()
	s.stale = err != nil || rep == nil || !rep.Complete
}

// begin registers a sync in flight. It refuses once the server is closing,
// because Close may already be waiting.
func (s *Server) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return false
	}

	s.wg.Add(1)

	return true
}
