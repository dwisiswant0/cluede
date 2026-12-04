package transcript_test

import (
	"bytes"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/transcript" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

//nolint:gochecknoglobals // go test flags are registered at package level
var update = flag.Bool("update", false, "rewrite golden files")

const (
	sessionID     = "11111111-1111-4111-8111-111111111111"
	otherID       = "22222222-2222-4222-8222-222222222222"
	toolBash      = "Bash"
	toolRead      = "Read"
	toolGrep      = "Grep"
	toolNotebook  = "NotebookEdit"
	toolMultiEdit = "MultiEdit"
	badInput      = `"oops"`
	abGo          = "/a/b.go"
	agentID       = "a1b2c3"
	mainRepo      = "/work/repo"
	branch        = "main"
	jsonNull      = "null"
	newTitle      = "new"
)

type (
	toolNameFunc      = func(string) (string, bool)
	readPersistedFunc = func(string) (string, bool)
)

// options builds a fully populated Options; nil funcs are left unset.
func options(sid string, toolName toolNameFunc, read readPersistedFunc) transcript.Options {
	return transcript.Options{SessionID: sid, ToolName: toolName, ReadPersisted: read}
}

func noOptions() transcript.Options { return options("", nil, nil) }

// readPersisted stands in for the tool-results files of the fixture session.
func readPersisted(path string) (string, bool) {
	const bigFound = "/home/u/.claude/projects/-work-repo/" + sessionID + "/tool-results/bigfound.txt"
	if path == bigFound {
		return "FULL LOG LINE 1\nFULL LOG LINE 2", true
	}

	return "", false
}

func toolLookup(id string) (string, bool) {
	if id == "toolu_late1" {
		return toolBash, true
	}

	return "", false
}

func fixtureOptions() transcript.Options { return options(sessionID, toolLookup, readPersisted) }

type parsed struct {
	events []transcript.Event
	errs   map[int]error // 1-based line number
	parser *transcript.Parser
}

// parseFile feeds a file to a Parser the way ingest does: split on '\n' only.
func parseFile(t *testing.T, path string, opts transcript.Options) parsed {
	t.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // path is a fixture name chosen by the test
	if err != nil {
		t.Fatal(err)
	}

	res := parsed{events: nil, errs: map[int]error{}, parser: transcript.NewParser(opts)}

	for idx, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
		evs, err := res.parser.ParseLine(line)
		if err != nil {
			res.errs[idx+1] = err
		}

		res.events = append(res.events, evs...)
	}

	return res
}

func TestParseSessionGolden(t *testing.T) {
	t.Parallel()

	res := parseFile(t, "testdata/session.jsonl", fixtureOptions())

	var out strings.Builder

	for _, ev := range res.events {
		fmt.Fprintf(&out, "%s %s block=%d tool=%q id=%q ts=%s cwd=%s parent=%q path=%q command=%q\n  %q\n",
			ev.UUID, ev.Kind, ev.Block, ev.Tool, ev.ToolUseID,
			ev.Timestamp.Format(time.RFC3339Nano), ev.CWD, ev.ParentUUID, ev.Path, ev.Command, ev.Text)
	}

	const golden = "testdata/session.golden"

	if *update {
		err := os.WriteFile(golden, []byte(out.String()), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}

	if got := out.String(); got != string(want) {
		t.Errorf("events differ from %s (run with -update to accept)\ngot:\n%s", golden, got)
	}
}

func TestParseSessionErrorsAndUnknownTypes(t *testing.T) {
	t.Parallel()

	res := parseFile(t, "testdata/session.jsonl", fixtureOptions())

	if len(res.errs) != 1 || res.errs[13] == nil {
		t.Errorf("errors = %v, want exactly line 13 (the truncated record)", res.errs)
	}

	want := map[string]int{"brand-new-type": 2}
	if got := res.parser.UnknownTypes(); !maps.Equal(got, want) {
		t.Errorf("UnknownTypes() = %v, want %v", got, want)
	}
}

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()

	parsedTime, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}

	return parsedTime
}

