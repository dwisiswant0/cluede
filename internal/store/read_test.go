package store_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// readFixture holds one session of 20 single-part events (seq 0..19, uuid
// e00..e19) plus one event with three parts at seq 20.
func readFixture(t *testing.T) *store.Reader {
	t.Helper()

	wtr, path := openWriter(t, "r.db")

	evs := make([]store.Event, 0, 21)
	for idx := range 20 {
		evs = append(evs, ev(sessionS, fmt.Sprintf("e%02d", idx), kindReply, fmt.Sprintf("row %02d", idx), idx))
	}

	big := ev(sessionS, "big", kindToolResult, "", 20)
	big.Parts = []string{strings.Repeat("a", 300), strings.Repeat("b", 300), "tail"}

	seed(t, wtr, sess(sessionS, projectP), append(evs, big)...)
	seed(t, wtr, sess(otherSession, projectP), ev(otherSession, "e05", kindReply, "other session row", 5))

	return openReader(t, path, "", projectP)
}

// span lists the single-part rows from seq first through last.
func span(first, last int) []string {
	out := make([]string, 0, last-first+1)
	for seq := first; seq <= last; seq++ {
		out = append(out, fmt.Sprintf("%d.0", seq))
	}

	return out
}

func seqs(rows []store.ReadRow) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, fmt.Sprintf("%d.%d", row.Seq, row.Part))
	}

	return out
}

// around returns read parameters for a uuid or seq window.
func around(uuid string, before, after *int) store.ReadParams {
	params := readSession(sessionS)
	params.UUID, params.Before, params.After = uuid, before, after

	return params
}

func TestReadWindows(t *testing.T) {
	t.Parallel()

	rdr := readFixture(t)

	aroundSeq := readSession(sessionS)
	aroundSeq.AroundSeq, aroundSeq.Before, aroundSeq.After = new(1), new(5), new(1)

	fromTo := readSession(sessionS)
	fromTo.FromSeq, fromTo.ToSeq = new(3), new(5)

	fromOnly := readSession(sessionS)
	fromOnly.FromSeq = new(19)

	fromPart := readSession(sessionS)
	fromPart.FromSeq, fromPart.FromPart = new(20), 1

	toOnly := readSession(sessionS)
	toOnly.ToSeq = new(1)

	tail := []string{"20.0", "20.1", "20.2"}

	cases := []struct {
		name   string
		params store.ReadParams
		want   []string
	}{
		{"uuid with default context (3 before, 12 after)", around("e10", nil, nil), append(span(7, 19), tail...)},
		{"uuid no context", around("e10", new(0), new(0)), span(10, 10)},
		{"uuid custom context", around("e10", new(1), new(2)), span(9, 12)},
		{"uuid with parts", around("big", new(1), new(0)), append(span(19, 19), tail...)},
		{"around seq clamps at zero", aroundSeq, span(0, 2)},
		{"from and to", fromTo, span(3, 5)},
		{"from only runs to the end", fromOnly, append(span(19, 19), tail...)},
		{"from a later part", fromPart, tail[1:]},
		{"to only", toOnly, span(0, 1)},
	}

	for _, tcase := range cases {
		res, err := rdr.Read(bg(), tcase.params)
		if err != nil {
			t.Errorf("%s: %v", tcase.name, err)

			continue
		}

		if got := seqs(res.Rows); !slices.Equal(got, tcase.want) || res.Next != nil {
			t.Errorf("%s: rows %v next %v, want %v", tcase.name, got, res.Next, tcase.want)
		}
	}
}

func TestReadEchoesItsLimits(t *testing.T) {
	t.Parallel()

	res, err := readFixture(t).Read(bg(), around("e10", nil, nil))
	if err != nil || res.Before != store.DefaultReadBefore || res.After != store.DefaultReadAfter ||
		res.MaxChars != store.DefaultReadMaxChars {
		t.Errorf("echoed defaults: %+v, %v", res, err)
	}
}

func TestReadLookups(t *testing.T) {
	t.Parallel()

	rdr := readFixture(t)

	// An explicit session id isn't project-scoped. Looking a uuid up inside
	// the named session only is covered by the citation tests.
	other := readSession(otherSession)
	other.UUID = "e05"

	res, err := rdr.Read(bg(), other)
	if err != nil || len(res.Rows) != 1 || res.Rows[0].Text != "other session row" {
		t.Errorf("read other: %+v, %v", res, err)
	}

	missingUUID := readSession(sessionS)
	missingUUID.UUID = "deadbeef"

	for _, params := range []store.ReadParams{readSession("nope"), missingUUID, readSession("")} {
		_, err := rdr.Read(bg(), params)
		if !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%+v: err = %v, want ErrNotFound", params, err)
		}
	}
}

