package ingest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// cutoffFileName holds the cutoff in the home: one RFC 3339 time. The cutoff
// belongs to the home, not to an index file, so that a new index (a version
// bump, a reindex) is built under the same cutoff. The index also records it
// in its meta, as the check that the two agree.
const cutoffFileName = "cutoff"

// readHomeCutoff reads the home's cutoff. found is false only when there is
// no file. A file that can't be read or parsed is an error: treating it as
// "no cutoff" would index what the cutoff exists to keep out.
func readHomeCutoff(home string) (time.Time, bool, error) {
	path := filepath.Join(home, cutoffFileName)

	data, err := os.ReadFile(path) //nolint:gosec // a fixed file name inside the cluede home
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, false, nil
	}

	if err != nil {
		return time.Time{}, false, fmt.Errorf("ingest: read cutoff: %w", err)
	}

	cutoff, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	if err != nil {
		return time.Time{}, false, fmt.Errorf("ingest: %s: %w", path, err)
	}

	return cutoff, true, nil
}

// writeHomeCutoff records the cutoff atomically, 0600.
func writeHomeCutoff(home string, cutoff time.Time) error {
	text := cutoff.UTC().Format(time.RFC3339Nano) + "\n"

	err := writeFileAtomic(filepath.Join(home, cutoffFileName), []byte(text))
	if err != nil {
		return fmt.Errorf("ingest: write cutoff: %w", err)
	}

	return nil
}
