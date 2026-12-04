// Package transcript turns Claude Code transcript JSONL into flattened
// [Event]s and per-session metadata.
//
// The transcript format is internal to Claude Code and unstable, so the parser
// is tolerant: it switches on the record type, ignores unknown types and
// fields, counts unknown types, and reports a bad line without failing the
// rest of the file.
//
// Records are separated by '\n' only. A few lines contain raw U+2028/U+2029,
// so a reader that splits on any Unicode line terminator cuts a record in
// half. Lines reach 1.35 MB, so the reader must not impose a line cap.
package transcript

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// ParserVersion changes whenever the same input would flatten to different
// events or metadata. It is part of the index's version stamp.
const ParserVersion = 1

// Kind classifies an [Event].
type Kind string

// The event kinds. Each content block yields at most one event.
const (
	KindPrompt         Kind = "prompt"
	KindReply          Kind = "reply"
	KindThinking       Kind = "thinking"
	KindToolCall       Kind = "tool_call"
	KindToolResult     Kind = "tool_result"
	KindCompactSummary Kind = "compact_summary"
	KindCompaction     Kind = "compaction"
)

// Event is one flattened content block.
type Event struct {
	UUID       string
	ParentUUID string
	// Block is the index of the content block within its record. A record
	// whose content is a plain string has one block, at index 0.
	Block     int
	Timestamp time.Time // zero when the record has no valid timestamp
	CWD       string
	Kind      Kind
	// Tool is the tool name for tool_call and tool_result. It is empty for a
	// tool_result whose call can't be found.
	Tool      string
	ToolUseID string
	Text      string
	// Path and Command are set only on tool_call events: the path the call
	// names (the input's file_path, else notebook_path, else path, which Grep
	// and Glob use) and Bash's command. They are raw, unredacted tool input, there so ingest can build
	// the redaction context for the call and its paired tool_result. Ingest
	// must redact them before storing them.
	Path    string
	Command string
}

// Options configures a [Parser]. Every field is optional.
type Options struct {
	// SessionID is the session the file belongs to. A derived-from entry that
	// names it is a self-reference (written by --resume), not a parent.
	SessionID string
	// ToolName resolves a tool_use_id whose tool_call was parsed in an earlier
	// increment.
	ToolName func(toolUseID string) (name string, ok bool)
	// ReadPersisted returns the content of a tool-results file named by a
	// <persisted-output> wrapper. The parser only passes paths of the form
	// <dir>/tool-results/<name>.txt, but the transcript is untrusted input, so
	// the reader should still confine the path to the project directory or
	// the archive.
	ReadPersisted func(path string) (content string, ok bool)
}

// Parser flattens one transcript file, one increment at a time. It isn't safe
// for concurrent use.
type Parser struct {
	opts    Options
	meta    SessionMeta
	tools   map[string]string // tool_use_id -> tool name, for this parser's lines
	unknown map[string]int
}

// NewParser returns a Parser for one file increment.
func NewParser(opts Options) *Parser {
	var meta SessionMeta

	return &Parser{
		opts:    opts,
		meta:    meta,
		tools:   map[string]string{},
		unknown: map[string]int{},
	}
}

// Meta returns a copy of the metadata accumulated so far. It covers only the
// lines this Parser has seen; use [SessionMeta.Merge] to combine increments.
func (p *Parser) Meta() SessionMeta { return p.meta.clone() }

// UnknownTypes returns how many records of each unrecognised type were seen.
// Known state and bookkeeping types that aren't indexed don't count.
func (p *Parser) UnknownTypes() map[string]int { return maps.Clone(p.unknown) }

// Record and content block types the parser acts on.
const (
	typeUser        = "user"
	typeAssistant   = "assistant"
	typeSystem      = "system"
	typeAITitle     = "ai-title"
	typePRLink      = "pr-link"
	typeDerivedFrom = "derived-from"

	subtypeCompactBoundary = "compact_boundary"

	blockText       = "text"
	blockThinking   = "thinking"
	blockToolUse    = "tool_use"
	blockToolResult = "tool_result"
	blockImage      = "image"

	originHuman = "human"
)

// record holds the fields of a transcript line that the parser reads. Every
// other field, including the large toolUseResult, is skipped by the decoder.
type record struct {
	Type             string `json:"type"`
	Subtype          string `json:"subtype"`
	UUID             string `json:"uuid"`
	ParentUUID       string `json:"parentUuid"`
	Timestamp        string `json:"timestamp"`
	CWD              string `json:"cwd"`
	GitBranch        string `json:"gitBranch"`
	SessionID        string `json:"sessionId"`
	IsMeta           bool   `json:"isMeta"`
	IsCompactSummary bool   `json:"isCompactSummary"`
	Origin           struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Message struct {
		Content jsontext.Value `json:"content"`
	} `json:"message"`
	Content  jsontext.Value `json:"content"` // system records
	AITitle  string         `json:"aiTitle"`
	PRURL    string         `json:"prUrl"`
	Sessions []struct {
		ID string `json:"id"`
	} `json:"sessions"`

	ts time.Time
}

