package cli_test

import (
	"regexp"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

var (
	frameOpen  = regexp.MustCompile(`<<cluede-data ([A-Za-z0-9]+)>>`)
	frameClose = regexp.MustCompile(`<</cluede-data ([A-Za-z0-9]+)>>`)
)

// mode is one of the three ways a query command prints.
type mode struct {
	name   string
	opt    opts
	flags  []string
	framed bool
}

func modes() []mode {
	return []mode{
		{name: "plain on a terminal", opt: pipe().tty(), flags: nil, framed: false},
		{name: "framed on a pipe", opt: pipe(), flags: nil, framed: true},
		{name: "json", opt: pipe().tty(), flags: []string{"--json"}, framed: true},
	}
}

// assertFramed checks the preamble and that every frame closes with its own
// nonce; assertPlain checks there is neither.
func assertFramed(t *testing.T, text string) {
	t.Helper()

	if !strings.Contains(text, store.Preamble) {
		t.Errorf("no preamble in %q", text)
	}

	opens, closes := frameOpen.FindAllStringSubmatch(text, -1), frameClose.FindAllStringSubmatch(text, -1)
	if len(opens) == 0 || len(opens) != len(closes) {
		t.Fatalf("frames: %d opens, %d closes in %q", len(opens), len(closes), text)
	}

	nonce := opens[0][1]
	for idx := range opens {
		if opens[idx][1] != nonce || closes[idx][1] != nonce {
			t.Errorf("nonce differs within one response: %q, %q", opens[idx][1], closes[idx][1])
		}
	}
}

func assertPlain(t *testing.T, text string) {
	t.Helper()

	if strings.Contains(text, store.Preamble) || strings.Contains(text, "<<cluede-data") {
		t.Errorf("plain output has a frame: %q", text)
	}
}

func TestQueryCommandsInEveryMode(t *testing.T) {
	t.Parallel()

	har := newHarness(t)
	har.seed()

	queries := []struct {
		name string
		args []string
		want string
	}{
		{cmdList, []string{cmdList}, zebraTitle},
		{cmdSearch, []string{cmdSearch, "zebra"}, "config lives in etc"},
		{cmdRead, []string{cmdRead, sidA}, "where is the zebra config"},
		{cmdSQL, []string{cmdSQL, "SELECT title FROM sessions WHERE id = '" + sidA + "'"}, zebraTitle},
	}

	for _, query := range queries {
		for _, mod := range modes() {
			t.Run(query.name+" "+mod.name, func(t *testing.T) {
				t.Parallel()

				args := append([]string{query.args[0]}, mod.flags...)
				args = append(args, query.args[1:]...)

				got := har.runWith(mod.opt, args...)
				if got.code != 0 || got.errOut != "" {
					t.Fatalf("code %d, stderr %q, stdout %q", got.code, got.errOut, got.out)
				}

				if !strings.Contains(got.out, query.want) {
					t.Errorf("output lacks %q: %q", query.want, got.out)
				}

				if !strings.Contains(got.out, "synced_at") || strings.Contains(got.out, `"never"`) {
					t.Errorf("no sync time in %q", got.out)
				}

				if mod.framed {
					assertFramed(t, got.out)
				} else {
					assertPlain(t, got.out)
				}
			})
		}
	}
}

func TestQueriesScopeToTheWorkingDirectoryProject(t *testing.T) {
	t.Parallel()

	har := newHarness(t)
	har.seed()

	here := har.run("list")
	if !strings.Contains(here.out, sidA) || strings.Contains(here.out, sidC) {
		t.Errorf("list from /work/pub: %q", here.out)
	}

	all := har.run("list", "--project", "*")
	if !strings.Contains(all.out, sidA) || !strings.Contains(all.out, sidC) {
		t.Errorf("list --project *: %q", all.out)
	}

	elsewhere := har.runWith(pipe().in(cwdOther), "search", "giraffe")
	if !strings.Contains(elsewhere.out, "feeding schedule") {
		t.Errorf("search from /work/other: %q", elsewhere.out)
	}

	if hidden := har.run("search", "giraffe"); strings.Contains(hidden.out, "feeding schedule") {
		t.Errorf("search from /work/pub found another project: %q", hidden.out)
	}

	byID := har.run("search", "--session", sidC, "giraffe")
	if !strings.Contains(byID.out, "feeding schedule") {
		t.Errorf("search --session: %q", byID.out)
	}
}

func TestSearchJoinsWordsAndFiltersKinds(t *testing.T) {
	t.Parallel()

	har := newHarness(t)
	har.seed()

	got := har.run("search", "--kinds", "prompt", "zebra", "config")
	if !strings.Contains(got.out, "where is the") || strings.Contains(got.out, "lives in etc") {
		t.Errorf("--kinds prompt: %q", got.out)
	}
}

func TestReadWindowFlags(t *testing.T) {
	t.Parallel()

	har := newHarness(t)
	har.seed()

	one := har.run("read", "--uuid", "u2", "--rows-before", "0", "--rows-after", "0", sidA)
	if !strings.Contains(one.out, "lives in etc") || strings.Contains(one.out, "where is the zebra config") {
		t.Errorf("--uuid with no context: %q", one.out)
	}

	both := har.run("read", "--uuid", "u2", "--rows-before", "1", sidA)
	if !strings.Contains(both.out, "where is the zebra config") {
		t.Errorf("--rows-before 1: %q", both.out)
	}

	first := har.run("read", "--from", "0", "--to", "0", sidA)
	if !strings.Contains(first.out, "where is the zebra config") || strings.Contains(first.out, "lives in etc") {
		t.Errorf("--from 0 --to 0: %q", first.out)
	}
}

func TestQueryErrorsAreRenderedOnStdout(t *testing.T) {
	t.Parallel()

	har := newHarness(t)
	har.seed()

	for _, mod := range modes() {
		t.Run(mod.name, func(t *testing.T) {
			t.Parallel()

			args := append([]string{cmdSearch}, mod.flags...)
			got := har.runWith(mod.opt, append(args, "--since", "not-a-date", "zebra")...)

			if got.code != 1 || got.errOut != "" || !strings.Contains(got.out, "bad_time") {
				t.Errorf("code %d, stderr %q, stdout %q", got.code, got.errOut, got.out)
			}

			if mod.framed {
				assertFramed(t, got.out)
			} else {
				assertPlain(t, got.out)
			}
		})
	}

	missing := har.run("read", sidB)
	if missing.code != 1 || !strings.Contains(missing.out, "not_found") {
		t.Errorf("read of an unknown session: code %d, %q", missing.code, missing.out)
	}
}

func TestQueriesSyncFirst(t *testing.T) {
	t.Parallel()

	har := newHarness(t)
	har.seed()

	rec := rec{sess: sidA, cwd: cwdPub}
	har.appendTo(mainRel(sidA), rec.prompt("u3", 20, "a fresh note about the quokka"))

	got := har.run("search", "quokka")
	if !strings.Contains(got.out, "fresh note about the") || !strings.Contains(got.out, "stale: false") {
		t.Errorf("search did not see a new record: %q", got.out)
	}
}

func TestQueriesNeedAnIndex(t *testing.T) {
	t.Parallel()

	har := newHarness(t)

	for _, cmd := range [][]string{{cmdList}, {cmdSearch, "x"}, {cmdRead, sidA}, {cmdSQL, "SELECT 1"}} {
		got := har.run(cmd...)
		if got.code != 1 || got.out != "" || !strings.Contains(got.errOut, `"cluede sync"`) {
			t.Errorf("%v: code %d, stdout %q, stderr %q", cmd, got.code, got.out, got.errOut)
		}
	}

	// The failed query must not have created the index: that is the job of
	// "cluede sync".
	if got := har.run("list"); !strings.Contains(got.errOut, "no index yet") {
		t.Errorf("a query created the index: %q", got.errOut)
	}
}

func TestIsolationChangeNeedsReindex(t *testing.T) {
	t.Parallel()

	har := newHarness(t)
	har.seed()
	har.writeConfig(`{"isolate": ["` + cwdPub + `"]}`)

	for _, cmd := range [][]string{{cmdList}, {cmdSync}} {
		got := har.run(cmd...)
		if got.code != 1 || !strings.Contains(got.errOut, `"cluede reindex"`) {
			t.Errorf("%v: code %d, stderr %q", cmd, got.code, got.errOut)
		}
	}

	rebuilt := har.run("reindex")
	if rebuilt.code != 0 || !strings.Contains(rebuilt.out, "reindex: complete") {
		t.Fatalf("reindex: code %d, stdout %q, stderr %q", rebuilt.code, rebuilt.out, rebuilt.errOut)
	}

	if got := har.run("list"); got.code != 0 || !strings.Contains(got.out, sidA) {
		t.Errorf("list after reindex: code %d, %q, %q", got.code, got.out, got.errOut)
	}
}
