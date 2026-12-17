package store_test

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const zebra = "zebrafish"

// searchFixture builds a shared index with three projects: /work/a holds a
// session and a continuation that copies one of its records, /work/b holds
// another session, and /work/a/sub (a different project key that contains
// /work/a as a substring) holds a subagent.
func searchFixture(t *testing.T) string {
	t.Helper()

	wtr, path := openWriter(t, "shared.db")

	first := sess("A1", projectA)
	first.Title = "alpha work"

	result := ev("A1", "u3", kindToolResult, "go test ./... ok", 3)
	result.Tool = toolBash

	seed(t, wtr, first,
		ev("A1", uuidU1, kindPrompt, "please fix the "+zebra+" parser", 1),
		ev("A1", uuidU2, kindReply, "the "+zebra+" parser is fixed in parse.go", 2), result)
	// A2 continues A1: it copies u2 and adds its own record.
	seed(t, wtr, sess("A2", projectA),
		ev("A2", uuidU2, kindReply, "the "+zebra+" parser is fixed in parse.go", 2),
		ev("A2", "u9", kindReply, zebra+" again, next topic", 20))
	seed(t, wtr, sess("B1", "/work/b"), ev("B1", "v1", kindPrompt, zebra+" in project b only", 30))
	seed(t, wtr, subagent("S1", "A1", "/work/a/sub"), ev("S1", "w1", kindReply, "subagent found a "+zebra, 40))

	return path
}

// hitIDs returns "session/uuid" for each hit, with the A2 copy of u2 counted
// as A1's, sorted.
func hitIDs(hits []store.Hit) []string {
	ids := make([]string, 0, len(hits))

	for _, hit := range hits {
		ids = append(ids, hit.Session+"/"+hit.UUID)
	}

	for idx, id := range ids {
		if id == "A2/u2" {
			ids[idx] = hitA1U2
		}
	}

	slices.Sort(ids)

	return ids
}

func TestSearchProjectScope(t *testing.T) {
	t.Parallel()

	rdr := openReader(t, searchFixture(t), "", projectA)

	noSubagents := inProject(zebra, store.AllProjects)
	noSubagents.ExcludeSubagents = true

	byKind := inProject(zebra, store.AllProjects)
	byKind.Kinds = []string{kindPrompt}

	cases := []struct {
		name   string
		params store.SearchParams
		scope  string
		want   []string
	}{
		{"default is the current project exactly", forQuery(zebra), projectA, []string{hitA1U1, hitA1U2, hitA2U9}},
		{"star is all projects", inProject(zebra, "*"), "*", []string{hitA1U1, hitA1U2, hitA2U9, hitB1V1, hitS1W1}},
		{"substring", inProject(zebra, "work/a"), "work/a", []string{hitA1U1, hitA1U2, hitA2U9, hitS1W1}},
		{"exact value is also a substring", inProject(zebra, "/work/b"), "/work/b", []string{hitB1V1}},
		{"explicit session overrides the project", forSession(zebra, "B1"), "session:B1", []string{hitB1V1}},
		{"explicit subagent session", forSession(zebra, "S1"), "session:S1", []string{hitS1W1}},
		{"subagents excluded", noSubagents, "*", []string{hitA1U1, hitA1U2, hitA2U9, hitB1V1}},
		{"kinds", byKind, "*", []string{hitA1U1, hitB1V1}},
	}

	for _, tcase := range cases {
		res := search(t, rdr, tcase.params)

		if got := hitIDs(res.Hits); !slices.Equal(got, tcase.want) || res.Scope != tcase.scope {
			t.Errorf("%s: hits %v scope %q, want %v scope %q", tcase.name, got, res.Scope, tcase.want, tcase.scope)
		}
	}
}

