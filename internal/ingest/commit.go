package ingest

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"go.dw1.io/cluede/internal/redact"     //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"      //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// commit routes a batch to its compartment and writes it in one transaction:
// events, session row, cwds and the file's tailing state together, so a crash
// leaves the state matching the rows.
func (r *run) commit(strm *stream, bat *batch) (outcome, error) {
	loc := strm.loc

	// A batch with no lines only refreshes a placed source file's state.
	if bat.lines == 0 && (strm.src == nil || !loc.placed) {
		return outcomeDone, nil
	}

	meta := strm.parser.Meta()

	moved, err := r.routeBatch(strm, bat, meta)
	if err != nil {
		return outcomeDone, err
	}

	if moved {
		return outcomeMoved, nil
	}

	wtr, err := r.writer(loc.comp)
	if err != nil {
		return outcomeDone, err
	}

	events, err := r.buildEvents(strm, bat)
	if err != nil {
		return outcomeDone, err
	}

	sess, upsert, err := r.buildSession(strm, meta, len(bat.events) > 0)
	if err != nil {
		return outcomeDone, err
	}

	err = wtr.Update(func() error { return r.write(strm, wtr, events, sess, upsert, meta, bat.eof) })
	if err != nil {
		return outcomeDone, fmt.Errorf("ingest: commit %s: %w", strm.inp.rel, err)
	}

	loc.placed = true

	r.truncateAfterReplace(wtr)

	return outcomeDone, nil
}

// truncateAfterReplace truncates the log of a file in which a commit replaced
// stored results, which left their old text in it.
func (r *run) truncateAfterReplace(wtr *store.Writer) {
	if r.replaced == 0 {
		return
	}

	r.replaced = 0

	err := finishCheckpoint(r.ctx, wtr)
	if err != nil {
		r.errs = append(r.errs, err)
	}
}

// routeBatch folds the batch's cwds into the root's and routes it. It
// reports true when the root was moved to another compartment.
func (r *run) routeBatch(strm *stream, bat *batch, meta transcript.SessionMeta) (bool, error) {
	if bat.lines == 0 {
		return false, nil
	}

	strm.loc.noteCwds(meta.CWDFirstSeen)

	return r.route(strm)
}

// route picks the compartment for the root now that the batch's cwds are
// known. It reports true after moving a placed root whose compartment
// changed; a stream pinned by a move in progress never re-routes.
func (r *run) route(strm *stream) (bool, error) {
	if strm.pinned {
		return false, nil
	}

	loc := strm.loc

	comp, key := r.compartmentFor(loc.cwds)

	// Recorded keys are saved before the rows that depend on them.
	err := r.keys.save()
	if err != nil {
		return false, err
	}

	switch {
	case loc.placed && comp == "" && loc.comp != "":
		// An isolated root stays isolated while syncing, whatever the
		// filesystem says now.
		return false, nil
	case loc.placed && comp != loc.comp:
		return true, r.moveRoot(loc, comp, key)
	case loc.placed:
		// The root was found in its file by an earlier run, which left
		// only the compartment; the key that names it comes from the cwds.
		loc.key = key
	default:
		loc.comp, loc.key = comp, key
	}

	return false, nil
}

func (r *run) write(
	strm *stream, wtr *store.Writer, events []store.Event, sess store.Session, upsert bool, meta transcript.SessionMeta,
	caughtUp bool,
) error {
	added, err := wtr.InsertEvents(events)
	if err != nil {
		return err //nolint:wrapcheck // commit adds the file
	}

	r.rep.EventsNew += added

	replaced, err := r.replaceEarlierResults(wtr, events)
	if err != nil {
		return err
	}

	r.replaced += replaced

	if upsert {
		err = wtr.UpsertSession(sess)
		if err != nil {
			return err //nolint:wrapcheck // commit adds the file
		}
	}

	if len(meta.CWDFirstSeen) > 0 {
		err = wtr.AddCwds(strm.inp.root, meta.CWDFirstSeen)
		if err != nil {
			return err //nolint:wrapcheck // commit adds the file
		}
	}

	if strm.src == nil {
		return nil
	}

	return wtr.SetFile(fileState(strm, caughtUp)) //nolint:wrapcheck // commit adds the file
}

// replaceEarlierResults handles results that were indexed before their call.
// A result whose call wasn't known gets content rules only, and when the call
// turns up later (it was in a file indexed after the result's) and would have
// had the whole result replaced, the stored result is replaced now. The index
// then holds the same text whatever order the files were read in.
func (r *run) replaceEarlierResults(wtr *store.Writer, events []store.Event) (int, error) {
	total := 0

	for idx := range events {
		event := &events[idx]
		if event.Kind != string(transcript.KindToolCall) || event.ToolResultRule == "" || event.ToolUseID == "" {
			continue
		}

		var ctx redact.Context

		ctx.Kind, ctx.ResultRule = redact.KindToolResult, event.ToolResultRule
		marker, _ := r.s.red.Redact("", ctx)

		replaced, err := wtr.ReplaceToolResults(event.ToolUseID, marker)
		if err != nil {
			return 0, err //nolint:wrapcheck // commit adds the file
		}

		total += replaced
	}

	if total > 0 {
		// The old text is in the log until it is truncated; see commit.
		err := wtr.SetMeta(metaCheckpointPending, "1")
		if err != nil {
			return 0, err //nolint:wrapcheck // commit adds the file
		}
	}

	return total, nil
}