func TestParseSessionMeta(t *testing.T) {
	t.Parallel()

	res := parseFile(t, "testdata/session.jsonl", fixtureOptions())
	meta := res.parser.Meta()

	checks := []struct {
		name      string
		got, want any
	}{
		{"Title", meta.Title, "Fix the cache race in a.go"},
		{"PRURLs", meta.PRURLs, []string{"https://github.com/example/repo/pull/7"}},
		{"ParentID", meta.ParentID, otherID},
		{"FirstPrompt", meta.FirstPrompt, "fix the flaky test in a.go"},
		{"FilesTouched", meta.FilesTouched, []string{mainRepo + "/a.go", mainRepo + "/b.go"}},
		{"CWD", meta.CWD, mainRepo},
		{"GitBranch", meta.GitBranch, branch},
		// Skipped record types (attachment, api-request) carry earlier times
		// and other cwds that must not leak into the range.
		{"StartedAt", meta.StartedAt, mustTime(t, "2025-12-31T23:00:00Z")},
		{"EndedAt", meta.EndedAt, mustTime(t, "2026-01-01T10:08:00Z")},
		{"NPrompts", meta.NPrompts, 4},
		{"NEvents", meta.NEvents, len(res.events)},
		{"CWDFirstSeen", fmt.Sprint(meta.CWDFirstSeen), fmt.Sprint(map[string]time.Time{
			mainRepo:      mustTime(t, "2026-01-01T10:00:00Z"),
			"/work/other": mustTime(t, "2025-12-31T23:00:00Z"),
		})},
	}
	for _, check := range checks {
		if fmt.Sprint(check.got) != fmt.Sprint(check.want) {
			t.Errorf("%s = %v, want %v", check.name, check.got, check.want)
		}
	}
}

func TestMetaIsACopy(t *testing.T) {
	t.Parallel()

	res := parseFile(t, "testdata/session.jsonl", fixtureOptions())
	meta := res.parser.Meta()
	meta.FilesTouched[0] = "mutated"
	meta.CWDFirstSeen["/x"] = time.Time{}

	if again := res.parser.Meta(); again.FilesTouched[0] == "mutated" || len(again.CWDFirstSeen) != 2 {
		t.Error("Meta() shares state with the Parser")
	}
}

func TestSelfEchoOmitsResult(t *testing.T) {
	t.Parallel()

	res := parseFile(t, "testdata/session.jsonl", fixtureOptions())
	seen := false

	for _, event := range res.events {
		if strings.Contains(event.Text, "TOP-SECRET-CANARY") {
			t.Fatalf("own-tool output was indexed: %+v", event)
		}

		if event.ToolUseID == "toolu_self1" && event.Kind == transcript.KindToolResult {
			seen = true

			if event.Text != transcript.OmittedText {
				t.Errorf("own-tool result text = %q, want %q", event.Text, transcript.OmittedText)
			}
		}
	}

	if !seen {
		t.Error("fixture has no own-tool result")
	}
}

func TestIsOwnTool(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want bool
	}{
		{"mcp__cluede__sessions_search", true},
		{"mcp__cluede__sessions_list", true},
		{"mcp__cluede__sessions_read", true},
		{"mcp__cluede__sessions_query", true},
		{"mcp__plugin_cluede_cluede__sessions_query", true},
		{"mcp__cluede__sessions_delete", false},
		{"mcp__other__sessions_search", false},
		{"mcp__cluede__", false},
		{"mcp__cluede", false},
		{"sessions_search", false},
		{toolBash, false},
		{"", false},
	}
	for _, test := range tests {
		if got := transcript.IsOwnTool(test.name); got != test.want {
			t.Errorf("IsOwnTool(%q) = %v, want %v", test.name, got, test.want)
		}
	}
}

// line builds one record line from a JSON fragment of its fields.
func line(fields string) []byte {
	return []byte(`{"uuid":"u1","timestamp":"2026-01-01T00:00:00Z",` + fields + `}`)
}

func userLine(content string) string { return `"type":"user","message":{"content":` + content + `}` }

func assistantLine(content string) string {
	return `"type":"assistant","message":{"content":` + content + `}`
}

func toolResultLine(content string) []byte {
	return line(userLine(`[{"type":"tool_result","tool_use_id":"t","content":` + content + `}]`))
}

func oneLine(t *testing.T, input []byte) []transcript.Event {
	t.Helper()

	evs, err := transcript.NewParser(noOptions()).ParseLine(input)
	if err != nil {
		t.Fatal(err)
	}

	return evs
}

func TestPromptEligibility(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		fields string
		want   []string // prompt texts
	}{
		{"string", userLine(`"hi"`), []string{"hi"}},
		{
			"text blocks",
			userLine(`[{"type":"text","text":"a"},{"type":"image"},{"type":"text","text":"b"}]`),
			[]string{"a", "b"},
		},
		{"empty text", userLine(`[{"type":"text","text":""}]`), nil},
		{"human origin", `"origin":{"kind":"human"},` + userLine(`"hi"`), []string{"hi"}},
		{"task notification", `"origin":{"kind":"task-notification"},` + userLine(`"x"`), nil},
		{"peer", `"origin":{"kind":"peer"},` + userLine(`"x"`), nil},
		{"isMeta", `"isMeta":true,` + userLine(`"x"`), nil},
		{"unsupported content", userLine(`42`), nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var got []string

			for _, ev := range oneLine(t, line(test.fields)) {
				if ev.Kind != transcript.KindPrompt {
					t.Errorf("unexpected kind %s", ev.Kind)
				}

				got = append(got, ev.Text)
			}

			if !slices.Equal(got, test.want) {
				t.Errorf("prompts = %q, want %q", got, test.want)
			}
		})
	}
}