func TestSearchCollapsesCopiesWithAlsoIn(t *testing.T) {
	t.Parallel()

	rdr := openReader(t, searchFixture(t), "", projectA)

	res := search(t, rdr, forQuery("parse.go"))
	if len(res.Hits) != 1 {
		t.Fatalf("hits = %+v, want one collapsed hit", res.Hits)
	}

	hit := res.Hits[0]
	if hit.UUID != uuidU2 || hit.Part != 0 {
		t.Errorf("hit = %+v", hit)
	}

	if len(hit.AlsoIn) != 1 || hit.AlsoIn[0] != "A2" || hit.AlsoInMore != 0 {
		t.Errorf("session %q also_in %v (+%d), want A2", hit.Session, hit.AlsoIn, hit.AlsoInMore)
	}

	// The pick is deterministic: ties go to the earlier ts, then session id.
	if hit.Session != "A1" {
		t.Errorf("best copy in %q, want A1", hit.Session)
	}
}

func TestSearchAlsoInIsCapped(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "a.db")

	for idx := range store.MaxAlsoIn + 5 {
		id := fmt.Sprintf("s%02d", idx)
		seed(t, wtr, sess(id, projectP), ev(id, "shared", kindReply, "narwhal tusk", 1))
	}

	res := search(t, openReader(t, path, "", projectP), forQuery("narwhal"))
	if len(res.Hits) != 1 || len(res.Hits[0].AlsoIn) != store.MaxAlsoIn || res.Hits[0].AlsoInMore != 4 {
		t.Errorf("hit = %+v, want %d also_in and 4 more", res.Hits, store.MaxAlsoIn)
	}
}

func TestSearchLimitMoreAndRanking(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "a.db")

	evs := make([]store.Event, 0, 30)

	for idx := range 30 {
		// More repeats of the term rank better under bm25.
		text := strings.Repeat("gopher ", idx+1) + "filler words here"
		evs = append(evs, ev(sessionS, fmt.Sprintf("u%02d", idx), kindReply, text, idx))
	}

	seed(t, wtr, sess(sessionS, projectP), evs...)

	rdr := openReader(t, path, "", projectP)

	limited := forQuery("gopher")
	limited.Limit = 5

	res := search(t, rdr, limited)
	if len(res.Hits) != 5 || !res.More || res.Limit != 5 {
		t.Fatalf("hits=%d more=%v limit=%d", len(res.Hits), res.More, res.Limit)
	}

	byScore := func(a, b store.Hit) int { return cmp.Compare(a.Score, b.Score) }
	if !slices.IsSortedFunc(res.Hits, byScore) {
		t.Errorf("hits not in bm25 order: %+v", res.Hits)
	}
}

func TestSearchLimitIsClamped(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "a.db")

	evs := make([]store.Event, 0, 30)
	for idx := range 30 {
		evs = append(evs, ev(sessionS, fmt.Sprintf("u%02d", idx), kindReply, "gopher", idx))
	}

	seed(t, wtr, sess(sessionS, projectP), evs...)

	limited := forQuery("gopher")
	limited.Limit = 1000

	res := search(t, openReader(t, path, "", projectP), limited)
	if res.Limit != store.MaxSearchLimit || len(res.Hits) != 30 || res.More {
		t.Errorf("clamped search: limit=%d hits=%d more=%v", res.Limit, len(res.Hits), res.More)
	}
}

func TestSearchTimeFilters(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "a.db")

	seed(t, wtr, sess(sessionS, projectP),
		ev(sessionS, uuidU1, kindReply, "walrus one", 0),    // 10:00:00 exactly
		ev(sessionS, uuidU2, kindReply, "walrus two", 3600)) // 11:00:00

	rdr := openReader(t, path, "", projectP)

	cases := []struct {
		since, until string
		want         int
	}{
		{"2026-12-01T10:00:00Z", "", 2}, // inclusive of the exact second despite the stored nanoseconds
		{"2026-12-01T10:00:01Z", "", 1},
		{"", "2026-12-01T11:00:00Z", 1}, // until is exclusive
		{"2026-12-01", "2026-12-02", 2},
		{"2026-12-02", "", 0},
	}

	for _, tcase := range cases {
		params := forQuery("walrus")
		params.Since, params.Until = tcase.since, tcase.until

		res := search(t, rdr, params)
		if len(res.Hits) != tcase.want {
			t.Errorf("since=%q until=%q: %d hits, want %d", tcase.since, tcase.until, len(res.Hits), tcase.want)
		}
	}

	bad := forQuery("walrus")
	bad.Since = "yesterday"

	_, err := rdr.Search(bg(), bad)
	if !errors.Is(err, store.ErrBadTime) {
		t.Errorf("bad since: err = %v", err)
	}
}

