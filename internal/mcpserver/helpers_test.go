package mcpserver_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/modelcontextprotocol/go-sdk/mcp" //nolint:depguard // github.com/modelcontextprotocol/go-sdk is a required dependency; depguard has no allow-list configured and the repo adds no golangci config

	"go.dw1.io/cluede/internal/config"    //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/ingest"    //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/mcpserver" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/redact"    //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"     //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Session ids, UUID-shaped and lower case.
const (
	sidPub   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	sidOther = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	sidIso   = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	sidNew   = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	sidNew2  = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"

	cwdPub   = "/work/pub"
	cwdOther = "/work/other"
	cwdIso   = "/work/iso"

	// isoCanary is text that only the isolated project may ever show.
	isoCanary = "isocanaryqwxz"

	wordZebra   = "zebra"
	wordGiraffe = "giraffe"
	wordOther   = "other"

	// uuidPubReply is the second event of the current project's session.
	uuidPubReply = "11111111-0000-4000-8000-000000000002"
	// uuidIsoPrompt is the first event of the isolated session.
	uuidIsoPrompt = "33333333-0000-4000-8000-000000000001"

	keyType    = "type"
	keyContent = "content"
	keyRole    = "role"
)

// Tool names and argument names, as the agent sends them.
const (
	toolList   = "sessions_list"
	toolSearch = "sessions_search"
	toolRead   = "sessions_read"
	toolQuery  = "sessions_query"

	argQuery     = "query"
	argProject   = "project"
	argSession   = "session"
	argSQL       = "sql"
	argUUID      = "uuid"
	argAroundSeq = "around_seq"
	argFromSeq   = "from_seq"
	argToSeq     = "to_seq"
	argFromPart  = "from_part"
	argLimit     = "limit"
	argMaxChars  = "max_chars"
	argBefore    = "before"
	argAfter     = "after"
	argSubagents = "include_subagents"
	argKinds     = "kinds"
	argSince     = "since"

	sqlOne = "SELECT 1"
)

// args are the arguments of a tool call.
type args = map[string]any

// sharedRedactor builds the redactor once for the whole test binary; the
// gitleaks config is slow to load.
var sharedRedactor = sync.OnceValues(redact.New) //nolint:gochecknoglobals // shared test fixture

// clock is a settable clock.
type clock struct{ nanos atomic.Int64 }

func newClock() *clock {
	clk := new(clock)
	clk.nanos.Store(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC).UnixNano())

	return clk
}

func (c *clock) now() time.Time { return time.Unix(0, c.nanos.Load()).UTC() }

func (c *clock) advance(d time.Duration) { c.nanos.Add(int64(d)) }

// env is a cluede home and a projects dir in a temp dir.
type env struct {
	t        *testing.T
	home     string
	projects string
	cfg      config.Config
	clk      *clock
}

