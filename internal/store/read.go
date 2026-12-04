package store

import (
	"context"
	"errors"
	"math"
	"strings"
	"unicode/utf8"
)

// Read parameter defaults and limits.
const (
	DefaultReadBefore   = 3
	DefaultReadAfter    = 12
	DefaultReadMaxChars = 20_000
	MaxReadMaxChars     = 40_000

	// MinUUIDPrefix is the shortest uuid prefix Read resolves; a citation
	// carries 8 characters. MaxAmbiguousUUIDs caps the ids an ambiguous prefix
	// lists.
	MinUUIDPrefix      = 8
	MaxAmbiguousUUIDs  = 10
	maxListedUUIDChars = 64

	// maxReadTokens is the token ceiling of the text of one read; it leaves
	// the rest of [MaxResponseTokens] for the headers of the rows.
	maxReadTokens = 18_000
)

var (
	// ErrBadUUID reports a uuid that matches no event and isn't a prefix Read
	// can resolve.
	ErrBadUUID = errors.New("store: uuid must be a full uuid or a prefix of at least 8 lowercase hex " +
		"characters and dashes")
	// ErrAmbiguousUUID reports a uuid prefix that matches several events of
	// the session. The error is an [*AmbiguousUUIDError].
	ErrAmbiguousUUID = errors.New("store: uuid prefix matches several events of the session; use more characters")
)

// AmbiguousUUIDError lists the events a uuid prefix matches. Matches holds
// the first ids of the session that are plain hex and dashes, so they are
// safe to print outside a frame; More counts the matches left out.
type AmbiguousUUIDError struct {
	Matches []string
	More    int
}

func (*AmbiguousUUIDError) Error() string { return ErrAmbiguousUUID.Error() }

func (*AmbiguousUUIDError) Unwrap() error { return ErrAmbiguousUUID }

// ReadParams are the sessions_read parameters. Session is required. Pick the
// window with UUID, with AroundSeq (both use Before and After), or with
// FromSeq/ToSeq. With none of them the read starts at the first row.
type ReadParams struct {
	Session string
	// UUID is the full uuid of an event or a prefix of at least
	// [MinUUIDPrefix] lowercase hex characters and dashes, which must match
	// one event of Session.
	UUID      string
	AroundSeq *int
	FromSeq   *int
	// FromPart continues inside a multi-part event; it is how a previous
	// result's Next resumes. It applies only with FromSeq.
	FromPart int
	ToSeq    *int
	// Before and After are the rows of context around UUID or AroundSeq; nil
	// takes the default, and 0 asks for none.
	Before, After *int
	// MaxChars is the shared text budget; 0 takes the default.
	MaxChars int
}

// ReadRow is one stored row, verbatim (already redacted at ingest).
type ReadRow struct {
	Seq, Part, Block                 int
	UUID, ParentUUID, TS, Kind, Tool string
	ToolUseID, Text                  string
	// Chars is the full length of the stored part. Cut reports that Text is
	// shorter because the row alone exceeded the budget.
	Chars int
	Cut   bool
}

// ReadPos names the row a following read should start at.
type ReadPos struct{ Seq, Part int }

// ReadResult is the answer to [Reader.Read].
type ReadResult struct {
	Session  string
	Before   int
	After    int
	MaxChars int
	Rows     []ReadRow
	// Next is set when rows remain in the window after the budget ran out.
	Next *ReadPos
}

// readWindow is the (seq, part) range a read covers: from (lo, part) through
// every part of seq hi.
type readWindow struct {
	lo, part, hi int
}

// Read returns rows of one session in (seq, part) order under a shared
// character budget. An explicit session id is not project-scoped, but it can
// only name a session in a file the reader holds.
func (r *Reader) Read(ctx context.Context, params ReadParams) (*ReadResult, error) {
	ctx, done, err := r.read.begin(ctx, opTimeout)
	if err != nil {
		return nil, err
	}

	defer done()

	if params.Session == "" {
		return nil, ErrNotFound
	}

	res := new(ReadResult)
	res.Session = params.Session
	res.Before = contextRows(params.Before, DefaultReadBefore)
	res.After = contextRows(params.After, DefaultReadAfter)
	res.MaxChars = clampLimit(params.MaxChars, DefaultReadMaxChars, MaxReadMaxChars)

	for _, schema := range r.schemas {
		win, found, err := r.window(schema, params, res.Before, res.After)
		if err != nil {
			return nil, interrupted(ctx, err)
		}

		if !found {
			continue
		}

		err = r.readRows(schema, res, win)
		if err != nil {
			return nil, interrupted(ctx, err)
		}

		return res, nil
	}

	if params.UUID != "" && !isUUIDPrefix(params.UUID) {
		return nil, ErrBadUUID
	}

	return nil, ErrNotFound
}

func contextRows(val *int, def int) int {
	if val == nil {
		return def
	}

	return max(0, *val)
}

// window resolves the range to read in schema. found is false when the schema
// doesn't hold the session, or the uuid within it.
func (r *Reader) window(schema string, params ReadParams, before, after int) (readWindow, bool, error) {
	var win readWindow

	events := qualify(schema, "events")

	if params.UUID != "" {
		return r.uuidWindow(events, params, before, after)
	}

	found, err := queryRow(r.read.conn, `SELECT 1 FROM `+events+` WHERE session_id = ? LIMIT 1`,
		func(*cursor) {}, params.Session)
	if err != nil || !found {
		return win, false, err
	}

	return seqWindow(params, before, after), true, nil
}