// fileState is the tailing state after the lines consumed so far. Size is
// recorded only once the stream has no unread complete line left (caughtUp);
// see [run.resume].
func fileState(strm *stream, caughtUp bool) store.FileState {
	var state store.FileState

	state.Path = strm.src.rel
	state.RootID = strm.inp.root
	state.Gen = strm.src.gen
	state.Offset = strm.settledPos()
	state.MTime = strm.src.mtime
	state.HeadSHA, state.TailSHA = strm.fprint.heads()
	state.Past = strm.past

	if caughtUp {
		state.Size = strm.src.size
	}

	return state
}

// redactJob is one string to redact: an event's text, or the path or command
// of a tool_call.
type redactJob struct {
	active bool
	text   string
	ctx    redact.Context
	out    string
	stats  redact.Stats
}

const jobsPerEvent = 3 // text, path, command

// buildEvents redacts and chunks a batch. Redaction runs on the whole text of
// each event before it is split into parts, so a secret can't straddle two
// parts; the parts are then what the index and its full-text index hold.
//
// The strings in the events and sessions tables pass through here or
// buildSession: the event text, and the path and command kept on tool_call
// rows. session_cwds is the exception. It keeps each cwd as written, because
// routing a root to a compartment compares real paths, and agent SQL can't
// read it (the reader's authorizer denies it). $CLUEDE_HOME/project-keys.json
// holds raw cwds for the same reason.
func (r *run) buildEvents(strm *stream, bat *batch) ([]store.Event, error) {
	jobs := make([]redactJob, jobsPerEvent*len(bat.events))
	uses := make([]toolCtx, len(bat.events))

	for idx := range bat.events {
		event := &bat.events[idx]
		use := r.eventContext(strm, event)
		uses[idx] = use

		text := &jobs[jobsPerEvent*idx]
		text.active, text.text = true, event.Text
		text.ctx = redactContext(event, use)

		if event.Kind != transcript.KindToolCall {
			continue
		}

		// The stored path and command are redacted under the call's own
		// context. A sensitive file or a secret-writing command becomes a
		// whole-replacement marker, and a result that arrives in a later
		// increment is looked up by these stored values: redact replaces a
		// tool_result whose stored path or command is such a marker.
		for off, value := range [...]string{event.Path, event.Command} {
			job := &jobs[jobsPerEvent*idx+1+off]
			job.active, job.text, job.ctx = value != "", value, text.ctx
		}
	}

	r.redactAll(jobs)

	events := make([]store.Event, len(bat.events))

	for idx := range bat.events {
		events[idx] = r.storeEvent(strm, &bat.events[idx], jobs[jobsPerEvent*idx:jobsPerEvent*(idx+1)], uses[idx])
	}

	return events, strm.err
}

// eventContext finds the call a tool_result answers.
func (r *run) eventContext(strm *stream, event *transcript.Event) toolCtx {
	switch event.Kind {
	case transcript.KindToolCall:
		if use, known := strm.tools[event.ToolUseID]; known {
			return use
		}

		return r.callContext(event)
	case transcript.KindToolResult:
		use, _ := r.toolUse(strm, event.ToolUseID)
		if use.tool == "" {
			use.tool = event.Tool
		}

		return use
	case transcript.KindPrompt, transcript.KindReply, transcript.KindThinking,
		transcript.KindCompactSummary, transcript.KindCompaction:
	}

	return toolCtx{tool: event.Tool, path: "", command: "", rule: ""}
}

// callContext is the context of a tool_call as written, with the verdict on
// its result.
func (r *run) callContext(event *transcript.Event) toolCtx {
	use := toolCtx{tool: event.Tool, path: event.Path, command: event.Command, rule: ""}

	var ctx redact.Context

	ctx.Tool, ctx.Path, ctx.Command = use.tool, use.path, use.command
	use.rule = r.s.red.ResultRule(ctx)

	return use
}

func redactContext(event *transcript.Event, use toolCtx) redact.Context {
	var ctx redact.Context

	ctx.Kind = redact.Kind(event.Kind)
	ctx.Tool, ctx.Path, ctx.Command = use.tool, use.path, use.command

	if event.Kind == transcript.KindToolResult {
		ctx.ResultRule = use.rule
	}

	return ctx
}

