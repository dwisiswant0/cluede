package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	// bytesPerUnit is the step between the size units humanBytes prints.
	bytesPerUnit = 1024
	// sizeUnits are the unit prefixes after bytes: KiB, MiB and so on.
	sizeUnits = "KMGTPE"
)

// errBadCutoff is the reason --before is refused.
var errBadCutoff = errors.New("not an RFC 3339 time such as 2026-12-04T09:00:00Z")

func (a *app) sync(ctx context.Context, args []string) int {
	return a.build(ctx, args, "sync")
}

func (a *app) reindex(ctx context.Context, args []string) int {
	return a.build(ctx, args, "reindex")
}

// build runs sync or reindex, both of which take a cutoff and return a
// report, and prints the report. Neither has a deadline: a backfill of a
// large history takes minutes.
func (a *app) build(ctx context.Context, args []string, name string) int {
	var before string

	flags := a.flags(name)
	flags.StringVar(&before, "before", "", "never index records timestamped at or after this RFC 3339 time (eval use); "+
		"it can only be chosen when the index is created, or with reindex")

	_, code, done := a.parse(flags, args, 0, 0)
	if done {
		return code
	}

	cutoff, err := parseCutoff(before)
	if err != nil {
		return a.usageError(flags, err)
	}

	syn, set, err := a.openSyncer()
	if err != nil {
		return a.fail("%v", err)
	}

	defer func() { _ = syn.Close() }()

	var rep *ingest.Report
	if name == "reindex" {
		rep, err = syn.Reindex(ctx, cutoff)
	} else {
		rep, err = syn.Sync(ctx, cutoff)
	}

	if rep != nil {
		printReport(a.env.Stdout, a.format(), name, rep, set.home)
	}

	return a.buildResult(name, rep, err)
}

// buildResult turns the outcome of a sync or reindex into an exit code and,
// for a failure, a message that says what to do next.
func (a *app) buildResult(name string, rep *ingest.Report, err error) int {
	switch {
	case errors.Is(err, ingest.ErrCutoffConflict):
		return a.fail("--before differs from the cutoff this index was built with, or the index already holds data.\n" +
			"A cutoff can only be chosen when the index is created. Run \"cluede reindex --before TIME\" to change it.")
	case errors.Is(err, ingest.ErrIsolationChanged):
		return a.fail("the isolation list changed since the index was built. Run \"cluede reindex\".")
	case err != nil:
		return a.fail("%s: %v", name, err)
	case rep.Stale:
		return a.fail("another cluede process is syncing; nothing was done. Try again when it finishes.")
	case !rep.Complete:
		return a.fail("%s was interrupted; run \"cluede sync\" to continue.", name)
	}

	return exitOK
}

// parseCutoff parses --before; empty means no cutoff.
func parseCutoff(text string) (time.Time, error) {
	if text == "" {
		return time.Time{}, nil
	}

	cutoff, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, fmt.Errorf("--before %q: %w", text, errBadCutoff)
	}

	return cutoff, nil
}

// usageError prints a usage error for flags' command and returns exit 2.
func (a *app) usageError(flags *flag.FlagSet, err error) int {
	sayf(a.env.Stderr, "%s: %v", flags.Name(), err)

	return exitUsage
}

// typeChars cuts the name of an unknown record type in the report.
const typeChars = 100

// printReport prints what a sync or reindex did. The names of unknown record
// types come from transcripts, so they are untrusted data: on a pipe they sit
// in the frame, after the preamble, and so the section is last. Every other
// name in the report comes from a fixed table.
func printReport(out io.Writer, format store.Format, name string, rep *ingest.Report, home string) {
	switch {
	case rep.Stale:
		sayf(out, "%s: skipped, another sync holds the lock", name)
	case rep.Complete:
		sayf(out, "%s: complete in %s", name, rep.Duration.Round(time.Millisecond))
	default:
		sayf(out, "%s: incomplete after %s", name, rep.Duration.Round(time.Millisecond))
	}

	if !rep.SyncedAt.IsZero() {
		sayf(out, "synced_at: %s", rep.SyncedAt.UTC().Format(time.RFC3339))
	}

	quote := store.NewQuoter(format)

	sayf(out, "files: %d seen, %d archived, %d indexed", rep.FilesSeen, rep.FilesArchived, rep.FilesIndexed)
	sayf(out, "bytes read: %s", humanBytes(rep.BytesRead))
	sayf(out, "events: %d new, %d parsed", rep.EventsNew, sumCounts(rep.EventsByKind))
	printCounts(out, rep.EventsByKind, quote.Ident)
	sayf(out, "redactions: %d", sumCounts(rep.Redactions))
	printCounts(out, rep.Redactions, quote.Ident)
	sayf(out, "bad lines: %d, dropped events: %d, sessions moved: %d", rep.BadLines, rep.DroppedEvents, rep.RootsMoved)
	sayf(out, "index: %s", diskSize(home, indexFiles))
	sayf(out, "archive: %s", diskSize(home, archiveFiles))

	if format == store.Framed && len(rep.UnknownTypes) > 0 {
		sayf(out, "%s", quote.Preamble())
	}

	sayf(out, "unknown record types: %d", sumCounts(rep.UnknownTypes))
	printCounts(out, rep.UnknownTypes, func(key string) string { return quoteLine(quote, key, typeChars) })
}

// printCounts lists a count map in key order, one entry per line, with each
// key shown as show returns it.
func printCounts(out io.Writer, counts map[string]int, show func(string) string) {
	for _, key := range slices.Sorted(maps.Keys(counts)) {
		sayf(out, "  %s: %d", show(key), counts[key])
	}
}

func sumCounts(counts map[string]int) int {
	total := 0
	for _, n := range counts {
		total += n
	}

	return total
}

// diskSize sums the sizes of the files that match returns for home, as text.
func diskSize(home string, match func(home string) (int64, error)) string {
	size, err := match(home)
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}

	return humanBytes(size)
}

// indexFiles sums the index files of this binary's version stamp, the shared
// one and the isolated ones, with their -wal and -shm.
func indexFiles(home string) (int64, error) {
	entries, err := os.ReadDir(home)
	if err != nil {
		return 0, fmt.Errorf("list home: %w", err)
	}

	var total int64

	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "index.v"+ingest.Stamp()+".") {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			return 0, fmt.Errorf("stat %s: %w", entry.Name(), err)
		}

		total += info.Size()
	}

	return total, nil
}

func archiveFiles(home string) (int64, error) {
	var total int64

	err := filepath.WalkDir(filepath.Join(home, "archive"), func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return err //nolint:wrapcheck // WalkDir adds the path
		}

		total += info.Size()

		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("walk archive: %w", err)
	}

	return total, nil
}

func humanBytes(size int64) string {
	if size < bytesPerUnit {
		return fmt.Sprintf("%d B", size)
	}

	div, exp := int64(bytesPerUnit), 0
	for rest := size / bytesPerUnit; rest >= bytesPerUnit; rest /= bytesPerUnit {
		div *= bytesPerUnit
		exp++
	}

	return fmt.Sprintf("%.1f %ciB", float64(size)/float64(div), sizeUnits[exp])
}