func TestNPromptsCountsRecords(t *testing.T) {
	t.Parallel()

	parser := transcript.NewParser(noOptions())

	for _, input := range []string{
		`{"type":"user","message":{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}`,
		`{"type":"user","isMeta":true,"message":{"content":"meta"}}`,
		`{"type":"user","message":{"content":"c"}}`,
	} {
		_, err := parser.ParseLine([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
	}

	if meta := parser.Meta(); meta.NPrompts != 2 || meta.NEvents != 3 || meta.FirstPrompt != "a" {
		t.Errorf("NPrompts=%d NEvents=%d FirstPrompt=%q, want 2, 3, \"a\"", meta.NPrompts, meta.NEvents, meta.FirstPrompt)
	}
}

func TestToolCallRendering(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		tool  string
		input string
		want  string
	}{
		{"bash", toolBash, `{"command":"ls -l","description":"List","timeout":5}`, "command: ls -l\ndescription: List"},
		{"bash without description", toolBash, `{"command":"ls"}`, "command: ls"},
		{
			"edit", "Edit", `{"file_path":"/a","old_string":"x","new_string":"y","replace_all":true}`,
			"file_path: /a\nold_string: x\nnew_string: y",
		},
		{"write", "Write", `{"file_path":"/a","content":"l1\nl2"}`, "file_path: /a\ncontent: l1\nl2"},
		{"read", toolRead, `{"file_path":"/a","offset":3}`, "file_path: /a"},
		{"other tool compacts", toolGrep, `{ "pattern" : "x",  "path":"." }`, `{"pattern":"x","path":"."}`},
		{"mcp tool compacts", "mcp__s__t", `{"a": [1, 2]}`, `{"a":[1,2]}`},
		{"null input", "Task", jsonNull, jsonNull},
		{"listed tool, non-object input", toolBash, badInput, badInput},
		{"listed tool, non-string field", toolBash, `{"command":["a", "b"]}`, `command: ["a","b"]`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			block := `[{"type":"tool_use","id":"toolu_1","name":"` + test.tool + `","input":` + test.input + `}]`

			evs := oneLine(t, line(assistantLine(block)))
			if len(evs) != 1 {
				t.Fatalf("got %d events, want 1", len(evs))
			}

			ev := evs[0]
			if ev.Kind != transcript.KindToolCall || ev.Tool != test.tool || ev.ToolUseID != "toolu_1" || ev.Text != test.want {
				t.Errorf("event = %+v, want call to %s with text %q", ev, test.tool, test.want)
			}
		})
	}
}

func TestToolCallRawFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		tool        string
		input       string
		wantPath    string
		wantCommand string
	}{
		{"bash", toolBash, `{"command":"cat .env","description":"d"}`, "", "cat .env"},
		{"read", toolRead, `{"file_path":"/a/b.go"}`, abGo, ""},
		{"write", "Write", `{"file_path":"/a/b.go","content":"x"}`, abGo, ""},
		{"edit", "Edit", `{"file_path":"/a/b.go","old_string":"x","new_string":"y"}`, abGo, ""},
		{"notebook", toolNotebook, `{"notebook_path":"/a/n.ipynb","new_source":"x"}`, "/a/n.ipynb", ""},
		{"unlisted tool with file_path", toolMultiEdit, `{"file_path":"/a/m.go","edits":[]}`, "/a/m.go", ""},
		{"command of another tool is not Bash's", "Task", `{"command":"x"}`, "", ""},
		{"grep path", toolGrep, `{"pattern":"KEY","path":".env"}`, ".env", ""},
		{"glob path", "Glob", `{"pattern":"*.pem","path":"/home/u/.ssh"}`, "/home/u/.ssh", ""},
		{"file_path wins over path", toolMultiEdit, `{"file_path":"/a/m.go","path":"/other"}`, "/a/m.go", ""},
		{"notebook_path wins over path", toolNotebook, `{"notebook_path":"/a/n.ipynb","path":"/other"}`, "/a/n.ipynb", ""},
		{"non-string path falls through", toolGrep, `{"file_path":1,"path":"src"}`, "src", ""},
		{"no path", toolGrep, `{"pattern":"x"}`, "", ""},
		{"non-string path", toolRead, `{"file_path":["a"]}`, "", ""},
		{"non-object input", toolBash, badInput, "", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			block := `[{"type":"tool_use","id":"toolu_1","name":"` + test.tool + `","input":` + test.input + `}]`

			evs := oneLine(t, line(assistantLine(block)))
			if len(evs) != 1 || evs[0].Path != test.wantPath || evs[0].Command != test.wantCommand {
				t.Errorf("events = %+v, want path %q and command %q", evs, test.wantPath, test.wantCommand)
			}
		})
	}
}

