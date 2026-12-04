package store

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

const (
	// MaxContextRows caps the before and after of a read. The window is
	// computed with them as plain additions, so an unbounded value could wrap
	// and silently read no rows.
	MaxContextRows = 10_000

	// maxSeq is the largest seq a read accepts, the same bound the read
	// window uses for "no end".
	maxSeq = math.MaxInt32
)

// ErrInvalidParams reports parameters that are well typed but that a tool
// can't use: values out of range, or ones that conflict. The text names the
// parameter and what is allowed. Callers validate before they query, so that
// the store never has to pick one of two conflicting values silently and have
// the caller read the wrong rows.
var ErrInvalidParams = errors.New("store: invalid parameters")

// EventKinds returns the values of events.kind, in the order the schema lists
// them.
func EventKinds() []string {
	return []string{"prompt", "reply", "thinking", "tool_call", "tool_result", "compact_summary", "compaction"}
}

// Validate checks the parameters of [Reader.Read] and returns an error that
// wraps [ErrInvalidParams] when they conflict or are out of range:
//   - at most one of UUID, AroundSeq and FromSeq/ToSeq picks the window;
//   - FromPart needs FromSeq;
//   - seqs, parts, Before, After and MaxChars aren't negative, seqs fit the
//     window arithmetic, and Before and After are at most [MaxContextRows].
func (p ReadParams) Validate() error {
	err := p.validateWindow()
	if err != nil {
		return err
	}

	err = p.validateSeqs()
	if err != nil {
		return err
	}

	switch {
	case negative(p.Before) || negative(p.After):
		return invalid("before and after must not be negative")
	case exceeds(p.Before, MaxContextRows) || exceeds(p.After, MaxContextRows):
		return invalid(fmt.Sprintf("before and after must be at most %d", MaxContextRows))
	case p.MaxChars < 0:
		return invalid("max_chars must not be negative")
	}

	return nil
}

// validateWindow checks that one way of picking the window is used.
func (p ReadParams) validateWindow() error {
	windows := 0

	for _, set := range []bool{p.UUID != "", p.AroundSeq != nil, p.FromSeq != nil || p.ToSeq != nil} {
		if set {
			windows++
		}
	}

	switch {
	case windows > 1:
		return invalid("give only one of uuid, around_seq, or from_seq with to_seq")
	case p.FromPart != 0 && p.FromSeq == nil:
		return invalid("from_part needs from_seq")
	}

	return nil
}

// validateSeqs checks the range of the seqs and the part.
func (p ReadParams) validateSeqs() error {
	seqs := []*int{p.AroundSeq, p.FromSeq, p.ToSeq, &p.FromPart}

	switch {
	case slices.ContainsFunc(seqs, negative):
		return invalid("seq and part values must not be negative")
	case slices.ContainsFunc(seqs, func(val *int) bool { return exceeds(val, maxSeq) }):
		return invalid(fmt.Sprintf("seq and part values must be at most %d", maxSeq))
	}

	return nil
}

// Validate checks the parameters of [Reader.Search] and returns an error that
// wraps [ErrInvalidParams] when a kind is not one of [EventKinds].
func (p SearchParams) Validate() error {
	kinds := EventKinds()

	for _, kind := range p.Kinds {
		if !slices.Contains(kinds, kind) {
			return invalid(fmt.Sprintf("unknown kind %q; kinds are %s", kind, strings.Join(kinds, ", ")))
		}
	}

	return nil
}

func negative(val *int) bool { return val != nil && *val < 0 }

func exceeds(val *int, limit int) bool { return val != nil && *val > limit }

func invalid(reason string) error { return fmt.Errorf("%w: %s", ErrInvalidParams, reason) }
