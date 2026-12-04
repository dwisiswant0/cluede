package ingest

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"go.dw1.io/cluede/internal/store"      //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	// fingerprintSize is how much of a file's start, and of the bytes before
	// the offset, is hashed to recognise it later.
	fingerprintSize = 4 << 10
	readerSize      = 256 << 10
	// batchText is how much event text goes into one transaction. About 2 MB
	// keeps a commit short enough to check the deadline between commits and
	// large enough that the per-commit cost (journal, session recompute) is
	// small.
	batchText = 2 << 20
)

// outcome says how consuming a stream ended.
type outcome int

const (
	outcomeDone outcome = iota
	// outcomeMoved means the root changed compartment and was reparsed
	// whole, so the stream's file needs nothing more.
	outcomeMoved
	// outcomeInterrupted means the context ended between commits.
	outcomeInterrupted
)

// fingerprint is the first and the last 4 KiB of what a stream has consumed.
type fingerprint struct {
	head, tail []byte
}

// add appends a consumed line.
func (fprint *fingerprint) add(line []byte) {
	if room := fingerprintSize - len(fprint.head); room > 0 {
		fprint.head = append(fprint.head, line[:min(room, len(line))]...)
	}

	if len(line) >= fingerprintSize {
		fprint.tail = append(fprint.tail[:0], line[len(line)-fingerprintSize:]...)

		return
	}

	fprint.tail = append(fprint.tail, line...)
	if over := len(fprint.tail) - fingerprintSize; over > 0 {
		fprint.tail = fprint.tail[:copy(fprint.tail, fprint.tail[over:])]
	}
}

func (fprint *fingerprint) heads() (string, string) { return digest(fprint.head), digest(fprint.tail) }

