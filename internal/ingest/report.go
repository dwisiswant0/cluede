package ingest

import (
	"time"
)

// Report says what a sync, reindex or purge-time sync did.
type Report struct {
	// FilesSeen counts the regular files found under the projects directory,
	// memory/ excluded; FilesArchived the ones written to the archive this
	// time; FilesIndexed the transcripts that gained new bytes in the index.
	FilesSeen, FilesArchived, FilesIndexed int
	// EventsByKind counts the events parsed, by kind, including ones the
	// index already held. EventsNew counts the ones that were new.
	EventsByKind map[string]int
	EventsNew    int
	// Redactions counts replacements by rule.
	Redactions map[string]int
	// UnknownTypes counts records of types the parser doesn't know.
	UnknownTypes map[string]int
	// BadLines counts lines that weren't valid records. DroppedEvents counts
	// events with no uuid, which the dedupe key can't hold.
	BadLines, DroppedEvents int
	// RootsMoved counts sessions moved to another isolation compartment.
	RootsMoved int
	// BytesRead is the transcript bytes parsed.
	BytesRead int64
	Duration  time.Duration
	// Complete is true when every file was brought up to date. A sync that
	// ran out of time or hit an error is incomplete; calling Sync again
	// continues where it stopped.
	Complete bool
	// Stale is true when another sync held the lock, so nothing was done and
	// the caller should serve the current index. SyncedAt is then the last
	// complete sync.
	Stale bool
	// SyncedAt is when the index was last brought up to date.
	SyncedAt time.Time
}

func newReport() *Report {
	return &Report{
		FilesSeen: 0, FilesArchived: 0, FilesIndexed: 0, EventsByKind: map[string]int{}, EventsNew: 0,
		Redactions: map[string]int{}, UnknownTypes: map[string]int{}, BadLines: 0, DroppedEvents: 0, RootsMoved: 0,
		BytesRead: 0, Duration: 0, Complete: false, Stale: false, SyncedAt: time.Time{},
	}
}

func addCounts(dst, src map[string]int) {
	for key, n := range src {
		dst[key] += n
	}
}
