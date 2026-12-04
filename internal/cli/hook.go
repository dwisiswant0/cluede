package cli

import (
	"context"

	"go.dw1.io/cluede/internal/hook" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// hook answers a Claude Code hook event. It does no index work, so it stays
// fast; events other than a compaction print nothing.
func (a *app) hook(_ context.Context, args []string) int {
	_, code, done := a.parse(a.flags("hook"), args, 0, 0)
	if done {
		return code
	}

	err := hook.Run(a.env.Stdin, a.env.Stdout)
	if err != nil {
		return a.fail("hook: %v", err)
	}

	return exitOK
}
