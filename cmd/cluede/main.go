// Command cluede is a searchable, lossless archive of Claude Code session
// history. Run "cluede help" for the commands.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"go.dw1.io/cluede/internal/cli" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func main() {
	os.Exit(run())
}

// run wires the process into [cli.Run]. It returns the exit code so that the
// deferred stop runs before the process exits.
func run() int {
	restrictUmask()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cluede: working directory:", err)

		return 1
	}

	return cli.Run(ctx, os.Args[1:], cli.Env{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Dir: dir, Getenv: os.Getenv,
		StdinTerminal: isTerminal(os.Stdin), StdoutTerminal: isTerminal(os.Stdout), Redactor: nil, Version: version(),
	})
}

// isTerminal reports whether file is a character device other than
// /dev/null, which is what a program started with its streams discarded
// sees.
func isTerminal(file *os.File) bool {
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}

	null, err := os.Stat(os.DevNull)

	return err != nil || !os.SameFile(info, null)
}

// version is the module version `go install ...@version` recorded.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "devel"
	}

	return info.Main.Version
}