func newEnv(t *testing.T, isolate ...string) *env {
	t.Helper()

	root := t.TempDir()
	env := &env{
		t: t, home: filepath.Join(root, "home"), projects: filepath.Join(root, "projects"),
		cfg: config.Config{Isolate: isolate}, clk: newClock(),
	}

	err := os.MkdirAll(filepath.Join(env.projects, "p"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	return env
}

// write replaces a source file under the projects dir.
func (e *env) write(sid string, records ...string) {
	e.t.Helper()

	path := filepath.Join(e.projects, "p", sid+".jsonl")

	err := os.WriteFile(path, []byte(strings.Join(records, "\n")+"\n"), 0o600)
	if err != nil {
		e.t.Fatal(err)
	}
}

// syncer returns a Syncer on the env, closed with the test.
func (e *env) syncer() *ingest.Syncer {
	e.t.Helper()

	red, err := sharedRedactor()
	if err != nil {
		e.t.Fatal(err)
	}

	syn, err := ingest.New(ingest.Options{
		Home: e.home, ProjectsDir: e.projects, Config: e.cfg, Redactor: red, Now: e.clk.now,
	})
	if err != nil {
		e.t.Fatal(err)
	}

	e.t.Cleanup(func() { _ = syn.Close() })

	return syn
}

// sync indexes the projects dir with a Syncer of its own, so the index exists
// before a server starts.
func (e *env) sync() {
	e.t.Helper()

	_, err := e.syncer().Sync(e.t.Context(), time.Time{})
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) options(projectDir string) mcpserver.Options {
	return mcpserver.Options{
		Home: e.home, ProjectsDir: e.projects, Config: e.cfg, ProjectDir: projectDir, Version: "test", Now: e.clk.now,
		Logger: nil,
	}
}

// client is a connected MCP client session.
type client struct {
	t  *testing.T
	cs *mcp.ClientSession
}

// connect starts srv on an in-memory transport and connects a client.
func connect(t *testing.T, srv *mcpserver.Server) *client {
	t.Helper()

	serverT, clientT := mcp.NewInMemoryTransports()

	serverSession, err := srv.MCP().Connect(t.Context(), serverT, nil)
	if err != nil {
		t.Fatal(err)
	}

	info := &mcp.Implementation{Name: "test", Version: "0", Title: "", Description: "", WebsiteURL: "", Icons: nil}

	session, err := mcp.NewClient(info, nil).Connect(t.Context(), clientT, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = session.Close()
		_ = serverSession.Wait()
		_ = srv.Close()
	})

	return &client{t: t, cs: session}
}

// start builds the index, starts a server for projectDir and waits for its
// background sync to end.
func (e *env) start(projectDir string) *client {
	e.t.Helper()

	e.sync()

	srv, err := mcpserver.New(e.t.Context(), e.options(projectDir))
	if err != nil {
		e.t.Fatal(err)
	}

	srv.Wait()

	return connect(e.t, srv)
}

// call calls a tool and returns its text and whether it was an error.
func (c *client) call(tool string, arguments args) (string, bool) {
	c.t.Helper()

	res, err := c.cs.CallTool(c.t.Context(), &mcp.CallToolParams{
		Name: tool, Arguments: arguments, Meta: nil, InputResponses: nil, RequestState: "",
	})
	if err != nil {
		c.t.Fatalf("%s: %v", tool, err)
	}

	if len(res.Content) != 1 || res.StructuredContent != nil {
		c.t.Fatalf("%s: want one text content and no structured content, got %+v", tool, res)
	}

	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		c.t.Fatalf("%s: content is %T", tool, res.Content[0])
	}

	return text.Text, res.IsError
}

// ok calls a tool, expects success and a framed response.
func (c *client) ok(tool string, arguments args) string {
	c.t.Helper()

	text, isErr := c.call(tool, arguments)
	if isErr {
		c.t.Fatalf("%s %v: error result:\n%s", tool, arguments, text)
	}

	assertFramed(c.t, text)

	return text
}

// fails calls a tool, expects an error result that is framed too, and returns
// its text.
func (c *client) fails(tool string, arguments args) string {
	c.t.Helper()

	text, isErr := c.call(tool, arguments)
	if !isErr {
		c.t.Fatalf("%s %v: want an error result, got:\n%s", tool, arguments, text)
	}

	assertFramed(c.t, text)

	return text
}

// has fails the test for each of wants that out lacks.
func has(t *testing.T, out string, wants ...string) {
	t.Helper()

	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("response lacks %q:\n%s", want, out)
		}
	}
}

// lacks fails the test for each of unwanted that out holds.
func lacks(t *testing.T, out string, unwanted ...string) {
	t.Helper()

	for _, bad := range unwanted {
		if strings.Contains(out, bad) {
			t.Errorf("response holds %q:\n%s", bad, out)
		}
	}
}

var nonceRE = regexp.MustCompile(`<<cluede-data ([A-Z2-7]{16})>>`)