// jsonOpts is immutable and shared by every decode on the per-line hot path.
//
//nolint:gochecknoglobals // rebuilding the options for every line and block costs allocations
var jsonOpts = json.JoinOptions(
	// Claude Code writes lone surrogates as \udXXX escapes; strict decoding
	// would drop the whole line for one of them.
	jsontext.AllowInvalidUTF8(true),
	jsontext.AllowDuplicateNames(true),
)

// ParseLine parses one complete transcript line, without its '\n'. A blank
// line yields nothing. On error the line contributed no events; the caller
// should report it and continue with the next line.
func (p *Parser) ParseLine(line []byte) ([]Event, error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil, nil
	}

	var rec record

	err := json.Unmarshal(line, &rec, jsonOpts)
	if err != nil {
		return nil, fmt.Errorf("transcript: decode record: %w", err)
	}

	rec.ts = parseTime(rec.Timestamp)

	events, err := p.dispatch(&rec)
	p.meta.NEvents += len(events)

	return events, err
}

func (p *Parser) dispatch(rec *record) ([]Event, error) {
	switch rec.Type {
	case typeUser:
		p.observe(rec)

		return p.userEvents(rec)
	case typeAssistant:
		p.observe(rec)

		return p.assistantEvents(rec)
	case typeSystem:
		p.observe(rec)

		return p.systemEvents(rec), nil
	case typeAITitle:
		if rec.AITitle != "" {
			p.meta.Title = rec.AITitle
		}
	case typePRLink:
		p.meta.PRURLs = addUnique(p.meta.PRURLs, rec.PRURL)
	case typeDerivedFrom:
		p.noteDerivedFrom(rec)
	default:
		if !isSkippedType(rec.Type) {
			p.unknown[rec.Type]++
		}
	}

	return nil, nil
}

// observe folds the fields every conversation record carries into the
// metadata. Other record types are left out: they don't describe where or
// when the conversation happened.
func (p *Parser) observe(rec *record) {
	meta := &p.meta
	meta.CWD = cmpFirst(meta.CWD, rec.CWD)
	meta.GitBranch = cmpFirst(meta.GitBranch, rec.GitBranch)

	// A cwd is noted even with no usable timestamp: isolation routes on the
	// set of cwds, and a record that can't be dated still says where the
	// session was.
	if rec.CWD != "" {
		meta.noteCWD(rec.CWD, rec.ts)
	}

	if rec.ts.IsZero() {
		return
	}

	meta.StartedAt = earliest(meta.StartedAt, rec.ts)
	meta.EndedAt = latest(meta.EndedAt, rec.ts)
}

func (p *Parser) noteDerivedFrom(rec *record) {
	if p.meta.ParentID != "" {
		return
	}

	for _, sess := range rec.Sessions {
		if sess.ID != "" && sess.ID != rec.SessionID && sess.ID != p.opts.SessionID {
			p.meta.ParentID = sess.ID

			return
		}
	}
}

func (p *Parser) systemEvents(rec *record) []Event {
	if rec.Subtype != subtypeCompactBoundary {
		return nil
	}

	return []Event{newEvent(rec, 0, KindCompaction, jsonString(rec.Content))}
}

// parseTime returns the zero time for a missing or malformed timestamp.
func parseTime(str string) time.Time {
	ts, err := time.Parse(time.RFC3339, str)
	if err != nil {
		return time.Time{}
	}

	return ts.UTC()
}

func newEvent(rec *record, block int, kind Kind, text string) Event {
	return newToolEvent(rec, block, kind, "", "", text)
}

func newToolEvent(rec *record, block int, kind Kind, tool, toolUseID, text string) Event {
	return Event{
		UUID:       rec.UUID,
		ParentUUID: rec.ParentUUID,
		Block:      block,
		Timestamp:  rec.ts,
		CWD:        rec.CWD,
		Kind:       kind,
		Tool:       tool,
		ToolUseID:  toolUseID,
		Text:       text,
		Path:       "",
		Command:    "",
	}
}

