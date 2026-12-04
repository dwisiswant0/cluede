package mcpserver_test

import (
	"os"
	"path/filepath"
	"testing"
)

// canaryCount is the SQL that counts events holding the isolated canary.
func canaryCount(table string) string {
	return "SELECT count(*) FROM " + table + " WHERE instr(text, '" + isoCanary + "') > 0"
}

// TestIsolationFromOutside checks that a caller outside an isolated project
// can't reach its text through any of the four tools.
func TestIsolationFromOutside(t *testing.T) {
	t.Parallel()

	env := newEnv(t, cwdIso)
	env.fixture()
	cli := env.start(cwdPub)

	for name, check := range map[string]func(*testing.T, *client){
		"list": outsideList, "search": outsideSearch, "read": outsideRead, "query": outsideQuery,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			check(t, cli)
		})
	}
}

func outsideList(t *testing.T, cli *client) {
	t.Helper()

	for _, project := range []string{"", "*", cwdIso, "iso"} {
		arguments := args{argSubagents: true}
		if project != "" {
			arguments[argProject] = project
		}

		lacks(t, cli.ok(toolList, arguments), isoCanary, sidIso)
	}
}

// outsideSearch relies on the hit count: a search echoes its query, so the
// canary can appear in the response without being found.
func outsideSearch(t *testing.T, cli *client) {
	t.Helper()

	for _, arguments := range []args{
		{argQuery: isoCanary},
		{argQuery: isoCanary, argProject: "*"},
		{argQuery: isoCanary, argProject: cwdIso},
		{argQuery: isoCanary, argSession: sidIso},
		{argQuery: "secret OR noted OR plan", argProject: "*"},
	} {
		has(t, cli.ok(toolSearch, arguments), "hits: 0 ")
	}
}

func outsideRead(t *testing.T, cli *client) {
	t.Helper()

	for _, arguments := range []args{
		{argSession: sidIso},
		{argSession: sidIso, argUUID: uuidIsoPrompt},
		{argSession: sidIso, argAroundSeq: 0},
		{argSession: sidIso, argFromSeq: 0, argToSeq: 10},
	} {
		out := cli.fails(toolRead, arguments)
		has(t, out, "error: not_found")
		lacks(t, out, isoCanary)
	}
}

// outsideQuery runs SQL over every table the caller can see, and tries the
// iso schema that exists only inside the isolated project.
func outsideQuery(t *testing.T, cli *client) {
	t.Helper()

	for _, sql := range []string{
		canaryCount("events"),
		"SELECT count(*) FROM sessions WHERE instr(title || first_prompt || ifnull(files_touched, ''), '" +
			isoCanary + "') > 0",
		"SELECT count(*) FROM events_fts WHERE events_fts MATCH '" + isoCanary + "'",
		"SELECT count(*) FROM events WHERE session_id = '" + sidIso + "'",
		"SELECT count(*) FROM sessions WHERE id = '" + sidIso + "' OR project = '" + cwdIso + "' OR cwd = '" +
			cwdIso + "'",
	} {
		has(t, cli.ok(toolQuery, args{argSQL: sql}), "\n- 0\n")
	}

	for _, sql := range []string{
		"SELECT * FROM iso.events",
		"SELECT * FROM iso.sessions",
		"SELECT count(*) FROM iso.events_fts WHERE events_fts MATCH '" + isoCanary + "'",
		"ATTACH DATABASE '/dev/null' AS iso",
	} {
		lacks(t, cli.fails(toolQuery, args{argSQL: sql}), isoCanary)
	}
}

// TestIsolationFromInside checks that the isolated project sees its own text.
func TestIsolationFromInside(t *testing.T) {
	t.Parallel()

	env := newEnv(t, cwdIso)
	env.fixture()
	cli := env.start(cwdIso)

	out := cli.ok(toolList, nil)
	has(t, out, "id="+sidIso, isoCanary)
	lacks(t, out, "id="+sidPub)

	has(t, cli.ok(toolList, args{argProject: "*"}), "id="+sidIso, "id="+sidPub)

	for _, arguments := range []args{
		{argQuery: isoCanary},
		{argQuery: isoCanary, argProject: "*"},
		{argQuery: isoCanary, argSession: sidIso},
	} {
		has(t, cli.ok(toolSearch, arguments), "hits: 2 ", "["+isoCanary+"]")
	}

	has(t, cli.ok(toolRead, args{argSession: sidIso, argUUID: uuidIsoPrompt}), "secret plan "+isoCanary)
	has(t, cli.ok(toolQuery, args{argSQL: canaryCount("iso.events")}), "\n- 2\n")
	has(t, cli.ok(toolQuery, args{argSQL: canaryCount("events")}), "\n- 0\n")
}

// TestIsolationInsideADotfilesRepo checks that the current project inside an
// isolated folder is the project the sync gives its sessions, even when a
// repo above the folder, such as dotfiles in the home directory, gives the
// folder a project key outside the isolate entry.
func TestIsolationInsideADotfilesRepo(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	secret := filepath.Join(base, "home", "secret")

	for _, dir := range []string{filepath.Join(base, "home", ".git"), secret} {
		err = os.MkdirAll(dir, 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}

	env := newEnv(t, secret)
	iso := jsonl{sid: sidIso, cwd: secret}
	env.write(sidIso, iso.prompt(uuidIsoPrompt, "secret plan "+isoCanary), title(sidIso, "Secret "+isoCanary))

	cli := env.start(secret)

	has(t, cli.ok(toolList, nil), "id="+sidIso)
	has(t, cli.ok(toolSearch, args{argQuery: isoCanary}), "hits: 1 ")
}