// assertFramed checks that text opens with the fixed preamble and the frame
// line, that frames are balanced, and that the response is under Claude
// Code's 50 000-character limit, counted in UTF-16 units.
func assertFramed(t *testing.T, text string) {
	t.Helper()

	parts := strings.SplitN(text, "\n", 3)
	if len(parts) < 3 || parts[0] != store.Preamble {
		t.Fatalf("response doesn't open with the preamble:\n%.300s", text)
	}

	match := nonceRE.FindStringSubmatch(parts[1])
	if !strings.HasPrefix(parts[1], "frame: ") || match == nil {
		t.Fatalf("second line isn't the frame line: %q", parts[1])
	}

	opens := strings.Count(parts[2], "<<cluede-data "+match[1]+">>")
	closes := strings.Count(parts[2], "<</cluede-data "+match[1]+">>")

	if opens != closes {
		t.Errorf("unbalanced frames: %d opens, %d closes", opens, closes)
	}

	if units := len(utf16.Encode([]rune(text))); units >= store.MaxResponseChars {
		t.Errorf("response is %d UTF-16 units, want under %d", units, store.MaxResponseChars)
	}
}

// jsonl builds the records of one session.
type jsonl struct{ sid, cwd string }

func at(sec int) string {
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	return base.Add(time.Duration(sec) * time.Second).Format("2006-01-02T15:04:05.000Z")
}

func (j jsonl) base(typ, uuid string, sec int) map[string]any {
	return map[string]any{
		keyType: typ, "uuid": uuid, "timestamp": at(sec), "cwd": j.cwd, "gitBranch": "main", "sessionId": j.sid,
	}
}

// prompt is the session's first record, at second 1.
func (j jsonl) prompt(uuid, text string) string {
	line := j.base("user", uuid, 1)
	line["message"] = map[string]any{keyRole: "user", keyContent: text}

	return marshal(line)
}

func (j jsonl) reply(uuid string, sec int, text string) string {
	line := j.base("assistant", uuid, sec)
	line["message"] = map[string]any{
		keyRole: "assistant", keyContent: []any{map[string]any{keyType: "text", "text": text}},
	}

	return marshal(line)
}

func (j jsonl) call(uuid string, sec int, id, tool string, input map[string]any) string {
	line := j.base("assistant", uuid, sec)
	line["message"] = map[string]any{keyRole: "assistant", keyContent: []any{
		map[string]any{keyType: "tool_use", "id": id, "name": tool, "input": input},
	}}

	return marshal(line)
}

func (j jsonl) result(uuid string, sec int, id, content string) string {
	line := j.base("user", uuid, sec)
	line["message"] = map[string]any{keyRole: "user", keyContent: []any{
		map[string]any{keyType: "tool_result", "tool_use_id": id, keyContent: content},
	}}

	return marshal(line)
}

// title is an ai-title record, which has no timestamp.
func title(sid, text string) string {
	return marshal(map[string]any{keyType: "ai-title", "sessionId": sid, "aiTitle": text})
}

func marshal(val any) string {
	data, err := json.Marshal(val)
	if err != nil {
		panic(err)
	}

	return string(data)
}

// fixture writes three sessions: one in the current project, one in another
// project and one in an isolated project.
func (e *env) fixture() {
	e.t.Helper()

	pub := jsonl{sid: sidPub, cwd: cwdPub}
	e.write(sidPub,
		pub.prompt("11111111-0000-4000-8000-000000000001", "how do I fix the zebra migration"),
		pub.reply(uuidPubReply, 2, "run the zebra tool with --dry-run first"),
		pub.call("11111111-0000-4000-8000-000000000003", 3, "toolu_1", "Bash", map[string]any{"command": "ls /work/pub"}),
		pub.result("11111111-0000-4000-8000-000000000004", 4, "toolu_1",
			"README.md main.go\nls: nope: no such file or directory"),
		title(sidPub, "Zebra migration"))

	other := jsonl{sid: sidOther, cwd: cwdOther}
	e.write(sidOther,
		other.prompt("22222222-0000-4000-8000-000000000001", "giraffe deployment notes"),
		other.reply("22222222-0000-4000-8000-000000000002", 2, "the giraffe rollout is scheduled"),
		title(sidOther, "Giraffe rollout"))

	iso := jsonl{sid: sidIso, cwd: cwdIso}
	e.write(sidIso,
		iso.prompt(uuidIsoPrompt, "secret plan "+isoCanary),
		iso.reply("33333333-0000-4000-8000-000000000002", 2, "noted "+isoCanary+" migration: no such file or directory"),
		title(sidIso, "Secret "+isoCanary))
}