// TestSearchSinceAcceptsHitTS pins the round trip the server instructions
// rely on: the ts a hit prints, passed back as since, returns that hit and
// the later ones. The three events share one second, so a ts that lost its
// fractional part would also return the earlier hit.
func TestSearchSinceAcceptsHitTS(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "a.db")

	early := ev(sessionS, uuidU1, kindReply, "narwhal early", 0)
	middle := ev(sessionS, uuidU2, kindReply, "narwhal middle", 0)
	late := ev(sessionS, "u3", kindReply, "narwhal late", 0)
	early.TS = at(0).Add(250 * time.Millisecond)
	middle.TS = at(0).Add(623456789 * time.Nanosecond)
	late.TS = at(0).Add(750 * time.Millisecond)

	seed(t, wtr, sess(sessionS, projectP), early, middle, late)

	rdr := openReader(t, path, "", projectP)

	found := search(t, rdr, forQuery("narwhal"))

	var shown string

	for _, hit := range found.Hits {
		if hit.UUID == uuidU2 {
			shown = hit.TS
		}
	}

	if shown == "" {
		t.Fatal("middle hit not found")
	}

	// Hit.TS must be the value a response prints as ts=.
	if out := found.Render(store.Framed, metaNone()); !strings.Contains(out, " ts="+shown+" ") {
		t.Fatalf("rendered hits do not print ts=%s:\n%s", shown, out)
	}

	params := forQuery("narwhal")
	params.Since = shown

	got := hitIDs(search(t, rdr, params).Hits)
	want := []string{"s/" + uuidU2, "s/u3"}

	if !slices.Equal(got, want) {
		t.Errorf("since=%q: hits %v, want %v", shown, got, want)
	}
}

func TestSearchSyntaxRetry(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "a.db")

	seed(t, wtr, sess(sessionS, projectP),
		ev(sessionS, uuidU1, kindReply, "call pkg.Func in internal/store/db.go", 1),
		ev(sessionS, uuidU2, kindReply, `she said "hello world" loudly`, 2))

	rdr := openReader(t, path, "", projectP)

	cases := []struct {
		query, used string
		hits        int
	}{
		{textPkgFunc, `"pkg.Func"`, 1},
		{"internal/store/db.go", `"internal/store/db.go"`, 1},
		{`hello "world`, `"hello" """world"`, 1},
		{"foo:bar", `"foo:bar"`, 0},
		{"zzz AND", `"zzz" "AND"`, 0},
		{"loudly", "", 1}, // valid syntax is untouched
	}

	for _, tcase := range cases {
		res := search(t, rdr, forQuery(tcase.query))
		if res.QueryUsed != tcase.used || len(res.Hits) != tcase.hits {
			t.Errorf("%q: used %q with %d hits, want %q with %d", tcase.query, res.QueryUsed, len(res.Hits),
				tcase.used, tcase.hits)
		}
	}

	_, err := rdr.Search(bg(), forQuery("   "))
	if !errors.Is(err, store.ErrEmptyQuery) {
		t.Errorf("empty query: err = %v", err)
	}
}

func TestSearchWorstCaseSnippetIsBounded(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "a.db")

	// One 8 KiB "token" with the term inside: snippet() returns all of it.
	blob := strings.Repeat("x", 4000) + "needle" + strings.Repeat("y", 4000)
	seed(t, wtr, sess(sessionS, projectP),
		ev(sessionS, uuidU1, kindReply, blob, 1), ev(sessionS, uuidU2, kindReply, "needle", 2))

	params := forQuery("needle")
	params.Limit = store.MaxSearchLimit

	for _, hit := range search(t, openReader(t, path, "", projectP), params).Hits {
		if got := len([]rune(hit.Snippet)); got > store.MaxSnippetChars {
			t.Errorf("snippet of %s has %d chars", hit.UUID, got)
		}
	}
}
