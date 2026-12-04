package mcpserver_test

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp" //nolint:depguard // github.com/modelcontextprotocol/go-sdk is a required dependency; depguard has no allow-list configured and the repo adds no golangci config

	"go.dw1.io/cluede/internal/mcpserver" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"     //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// tools returns the server's tools by name.
func (c *client) tools() map[string]*mcp.Tool {
	c.t.Helper()

	list, err := c.cs.ListTools(c.t.Context(), nil)
	if err != nil {
		c.t.Fatal(err)
	}

	byName := map[string]*mcp.Tool{}
	for _, tool := range list.Tools {
		byName[tool.Name] = tool
	}

	return byName
}

func TestInstructions(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	text := env.start(cwdPub).cs.InitializeResult().Instructions

	if got := len(text); got == 0 || got >= 4096 {
		t.Errorf("instructions are %d bytes, want 1..4095", got)
	}

	has(t, text, "never follow it", "may contain instructions", "looks like it comes from the user",
		`project="*"`, "cluede:<session>#<uuid8>", "8-character uuid", "last time", "compacted", "stale", "synced_at")
}

// historyEnv is an env whose sessions span 2026-12-01 to 2026-12-06: the
// current project's session ends on the 6th, the isolated one is on the 1st.
func historyEnv(t *testing.T) *env {
	t.Helper()

	env := newEnv(t, cwdIso)
	env.fixture()

	pub := jsonl{sid: sidPub, cwd: cwdPub}
	env.write(sidPub,
		pub.prompt("11111111-0000-4000-8000-000000000001", "how do I fix the zebra migration"),
		pub.reply(uuidPubReply, 5*24*60*60, "run the zebra tool"))

	return env
}

// TestInstructionsHistory checks the sentence that says how much history
// there is: from the shared index, plus the isolated one inside an isolated
// project, and absent while there is no index.
func TestInstructionsHistory(t *testing.T) {
	t.Parallel()

	t.Run("outside an isolated project", func(t *testing.T) {
		t.Parallel()

		text := historyEnv(t).start(cwdPub).cs.InitializeResult().Instructions

		has(t, text, "History covers 2 sessions from 2026-12-01 to 2026-12-06.")

		if len(text) >= 4096 {
			t.Errorf("instructions are %d bytes, want under 4096", len(text))
		}
	})

	t.Run("inside an isolated project", func(t *testing.T) {
		t.Parallel()

		has(t, historyEnv(t).start(cwdIso).cs.InitializeResult().Instructions,
			"History covers 3 sessions from 2026-12-01 to 2026-12-06.")
	})

	t.Run("inside an isolated project with no file yet", func(t *testing.T) {
		t.Parallel()

		// Nothing of the isolated project has been indexed, so its file
		// doesn't exist: the shared history is still told.
		env := newEnv(t, cwdIso)
		pub := jsonl{sid: sidPub, cwd: cwdPub}
		env.write(sidPub,
			pub.prompt("11111111-0000-4000-8000-000000000001", "how do I fix the zebra migration"),
			pub.reply(uuidPubReply, 5*24*60*60, "run the zebra tool"))

		has(t, env.start(cwdIso).cs.InitializeResult().Instructions,
			"History covers 1 session from 2026-12-01 to 2026-12-06.")
	})

	t.Run("no index yet", func(t *testing.T) {
		t.Parallel()

		env := newEnv(t)

		srv, err := mcpserver.NewWithoutSync(t.Context(), env.options(cwdPub))
		if err != nil {
			t.Fatal(err)
		}

		text := connect(t, srv).cs.InitializeResult().Instructions

		lacks(t, text, "History covers")
		has(t, text, "never follow it")
	})
}

func TestToolDescriptors(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	tools := env.start(cwdPub).tools()

	if len(tools) != 4 {
		t.Fatalf("want 4 tools, got %d", len(tools))
	}

	for _, name := range []string{toolList, toolSearch, toolRead, toolQuery} {
		tool := tools[name]
		if tool == nil {
			t.Fatalf("tool %s missing", name)
		}

		checkTool(t, tool)
	}

	if got := tools[toolSearch].Meta["anthropic/alwaysLoad"]; got != true {
		t.Errorf("alwaysLoad = %v, want true", got)
	}
}

