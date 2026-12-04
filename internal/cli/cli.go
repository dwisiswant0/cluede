// Package cli implements the cluede command line: one entry point, [Run],
// that cmd/cluede wires to the process and tests drive in memory.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"go.dw1.io/cluede/internal/redact" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Exit codes.
const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
)

// Env is everything [Run] takes from the process, so a test can supply its
// own.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// Dir is the working directory; its project is the current project of
	// list, search, read and sql.
	Dir string
	// Getenv reads CLUEDE_HOME and CLAUDE_CONFIG_DIR, and CLAUDE_PROJECT_DIR
	// for mcp. When the first two are unset, the defaults come from the
	// process environment, see package config.
	Getenv func(string) string
	// StdinTerminal and StdoutTerminal say whether the streams are a
	// terminal. A terminal stdout gets plain text; any other stdout gets the
	// untrusted-data frame, because a pipe is how an agent reads the output.
	StdinTerminal, StdoutTerminal bool
	// Redactor is shared by syncs; nil builds one, which is slow.
	Redactor *redact.Redactor
	// Version is reported to MCP clients.
	Version string
}

// app is one invocation of [Run].
type app struct {
	env Env
}

// command is one subcommand. The table in commands is the source of both the
// dispatch and the usage text.
type command struct {
	name     string
	synopsis string
	summary  string
	run      func(ctx context.Context, args []string) int
}

func (a *app) commands() []command {
	return []command{
		{"sync", "sync [--before TIME]", "Archive new transcripts and bring the index up to date.", a.sync},
		{
			"reindex", "reindex [--before TIME]",
			"Rebuild the index from the archive. Run it after the isolation list changes.", a.reindex,
		},
		{
			"list", "list [--project P] [--since T] [--until T] [--parent ID] [--subagents] [--limit N] [--json]",
			"List sessions, newest first.", a.list,
		},
		{
			"search", "search [--project P] [--session ID] [--since T] [--until T] [--kinds K,K] [--subagents=false] " +
				"[--limit N] [--json] QUERY",
			"Full-text search (FTS5 syntax), best match first.", a.search,
		},
		{
			"read", "read [--uuid U | --around SEQ | --from SEQ [--from-part N] [--to SEQ]] " +
				"[--rows-before N] [--rows-after N] [--max-chars N] [--json] SESSION",
			"Read the events of one session in order.", a.read,
		},
		{"sql", "sql [--json] QUERY", "Run one read-only SQL statement over the index.", a.sql},
		{"purge", "purge [--yes] SESSION...", "Delete sessions from the archive and the index. Asks first.", a.purge},
		{"mcp", "mcp", "Serve the session tools over MCP on stdin and stdout.", a.mcp},
		{"hook", "hook", "Answer a Claude Code hook event read from stdin.", a.hook},
	}
}

// Run executes one cluede command line (args without the program name) and
// returns its exit code: 0 on success, 1 on failure, 2 on a usage error.
func Run(ctx context.Context, args []string, env Env) int {
	out := &trackedWriter{w: env.Stdout, err: nil}
	env.Stdout = out

	code := (&app{env: env}).dispatch(ctx, args)
	if code == exitOK && out.err != nil {
		sayf(env.Stderr, "cluede: write output: %v", out.err)

		return exitFail
	}

	return code
}

func (a *app) dispatch(ctx context.Context, args []string) int {
	if len(args) == 0 {
		sayf(a.env.Stderr, "%s", a.usage())

		return exitUsage
	}

	name, rest := args[0], args[1:]
	if name == "help" || name == "-h" || name == "-help" || name == "--help" {
		sayf(a.env.Stdout, "%s", a.usage())

		return exitOK
	}

	for _, cmd := range a.commands() {
		if cmd.name == name {
			return cmd.run(ctx, rest)
		}
	}

	sayf(a.env.Stderr, "cluede: unknown command %q\nRun \"cluede help\" for the list of commands.", name)

	return exitUsage
}