// seqWindow picks the range from the seq parameters; with none, everything.
func seqWindow(params ReadParams, before, after int) readWindow {
	win := readWindow{lo: 0, part: 0, hi: math.MaxInt32}

	if params.AroundSeq != nil {
		win.lo, win.hi = max(0, *params.AroundSeq-before), *params.AroundSeq+after

		return win
	}

	if params.FromSeq != nil {
		win.lo, win.part = *params.FromSeq, params.FromPart
	}

	if params.ToSeq != nil {
		win.hi = *params.ToSeq
	}

	return win
}

// readRows fills res from the rows in win.
//
// The budget is shared and counted by [tally]: UTF-16 units up to MaxChars,
// and estimated tokens up to maxReadTokens. A row that doesn't fit ends the
// read with Next set to it, unless it is the first row, in which case it is
// cut to the budget so a small budget can't stall the caller on one row
// forever.
//
// substr keeps the Go side from copying more than the largest budget of a
// row's text. SQLite still reads the whole value from its pages, which is
// bounded by the data, not by the agent limits the read connection omits.
func (r *Reader) readRows(schema string, res *ReadResult, win readWindow) error {
	sql := `SELECT seq, part, block, uuid, parent_uuid, ts, kind, tool, tool_use_id, chars, substr(text, 1, ?)
FROM ` + qualify(schema, "events") + `
WHERE session_id = ? AND (seq > ? OR (seq = ? AND part >= ?)) AND seq <= ?
ORDER BY seq, part`

	var used tally

	budget := caps{units: res.MaxChars, tokens: maxReadTokens}

	return eachRow(r.read.conn, sql, func(cur *cursor) bool {
		row := scanReadRow(cur)
		cost := used.plus(measure(row.Text))

		switch {
		case budget.allows(cost) && row.Chars <= utf8.RuneCountInString(row.Text):
		case len(res.Rows) == 0:
			row.Text, row.Cut = prefix(row.Text, used, budget), true
			cost = used.plus(measure(row.Text))
		default:
			res.Next = &ReadPos{Seq: row.Seq, Part: row.Part}

			return false
		}

		used = cost

		res.Rows = append(res.Rows, row)

		return true
	}, MaxReadMaxChars, res.Session, win.lo, win.lo, win.part, win.hi)
}

// scanReadRow reads a row of the readRows select.
func scanReadRow(cur *cursor) ReadRow {
	var row ReadRow

	row.Seq = cur.integer()
	row.Part = cur.integer()
	row.Block = cur.integer()
	row.UUID = cur.text()
	row.ParentUUID = cur.text()
	row.TS = cur.text()
	row.Kind = cur.text()
	row.Tool = cur.text()
	row.ToolUseID = cur.text()
	row.Chars = cur.integer()
	row.Text = clean(cur.text(), math.MaxInt)

	return row
}

// isUUIDPrefix reports whether text is long enough to be a prefix Read
// resolves and made of lowercase hex characters and dashes.
func isUUIDPrefix(text string) bool {
	return len(text) >= MinUUIDPrefix && !strings.ContainsFunc(text, func(char rune) bool {
		return (char < '0' || char > '9') && (char < 'a' || char > 'f') && char != '-'
	})
}

// uuidSpan is an event uuid of a session with the seq range of its rows.
type uuidSpan struct {
	uuid   string
	lo, hi int
}

// uuidWindow resolves params.UUID in events. An exact uuid wins, so ids
// shorter than a prefix still read; otherwise a prefix must match exactly one.
func (r *Reader) uuidWindow(events string, params ReadParams, before, after int) (readWindow, bool, error) {
	var win readWindow

	var (
		spans []uuidSpan
		total int
	)

	err := eachRow(r.read.conn, `SELECT uuid, min(seq), max(seq), count(*) OVER () FROM `+events+
		` WHERE session_id = ? AND substr(uuid, 1, ?) = ? GROUP BY uuid ORDER BY uuid = ? DESC, uuid LIMIT ?`,
		func(cur *cursor) bool {
			var span uuidSpan

			span.uuid, span.lo, span.hi, total = cur.text(), cur.integer(), cur.integer(), cur.integer()
			spans = append(spans, span)

			return true
		}, params.Session, utf8.RuneCountInString(params.UUID), params.UUID, params.UUID, MaxAmbiguousUUIDs+1)
	if err != nil {
		return win, false, err
	}

	switch {
	case len(spans) == 0:
		return win, false, nil
	case spans[0].uuid == params.UUID, total == 1 && isUUIDPrefix(params.UUID):
		win.lo, win.hi = max(0, spans[0].lo-before), spans[0].hi+after

		return win, true, nil
	case !isUUIDPrefix(params.UUID):
		return win, false, nil
	}

	return win, false, ambiguousUUIDs(spans, total)
}

func ambiguousUUIDs(spans []uuidSpan, total int) error {
	var ambiguous AmbiguousUUIDError

	for _, span := range spans {
		if len(span.uuid) <= maxListedUUIDChars && isUUIDPrefix(span.uuid) && len(ambiguous.Matches) < MaxAmbiguousUUIDs {
			ambiguous.Matches = append(ambiguous.Matches, span.uuid)
		}
	}

	ambiguous.More = total - len(ambiguous.Matches)

	return &ambiguous
}
