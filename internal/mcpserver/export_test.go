package mcpserver

import (
	"context"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// NewWithoutSync builds a server that starts no background sync.
func NewWithoutSync(ctx context.Context, opts Options) (*Server, error) {
	return build(ctx, opts)
}

// NewWithSync builds a server whose syncs, background and before calls, run
// fn in place of the syncer's.
func NewWithSync(
	ctx context.Context, opts Options, syncFn func(context.Context) (*ingest.Report, error),
) (*Server, error) {
	srv, err := build(ctx, opts)
	if err != nil {
		return nil, err
	}

	srv.run = syncFn
	srv.start(ctx)

	return srv, nil
}

// Wait blocks until every sync in flight has finished.
func (s *Server) Wait() { s.wg.Wait() }

// AddPanicTool registers a tool that runs boom after the reader opened, the
// way a bug in a tool would.
func (s *Server) AddPanicTool(boom func()) {
	addTool(s, newTool("sessions_panic", "panics", querySchema()),
		func(context.Context, *store.Reader, queryInput) (*store.QueryResult, error) {
			boom()

			return nil, errInternal
		})
}