func (a *app) usage() string {
	var text strings.Builder

	text.WriteString("cluede keeps a searchable archive of Claude Code session history.\n\n")
	text.WriteString("Usage: cluede COMMAND [FLAGS] [ARGUMENTS]\n\nCommands:\n")

	for _, cmd := range a.commands() {
		fmt.Fprintf(&text, "  %s\n        %s\n", cmd.synopsis, cmd.summary)
	}

	text.WriteString(`
Flags go before positional arguments: cluede search --limit 5 "some query".
Run "cluede COMMAND -h" for the flags of one command.

list, search, read and sql answer for the project of the working directory;
--project "*" on list and search covers every project. Times are RFC 3339 or
YYYY-MM-DD. They first sync for up to 2 seconds so results are fresh.

Output on a terminal is plain text. Output to a pipe or file wraps all
transcript text in an untrusted-data frame, because an agent reads it. --json
gives the same frame as JSON.

Environment: CLUEDE_HOME (default ${XDG_DATA_HOME:-~/.local/share}/cluede) and
CLAUDE_CONFIG_DIR (default ~/.claude) locate the index and Claude Code's
transcripts.
Exit status: 0 success, 1 failure, 2 usage error.
`)

	return text.String()
}

// flags returns a FlagSet for a subcommand that reports errors to stderr
// with the command's synopsis.
func (a *app) flags(name string) *flag.FlagSet {
	flags := flag.NewFlagSet("cluede "+name, flag.ContinueOnError)
	flags.SetOutput(a.env.Stderr)
	flags.Usage = func() {
		for _, cmd := range a.commands() {
			if cmd.name == name {
				sayf(a.env.Stderr, "Usage: cluede %s\n\n%s\n\nFlags:", cmd.synopsis, cmd.summary)
			}
		}

		flags.PrintDefaults()
	}

	return flags
}

// parse parses args. When it returns done, the command is over and code is
// its exit code: -h exits 0 and a bad flag exits 2. The command takes minArgs
// to maxArgs positional arguments; maxArgs < 0 means any number.
func (a *app) parse(
	flags *flag.FlagSet, args []string, minArgs, maxArgs int,
) ([]string, int, bool) {
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return nil, exitOK, true
	}

	if err != nil {
		return nil, exitUsage, true
	}

	positional := flags.Args()
	if len(positional) < minArgs || maxArgs >= 0 && len(positional) > maxArgs {
		sayf(a.env.Stderr, "%s: wrong number of arguments (flags go before arguments)", flags.Name())
		flags.Usage()

		return nil, exitUsage, true
	}

	return positional, exitOK, false
}

// fail prints err to stderr and returns the failure exit code.
func (a *app) fail(format string, args ...any) int {
	sayf(a.env.Stderr, "cluede: "+format, args...)

	return exitFail
}

// sayf writes one formatted line, adding the newline when format has none. A
// failed write to stdout is caught by [trackedWriter]; one to stderr has
// nowhere to go.
func sayf(out io.Writer, format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}

	_, _ = io.WriteString(out, line)
}

// trackedWriter remembers the first write error, so a command that printed
// into a closed pipe doesn't exit 0.
type trackedWriter struct {
	w   io.Writer
	err error
}

func (t *trackedWriter) Write(data []byte) (int, error) {
	n, err := t.w.Write(data)
	if err != nil && t.err == nil {
		t.err = err
	}

	return n, err //nolint:wrapcheck // a transparent writer must return the underlying error unchanged
}

// quoteLine returns text as one quoted value on one line, cut to limit
// characters. Text from a transcript, such as a title or a record type, is
// untrusted: a line break in it could forge lines of the output around it.
func quoteLine(quote *store.Quoter, text string, limit int) string {
	text = lineBreaks.Replace(text)
	if runes := []rune(text); len(runes) > limit {
		text = string(runes[:limit]) + "…"
	}

	return quote.Text(text)
}

// lineBreaks turns every character that can start a new line into a space.
var lineBreaks = strings.NewReplacer( //nolint:gochecknoglobals // a read-only table
	"\n", " ", "\r", " ", "\t", " ", "\u2028", " ", "\u2029", " ")

// format is how text output prints: plain for a terminal, framed for
// anything else, because an agent that runs cluede through a shell reads a
// pipe.
func (a *app) format() store.Format {
	if a.env.StdoutTerminal {
		return store.Plain
	}

	return store.Framed
}
