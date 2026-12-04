package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp" //nolint:depguard // github.com/modelcontextprotocol/go-sdk is a required dependency; depguard has no allow-list configured and the repo adds no golangci config

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Tool names, as the agent sees them.
const (
	toolList   = "sessions_list"
	toolSearch = "sessions_search"
	toolRead   = "sessions_read"
	toolQuery  = "sessions_query"
)

// alwaysLoadKey is the _meta key that keeps Claude Code's tool search from
// hiding a tool. sessions_search carries it so the agent finds it without a
// lookup.
const alwaysLoadKey = "anthropic/alwaysLoad"

// eventKinds are the values of events.kind, for the input schema.
func eventKinds() []string { return store.EventKinds() }

// errInternal is what the agent sees when a handler panicked. The panic value
// stays out of it: it can quote stored text.
var errInternal = errors.New("internal error; the server logged it")

// The input structs hold the arguments of each tool. Their schemas are in
// schema.go.

//nolint:tagliatelle // parameter names are snake_case by the tool API
type listInput struct {
	Project          string `json:"project"`
	Since            string `json:"since"`
	Until            string `json:"until"`
	Parent           string `json:"parent"`
	IncludeSubagents bool   `json:"include_subagents"`
	Limit            int    `json:"limit"`
}

//nolint:tagliatelle // parameter names are snake_case by the tool API
type searchInput struct {
	Query   string   `json:"query"`
	Project string   `json:"project"`
	Session string   `json:"session"`
	Since   string   `json:"since"`
	Until   string   `json:"until"`
	Kinds   []string `json:"kinds"`
	// IncludeSubagents defaults to true, so absent must differ from false.
	IncludeSubagents *bool `json:"include_subagents"`
	Limit            int   `json:"limit"`
}

//nolint:tagliatelle // parameter names are snake_case by the tool API
type readInput struct {
	Session   string `json:"session"`
	UUID      string `json:"uuid"`
	AroundSeq *int   `json:"around_seq"`
	FromSeq   *int   `json:"from_seq"`
	FromPart  int    `json:"from_part"`
	ToSeq     *int   `json:"to_seq"`
	Before    *int   `json:"before"`
	After     *int   `json:"after"`
	MaxChars  int    `json:"max_chars"`
}

type queryInput struct {
	SQL string `json:"sql"`
}

// renderer is a store result that can render itself as a response.
type renderer interface {
	Render(format store.Format, meta store.Meta) string
}

// addTools registers the four tools.
func (s *Server) addTools() {
	addTool(s, newTool(toolList, listDescription(), listSchema()),
		func(ctx context.Context, rdr *store.Reader, args listInput) (*store.ListResult, error) {
			return rdr.List(ctx, store.ListParams{
				Project: args.Project, Since: args.Since, Until: args.Until, Parent: args.Parent,
				IncludeSubagents: args.IncludeSubagents, Limit: args.Limit,
			})
		})

	search := newTool(toolSearch, searchDescription(), searchSchema())
	search.Meta = mcp.Meta{alwaysLoadKey: true}

	addTool(s, search, func(ctx context.Context, rdr *store.Reader, args searchInput) (*store.SearchResult, error) {
		params := store.SearchParams{
			Query: args.Query, Project: args.Project, Session: args.Session, Since: args.Since, Until: args.Until,
			Kinds: args.Kinds, ExcludeSubagents: args.IncludeSubagents != nil && !*args.IncludeSubagents,
			Limit: args.Limit,
		}

		err := params.Validate()
		if err != nil {
			return nil, err //nolint:wrapcheck // rendered to the agent as it is
		}

		return rdr.Search(ctx, params)
	})

	addTool(s, newTool(toolRead, readDescription(), readSchema()),
		func(ctx context.Context, rdr *store.Reader, args readInput) (*store.ReadResult, error) {
			params := store.ReadParams{
				Session: args.Session, UUID: args.UUID, AroundSeq: args.AroundSeq, FromSeq: args.FromSeq,
				FromPart: args.FromPart, ToSeq: args.ToSeq, Before: args.Before, After: args.After,
				MaxChars: args.MaxChars,
			}

			err := params.Validate()
			if err != nil {
				return nil, err //nolint:wrapcheck // rendered to the agent as it is
			}

			return rdr.Read(ctx, params)
		})

	addTool(s, newTool(toolQuery, queryDescription(), querySchema()),
		func(ctx context.Context, rdr *store.Reader, args queryInput) (*store.QueryResult, error) {
			return rdr.Query(ctx, args.SQL)
		})
}