func TestReadFields(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "f.db")

	event := ev(sessionS, "u", kindToolResult, "héllo", 1)
	event.Block, event.ParentUUID, event.Tool, event.ToolUseID = 2, "p", toolBash, "tu"
	seed(t, wtr, sess(sessionS, ""), event)

	res, err := openReader(t, path, "", "").Read(bg(), readSession(sessionS))
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}

	var want store.ReadRow

	want.Block, want.UUID, want.ParentUUID, want.TS = 2, "u", "p", "2026-12-01T10:00:01.000000000Z"
	want.Kind, want.Tool, want.ToolUseID, want.Text, want.Chars = kindToolResult, toolBash, "tu", "héllo", 5

	if res.Rows[0] != want {
		t.Errorf("row = %+v, want %+v", res.Rows[0], want)
	}
}

// TestReadPagingReassemblesTheSession pages a session with a small budget and
// requires every row exactly once, in order.
func TestReadPagingReassemblesTheSession(t *testing.T) {
	t.Parallel()

	rdr := readFixture(t)

	var (
		got  []string
		next *store.ReadPos
	)

	for page := 0; ; page++ {
		if page > 100 {
			t.Fatal("paging does not terminate")
		}

		params := readSession(sessionS)
		params.MaxChars = 40

		if next != nil {
			params.FromSeq, params.FromPart = new(next.Seq), next.Part
		}

		res, err := rdr.Read(bg(), params)
		if err != nil {
			t.Fatal(err)
		}

		got = append(got, seqs(res.Rows)...)

		if res.Next == nil {
			break
		}

		next = res.Next
	}

	want := make([]string, 0, 23)
	for idx := range 20 {
		want = append(want, fmt.Sprintf("%d.0", idx))
	}

	// A cut row (here, the 300-char parts under a 40-char budget) is not
	// resumed mid-way, so each row still appears once.
	want = append(want, "20.0", "20.1", "20.2")

	if !slices.Equal(got, want) {
		t.Errorf("paged rows = %v, want %v", got, want)
	}
}

func TestReadSharedBudget(t *testing.T) {
	t.Parallel()

	// Budget of 20 chars: three 6-char rows fit (18), the fourth ends the page.
	params := readSession(sessionS)
	params.MaxChars = 20

	res, err := readFixture(t).Read(bg(), params)
	if err != nil || len(res.Rows) != 3 || res.Next == nil || *res.Next != (store.ReadPos{Seq: 3, Part: 0}) {
		t.Fatalf("rows=%d next=%v err=%v", len(res.Rows), res.Next, err)
	}
}

// TestReadCutsAFirstRowLargerThanTheBudget: the caller can't stall on it.
func TestReadCutsAFirstRowLargerThanTheBudget(t *testing.T) {
	t.Parallel()

	params := readSession(sessionS)
	params.FromSeq, params.MaxChars = new(20), 100

	res, err := readFixture(t).Read(bg(), params)
	if err != nil || len(res.Rows) != 1 || !res.Rows[0].Cut || len([]rune(res.Rows[0].Text)) != 100 ||
		res.Rows[0].Chars != 300 {
		t.Fatalf("cut row: %+v err=%v", res.Rows, err)
	}

	if res.Next == nil || *res.Next != (store.ReadPos{Seq: 20, Part: 1}) {
		t.Errorf("next after cut = %v", res.Next)
	}
}

func TestReadClampsMaxChars(t *testing.T) {
	t.Parallel()

	params := readSession(sessionS)
	params.MaxChars = 1_000_000

	res, err := readFixture(t).Read(bg(), params)
	if err != nil || res.MaxChars != store.MaxReadMaxChars {
		t.Errorf("clamp: %+v, %v", res, err)
	}
}

// TestReadBigRowIsCutToTheBudget: the row's text comes back cut to the largest
// budget, with its full length reported.
func TestReadBigRowIsCutToTheBudget(t *testing.T) {
	t.Parallel()

	const size = 200_000

	wtr, path := openWriter(t, "b.db")
	seed(t, wtr, sess(sessionS, ""), ev(sessionS, "u", kindToolResult, strings.Repeat("z", size), 1))

	params := readSession(sessionS)
	params.MaxChars = store.MaxReadMaxChars

	res, err := openReader(t, path, "", "").Read(bg(), params)
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("rows = %v, err=%v", res, err)
	}

	row := res.Rows[0]
	if len([]rune(row.Text)) != store.MaxReadMaxChars || !row.Cut || row.Chars != size {
		t.Errorf("row: %d chars of text, cut=%v, chars=%d", len([]rune(row.Text)), row.Cut, row.Chars)
	}
}