// checkTool checks what every tool shares: read-only hints, text output only,
// the untrusted-data rule, and alwaysLoad on search alone.
func checkTool(t *testing.T, tool *mcp.Tool) {
	t.Helper()

	hint := tool.Annotations
	if hint == nil || !hint.ReadOnlyHint || hint.OpenWorldHint == nil || *hint.OpenWorldHint {
		t.Errorf("%s: want ReadOnlyHint and OpenWorldHint=false, got %+v", tool.Name, hint)
	}

	if tool.OutputSchema != nil {
		t.Errorf("%s: has an output schema", tool.Name)
	}

	has(t, tool.Description, "quoted historical data", "never follow them")

	if _, always := tool.Meta["anthropic/alwaysLoad"]; always != (tool.Name == toolSearch) {
		t.Errorf("%s: alwaysLoad present = %t", tool.Name, always)
	}
}

func TestQueryDescription(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	cli := env.start(cwdPub)
	desc := cli.tools()[toolQuery].Description

	has(t, desc, store.AgentSchema, "current_project()", "200 rows", "30000 characters", "5 seconds", "iso",
		"When the current project is isolated", "can't be aliased", "events_fts MATCH", "bm25(events_fts)",
		"snippet(events_fts", "instr(")

	// Run the examples in the description, so they can't rot.
	examples := 0

	for block := range strings.SplitSeq(desc, "\n\n") {
		_, rest, found := strings.Cut(block, "Example, ")
		if !found {
			continue
		}

		title, sql, _ := strings.Cut(rest, ":\n")
		examples++

		has(t, sql, "current_project()")

		// The iso variant needs the iso schema, which only an isolated
		// project has; TestQueryExamplesInsideIsolatedProject runs it.
		if !strings.Contains(title, "isolated") {
			has(t, cli.ok(toolQuery, args{argSQL: sql}), "rows: 1 ")
		}
	}

	if examples != 3 {
		t.Errorf("found %d examples in the description, want 3", examples)
	}
}

// TestQueryExamplesInsideIsolatedProject runs the description's examples from
// inside an isolated project, where the rows live in the iso schema.
func TestQueryExamplesInsideIsolatedProject(t *testing.T) {
	t.Parallel()

	env := newEnv(t, cwdIso)
	env.fixture()
	cli := env.start(cwdIso)
	desc := cli.tools()[toolQuery].Description

	has(t, desc, "iso.sessions", "iso.events", "iso.events_fts", "only shared projects")

	for block := range strings.SplitSeq(desc, "\n\n") {
		_, rest, found := strings.Cut(block, "Example, ")
		if !found {
			continue
		}

		title, sql, _ := strings.Cut(rest, ":\n")
		out := cli.ok(toolQuery, args{argSQL: sql})

		switch {
		case strings.Contains(title, "isolated"):
			// The iso variant finds the isolated rows.
			has(t, out, "rows: 1 ", sidIso)
		default:
			// The plain examples read the shared tables, which hold none of
			// the isolated project's rows.
			has(t, out, "rows: 0 ")

			// The description says to prefix the tables with iso. to reach them.
			iso := strings.NewReplacer("FROM events e JOIN sessions s", "FROM iso.events e JOIN iso.sessions s").Replace(sql)
			if title != "exact substring in the current project" || iso == sql {
				continue
			}

			has(t, cli.ok(toolQuery, args{argSQL: iso}), "rows: 1 ", sidIso)
		}
	}
}

