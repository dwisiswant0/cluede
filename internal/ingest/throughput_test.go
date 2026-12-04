package ingest_test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	throughputEnv   = "CLUEDE_INGEST_THROUGHPUT"
	throughputBytes = 50 << 20
	throughputFiles = 20
)

// TestThroughput times a backfill of about 50 MB of synthetic transcripts. It
// is a local measurement, not a benchmark: run it with CLUEDE_INGEST_THROUGHPUT=1.
func TestThroughput(t *testing.T) {
	if os.Getenv(throughputEnv) == "" {
		t.Skip("set " + throughputEnv + "=1 to run")
	}

	t.Parallel()

	fix := newFixture(t)
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // synthetic data

	var total int

	for idx := range throughputFiles {
		sid := fmt.Sprintf("%08x-0000-4000-8000-000000000000", idx+1)
		lines := syntheticSession(rng, sid, throughputBytes/throughputFiles)

		fix.write(mainRel(sid), lines...)

		for _, line := range lines {
			total += len(line) + 1
		}
	}

	start := time.Now()
	rep := fix.sync()
	elapsed := time.Since(start)

	t.Logf("%d files, %.1f MB of JSONL, %d events, %d redactions: %v (%.1f MB/s)",
		throughputFiles, float64(total)/(1<<20), rep.EventsNew, sumCounts(rep.Redactions), elapsed.Round(time.Millisecond),
		float64(total)/(1<<20)/elapsed.Seconds())
}

func sumCounts(counts map[string]int) int {
	sum := 0
	for _, n := range counts {
		sum += n
	}

	return sum
}

// syntheticSession builds about size bytes of records: prompts, replies, and
// tool calls whose results are log-like text.
func syntheticSession(rng *rand.Rand, sid string, size int) []string {
	rcd := newRec(sid, cwdPub, branchMain)

	var (
		lines []string
		have  int
	)

	for turn := 0; have < size; turn++ {
		sec := turn * 4
		toolID := fmt.Sprintf("tu%d", turn)

		batch := []string{
			rcd.prompt(fmt.Sprintf("p%d", turn), sec, words(rng, 40)),
			rcd.reply(fmt.Sprintf("a%d", turn), sec+1, words(rng, 120)),
			rcd.call(fmt.Sprintf("c%d", turn), sec+2, toolID, "Bash",
				map[string]any{keyCommand: "go test ./... && " + words(rng, 6)}),
			rcd.result(fmt.Sprintf("r%d", turn), sec+3, toolID, logText(rng, 6+rng.IntN(40))),
		}

		for _, line := range batch {
			have += len(line) + 1
		}

		lines = append(lines, batch...)
	}

	return lines
}

func words(rng *rand.Rand, count int) string {
	vocabulary := strings.Fields(`request handler cache index session token build module config server client error retry
timeout context writer reader buffer channel worker queue deploy commit branch merge review function struct interface`)
	out := make([]string, count)

	for idx := range out {
		out[idx] = vocabulary[rng.IntN(len(vocabulary))]
	}

	return strings.Join(out, " ")
}

func logText(rng *rand.Rand, lines int) string {
	var out strings.Builder

	for line := range lines {
		fmt.Fprintf(&out, "2026-12-01T12:%02d:%02d INFO %s id=%016x took=%dms path=/api/v1/%s\n",
			line%60, rng.IntN(60), words(rng, 3), rng.Uint64(), rng.IntN(900), words(rng, 1))
	}

	return out.String()
}
