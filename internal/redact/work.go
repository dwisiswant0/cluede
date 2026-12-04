package redact

import (
	"path"
	"slices"
	"strconv"
	"strings"
)

const (
	// workPerByte is how many units of work an analysis may spend for each
	// byte of its input. A command that is not hostile spends a few: each
	// script that it nests is analyzed once more.
	workPerByte = 12
	// workFloor lets a short command spend what a quoted script, or a runner
	// with many words, needs.
	workFloor = 1 << 18
)

// analysisState is shared by the scopes of one analysis.
type analysisState struct {
	// left is the work that the analysis may still spend. It is negative once
	// the analysis ran out, and the results are then not exact.
	left int
	// version counts the changes to the scopes: a variable that was marked, a
	// file that was written, xtrace. A result in named is valid while the
	// version is the one it was found at.
	version int
	// named holds the facts of the scripts that were run from a file.
	named map[namedKey]commandFacts
	// stdin holds what the command lines that a program runs elsewhere do
	// with their stdin: a line that many candidates reach is read once.
	stdin map[remoteKey]feedKind
}

// remoteKey identifies a command line that a program runs elsewhere, by
// where its words are, and how the program joins them.
type remoteKey struct {
	first *string
	words int
	join  bool
}

// remoteKeyOf returns the key of argv, which has words.
func remoteKeyOf(argv []string, join bool) remoteKey {
	return remoteKey{first: &argv[0], words: len(argv), join: join}
}

func newAnalysisState(size int) *analysisState {
	return &analysisState{left: size*workPerByte + workFloor, version: 0, named: nil, stdin: nil}
}

// charge spends n units of work, and reports whether the analysis may go on.
// Every step that costs time in proportion to text it reads charges for the
// text, so the time of an analysis is linear in the size of its input.
func (s *analysisState) charge(n int) bool {
	s.left -= n

	return s.left >= 0
}

// exhausted reports whether the analysis ran out of work.
func (s *analysisState) exhausted() bool { return s.left < 0 }

// exhaust ends the analysis: the text that is not read yet counts as unsafe.
func (s *analysisState) exhaust() { s.left = min(s.left, -1) }

// exhaustedFacts is what an analysis that ran out of work stands for: the
// command may print credentials, and may write them into a file that it
// names. It fails closed, like the nesting limit.
func exhaustedFacts() commandFacts {
	return commandFacts{
		namesSensitivePath:  false,
		listsSensitivePath:  false,
		writesSensitivePath: false,
		unreadSensitive:     true,
		runsDumper:          true,
	}
}

// namedKind says how a script that was written to a file is run.
type namedKind uint8

const (
	// namedShell: a shell runs it.
	namedShell namedKind = iota
	// namedCode: an interpreter runs it.
	namedCode
)

// namedKey identifies the analysis of a script that was written to a file:
// the same file, run the same way in the same scope, with nothing changed
// since, gives the same facts.
type namedKey struct {
	scope   *shellEnv
	name    string
	kind    namedKind
	depth   int
	setup   string
	version int
}

// mergeNamed adds the facts of the script that a here-document wrote to the
// file, run by kind in a scope below env. The facts of a script that runs
// again with nothing changed in between are kept, so that running a file k
// times costs the analysis of it once.
func (f *commandFacts) mergeNamed(name string, kind namedKind, run *shellEnv, depth int, env *shellEnv) {
	body, ok := env.scriptNamed(name)
	if !ok {
		return
	}

	key := namedKey{
		scope: env, name: path.Clean(name), kind: kind, depth: depth,
		setup: run.setup(), version: env.state.version,
	}

	if facts, found := env.state.named[key]; found {
		f.merge(facts)

		return
	}

	var facts commandFacts

	switch kind {
	case namedShell:
		facts.mergeScriptText(body, depth, run, false)
	case namedCode:
		facts.mergeCode(body, env)
	}

	if env.state.named == nil {
		env.state.named = make(map[namedKey]commandFacts)
	}

	env.state.named[key] = facts

	f.merge(facts)
}

// setup describes what a scope of a script adds to its parent, to tell the
// runs of one file in different settings apart.
func (e *shellEnv) setup() string {
	if e == nil {
		return ""
	}

	names := make([]string, 0, len(e.vars))
	for name := range e.vars {
		names = append(names, name)
	}

	slices.Sort(names)

	return strings.Join(names, ",") + "|" + strconv.FormatBool(e.injected) + strconv.FormatBool(e.xtrace) +
		strconv.FormatBool(e.stdinNames)
}
