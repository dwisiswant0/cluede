package mcpserver_test

import (
	"fmt"
	"os"
	"testing"
)

func TestProjectScope(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	cli := env.start(cwdPub)

	tests := []struct {
		project string
		want    []string
		absent  []string
	}{
		{"", []string{sidPub}, []string{sidOther, sidIso}},
		{"*", []string{sidPub, sidOther, sidIso}, nil},
		{wordOther, []string{sidOther}, []string{sidPub, sidIso}},
		{cwdIso, []string{sidIso}, []string{sidPub, sidOther}},
		{"/work", []string{sidPub, sidOther, sidIso}, nil},
		{"/nowhere", nil, []string{sidPub, sidOther, sidIso}},
	}

	for _, tcase := range tests {
		t.Run("list project="+tcase.project, func(t *testing.T) {
			t.Parallel()

			arguments := args{}
			if tcase.project != "" {
				arguments[argProject] = tcase.project
			}

			out := cli.ok(toolList, arguments)

			for _, sid := range tcase.want {
				has(t, out, "id="+sid)
			}

			for _, sid := range tcase.absent {
				lacks(t, out, "id="+sid)
			}

			scope := tcase.project
			if scope == "" {
				scope = cwdPub
			}

			has(t, out, ">>"+scope+"<</cluede-data ")
		})
	}
}

func TestSearchScope(t *testing.T) {
	t.Parallel()

	env := newEnv(t)
	env.fixture()
	cli := env.start(cwdPub)

	tests := []struct {
		project, query string
		hits           int
	}{
		{"", wordZebra, 2},
		{"", wordGiraffe, 0},
		{"*", wordGiraffe, 2},
		{wordOther, wordGiraffe, 2},
		{wordOther, wordZebra, 0},
	}

	for _, tcase := range tests {
		t.Run(tcase.query+" in project="+tcase.project, func(t *testing.T) {
			t.Parallel()

			arguments := args{argQuery: tcase.query}
			if tcase.project != "" {
				arguments[argProject] = tcase.project
			}

			has(t, cli.ok(toolSearch, arguments), fmt.Sprintf("hits: %d ", tcase.hits))
		})
	}

	// An explicit session overrides the project default.
	out := cli.ok(toolSearch, args{argQuery: wordGiraffe, argSession: sidOther})
	has(t, out, "hits: 2 ", "session:"+sidOther)
}

// TestProjectDirFallback covers an empty ProjectDir: the server uses its
// working directory, like the CLI does.
func TestProjectDirFallback(t *testing.T) {
	// Not parallel: t.Chdir changes the process's working directory.
	env := newEnv(t)

	t.Chdir(t.TempDir())

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	here := jsonl{sid: sidPub, cwd: cwd}
	env.write(sidPub, here.prompt("11111111-0000-4000-8000-000000000001", "walrus plan"), title(sidPub, "Walrus"))

	elsewhere := jsonl{sid: sidOther, cwd: cwdOther}
	env.write(sidOther, elsewhere.prompt("22222222-0000-4000-8000-000000000001", "walrus elsewhere"))

	cli := env.start("")

	out := cli.ok(toolList, nil)
	has(t, out, "id="+sidPub, ">>"+cwd+"<</cluede-data ")
	lacks(t, out, "id="+sidOther)

	has(t, cli.ok(toolSearch, args{argQuery: "walrus"}), "hits: 1 ")
	has(t, cli.ok(toolSearch, args{argQuery: "walrus", argProject: "*"}), "hits: 2 ")
}
