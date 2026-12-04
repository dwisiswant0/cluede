package cli

import (
	"context"

	"go.dw1.io/cluede/internal/mcpserver" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// mcp serves the session tools over MCP. The server speaks on the process's
// own stdin and stdout, not on the streams in [Env].
//
// Claude Code starts a stdio server in the project's root and sets
// CLAUDE_PROJECT_DIR; the working directory is the fallback for other
// clients.
func (a *app) mcp(ctx context.Context, args []string) int {
	_, code, done := a.parse(a.flags("mcp"), args, 0, 0)
	if done {
		return code
	}

	set, err := a.setup()
	if err != nil {
		return a.fail("%v", err)
	}

	projectDir := a.env.Getenv("CLAUDE_PROJECT_DIR")
	if projectDir == "" {
		projectDir = a.env.Dir
	}

	err = mcpserver.Run(ctx, mcpserver.Options{
		Home: set.home, ProjectsDir: set.projects, Config: set.cfg, ProjectDir: projectDir, Version: a.env.Version,
		Now: nil, Logger: nil,
	})
	if err != nil {
		return a.fail("mcp: %v", err)
	}

	return exitOK
}