func TestFilesTouchedIgnoresOtherPaths(t *testing.T) {
	t.Parallel()

	parser := transcript.NewParser(noOptions())

	for _, call := range []struct{ tool, input string }{
		{toolGrep, `{"pattern":"KEY","path":".env"}`},
		{"Glob", `{"pattern":"*.go","path":"/src"}`},
		{toolNotebook, `{"notebook_path":"/a/n.ipynb"}`},
		{toolMultiEdit, `{"file_path":"/a/m.go"}`},
		{toolRead, `{"file_path":"/a/read.go"}`},
	} {
		block := `[{"type":"tool_use","id":"t","name":"` + call.tool + `","input":` + call.input + `}]`

		_, err := parser.ParseLine(line(assistantLine(block)))
		if err != nil {
			t.Fatal(err)
		}
	}

	if got, want := parser.Meta().FilesTouched, []string{"/a/read.go"}; !slices.Equal(got, want) {
		t.Errorf("FilesTouched = %q, want %q", got, want)
	}
}

func TestRawFieldsOnlyOnToolCalls(t *testing.T) {
	t.Parallel()

	res := parseFile(t, "testdata/session.jsonl", fixtureOptions())

	for _, event := range res.events {
		if event.Kind != transcript.KindToolCall && (event.Path != "" || event.Command != "") {
			t.Errorf("%s event carries path/command: %+v", event.Kind, event)
		}
	}
}

func TestToolCallWithoutInputField(t *testing.T) {
	t.Parallel()

	evs := oneLine(t, line(assistantLine(`[{"type":"tool_use","id":"t","name":"Task"}]`)))
	if len(evs) != 1 || evs[0].Text != "{}" {
		t.Errorf("events = %+v, want one call with text {}", evs)
	}
}

func TestToolResultText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"string", `"out"`, "out"},
		{"empty string", `""`, ""},
		{
			"text and image",
			`[{"type":"text","text":"a"},{"type":"image","source":{"data":"AAAA"}},{"type":"text","text":"b"}]`,
			"a\n[image]\nb",
		},
		{"image only", `[{"type":"image"}]`, "[image]"},
		{"tool reference is dropped", `[{"type":"tool_reference","tool_name":"X"}]`, ""},
		{"null", jsonNull, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			evs := oneLine(t, toolResultLine(test.content))
			if len(evs) != 1 || evs[0].Kind != transcript.KindToolResult || evs[0].Text != test.want {
				t.Errorf("events = %+v, want one tool_result with text %q", evs, test.want)
			}
		})
	}
}

