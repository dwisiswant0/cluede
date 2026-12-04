package mcpserver_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/config"    //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/ingest"    //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/mcpserver" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// TestSyncThrottle checks that a tool call syncs only when the last sync
// finished more than 15 s ago.
func TestSyncThrottle(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	cli := env.start(cwdPub)

	narwhal := jsonl{sid: sidNew, cwd: cwdPub}
	env.write(sidNew, narwhal.prompt("44444444-0000-4000-8000-000000000001", "narwhal sighting"))

	hits := func(want int) bool {
		t.Helper()

		return strings.Contains(cli.ok(toolSearch, args{argQuery: "narwhal"}), fmt.Sprintf("hits: %d ", want))
	}

	if hits(1) {
		t.Fatal("a call right after the startup sync should not sync again")
	}

	env.clk.advance(15 * time.Second)

	if hits(1) {
		t.Error("a call exactly 15 s after the last sync should not sync yet")
	}

	env.clk.advance(time.Second)

	if !hits(1) {
		t.Error("a call more than 15 s after the last sync should sync first")
	}

	// That sync finished at the new time, so the interval starts over. The
	// second session is on disk but not indexed, so the count stays at one.
	later := jsonl{sid: sidNew2, cwd: cwdPub}
	env.write(sidNew2, later.prompt("55555555-0000-4000-8000-000000000001", "narwhal again"))
	env.clk.advance(14 * time.Second)

	if !hits(1) {
		t.Error("the interval should restart after a sync")
	}
}

// TestCloseJoinsBackgroundSync checks that Close cancels the background sync
// and returns only once it has ended, so the index outlives the sync.
func TestCloseJoinsBackgroundSync(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	started := make(chan struct{})

	var finished atomic.Bool

	srv, err := mcpserver.NewWithSync(t.Context(), env.options(cwdPub),
		func(ctx context.Context) (*ingest.Report, error) {
			close(started)
			<-ctx.Done() // a sync that stops when told to, but not at once
			time.Sleep(50 * time.Millisecond)
			finished.Store(true)

			return new(ingest.Report), nil
		})
	if err != nil {
		t.Fatal(err)
	}

	<-started

	err = srv.Close()
	if err != nil {
		t.Fatal(err)
	}

	if !finished.Load() {
		t.Error("Close returned before the background sync ended")
	}

	err = srv.Close()
	if err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// TestCloseReleasesSyncLock checks that, after Close, the sync lock is free
// and no goroutine is left behind.
//
//nolint:paralleltest // it counts goroutines, so no other test may run beside it
func TestCloseReleasesSyncLock(t *testing.T) {
	env := newEnv(t)
	env.fixture()

	before := runtime.NumGoroutine()

	srv, err := mcpserver.New(t.Context(), env.options(cwdPub))
	if err != nil {
		t.Fatal(err)
	}

	err = srv.Close()
	if err != nil {
		t.Fatal(err)
	}

	rep, err := env.syncer().Sync(t.Context(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	if rep.Stale {
		t.Error("the sync lock is still held after Close")
	}

	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// +1 for the syncer the test opened just above.
	if after := runtime.NumGoroutine(); after > before+1 {
		t.Errorf("goroutines: %d before New, %d after Close", before, after)
	}
}

// TestSyncOutcomes checks what a sync that lost the lock, ran out of time or
// finished means for the response and for the next call.
func TestSyncOutcomes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		report func(*ingest.Report)
		stale  bool
		// syncs is how many syncs run: the startup sync, then one for each
		// of the two calls that finds the last sync not finished.
		syncs int32
	}{
		{"complete", func(rep *ingest.Report) { rep.Complete = true }, false, 1},
		{"deadline", func(*ingest.Report) {}, true, 1},
		{"lock lost", func(rep *ingest.Report) { rep.Stale = true }, true, 3},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			env := newEnv(t)
			env.fixture()
			env.sync()

			var calls atomic.Int32

			srv, err := mcpserver.NewWithSync(t.Context(), env.options(cwdPub),
				func(context.Context) (*ingest.Report, error) {
					calls.Add(1)

					rep := new(ingest.Report)
					tcase.report(rep)

					return rep, nil
				})
			if err != nil {
				t.Fatal(err)
			}

			srv.Wait()

			cli := connect(t, srv)
			want := fmt.Sprintf("stale: %t", tcase.stale)

			has(t, cli.ok(toolList, nil), want)
			has(t, cli.ok(toolList, nil), want)

			if got := calls.Load(); got != tcase.syncs {
				t.Errorf("%d syncs, want %d", got, tcase.syncs)
			}
		})
	}
}

// TestNoIndex checks the answer while no index exists: a tool result that
// says the index is being built, with no frame, since it quotes nothing.
func TestNoIndex(t *testing.T) {
	t.Parallel()

	env := newEnv(t)

	srv, err := mcpserver.NewWithoutSync(t.Context(), env.options(cwdPub))
	if err != nil {
		t.Fatal(err)
	}

	// A closed server runs no sync, so nothing builds the index.
	err = srv.Close()
	if err != nil {
		t.Fatal(err)
	}

	cli := connect(t, srv)

	for tool, arguments := range map[string]args{
		toolList: nil, toolSearch: {argQuery: "x"}, toolRead: {argSession: sidPub}, toolQuery: {argSQL: sqlOne},
	} {
		out, isErr := cli.call(tool, arguments)
		if !isErr {
			t.Errorf("%s: want an error result:\n%s", tool, out)
		}

		has(t, out, "still being built", "cluede sync")
	}
}

// TestIsolationChanged checks the answer when the isolation list changed
// after the index was built.
func TestIsolationChanged(t *testing.T) {
	t.Parallel()

	env := newEnv(t, cwdIso)
	env.fixture()
	env.sync()

	env.cfg = config.Config{Isolate: nil}

	opts := env.options(cwdPub)
	opts.Logger = slog.New(slog.DiscardHandler) // the server's own sync fails the same way, and logs it

	srv, err := mcpserver.NewWithoutSync(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}

	cli := connect(t, srv)

	for tool, arguments := range map[string]args{
		toolList: nil, toolSearch: {argQuery: wordZebra}, toolRead: {argSession: sidPub}, toolQuery: {argSQL: sqlOne},
	} {
		out, isErr := cli.call(tool, arguments)
		if !isErr {
			t.Errorf("%s: want an error result:\n%s", tool, out)
		}

		has(t, out, "cluede reindex")
		lacks(t, out, "Zebra migration")
	}
}

// syncBuffer is a log destination that tests can read while the server
// writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(data) //nolint:wrapcheck // a bytes.Buffer never fails; the error is passed through unchanged
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// captureLogs returns a logger for [mcpserver.Options] and the buffer it
// writes to. Tests pass it to the server rather than replacing the default
// logger, which parallel tests share.
func captureLogs() (*syncBuffer, *slog.Logger) {
	buf := new(syncBuffer)

	return buf, slog.New(slog.NewTextHandler(buf, nil))
}