// contentBlock is one element of message.content. Fields are the union over
// the block types the parser reads.
type contentBlock struct {
	Type      string         `json:"type"`
	Text      string         `json:"text"`
	Thinking  string         `json:"thinking"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Input     jsontext.Value `json:"input"`
	ToolUseID string         `json:"tool_use_id"` //nolint:tagliatelle // fixed by Claude Code's transcript format
	Content   jsontext.Value `json:"content"`
}

// parseBlocks decodes message.content, which is a plain string for typed
// prompts and an array of blocks otherwise.
func parseBlocks(content jsontext.Value) ([]contentBlock, error) {
	switch {
	case content.Kind() == '"':
		var blk contentBlock

		blk.Type = blockText
		blk.Text = jsonString(content)

		return []contentBlock{blk}, nil
	case content.Kind() == '[':
		var blocks []contentBlock

		err := json.Unmarshal(content, &blocks, jsonOpts)
		if err != nil {
			return nil, fmt.Errorf("transcript: decode content blocks: %w", err)
		}

		return blocks, nil
	default:
		return nil, nil
	}
}

func (p *Parser) userEvents(rec *record) ([]Event, error) {
	blocks, err := parseBlocks(rec.Message.Content)
	if err != nil {
		return nil, err
	}

	if rec.IsCompactSummary {
		return []Event{newEvent(rec, 0, KindCompactSummary, joinText(blocks))}, nil
	}

	isPrompt := isHumanPrompt(rec)

	var events []Event

	prompts := 0

	for idx := range blocks {
		blk := &blocks[idx]

		switch {
		case blk.Type == blockText && isPrompt && blk.Text != "":
			events = append(events, newEvent(rec, idx, KindPrompt, blk.Text))
			prompts++
		case blk.Type == blockToolResult:
			events = append(events, p.toolResult(rec, idx, blk))
		}
	}

	if prompts > 0 {
		p.meta.NPrompts++
		p.meta.FirstPrompt = cmpFirst(p.meta.FirstPrompt, firstPromptText(events))
	}

	return events, nil
}

// isHumanPrompt reports whether a user record is something the user typed:
// not injected meta text and not a notification or a peer's hand-back.
func isHumanPrompt(rec *record) bool {
	return !rec.IsMeta && (rec.Origin.Kind == "" || rec.Origin.Kind == originHuman)
}

func joinText(blocks []contentBlock) string {
	var texts []string

	for _, blk := range blocks {
		if blk.Type == blockText {
			texts = append(texts, blk.Text)
		}
	}

	return strings.Join(texts, "\n")
}

func firstPromptText(events []Event) string {
	for _, ev := range events {
		if ev.Kind == KindPrompt {
			return ev.Text
		}
	}

	return ""
}

func (p *Parser) toolResult(rec *record, block int, blk *contentBlock) Event {
	tool := p.tools[blk.ToolUseID]
	if tool == "" && p.opts.ToolName != nil {
		tool, _ = p.opts.ToolName(blk.ToolUseID)
	}

	// A search result quotes other sessions' text. Indexing it would copy that
	// text into this session, and a search would then match its own output.
	text := OmittedText
	if !IsOwnTool(tool) {
		text = p.resolvePersisted(toolResultText(blk.Content))
	}

	return newToolEvent(rec, block, KindToolResult, tool, blk.ToolUseID, text)
}

func (p *Parser) assistantEvents(rec *record) ([]Event, error) {
	blocks, err := parseBlocks(rec.Message.Content)
	if err != nil {
		return nil, err
	}

	var events []Event

	for idx := range blocks {
		blk := &blocks[idx]

		switch {
		case blk.Type == blockText && blk.Text != "":
			events = append(events, newEvent(rec, idx, KindReply, blk.Text))
		case blk.Type == blockThinking && blk.Thinking != "":
			events = append(events, newEvent(rec, idx, KindThinking, blk.Thinking))
		case blk.Type == blockToolUse:
			input := parseToolInput(blk.Name, blk.Input)
			if slices.Contains(toolFields(blk.Name), fieldFilePath) {
				p.meta.FilesTouched = addUnique(p.meta.FilesTouched, input.path)
			}

			if blk.ID != "" {
				p.tools[blk.ID] = blk.Name
			}

			call := newToolEvent(rec, idx, KindToolCall, blk.Name, blk.ID, input.text)
			call.Path, call.Command = input.path, input.command
			events = append(events, call)
		}
	}

	return events, nil
}

// jsonString returns the value as a string, or "" when it isn't one.
func jsonString(val jsontext.Value) string {
	var str string

	if val.Kind() != '"' || json.Unmarshal(val, &str, jsonOpts) != nil {
		return ""
	}

	return str
}

// isSkippedType reports whether a record type is archived but carries nothing
// to index: request copies, snapshots, bookkeeping and state. toolUseResult
// needs no entry because it is a field of user records, not a type.
func isSkippedType(typ string) bool {
	switch typ {
	case "prompt_snapshot", "queue-operation", "mode", "permission-mode",
		"session-owner", "atis-latch", "cost-state", "last-prompt",
		"data-flow-records", "data-flow-incomplete", "tools-used",
		"agent-name", "frame-link", "worktree-state", "relocated",
		"continued-in":
		return true
	}

	for _, prefix := range [...]string{"attachment", "api-request", "file-history-", "artifact-"} {
		if strings.HasPrefix(typ, prefix) {
			return true
		}
	}

	return false
}