func digest(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

// sourceState is what the stream knows about the source file it reads, for
// the tailing bookkeeping. It is nil for an archived generation.
type sourceState struct {
	rel         string
	gen         int
	size, mtime int64
}

// toolCtx is what a tool_result needs to know about its call: the tool name,
// path and command, and the verdict on the result. Within one stream these are
// the call's raw values; from the index they are the stored ones, with
// secrets already replaced.
type toolCtx struct {
	tool, path, command string
	// rule is the whole-text redaction rule the result gets, decided from the
	// raw call. The stored command can be cut short at the first secret in
	// it, so a later sync can't decide this from the stored values.
	rule string
}

// stream reads the lines of one file, or of one archived generation, from a
// byte offset.
type stream struct {
	inp    *input
	loc    *rootLoc
	src    *sourceState
	rdr    *bufio.Reader
	line   []byte
	pos    int64 // offset of the next unread byte
	fprint fingerprint
	parser *transcript.Parser
	tools  map[string]toolCtx
	// pinned means the target compartment was fixed by a move in progress:
	// routing isn't recomputed and the context isn't checked.
	pinned bool
	// err is a store error from a tool lookup made inside the parser.
	err error
	// counted is true once the file has been counted in the report.
	counted bool
	// past and pending are the cutoff's state for this stream; see
	// admitUnderCutoff. past is true once a line dated at or after the
	// cutoff has been read; it is kept with the file's tailing state, so a
	// resumed stream starts with it. pending holds copies of the undated
	// lines read since the last line dated before the cutoff.
	past    bool
	pending [][]byte
	// held is the length of the lines in pending, in bytes.
	held int64
}

// batch is the lines read for one commit.
type batch struct {
	events []transcript.Event
	lines  int
	eof    bool
}

func (r *run) newStream(inp *input, loc *rootLoc, rdr io.Reader, offset int64, pinned bool) *stream {
	strm := &stream{
		inp: inp, loc: loc, src: nil, rdr: bufio.NewReaderSize(rdr, readerSize), line: nil, pos: offset,
		fprint: fingerprint{head: nil, tail: nil}, parser: nil, tools: map[string]toolCtx{}, pinned: pinned,
		err: nil, counted: false, past: false, pending: nil, held: 0,
	}

	var opts transcript.Options

	opts.SessionID = inp.session
	opts.ToolName = func(id string) (string, bool) {
		use, ok := r.toolUse(strm, id)

		return use.tool, ok && use.tool != ""
	}
	opts.ReadPersisted = r.persistedReader(inp)
	strm.parser = transcript.NewParser(opts)

	return strm
}

// toolUse returns the call a tool_result answers: from this stream's own
// calls (raw values), else from the index (already redacted values), which
// holds calls committed in an earlier increment.
func (r *run) toolUse(strm *stream, toolID string) (toolCtx, bool) {
	if use, ok := strm.tools[toolID]; ok {
		return use, true
	}

	if !strm.loc.placed || strm.err != nil {
		return noToolCtx(), false
	}

	wtr, err := r.writer(strm.loc.comp)
	if err == nil {
		var use store.ToolUse

		var found bool

		use, found, err = wtr.LookupToolUse(toolID)
		if err == nil {
			return toolCtx{tool: use.Tool, path: use.Path, command: use.Command, rule: use.ResultRule}, found
		}
	}

	strm.err = fmt.Errorf("ingest: look up tool call: %w", err)

	return noToolCtx(), false
}

func noToolCtx() toolCtx { return toolCtx{tool: "", path: "", command: "", rule: ""} }

// nextLine returns the next complete line, with its '\n', valid until the
// next call. It returns io.EOF at the last '\n': a partial line after it is
// a record Claude Code is still writing, and its offset stays unconsumed.
//
// The reader has no line cap and splits on '\n' only. The largest real line
// is 1.35 MB, which any fixed scanner buffer would choke on, and five real
// lines hold a raw U+2028 or U+2029, which a splitter that honours Unicode
// line terminators would cut in half.
func (strm *stream) nextLine() ([]byte, error) {
	strm.line = strm.line[:0]

	for {
		frag, err := strm.rdr.ReadSlice('\n')

		switch {
		case err == nil:
			if len(strm.line) == 0 {
				return strm.consumed(frag), nil
			}

			strm.line = append(strm.line, frag...)

			return strm.consumed(strm.line), nil
		case errors.Is(err, bufio.ErrBufferFull):
			strm.line = append(strm.line, frag...)
		case errors.Is(err, io.EOF):
			return nil, io.EOF
		default:
			return nil, fmt.Errorf("ingest: read %s: %w", strm.inp.rel, err)
		}
	}
}

// consumed moves the read position past line. The fingerprint, which stands
// for the bytes before the saved offset, is advanced separately by
// [stream.settle], because a line that must be read again isn't part of it.
func (strm *stream) consumed(line []byte) []byte {
	strm.pos += int64(len(line))

	return line
}

// settle makes line part of what the saved offset and fingerprint cover: it
// has been decided, parsed or deliberately skipped, and is never read again.
func (strm *stream) settle(line []byte) { strm.fprint.add(line) }

// settledPos is the offset to save: the read position, less the undated lines
// held back (see [run.admitUnderCutoff]), which the next increment reads again.
func (strm *stream) settledPos() int64 { return strm.pos - strm.held }

// readBatch reads and parses lines until about batchText bytes of event text
// are held, or the input ends.
func (r *run) readBatch(strm *stream) (*batch, error) {
	var (
		bat  batch
		text int
	)

	start := strm.pos

	for text < batchText {
		line, err := strm.nextLine()
		if errors.Is(err, io.EOF) {
			bat.eof = true

			break
		}

		if err != nil {
			return nil, err
		}

		bat.lines++

		if r.cutoff.IsZero() {
			strm.settle(line)
			r.parseLine(strm, &bat, &text, line)

			continue
		}

		r.admitUnderCutoff(strm, &bat, &text, line)
	}

	r.rep.BytesRead += strm.pos - start

	if strm.err != nil {
		return nil, strm.err
	}

	return &bat, nil
}

// parseLine parses one line into the batch.
func (r *run) parseLine(strm *stream, bat *batch, text *int, line []byte) {
	events, err := strm.parser.ParseLine(line)
	if err != nil {
		r.rep.BadLines++

		return
	}

	for _, event := range events {
		if event.UUID == "" {
			r.rep.DroppedEvents++

			continue
		}

		if event.Kind == transcript.KindToolCall {
			strm.tools[event.ToolUseID] = r.callContext(&event)
		}

		bat.events = append(bat.events, event)
		*text += len(event.Text)
		r.rep.EventsByKind[string(event.Kind)]++
	}
}

// cutoffTimestamp is the one field the cutoff test decodes.
type cutoffTimestamp struct {
	Timestamp string `json:"timestamp"`
}

// cutoffOpts matches the parser's tolerance for the lone surrogates and
// duplicate keys that Claude Code writes.
//
//nolint:gochecknoglobals // immutable options shared by every decode on the per-line hot path
var cutoffOpts = json.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

// cutoffSide is where a line's top-level timestamp puts it.
type cutoffSide int

const (
	sideUndated cutoffSide = iota // no timestamp, or an unreadable one
	sideBefore
	sideAtOrAfter
)

func (r *run) cutoffSide(line []byte) cutoffSide {
	var rec cutoffTimestamp

	err := json.Unmarshal(line, &rec, cutoffOpts)
	if err != nil {
		return sideUndated
	}

	ts, err := time.Parse(time.RFC3339, rec.Timestamp)

	switch {
	case err != nil:
		return sideUndated
	case ts.Before(r.cutoff):
		return sideBefore
	default:
		return sideAtOrAfter
	}
}

// admitUnderCutoff parses the line, and the undated lines held for it, only
// when the cutoff allows.
//
// The cutoff exists so an evaluation can index history up to a moment and no
// later (the session that holds the answers must never be searchable). A
// dated line is decided on its top-level timestamp, before parsing. Many
// records carry no timestamp, such as ai-title, and indexing one blindly
// would leak metadata, such as a title, written after the cutoff, while
// dropping all of them loses every title. A file is append-only, so its order
// vouches for an undated line: it is indexed only when a later line of the
// same file is dated before the cutoff and no line dated at or after the
// cutoff comes in between.
//
// So an undated line, or one with an unreadable timestamp, waits in
// strm.pending. The next line dated before the cutoff parses the waiting
// lines in order and then itself. A line dated at or after the cutoff drops
// them and sets strm.past, which skips every later line of the stream, dated
// or not. At the end of the file whatever waits stays unsettled.
//
// A skipped or dropped line is settled, which is safe because the cutoff
// never changes for an index. A waiting line is not: the offset and
// fingerprint saved with the file stop before the first of them, so the next
// increment reads them again and the later lines can still vouch for them. A
// file synced in steps therefore holds what a single pass would. The file's
// size and time are saved all the same: an unchanged file would only be read
// again to the same decision, and an append changes the size, which sends it
// down the normal path from the saved offset. past is saved with the file's
// state too, so a resumed stream reads the rest as a single pass would.
func (r *run) admitUnderCutoff(strm *stream, bat *batch, text *int, line []byte) {
	if strm.past {
		strm.settle(line)

		return
	}

	switch r.cutoffSide(line) {
	case sideUndated:
		strm.pending = append(strm.pending, bytes.Clone(line))
		strm.held += int64(len(line))
	case sideBefore:
		for _, held := range strm.pending {
			strm.settle(held)
			r.parseLine(strm, bat, text, held)
		}

		strm.pending, strm.held = nil, 0

		strm.settle(line)
		r.parseLine(strm, bat, text, line)
	case sideAtOrAfter:
		for _, held := range strm.pending {
			strm.settle(held)
		}

		strm.pending, strm.held = nil, 0

		strm.settle(line)

		strm.past = true
	}
}

// consume reads a stream to its end, committing about batchText of text at a
// time.
func (r *run) consume(strm *stream) (outcome, error) {
	defer func() { addCounts(r.rep.UnknownTypes, strm.parser.UnknownTypes()) }()

	for {
		bat, err := r.readBatch(strm)
		if err != nil {
			return outcomeDone, err
		}

		r.noteIndexed(strm, bat)

		out, err := r.commit(strm, bat)
		if err != nil || out != outcomeDone {
			return out, err
		}

		if bat.eof {
			return outcomeDone, nil
		}

		if !strm.pinned && r.cancelled() {
			return outcomeInterrupted, nil
		}
	}
}

// noteIndexed counts a source file once, when it first yields lines.
func (r *run) noteIndexed(strm *stream, bat *batch) {
	if strm.src != nil && bat.lines > 0 && !strm.counted {
		r.rep.FilesIndexed++

		strm.counted = true
	}
}

// indexSource tails one source file into the index, resuming where the
// stored state says it stopped when that state still describes the file.
func (r *run) indexSource(rel string, inp *input, gen int, pinned bool) error {
	file, err := r.s.projects.Open(rel)
	if err != nil {
		return fmt.Errorf("ingest: open %s: %w", rel, err)
	}

	defer func() { _ = file.Close() }() // read-only

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("ingest: stat %s: %w", rel, err)
	}

	if !info.Mode().IsRegular() {
		return nil
	}

	loc, err := r.root(inp.root)
	if err != nil {
		return err
	}

	src := &sourceState{rel: rel, gen: gen, size: info.Size(), mtime: info.ModTime().UnixNano()}

	start, err := r.resume(loc, file, src)
	if err != nil {
		return err
	}

	if start.skip {
		r.read[rel] = true

		return nil
	}

	// Read no further than the size seen now: the recorded size and offset
	// then describe exactly the bytes parsed, even if the file grows during
	// the read.
	strm := r.newStream(inp, loc, io.NewSectionReader(file, start.offset, src.size-start.offset), start.offset, pinned)
	strm.fprint = start.fprint
	strm.past = start.past
	strm.src = src

	out, err := r.consume(strm)
	if err == nil && out != outcomeInterrupted {
		r.read[rel] = true
	}

	return err
}

