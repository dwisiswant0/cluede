package store_test

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/store"      //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func TestEventKindsAreTheTranscriptKinds(t *testing.T) {
	t.Parallel()

	want := []string{
		string(transcript.KindPrompt), string(transcript.KindReply), string(transcript.KindThinking),
		string(transcript.KindToolCall), string(transcript.KindToolResult), string(transcript.KindCompactSummary),
		string(transcript.KindCompaction),
	}

	got := store.EventKinds()
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Errorf("EventKinds() = %v, want the kinds %v", got, want)
	}

	got[0] = "changed"

	if store.EventKinds()[0] == "changed" {
		t.Error("EventKinds returns shared storage")
	}
}

const (
	msgOnlyOne  = "only one of"
	msgNegative = "must not be negative"
)

// readWith returns the parameters of a read of session "s" that edit changed.
func readWith(edit func(*store.ReadParams)) store.ReadParams {
	var params store.ReadParams

	params.Session = "s"
	edit(&params)

	return params
}

func TestReadParamsValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		edit func(*store.ReadParams)
		want string // "" means valid
	}{
		{"session only", func(*store.ReadParams) {}, ""},
		{"uuid with context", func(p *store.ReadParams) { p.UUID, p.Before, p.After = "u", new(0), new(10_000) }, ""},
		{"around", func(p *store.ReadParams) { p.AroundSeq = new(0) }, ""},
		{"range with part", func(p *store.ReadParams) { p.FromSeq, p.FromPart, p.ToSeq = new(2), 3, new(9) }, ""},
		{"uuid and around", func(p *store.ReadParams) { p.UUID, p.AroundSeq = "u", new(0) }, msgOnlyOne},
		{"around and from", func(p *store.ReadParams) { p.AroundSeq, p.FromSeq = new(0), new(0) }, msgOnlyOne},
		{"uuid and to", func(p *store.ReadParams) { p.UUID, p.ToSeq = "u", new(3) }, msgOnlyOne},
		{"part without from", func(p *store.ReadParams) { p.FromPart = 3 }, "from_part needs from_seq"},
		{"negative around", func(p *store.ReadParams) { p.AroundSeq = new(-5) }, msgNegative},
		{"negative from", func(p *store.ReadParams) { p.FromSeq = new(-1) }, msgNegative},
		{"negative to", func(p *store.ReadParams) { p.ToSeq = new(-1) }, msgNegative},
		{"negative part", func(p *store.ReadParams) { p.FromSeq, p.FromPart = new(0), -1 }, msgNegative},
		{"negative before", func(p *store.ReadParams) { p.Before = new(-1) }, "before and after " + msgNegative},
		{"negative after", func(p *store.ReadParams) { p.After = new(-1) }, "before and after " + msgNegative},
		{"negative max chars", func(p *store.ReadParams) { p.MaxChars = -1 }, "max_chars " + msgNegative},
		{"huge after", func(p *store.ReadParams) { p.After = new(math.MaxInt64) }, "at most 10000"},
		{"huge before", func(p *store.ReadParams) { p.Before = new(10_001) }, "at most 10000"},
		{"huge seq", func(p *store.ReadParams) { p.AroundSeq = new(math.MaxInt64) }, "at most"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assertValidation(t, readWith(test.edit).Validate(), test.want)
		})
	}
}

func TestSearchParamsValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		kinds []string
		want  string
	}{
		{"no kinds", nil, ""},
		{"every kind", store.EventKinds(), ""},
		{"unknown kind", []string{"prompt", "replies"}, `"replies"`},
		{"empty kind", []string{""}, "unknown kind"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var params store.SearchParams

			params.Query, params.Kinds = "x", test.kinds

			assertValidation(t, params.Validate(), test.want)
		})
	}
}

// assertValidation checks err: nil when want is empty, else an
// ErrInvalidParams whose text contains want.
func assertValidation(t *testing.T, err error, want string) {
	t.Helper()

	if want == "" {
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}

		return
	}

	if !errors.Is(err, store.ErrInvalidParams) || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want ErrInvalidParams containing %q", err, want)
	}
}
