package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"io"
	"strings"

	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	// titleChars cuts a title in the purge listing, like the list tool.
	titleChars = 300
)

// purge deletes sessions everywhere cluede keeps them. It is a command and
// not an MCP tool on purpose: only a person at a terminal, or a script that
// passes --yes, deletes history.
func (a *app) purge(ctx context.Context, args []string) int {
	var yes bool

	flags := a.flags("purge")
	flags.BoolVar(&yes, "yes", false, "delete without asking; required when stdin is not a terminal")

	ids, code, done := a.parse(flags, args, 1, -1)
	if done {
		return code
	}

	if !yes && !a.env.StdinTerminal {
		return a.fail("purge asks before it deletes, and stdin is not a terminal. Pass --yes to delete without asking.")
	}

	syn, _, err := a.openSyncer()
	if err != nil {
		return a.fail("%v", err)
	}

	defer func() { _ = syn.Close() }()

	plan, err := syn.PurgePreview(ctx, ids)

	code, ok := a.checkPlan(flags, ids, plan, err)
	if !ok {
		return code
	}

	view := a.newView()
	view.begin()
	view.print(plan, "Will delete")

	if !yes && !a.confirm(ctx) {
		sayf(a.env.Stdout, "Nothing was deleted.")

		return exitFail
	}

	return a.deleteSessions(ctx, syn, ids, view)
}

// checkPlan turns a failed or empty preview into an exit code; ok is true
// when the plan has something to delete.
func (a *app) checkPlan(flags *flag.FlagSet, ids []string, plan *ingest.PurgeReport, err error) (int, bool) {
	switch {
	case errors.Is(err, ingest.ErrInvalidSessionID):
		return a.usageError(flags, err), false
	case err != nil:
		return a.fail("purge preview: %v", err), false
	case len(plan.Sessions) == 0 && len(plan.ArchiveFiles) == 0 && len(plan.PendingCheckpoints) == 0:
		return a.fail("no session of %s is in the index or the archive. Run \"cluede list --subagents\" to find ids.",
			strings.Join(ids, ", ")), false
	}

	return exitOK, true
}

// deleteSessions purges ids and prints what was removed.
func (a *app) deleteSessions(ctx context.Context, syn *ingest.Syncer, ids []string, view view) int {
	// An interrupt that arrives while the preview prints or the prompt is
	// answered must not start a delete.
	if ctx.Err() != nil {
		return a.fail("interrupted; nothing was deleted.")
	}

	purged, err := syn.Purge(ctx, ids)
	if purged != nil {
		view.print(purged, "Deleted")
	}

	if err != nil {
		return a.fail("purge: %v\nRun the command again to finish.", err)
	}

	return exitOK
}

// confirm asks on stdout and reads one line from stdin. Anything but y or
// yes, end of input and an interrupt included, means no. The read runs in a
// goroutine because a read from a terminal can't be cancelled: Ctrl-C ends
// the context, and the prompt returns while the read stays blocked until the
// process exits.
func (a *app) confirm(ctx context.Context) bool {
	_, _ = io.WriteString(a.env.Stdout, "Delete these? [y/N] ")

	answers := make(chan string, 1)

	go func() {
		line, err := bufio.NewReader(a.env.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			line = ""
		}

		answers <- line
	}()

	select {
	case <-ctx.Done():
		sayf(a.env.Stdout, "")

		return false
	case line := <-answers:
		if ctx.Err() != nil {
			return false
		}

		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true
		default:
			return false
		}
	}
}

// view prints a purge report. Titles come from transcripts, so they are
// untrusted data: framed like the other tools' output when stdout isn't a
// terminal, and stripped of terminal control characters either way. The
// store's Quoter owns the frame and the cleaning rules.
type view struct {
	out    io.Writer
	framed bool
	quote  *store.Quoter
}

func (a *app) newView() view {
	return view{out: a.env.Stdout, framed: !a.env.StdoutTerminal, quote: store.NewQuoter(a.format())}
}

// title returns text as a quoted value on one line, cut to titleChars. The
// nonce is fresh per run, so a title can't close the frame.
func (vw view) title(text string) string { return quoteLine(vw.quote, text, titleChars) }

// begin writes the lines a framed output starts with, once.
func (vw view) begin() {
	if vw.framed {
		sayf(vw.out, "%s", vw.quote.Preamble())
	}
}

// print writes what a purge covers. verb is "Will delete" for the preview
// and "Deleted" for the result.
func (vw view) print(rep *ingest.PurgeReport, verb string) {
	sayf(vw.out, "%s: %d sessions, %d archive files", verb, len(rep.Sessions), len(rep.ArchiveFiles))

	vw.list("Finishing an earlier purge: these index files still need their log truncated:", rep.PendingCheckpoints)

	for _, sess := range rep.Sessions {
		sayf(vw.out, "  session %s kind=%s events=%d index=%s title=%s", vw.quote.Ident(sess.ID),
			vw.quote.Ident(sess.Kind), sess.Events, vw.quote.Ident(sess.Index), vw.title(sess.Title))
	}

	vw.list("Archive files, relative to the archive directory:", rep.ArchiveFiles)
	vw.list("Index files of other versions, removed whole because this binary can't open them:", rep.OtherIndexFiles)
	vw.list("Not touched: Claude Code's own files. A later sync does not read them again:", rep.SourcePaths)

	if len(rep.SharedCopies) == 0 {
		return
	}

	sayf(vw.out, "Not deleted: other sessions that hold copies of the same records. Purge them too if you want them gone:")

	for _, shared := range rep.SharedCopies {
		sayf(vw.out, "  session %s shares %d record uuids with %s", vw.quote.Ident(shared.Session), shared.UUIDs,
			vw.quote.Ident(shared.Root))
	}
}

func (vw view) list(heading string, items []string) {
	if len(items) == 0 {
		return
	}

	sayf(vw.out, "%s", heading)

	for _, item := range items {
		sayf(vw.out, "  %s", vw.quote.Ident(item))
	}
}
