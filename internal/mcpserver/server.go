// Package mcpserver serves cluede's four session tools over MCP on stdio.
//
// The tools answer from the index that internal/ingest builds. The server
// keeps that index fresh with a background sync at startup and a throttled
// sync before tool calls, and opens a store.Reader for each call through
// ingest.ResolveReader, the one place that decides which isolated files a
// caller may see.
package mcpserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp" //nolint:depguard // github.com/modelcontextprotocol/go-sdk is a required dependency; depguard has no allow-list configured and the repo adds no golangci config

	"go.dw1.io/cluede/internal/config" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Options configures a Server.
type Options struct {
	// Home is the cluede home; ProjectsDir is Claude Code's projects
	// directory, which must exist.
	Home, ProjectsDir string
	// Config is the loaded config.json.
	Config config.Config
	// ProjectDir is the caller's working directory, CLAUDE_PROJECT_DIR or
	// the process's own; the current project is the one [ingest.ResolveReader]
	// gives this directory. Empty means the process's working directory.
	ProjectDir string
	// Version is reported to the client as the server's version.
	Version string
	// Now is the clock for the sync throttle; nil means [time.Now].
	Now func() time.Time
	// Logger receives failed syncs and contained panics; nil means
	// [slog.Default].
	Logger *slog.Logger
}

// Server is cluede's MCP server. Create it with [New] and release it with
// [Server.Close].
type Server struct {
	opts   Options
	mcp    *mcp.Server
	syncer *ingest.Syncer
	cancel context.CancelFunc

	// run does one sync; it is the syncer's Sync, replaceable in tests.
	run func(ctx context.Context) (*ingest.Report, error)

	// wg counts the syncs in flight: the background sync and the ones run
	// before tool calls. Close waits for them before it closes the syncer.
	wg sync.WaitGroup

	// mu guards the fields below.
	mu     sync.Mutex
	closed bool
	// last is when a sync last finished, and stale is whether that sync
	// left the index behind the transcripts.
	last  time.Time
	stale bool
}

// New builds the server and starts the background sync. The sync stops when
// ctx ends or the server is closed.
func New(ctx context.Context, opts Options) (*Server, error) {
	srv, err := build(ctx, opts)
	if err != nil {
		return nil, err
	}

	srv.start(ctx)

	return srv, nil
}

// build makes a server that syncs nothing until [Server.start], so tests can
// look at it before any index exists. ctx bounds the query that reads the
// index's history for the instructions.
func build(ctx context.Context, opts Options) (*Server, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}

	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	if opts.ProjectDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("mcpserver: working directory: %w", err)
		}

		opts.ProjectDir = wd
	}

	syncer, err := ingest.New(ingest.Options{
		Home: opts.Home, ProjectsDir: opts.ProjectsDir, Config: opts.Config, Redactor: nil, Now: opts.Now,
	})
	if err != nil {
		return nil, fmt.Errorf("mcpserver: %w", err)
	}

	srv := new(Server)
	srv.opts, srv.syncer = opts, syncer
	srv.cancel = func() {}
	srv.run = func(ctx context.Context) (*ingest.Report, error) {
		// A cutoff recorded in the home applies to every sync, so none is
		// passed here.
		return syncer.Sync(ctx, time.Time{})
	}

	var serverOpts mcp.ServerOptions

	serverOpts.Instructions = instructions(srv.history(ctx))
	srv.mcp = mcp.NewServer(&mcp.Implementation{
		Name: "cluede", Version: cmp.Or(opts.Version, "dev"), Title: "", Description: "", WebsiteURL: "", Icons: nil,
	}, &serverOpts)
	srv.addTools()

	return srv, nil
}

// MCP returns the underlying MCP server, for connecting a transport.
func (s *Server) MCP() *mcp.Server { return s.mcp }

// Close stops the background sync, waits for every sync in flight, and
// releases the syncer. The index is closed only after that, so a sync never
// outlives the files it writes. It is safe to call twice.
func (s *Server) Close() error {
	s.mu.Lock()
	closed := s.closed
	s.closed = true
	s.mu.Unlock()

	if closed {
		return nil
	}

	s.cancel()
	s.wg.Wait()

	err := s.syncer.Close()
	if err != nil {
		return fmt.Errorf("mcpserver: %w", err)
	}

	return nil
}

// start runs the background sync until ctx ends or the server closes.
func (s *Server) start(ctx context.Context) {
	ctx, s.cancel = context.WithCancel(ctx)

	s.wg.Go(func() { s.sync(ctx) })
}

// Run serves MCP on stdin and stdout until ctx ends or the client closes
// stdin, then closes the server. A normal end returns nil.
func Run(ctx context.Context, opts Options) error {
	srv, err := New(ctx, opts)
	if err != nil {
		return err
	}

	err = srv.mcp.Run(ctx, &mcp.StdioTransport{MaxLineLength: 0})
	if ctx.Err() != nil || errors.Is(err, io.EOF) {
		err = nil
	}

	return errors.Join(err, srv.Close())
}

// errBadSpan reports a history query whose answer isn't the three values
// asked for.
var errBadSpan = errors.New("mcpserver: unexpected history result")

// span is how many sessions an index file holds and when they started and
// ended, as fixed-width UTC timestamps, so text order is time order.
type span struct {
	count       int
	first, last string
}

// add folds other into sp.
func (sp *span) add(other span) {
	if other.count == 0 {
		return
	}

	if sp.count == 0 || other.first < sp.first {
		sp.first = other.first
	}

	sp.last = max(sp.last, other.last)
	sp.count += other.count
}

// spanOf measures the main sessions of table, "sessions" or "iso.sessions".
func spanOf(ctx context.Context, rdr *store.Reader, table string) (span, error) {
	var result span

	res, err := rdr.Query(ctx, "SELECT count(*), min(started_at), max(ended_at) FROM "+table+" WHERE kind = 'main'")
	if err != nil {
		return result, fmt.Errorf("mcpserver: %w", err)
	}

	if len(res.Rows) != 1 || len(res.Rows[0]) != 3 {
		return result, errBadSpan
	}

	row := res.Rows[0]

	result.count, err = strconv.Atoi(row[0].Text)
	if err != nil {
		return result, errBadSpan
	}

	result.first, result.last = row[1].Text, row[2].Text

	return result, nil
}

// history says how much the index holds, for the server instructions: the
// number of sessions and the dates they span, in the shared index and, inside
// an isolated project, that project's index. It is empty when there is no
// index to read yet, so a first run has no sentence and nothing to get wrong.
func (s *Server) history(ctx context.Context) string {
	rdr, err := s.openReader()
	if err != nil {
		return ""
	}

	defer func() { _ = rdr.Close() }()

	tables := []string{"sessions"}
	// An isolated project's file doesn't exist until something of it has
	// been indexed, and then there is no iso schema to query.
	if rdr.Isolated() {
		tables = append(tables, "iso.sessions")
	}

	var total span

	for _, table := range tables {
		sp, err := spanOf(ctx, rdr, table)
		if err != nil {
			return ""
		}

		total.add(sp)
	}

	const dateChars = len("2006-01-02")
	if total.count == 0 || len(total.first) < dateChars || len(total.last) < dateChars {
		return ""
	}

	plural := "s"
	if total.count == 1 {
		plural = ""
	}

	return fmt.Sprintf("History covers %d session%s from %s to %s.",
		total.count, plural, total.first[:dateChars], total.last[:dateChars])
}