// newTool describes a read-only tool that touches nothing outside the index.
func newTool(name, description string, inputSchema map[string]any) *mcp.Tool {
	var tool mcp.Tool

	tool.Name = name
	tool.Description = description
	tool.InputSchema = inputSchema
	tool.Annotations = &mcp.ToolAnnotations{
		DestructiveHint: nil, IdempotentHint: false, OpenWorldHint: new(false), ReadOnlyHint: true, Title: "",
	}

	return &tool
}

// addTool registers tool with a handler that runs act on a fresh reader.
// The tools return explicit text content only: no output schema and no
// structured content, so the client sees exactly the framed response.
func addTool[In any, Out renderer](
	srv *Server, tool *mcp.Tool, act func(context.Context, *store.Reader, In) (Out, error),
) {
	handler := func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, any, error) {
		render := func(rdr *store.Reader, meta store.Meta) (string, error) {
			out, err := act(ctx, rdr, args)
			if err != nil {
				return "", err
			}

			return out.Render(store.Framed, meta), nil
		}

		return srv.call(ctx, tool.Name, render), nil, nil
	}

	mcp.AddTool(srv.mcp, tool, handler)
}

// call runs one tool call. Every failure becomes an error result, so no call
// can end the server, and a panic in a tool is contained here.
func (s *Server) call(
	ctx context.Context, tool string, render func(*store.Reader, store.Meta) (string, error),
) *mcp.CallToolResult {
	var res *mcp.CallToolResult

	func() {
		defer func() {
			if rec := recover(); rec != nil {
				// The panic value can quote stored text, so log its type and
				// the stack only.
				s.opts.Logger.Error("cluede: tool panicked", "tool", tool, "type", fmt.Sprintf("%T", rec),
					"stack", string(debug.Stack()))

				res = errorResult(tool, errInternal, store.Meta{SyncedAt: time.Time{}, Stale: false})
			}
		}()

		res = s.serve(ctx, tool, render)
	}()

	return res
}

// serve refreshes the index when it is due, opens a reader, runs the tool and
// renders the result.
func (s *Server) serve(
	ctx context.Context, tool string, render func(*store.Reader, store.Meta) (string, error),
) *mcp.CallToolResult {
	meta := store.Meta{SyncedAt: time.Time{}, Stale: s.refresh(ctx)}

	rdr, err := s.openReader()

	switch {
	case errors.Is(err, ingest.ErrNoIndex):
		return textResult(noIndexMessage, true)
	case errors.Is(err, ingest.ErrIsolationChanged):
		return textResult(isolationChangedMessage, true)
	case err != nil:
		return errorResult(tool, err, meta)
	}

	defer func() { _ = rdr.Close() }()

	meta.SyncedAt = ingest.SyncedAt(rdr)

	out, err := render(rdr, meta)
	if err != nil {
		return errorResult(tool, err, meta)
	}

	return textResult(out, false)
}

// openReader opens a reader for the current project. ResolveReader decides which index files the project may see and
// which project is current; nothing here opens a file directly. A reader per
// call costs about a millisecond on a 100 000-event index (see
// BenchmarkOpenReader), so no reader outlives its call, and a reindex or a
// new isolated file is seen by the next call without any bookkeeping.
func (s *Server) openReader() (*store.Reader, error) {
	paths, err := ingest.ResolveReader(s.opts.Home, s.opts.Config, s.opts.ProjectDir)
	if err != nil {
		return nil, fmt.Errorf("mcpserver: %w", err)
	}

	rdr, err := store.OpenReader(paths.Shared, paths.Isolated, paths.Project)
	if err != nil {
		return nil, fmt.Errorf("mcpserver: %w", err)
	}

	return rdr, nil
}

// errorResult renders err as a framed error result: error text can quote
// stored data, so store.RenderError frames it.
func errorResult(tool string, err error, meta store.Meta) *mcp.CallToolResult {
	return textResult(store.RenderError(store.Framed, tool, err, meta), true)
}

func textResult(text string, isError bool) *mcp.CallToolResult {
	var res mcp.CallToolResult

	res.Content = []mcp.Content{&mcp.TextContent{Text: text, Meta: nil, Annotations: nil}}
	res.IsError = isError

	return &res
}