func TestToolNameResolution(t *testing.T) {
	t.Parallel()

	parser := transcript.NewParser(options("", toolLookup, nil))
	call := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_mem","name":"Read","input":{}}]}}`

	_, err := parser.ParseLine([]byte(call))
	if err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]string{"toolu_mem": toolRead, "toolu_late1": toolBash, "toolu_unknown": ""} {
		input := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"x"}]}}`

		evs, err := parser.ParseLine([]byte(input))
		if err != nil || len(evs) != 1 || evs[0].Tool != want {
			t.Errorf("result for %s: events=%+v err=%v, want tool %q", id, evs, err, want)
		}
	}
}

func TestPersistedOutput(t *testing.T) {
	t.Parallel()

	const dir = "/p/sid/tool-results/"

	wrapper := func(path string) string {
		return "<persisted-output>\nOutput too large (38.4KB). Full output saved to: " + path +
			"\n\nPreview (first 2KB):\nHEAD\n...\n</persisted-output>"
	}
	unterminated := "<persisted-output>\nOutput too large (1KB). Full output saved to: " + dir + "ok.txt\n"
	traversal := wrapper("/p/sid/tool-results/../../../etc/x.txt")

	tests := []struct {
		name      string
		text      string
		want      string
		wantReads int
	}{
		{"found", wrapper(dir + "ok.txt"), "FULL", 1},
		{"trailing text stays", wrapper(dir+"ok.txt") + "\nShell cwd was reset", "FULL\nShell cwd was reset", 1},
		{"leading text stays", "note\n" + wrapper(dir+"ok.txt"), "note\nFULL", 1},
		{"not found keeps wrapper", wrapper(dir + "gone.txt"), wrapper(dir + "gone.txt"), 1},
		{"plain text", "nothing special", "nothing special", 0},
		{"unterminated wrapper", unterminated, unterminated, 0},
		{"not a tool-results dir", wrapper("/etc/passwd"), wrapper("/etc/passwd"), 0},
		{"not a txt file", wrapper(dir + "ok.json"), wrapper(dir + "ok.json"), 0},
		{"relative path", wrapper("tool-results/ok.txt"), wrapper("tool-results/ok.txt"), 0},
		{"traversal", traversal, traversal, 0},
		{"nested under tool-results", wrapper(dir + "sub/ok.txt"), wrapper(dir + "sub/ok.txt"), 0},
	}
	for _, test := range tests {
		reads := 0
		opts := options("", nil, func(path string) (string, bool) {
			reads++

			return "FULL", path == dir+"ok.txt"
		})

		evs, err := transcript.NewParser(opts).ParseLine(toolResultLine(jsonString(test.text)))
		if err != nil || len(evs) != 1 {
			t.Fatalf("%s: events=%+v err=%v", test.name, evs, err)
		}

		if evs[0].Text != test.want || reads != test.wantReads {
			t.Errorf("%s: text=%q reads=%d, want %q and %d reads", test.name, evs[0].Text, reads, test.want, test.wantReads)
		}
	}
}

func TestPersistedOutputWithoutReader(t *testing.T) {
	t.Parallel()

	text := "<persisted-output>\nOutput too large (1KB). Full output saved to: /p/tool-results/a.txt" +
		"\n\nPreview\n</persisted-output>"

	evs := oneLine(t, toolResultLine(jsonString(text)))
	if len(evs) != 1 || evs[0].Text != text {
		t.Errorf("events = %+v, want the wrapper kept", evs)
	}
}

// jsonString quotes s as a JSON string; the tests only need \n, " and \.
func jsonString(str string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(str) + `"`
}

func TestDerivedFrom(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		sid  string // Options.SessionID
		line string
		want string
	}{
		{"self then other", "", `{"type":"derived-from","sessionId":"S","sessions":[{"id":"S"},{"id":"P"}]}`, "P"},
		{"only self", "", `{"type":"derived-from","sessionId":"S","sessions":[{"id":"S","via":"resume"}]}`, ""},
		{"first other wins", "", `{"type":"derived-from","sessionId":"S","sessions":[{"id":"A"},{"id":"B"}]}`, "A"},
		{"file session is self too", "F", `{"type":"derived-from","sessionId":"S","sessions":[{"id":"F"},{"id":"P"}]}`, "P"},
		{"empty list", "", `{"type":"derived-from","sessionId":"S","sessions":[]}`, ""},
	}
	for _, test := range tests {
		parser := transcript.NewParser(options(test.sid, nil, nil))

		_, err := parser.ParseLine([]byte(test.line))
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}

		if got := parser.Meta().ParentID; got != test.want {
			t.Errorf("%s: ParentID = %q, want %q", test.name, got, test.want)
		}
	}
}

