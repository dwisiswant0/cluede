package cli_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/cli"    //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/redact" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Session ids, UUID-shaped and lower case.
const (
	sidA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	sidB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	sidC = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"

	cwdPub   = "/work/pub"
	cwdOther = "/work/other"
	branch   = "main"
	projDir  = "-work-pub"

	zebraTitle = "Zebra planning"
	cmdSync    = "sync"
	cmdList    = "list"
	cmdSearch  = "search"
	cmdRead    = "read"
	cmdSQL     = "sql"
	cmdPurge   = "purge"
	extraArg   = "extra"

	flagAround = "--around"
	keySession = "sessionId"
	keyUUID    = "uuid"
	keyType    = "type"
	keyContent = "content"
	keyRole    = "role"
)

// sharedRedactor builds the redactor once for the test binary; the gitleaks
// config is slow to load.
var sharedRedactor = sync.OnceValues(redact.New) //nolint:gochecknoglobals // shared test fixture

// harness is a cluede home and a Claude projects directory in a temp dir.
type harness struct {
	t        *testing.T
	root     string
	home     string
	projects string
	// dir is the working directory of the commands.
	dir string
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	root := t.TempDir()
	har := &harness{
		t: t, root: root, home: filepath.Join(root, "home"), projects: filepath.Join(root, "projects"), dir: cwdPub,
	}

	err := os.MkdirAll(filepath.Join(har.projects, projDir), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	return har
}

// opts say how a command's streams look. Build them with pipe and the
// methods below.
type opts struct {
	stdin                         string
	stdinTerminal, stdoutTerminal bool
	dir                           string
}

// pipe is a command whose stdin and stdout are pipes, run from the harness's
// directory.
func pipe() opts {
	var opt opts

	return opt
}

// tty makes stdout a terminal.
func (o opts) tty() opts {
	o.stdoutTerminal = true

	return o
}

// input feeds text to stdin; terminal says whether stdin is a terminal.
func (o opts) input(text string, terminal bool) opts {
	o.stdin, o.stdinTerminal = text, terminal

	return o
}

// in runs the command from another working directory.
func (o opts) in(dir string) opts {
	o.dir = dir

	return o
}

// outcome is what a command printed and returned.
type outcome struct {
	code        int
	out, errOut string
}

// run runs a command with stdout as a pipe and stdin as a pipe.
func (h *harness) run(args ...string) outcome {
	h.t.Helper()

	return h.runWith(pipe(), args...)
}

func (h *harness) runWith(opt opts, args ...string) outcome {
	h.t.Helper()

	var stdout, stderr bytes.Buffer

	code := cli.Run(h.t.Context(), args, h.env(opt, &stdout, &stderr))

	return outcome{code: code, out: stdout.String(), errOut: stderr.String()}
}

func (h *harness) env(opt opts, stdout, stderr io.Writer) cli.Env {
	h.t.Helper()

	red, err := sharedRedactor()
	if err != nil {
		h.t.Fatal(err)
	}

	dir := h.dir
	if opt.dir != "" {
		dir = opt.dir
	}

	vars := map[string]string{"CLUEDE_HOME": h.home, "CLAUDE_CONFIG_DIR": h.root}

	return cli.Env{
		Stdin: strings.NewReader(opt.stdin), Stdout: stdout, Stderr: stderr, Dir: dir,
		Getenv:        func(key string) string { return vars[key] },
		StdinTerminal: opt.stdinTerminal, StdoutTerminal: opt.stdoutTerminal, Redactor: red, Version: "test",
	}
}

// write replaces a source file under the projects dir and makes it an hour
// old, so that the archive sees it as idle.
func (h *harness) write(rel string, lines ...string) {
	h.t.Helper()

	h.put(rel, strings.Join(lines, "\n")+"\n", os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
}

func (h *harness) appendTo(rel string, lines ...string) {
	h.t.Helper()

	h.put(rel, strings.Join(lines, "\n")+"\n", os.O_CREATE|os.O_APPEND|os.O_WRONLY)
}

func (h *harness) put(rel, data string, flag int) {
	h.t.Helper()

	path := filepath.Join(h.projects, filepath.FromSlash(rel))

	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		h.t.Fatal(err)
	}

	file, err := os.OpenFile(path, flag, 0o600) //nolint:gosec // test path under t.TempDir
	if err != nil {
		h.t.Fatal(err)
	}

	_, err = file.WriteString(data)

	err = errors.Join(err, file.Close())
	if err == nil {
		old := time.Now().Add(-time.Hour)
		err = os.Chtimes(path, old, old)
	}

	if err != nil {
		h.t.Fatal(err)
	}
}

func mainRel(sid string) string { return projDir + "/" + sid + ".jsonl" }

// at is the time sec seconds after the fixtures' clock zero.
func at(sec int) string {
	return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Add(time.Duration(sec) * time.Second).
		Format("2006-01-02T15:04:05.000Z")
}

// rec builds records of one session.
type rec struct{ sess, cwd string }

func (r rec) base(typ, uuid string, sec int) map[string]any {
	return map[string]any{
		keyType: typ, keyUUID: uuid, "timestamp": at(sec), "cwd": r.cwd, "gitBranch": branch, keySession: r.sess,
	}
}

func (r rec) prompt(uuid string, sec int, text string) string {
	line := r.base("user", uuid, sec)
	line["message"] = map[string]any{keyRole: "user", keyContent: text}

	return marshal(line)
}

func (r rec) reply(uuid string, sec int, text string) string {
	line := r.base("assistant", uuid, sec)
	line["message"] = map[string]any{
		keyRole: "assistant", keyContent: []any{map[string]any{keyType: "text", "text": text}},
	}

	return marshal(line)
}

func (r rec) call(uuid string, sec int, id, tool string, input map[string]any) string {
	line := r.base("assistant", uuid, sec)
	line["message"] = map[string]any{keyRole: "assistant", keyContent: []any{
		map[string]any{keyType: "tool_use", "id": id, "name": tool, "input": input},
	}}

	return marshal(line)
}

func (r rec) result(uuid string, sec int, id, content string) string {
	line := r.base("user", uuid, sec)
	line["message"] = map[string]any{keyRole: "user", keyContent: []any{
		map[string]any{keyType: "tool_result", "tool_use_id": id, keyContent: content},
	}}

	return marshal(line)
}

// title is an ai-title record, which has no timestamp.
func title(sid, text string) string {
	return marshal(map[string]any{keyType: "ai-title", keySession: sid, "aiTitle": text})
}

func marshal(val any) string {
	data, err := json.Marshal(val)
	if err != nil {
		panic(err)
	}

	return string(data)
}

// seed writes the sessions most tests use and syncs them: sidA in the
// current project, sidC in another one.
func (h *harness) seed() {
	h.t.Helper()

	pub := rec{sess: sidA, cwd: cwdPub}
	other := rec{sess: sidC, cwd: cwdOther}

	h.write(mainRel(sidA),
		pub.prompt("u1", 1, "where is the zebra config"),
		pub.reply("u2", 2, "the zebra config lives in etc"),
		title(sidA, zebraTitle))
	h.write(projDir+"/"+sidC+".jsonl",
		other.prompt("o1", 3, "giraffe feeding schedule"),
		title(sidC, "Giraffe notes"))

	got := h.run("sync")
	if got.code != 0 {
		h.t.Fatalf("seed sync: code %d, stdout %q, stderr %q", got.code, got.out, got.errOut)
	}
}

func (h *harness) writeConfig(text string) {
	h.t.Helper()

	err := os.WriteFile(filepath.Join(h.home, "config.json"), []byte(text), 0o600)
	if err != nil {
		h.t.Fatal(err)
	}
}

// runWithWriters runs a command with caller-chosen stdout and stderr.
func runWithWriters(h *harness, stdout, stderr io.Writer, args ...string) int {
	h.t.Helper()

	return cli.Run(h.t.Context(), args, h.env(pipe(), stdout, stderr))
}