func (r *run) storeEvent(strm *stream, event *transcript.Event, jobs []redactJob, use toolCtx) store.Event {
	var out store.Event

	out.SessionID = strm.inp.session
	out.UUID = event.UUID
	out.Block = event.Block
	out.Parts = chunk(jobs[0].out)
	out.ParentUUID = event.ParentUUID
	out.TS = event.Timestamp
	out.Kind = string(event.Kind)
	out.Tool = event.Tool
	out.ToolUseID = event.ToolUseID
	out.ToolPath = jobs[1].out
	out.ToolCommand = jobs[2].out

	if event.Kind == transcript.KindToolCall {
		out.ToolResultRule = use.rule
	}

	for idx := range jobs {
		for rule, count := range jobs[idx].stats.ByRule {
			r.rep.Redactions[rule] += count
		}
	}

	return out
}

// redactAll runs the jobs on GOMAXPROCS workers. The redactor does about
// 2.5 MB/s per goroutine, so on a backfill it is the bottleneck: parsing and
// the database writes are an order of magnitude faster. Each job writes only
// its own slot, so the results keep the events' order.
func (r *run) redactAll(jobs []redactJob) {
	var next atomic.Int64

	var group sync.WaitGroup

	for range min(runtime.GOMAXPROCS(0), len(jobs)) {
		group.Go(func() {
			for {
				idx := int(next.Add(1)) - 1
				if idx >= len(jobs) {
					return
				}

				if job := &jobs[idx]; job.active {
					job.out, job.stats = r.s.red.Redact(job.text, job.ctx)
				}
			}
		})
	}

	group.Wait()
}

// plain redacts a string that has no tool context: a title, a branch name, a
// path in files_touched.
func (r *run) plain(text string) string {
	if text == "" {
		return ""
	}

	var ctx redact.Context

	out, stats := r.s.red.Redact(text, ctx)
	for rule, count := range stats.ByRule {
		r.rep.Redactions[rule] += count
	}

	return out
}

// buildSession returns the session row for the stream's file. The fields
// follow rules that don't depend on processing order (see [store.Session]):
//   - cwd and project: the cwd with the earliest timestamp seen in this file;
//     the store keeps the earliest over all files;
//   - git_branch: the first one in the file, stamped with the file's earliest
//     timestamp, which is exact while a file's timestamps don't go backwards
//     across the point where it was split into increments;
//   - title and parent: only from main and subagent files, never a set-aside
//     copy, because ai-title records carry no timestamp, so with several files
//     "the last title" would be whichever file was read last;
//   - files_touched and pr_urls: unions.
//
// upsert is false when the file has contributed nothing to the session yet.
func (r *run) buildSession(strm *stream, meta transcript.SessionMeta, hasEvents bool) (store.Session, bool, error) {
	inp := strm.inp

	var sess store.Session

	sess.ID, sess.RootID, sess.Kind = inp.session, inp.root, inp.kind

	r.sessionPlace(&sess, strm.loc, meta)
	r.sessionLabels(&sess, inp, meta)

	if inp.kind == kindSubagent {
		err := r.addSubagentMeta(&sess, inp)
		if err != nil {
			return sess, false, err
		}
	}

	upsert := hasEvents || meta.Title != "" || meta.ParentID != "" || meta.CWD != "" ||
		len(meta.PRURLs) > 0 || len(meta.FilesTouched) > 0

	return sess, upsert, nil
}

// sessionPlace fills where the session started. In an isolated compartment
// the project is the compartment's own project key, whatever cwd the session
// started in, because that is the project a search from inside it scopes to
// by default.
func (r *run) sessionPlace(sess *store.Session, loc *rootLoc, meta transcript.SessionMeta) {
	cwd, cwdAt := earliestCwd(meta)
	sess.Cwd, sess.CwdAt = r.plain(cwd), cwdAt

	switch {
	case loc.comp != "" && loc.key != "":
		sess.Project = r.plain(loc.key)
	case cwd != "":
		sess.Project = r.plain(r.placeOf(cwd).key)
	}

	sess.GitBranch, sess.GitBranchAt = r.plain(meta.GitBranch), meta.StartedAt
}

// sessionLabels fills the title, parent and the lists.
func (r *run) sessionLabels(sess *store.Session, inp *input, meta transcript.SessionMeta) {
	if !inp.setAside {
		sess.Title = r.plain(meta.Title)
	}

	switch {
	case inp.kind == kindSubagent:
		sess.ParentID = inp.root
	case !inp.setAside:
		sess.ParentID = meta.ParentID
	}

	for _, path := range meta.FilesTouched {
		sess.FilesTouched = append(sess.FilesTouched, r.plain(path))
	}

	for _, url := range meta.PRURLs {
		sess.PRURLs = append(sess.PRURLs, r.plain(url))
	}
}

// earliestCwd returns the cwd seen at the earliest time, the smaller cwd on a
// tie. A cwd that came only on records with no valid timestamp has no time.
func earliestCwd(meta transcript.SessionMeta) (string, time.Time) {
	var (
		best   string
		bestAt time.Time
	)

	for cwd, seen := range meta.CWDFirstSeen {
		if best == "" || timeBefore(seen, bestAt) || (seen.Equal(bestAt) && cwd < best) {
			best, bestAt = cwd, seen
		}
	}

	if best == "" {
		return meta.CWD, time.Time{}
	}

	return best, bestAt
}