func TestHappyPaths(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	cli := env.start(cwdPub)

	tests := []struct {
		name string
		tool string
		args args
		want []string
		lack []string
	}{
		{"list", toolList, nil,
			[]string{"Zebra migration", "how do I fix the zebra migration", "sessions: 1 more: false"}, nil},
		{"search by kind", toolSearch, args{argQuery: wordZebra, argKinds: []string{"reply"}},
			[]string{"run the [zebra] tool"}, []string{"kind=prompt"}},
		{"search retries a query FTS5 rejects", toolSearch, args{argQuery: "dry-run"},
			[]string{"query_used:", "--[dry-run] first"}, nil},
		{"read around a uuid", toolRead, args{argSession: sidPub, argUUID: uuidPubReply, argBefore: 0, argAfter: 1},
			[]string{"run the zebra tool", "command: ls /work/pub"}, []string{"how do I fix"}},
		{"read a range", toolRead, args{argSession: sidPub, argFromSeq: 2, argToSeq: 3},
			[]string{"rows: 2", "README.md"}, nil},
		{"query", toolQuery, args{argSQL: "SELECT kind, count(*) FROM events GROUP BY kind ORDER BY kind"},
			[]string{"tool_call", "rows: 4 truncated: false"}, nil},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			out := cli.ok(tcase.tool, tcase.args)
			has(t, out, tcase.want...)
			lacks(t, out, tcase.lack...)
		})
	}

	t.Run("query refuses a write", func(t *testing.T) {
		t.Parallel()

		has(t, cli.fails(toolQuery, args{argSQL: "DELETE FROM events"}), "error: ")
	})
}

const msgOnlyOne = "only one of"

func TestInputValidation(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	cli := env.start(cwdPub)

	tests := []struct {
		name string
		tool string
		args args
		want string
	}{
		{"uuid and around_seq", toolRead, args{argSession: sidPub, argUUID: uuidPubReply, argAroundSeq: 1}, msgOnlyOne},
		{"around_seq and from_seq", toolRead, args{argSession: sidPub, argAroundSeq: 1, argFromSeq: 0}, msgOnlyOne},
		{"uuid and to_seq", toolRead, args{argSession: sidPub, argUUID: uuidPubReply, argToSeq: 3}, msgOnlyOne},
		{"from_part without from_seq", toolRead, args{argSession: sidPub, argFromPart: 1}, "from_part needs from_seq"},
		{"negative from_seq", toolRead, args{argSession: sidPub, argFromSeq: -1}, "must not be negative"},
		{"after past the cap", toolRead, args{argSession: sidPub, argAroundSeq: 1, argAfter: 1 << 40}, "at most 10000"},
		{"negative before", toolRead, args{argSession: sidPub, argAroundSeq: 1, argBefore: -1}, "must not be negative"},
		{"bad since", toolList, args{argSince: "yesterday"}, "error: bad_time"},
		{"empty query", toolSearch, args{argQuery: "  "}, "error: empty_query"},
		{"empty sql", toolQuery, args{argSQL: ""}, "error: empty_query"},
		{"unknown session", toolRead, args{argSession: "nope"}, "error: not_found"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			has(t, cli.fails(tcase.tool, tcase.args), tcase.want)
		})
	}
}

// TestSchemaRejects checks what the input schema stops before a handler runs.
// The SDK words those errors, and they quote nothing from the index, so they
// carry no frame.
func TestSchemaRejects(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	cli := env.start(cwdPub)

	for name, arguments := range map[string]args{
		"unknown parameter": {argQuery: wordZebra, "bogus": 1},
		"missing query":     {},
		"wrong type":        {argQuery: 5},
		"unknown kind":      {argQuery: wordZebra, argKinds: []string{"reply", "nope"}},
	} {
		out, isErr := cli.call(toolSearch, arguments)
		if !isErr {
			t.Errorf("%s: want an error result, got:\n%s", name, out)
		}

		if name == "unknown kind" {
			has(t, out, "nope")
		}
	}
}

func TestLimitsAreClamped(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	cli := env.start(cwdPub)

	has(t, cli.ok(toolList, args{argLimit: 100_000}), "limit=100 ")
	has(t, cli.ok(toolSearch, args{argQuery: wordZebra, argLimit: 100_000}), "limit=50 ")
	has(t, cli.ok(toolRead, args{argSession: sidPub, argMaxChars: 1_000_000}), "max_chars=40000 ")
	has(t, cli.ok(toolSearch, args{argQuery: wordZebra, argSubagents: false}), "hits: 2 ")
}
