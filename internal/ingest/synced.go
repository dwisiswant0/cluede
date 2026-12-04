package ingest

import (
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// SyncedAt returns when the index behind rdr last finished a complete sync,
// read from the index itself, so it holds for syncs that other processes ran.
// The zero time means never: no sync completed, or the value is unreadable.
func SyncedAt(rdr *store.Reader) time.Time {
	text, found, err := rdr.Meta(MetaSyncedAt)
	if err != nil || !found {
		return time.Time{}
	}

	synced, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}
	}

	return synced
}