func TestLongLineHasNoCap(t *testing.T) {
	t.Parallel()

	text := strings.Repeat("x", 3<<20)

	evs := oneLine(t, []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"`+text+`"}]}}`))
	if len(evs) != 1 || len(evs[0].Text) != len(text) {
		t.Errorf("got %d events, want one with %d bytes", len(evs), len(text))
	}
}

func TestBadLines(t *testing.T) {
	t.Parallel()

	parser := transcript.NewParser(noOptions())

	for _, input := range []string{
		`not json`, `{"type":"user","message":{"content":[1,2]}}`, `{"type":"user","isMeta":"yes"}`, `[]`,
	} {
		evs, err := parser.ParseLine([]byte(input))
		if err == nil || len(evs) != 0 {
			t.Errorf("ParseLine(%q) = %v, %v; want an error and no events", input, evs, err)
		}
	}

	for _, input := range []string{"", "  \r"} {
		evs, err := parser.ParseLine([]byte(input))
		if err != nil || evs != nil {
			t.Errorf("ParseLine(%q) = %v, %v; want nothing", input, evs, err)
		}
	}

	// The parser keeps working after bad lines.
	evs, err := parser.ParseLine([]byte(`{"type":"user","message":{"content":"ok"}}`))
	if err != nil || len(evs) != 1 {
		t.Errorf("after bad lines: %v, %v", evs, err)
	}
}

func TestSubagentFixture(t *testing.T) {
	t.Parallel()

	const dir = "testdata/subagent/"

	data, err := os.ReadFile(dir + "agent-" + agentID + ".meta.json")
	if err != nil {
		t.Fatal(err)
	}

	meta, err := transcript.ParseSubagentMeta(data)
	if err != nil {
		t.Fatal(err)
	}

	want := transcript.SubagentMeta{
		AgentType: "reviewer", Description: "Review the cache change", ToolUseID: "toolu_agent1",
	}
	if meta != want {
		t.Errorf("meta = %+v, want %+v", meta, want)
	}

	_, err = transcript.ParseSubagentMeta([]byte(`{`))
	if err == nil {
		t.Error("ParseSubagentMeta accepted invalid JSON")
	}

	res := parseFile(t, dir+"agent-"+agentID+".jsonl", options(agentID, nil, nil))
	if len(res.errs) != 0 || len(res.events) != 2 {
		t.Fatalf("events=%d errs=%v, want 2 events", len(res.events), res.errs)
	}

	got := res.parser.Meta()
	if got.GitBranch != "feature" || got.FirstPrompt != "Review the cache change in a.go." || got.NPrompts != 1 {
		t.Errorf("meta = %+v", got)
	}
}

func TestMetaMerge(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	after := base.Add(time.Hour)
	before := base.Add(-time.Hour)

	var first, later transcript.SessionMeta

	first.Title, first.PRURLs, first.FilesTouched = "old", []string{"u1"}, []string{"a"}
	first.CWD, first.GitBranch, first.FirstPrompt = "/a", branch, "p1"
	first.StartedAt, first.EndedAt, first.NPrompts, first.NEvents = base, base, 1, 2
	first.CWDFirstSeen = map[string]time.Time{"/a": base}

	later.Title, later.PRURLs, later.FilesTouched = newTitle, []string{"u1", "u2"}, []string{"b", "a"}
	later.ParentID, later.CWD, later.GitBranch, later.FirstPrompt = "P", "/b", "dev", "p2"
	later.StartedAt, later.EndedAt, later.NPrompts, later.NEvents = before, after, 2, 3
	later.CWDFirstSeen = map[string]time.Time{"/a": after, "/b": before}

	var fromZero, intoEmpty transcript.SessionMeta

	fromZero.Merge(later)
	intoEmpty = later

	var empty transcript.SessionMeta

	intoEmpty.Merge(empty)
	first.Merge(later)

	switch {
	case first.Title != newTitle, !slices.Equal(first.PRURLs, []string{"u1", "u2"}),
		!slices.Equal(first.FilesTouched, []string{"a", "b"}):
		t.Errorf("title/lists wrong: %+v", first)
	case first.ParentID != "P", first.CWD != "/a", first.GitBranch != branch, first.FirstPrompt != "p1":
		t.Errorf("first-wins fields wrong: %+v", first)
	case !first.StartedAt.Equal(before), !first.EndedAt.Equal(after), first.NPrompts != 3, first.NEvents != 5:
		t.Errorf("range/counts wrong: %+v", first)
	case !first.CWDFirstSeen["/a"].Equal(base), !first.CWDFirstSeen["/b"].Equal(before):
		t.Errorf("CWDFirstSeen wrong: %v", first.CWDFirstSeen)
	}

	if fromZero.Title != newTitle || !fromZero.CWDFirstSeen["/b"].Equal(before) {
		t.Errorf("merge into zero value: %+v", fromZero)
	}

	if intoEmpty.Title != newTitle || !intoEmpty.StartedAt.Equal(before) {
		t.Errorf("merging an empty meta changed the receiver: %+v", intoEmpty)
	}
}

func TestClassifyPath(t *testing.T) {
	t.Parallel()

	info := func(kind transcript.PathKind, sid, parent string) transcript.PathInfo {
		return transcript.PathInfo{Kind: kind, SessionID: sid, ParentID: parent}
	}
	none := info(transcript.PathNone, "", "")
	subagent := func(sid, parent string) transcript.PathInfo { return info(transcript.PathSubagent, sid, parent) }

	tests := []struct {
		rel  string
		want transcript.PathInfo
	}{
		{sessionID + ".jsonl", info(transcript.PathMain, sessionID, "")},
		{sessionID + ".jsonl.superseded-20260101T000000Z", info(transcript.PathSetAside, sessionID, "")},
		{sessionID + ".orphaned-20260101T000000Z-ab12.jsonl", info(transcript.PathSetAside, sessionID, "")},
		{sessionID + "/subagents/agent-" + agentID + ".jsonl", subagent(agentID, sessionID)},
		{otherID + "/subagents/workflows/wf_1/agent-ff00.jsonl", subagent("ff00", otherID)},
		{filepath.Join(sessionID, "subagents", "agent-"+agentID+".jsonl"), subagent(agentID, sessionID)},
		{sessionID + "/subagents/agent-" + agentID + ".meta.json", none},
		{sessionID + "/subagents/workflows/wf_1/journal.jsonl", none},
		{sessionID + "/subagents/agent-.jsonl", none},
		{sessionID + "/tool-results/abc.txt", none},
		{sessionID + "/agent-" + agentID + ".jsonl", none},
		{"other/subagents/agent-" + agentID + ".jsonl", none},
		{"journal.jsonl", none},
		{"history.jsonl", none},
		{"memory/MEMORY.md", none},
		{sessionID + ".jsonl.bak", none},
		{sessionID + ".orphaned-x.json", none},
		{"not-a-uuid.jsonl", none},
		{"", none},
	}
	for _, test := range tests {
		if got := transcript.ClassifyPath(test.rel); got != test.want {
			t.Errorf("ClassifyPath(%q) = %+v, want %+v", test.rel, got, test.want)
		}
	}
}

// projectTree is a throwaway directory layout for the project-key cases.
type projectTree struct {
	t    *testing.T
	root string
}

func newProjectTree(t *testing.T) projectTree {
	t.Helper()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	return projectTree{t: t, root: root}
}

func (p projectTree) mkdir(parts ...string) string {
	p.t.Helper()

	dir := filepath.Join(append([]string{p.root}, parts...)...)

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		p.t.Fatal(err)
	}

	return dir
}

func (p projectTree) write(path, content string) {
	p.t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		p.t.Fatal(err)
	}
}

// linkWorktree records the back-reference git writes for a linked worktree:
// <gitdir>/gitdir names the worktree's .git file.
func (p projectTree) linkWorktree(gitdir, worktree string) {
	p.t.Helper()

	err := os.MkdirAll(gitdir, 0o750)
	if err != nil {
		p.t.Fatal(err)
	}

	p.write(filepath.Join(gitdir, "gitdir"), filepath.Join(worktree, ".git")+"\n")
}

func TestProjectKey(t *testing.T) {
	t.Parallel()

	tree := newProjectTree(t)
	repo := tree.mkdir("repo")
	tree.mkdir("repo", ".git")

	worktree := tree.mkdir("wt", "feature")
	tree.write(filepath.Join(worktree, ".git"), "gitdir: "+filepath.Join(repo, ".git", "worktrees", "feature")+"\n")
	tree.linkWorktree(filepath.Join(repo, ".git", "worktrees", "feature"), worktree)

	relWorktree := tree.mkdir("repo", ".claude", "worktrees", "x")
	tree.write(filepath.Join(relWorktree, ".git"), "gitdir: ../../../.git/worktrees/x\n")
	tree.linkWorktree(filepath.Join(repo, ".git", "worktrees", "x"), relWorktree)

	submodule := tree.mkdir("super", "sub")
	tree.write(filepath.Join(submodule, ".git"), "gitdir: ../.git/modules/sub\n")

	garbage := tree.mkdir("garbage")
	tree.write(filepath.Join(garbage, ".git"), "not a gitdir line")

	plain := tree.mkdir("plain", "dir")
	file := filepath.Join(plain, "file.txt")
	tree.write(file, "x")

	gone := filepath.Join(tree.root, "gone", "dir")
	goneInRepo := filepath.Join(repo, ".claude", "worktrees", "deleted", "cmd")
	goneUnderWorktree := filepath.Join(worktree, "removed", "dir")

	tests := []struct {
		name string
		cwd  string
		want string
	}{
		{"repo root", repo, repo},
		{"subdirectory of repo", tree.mkdir("repo", "pkg", "deep"), repo},
		{"worktree root", worktree, repo},
		{"subdirectory of worktree", tree.mkdir("wt", "feature", "cmd"), repo},
		{"worktree with relative gitdir", relWorktree, repo},
		{"submodule is its own project", submodule, submodule},
		{"unparsable .git file", garbage, garbage},
		{"no .git", plain, plain},
		{"missing directory without a repo above", gone, gone},
		{"deleted directory inside a live repo", goneInRepo, repo},
		{"deleted directory inside a worktree", goneUnderWorktree, repo},
		{"cleaned cwd when nothing above has .git", gone + "/../dir/", gone},
		{"a file", file, file},
		{"relative path", "rel/dir", "rel/dir"},
		{"empty", "", ""},
	}

	var resolver transcript.ProjectResolver

	for _, test := range tests {
		for range 2 { // the second call is served from the cache
			if got := resolver.Key(test.cwd); got != test.want {
				t.Errorf("%s: Key(%q) = %q, want %q", test.name, test.cwd, got, test.want)
			}
		}
	}
}

// A .git file is text anyone can write, so naming a repo's worktrees directory
// doesn't make a directory a worktree of it: the repo must name the file back.
func TestProjectKeyIgnoresAForgedWorktree(t *testing.T) {
	t.Parallel()

	tree := newProjectTree(t)
	repo := tree.mkdir("repo")
	gitdir := filepath.Join(repo, ".git", "worktrees", "feature")

	linked := tree.mkdir("wt", "feature")
	tree.write(filepath.Join(linked, ".git"), "gitdir: "+gitdir+"\n")
	tree.linkWorktree(gitdir, linked)

	// Another directory with the same .git file: the gitdir's back-reference
	// names the real worktree, not this one.
	forged := tree.mkdir("forged")
	tree.write(filepath.Join(forged, ".git"), "gitdir: "+gitdir+"\n")

	// A gitdir with no back-reference at all.
	noBackRef := tree.mkdir("nobackref")
	tree.write(filepath.Join(noBackRef, ".git"), "gitdir: "+filepath.Join(repo, ".git", "worktrees", "none")+"\n")
	tree.mkdir("repo", ".git", "worktrees", "none")

	var resolver transcript.ProjectResolver

	for name, test := range map[string]struct{ cwd, want string }{
		"the real worktree":         {linked, repo},
		"a forged .git file":        {forged, forged},
		"below a forged .git file":  {tree.mkdir("forged", "sub"), forged},
		"a gitdir with no back-ref": {noBackRef, noBackRef},
		"below the real worktree":   {tree.mkdir("wt", "feature", "sub"), repo},
	} {
		if got := resolver.Key(test.cwd); got != test.want {
			t.Errorf("%s: Key(%q) = %q, want %q", name, test.cwd, got, test.want)
		}
	}
}

// A .git file that names a repo's worktree but isn't verified by the repo is
// its own project, and the resolver reports the checkout it claimed, so a
// caller can keep a claim on an isolated repo out of the shared index.
func TestResolveReportsTheClaimOfAnUnverifiedWorktree(t *testing.T) {
	t.Parallel()

	tree := newProjectTree(t)
	repo := tree.mkdir("repo")
	gitdir := filepath.Join(repo, ".git", "worktrees", "feature")

	linked := tree.mkdir("wt", "feature")
	tree.write(filepath.Join(linked, ".git"), "gitdir: "+gitdir+"\n")
	tree.linkWorktree(gitdir, linked)

	// A worktree moved with mv: git still works in it, but the repo's
	// back-reference names the old path.
	moved := tree.mkdir("moved")
	tree.write(filepath.Join(moved, ".git"), "gitdir: "+gitdir+"\n")

	plain := tree.mkdir("plain")
	tree.mkdir("plain", ".git")

	var resolver transcript.ProjectResolver

	for name, test := range map[string]struct {
		cwd  string
		want transcript.Project
	}{
		"verified worktree": {linked, transcript.Project{Key: repo, Claimed: ""}},
		"moved or forged":   {moved, transcript.Project{Key: moved, Claimed: repo}},
		"below a moved one": {tree.mkdir("moved", "sub"), transcript.Project{Key: moved, Claimed: repo}},
		"repo itself":       {repo, transcript.Project{Key: repo, Claimed: ""}},
		"unrelated repo":    {plain, transcript.Project{Key: plain, Claimed: ""}},
		"no repo":           {tree.mkdir("none"), transcript.Project{Key: tree.mkdir("none"), Claimed: ""}},
		"a relative cwd":    {"rel/other", transcript.Project{Key: "rel/other", Claimed: ""}},
		"empty":             {"", transcript.Project{Key: "", Claimed: ""}},
	} {
		if got := resolver.Resolve(test.cwd); got != test.want {
			t.Errorf("%s: Resolve(%q) = %+v, want %+v", name, test.cwd, got, test.want)
		}
	}
}

func TestProjectKeyCachesPerResolver(t *testing.T) {
	t.Parallel()

	tree := newProjectTree(t)
	late := tree.mkdir("late")

	var resolver, fresh transcript.ProjectResolver

	if got := resolver.Key(late); got != late {
		t.Fatalf("Key(late) = %q", got)
	}

	tree.mkdir("late", ".git")

	if got := resolver.Key(late); got != late {
		t.Errorf("Key(late) after git init = %q, want the cached %q", got, late)
	}

	if got := fresh.Key(late); got != late {
		t.Errorf("fresh Key(late) = %q, want %q", got, late)
	}
}

func TestProjectKeyConcurrent(t *testing.T) {
	t.Parallel()

	repo := newProjectTree(t).mkdir("repo", ".git")
	want := filepath.Dir(repo)

	var (
		resolver transcript.ProjectResolver
		group    sync.WaitGroup
	)

	for range 8 {
		group.Go(func() {
			for range 100 {
				if got := resolver.Key(want); got != want {
					t.Errorf("Key = %q, want %q", got, want)

					return
				}
			}
		})
	}

	group.Wait()
}