// startPoint is where to begin reading a source file.
type startPoint struct {
	offset int64
	fprint fingerprint
	// skip is true when the file is unchanged since it was last read.
	skip bool
	// past is the cutoff state of the stream at offset; see
	// [stream.past].
	past bool
}

// resume decides where to start reading file. It resumes from the stored
// offset only when all of these hold, because anything less can mean the file
// was replaced or rewritten and the offset points into different content:
//   - the file is at least as long as the offset;
//   - the byte before the offset is '\n';
//   - the SHA-256 of the file's first 4 KiB matches;
//   - the SHA-256 of the 4 KiB before the offset matches.
//
// Otherwise it reparses from 0. That is safe: inserts are idempotent and
// nothing is deleted.
func (r *run) resume(loc *rootLoc, file *os.File, src *sourceState) (startPoint, error) {
	var fresh startPoint

	if !loc.placed {
		return fresh, nil
	}

	wtr, err := r.writer(loc.comp)
	if err != nil {
		return fresh, err
	}

	state, found, err := wtr.GetFile(src.rel)
	if err != nil {
		return fresh, fmt.Errorf("ingest: %w", err)
	}

	if !found {
		return fresh, nil
	}

	// Size is nonzero only for a file that was read through its last '\n',
	// so equal size and mtime mean there is nothing new.
	if src.size > 0 && state.Size == src.size && state.MTime == src.mtime {
		fresh.skip = true

		return fresh, nil
	}

	fprint, ok, err := verify(file, state, src.size)
	if err != nil || !ok {
		return fresh, err
	}

	return startPoint{offset: state.Offset, fprint: fprint, skip: false, past: state.Past}, nil
}

// verify checks the stored state against the file, and on success returns
// the fingerprint to continue from.
func verify(file *os.File, state store.FileState, size int64) (fingerprint, bool, error) {
	var fprint fingerprint

	off := state.Offset
	if off <= 0 || off > size {
		return fprint, false, nil
	}

	span := min(off, fingerprintSize)

	head, intact, err := readAt(file, 0, span)
	if err != nil || !intact {
		return fprint, false, err
	}

	tail, intact, err := readAt(file, off-span, span)
	if err != nil || !intact {
		return fprint, false, err
	}

	if tail[len(tail)-1] != '\n' || digest(head) != state.HeadSHA || digest(tail) != state.TailSHA {
		return fprint, false, nil
	}

	fprint.head, fprint.tail = head, tail

	return fprint, true, nil
}

// readAt reads exactly count bytes at offset. ok is false when the file is
// shorter, which means it changed under us.
func readAt(file *os.File, offset, count int64) ([]byte, bool, error) {
	buf := make([]byte, count)

	_, err := file.ReadAt(buf, offset)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("ingest: read %s: %w", file.Name(), err)
	}

	return buf, true, nil
}
