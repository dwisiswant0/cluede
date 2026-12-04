package redact

import (
	"path"
	"slices"
	"strings"
)

// varKind says what the value of a shell variable is known to be.
type varKind uint8

const (
	// varSecret: the output of a dumper.
	varSecret varKind = 1 << iota
	// varPath: the name of a sensitive file, or a list of them.
	varPath
)

// shellEnv is what the commands before the current one left behind. A
// quoted command or a substitution runs in a child scope that sees its
// parent but changes none of it.
type shellEnv struct {
	parent *shellEnv
	// vars are the variables that this scope set.
	vars map[string]varKind
	// scripts are the files that a here-document wrote, by name.
	scripts map[string]string
	// xtrace is true once set -x is on: the shell then prints every command
	// it runs, with its expansions, to stderr.
	xtrace bool
	// stdinNames is true when the stdin of the script that this scope runs
	// carries the name of a sensitive file.
	stdinNames bool
	// injected is true when a runner such as op run put the secrets of a
	// project in the environment of the script that this scope runs, so any
	// variable may hold one.
	injected bool
	// state is the work budget and the results that all scopes share.
	state *analysisState
}

func newShellEnv(size int) *shellEnv {
	return &shellEnv{
		parent: nil, vars: nil, scripts: nil, xtrace: false, stdinNames: false, injected: false,
		state: newAnalysisState(size),
	}
}

// child returns the scope of a sub-shell or a quoted command. It costs
// nothing to make, however many variables its parents hold.
func (e *shellEnv) child() *shellEnv {
	return &shellEnv{
		parent: e, vars: nil, scripts: nil, xtrace: e.xtrace, stdinNames: false, injected: e.injected,
		state: e.state,
	}
}

// payloadScope returns the scope of a command line that the current command
// runs, which sees the secrets that a runner injects when injected is true.
func (e *shellEnv) payloadScope(injected bool) *shellEnv {
	scope := e.child()
	scope.injected = scope.injected || injected

	return scope
}

// runScope returns the scope of the text that cmd runs: it sees the
// variables of e, the ones that cmd sets for it, as in
// T=$t sh -c 'echo $T', and the secrets that a runner injects. dumps says
// which words of cmd hold the output of a dumper, or is nil when not known.
func (e *shellEnv) runScope(cmd command, dumps []bool, depth int) *shellEnv {
	e.state.charge(len(cmd.words))

	scope := e.payloadScope(roleOf(cmd.program)&roleRunner != 0)

	if cmd.at > 0 {
		if dumps == nil {
			dumps = e.prefixDumps(cmd, depth)
		}

		scope.mark(varSecret, e.prefixSecrets(cmd, dumps)...)
	}

	return scope
}

// prefixDumps says which of the VAR=value words in front of the program of
// cmd hold a substitution that runs a dumper.
func (e *shellEnv) prefixDumps(cmd command, depth int) []bool {
	var scratch commandFacts

	dumps := make([]bool, len(cmd.words))

	for pos := range min(cmd.at, len(cmd.words)) {
		_, dumps[pos] = scratch.mergeSubstitutions(cmd.words[pos], depth, e)
	}

	return dumps
}

// has reports whether the variable is known to hold a value of the kind.
func (e *shellEnv) has(name string, kind varKind) bool {
	for scope := e; scope != nil; scope = scope.parent {
		if scope.vars[name]&kind != 0 {
			return true
		}
	}

	return false
}

// mark records that the variables hold values of the kind.
func (e *shellEnv) mark(kind varKind, names ...string) {
	if len(names) > 0 {
		e.state.version++
	}

	for _, name := range names {
		if e.vars == nil {
			e.vars = make(map[string]varKind)
		}

		e.vars[name] |= kind
	}
}

// isSecret reports whether the variable holds a dumper's output.
func (e *shellEnv) isSecret(name string) bool { return e.has(name, varSecret) }

// referencesSecret reports whether text expands a variable that holds a
// credential: one that a dumper filled, one whose name looks secret, or any
// when a runner injected the secrets of a project.
func (e *shellEnv) referencesSecret(text string) bool {
	return slices.ContainsFunc(printedVariables(text), func(name string) bool {
		return e.injected || isSecretName(name) || e.isSecret(name)
	})
}

// referencesPath reports whether text expands a variable that holds the name
// of a sensitive file.
func (e *shellEnv) referencesPath(text string) bool {
	return slices.ContainsFunc(printedVariables(text), func(name string) bool { return e.has(name, varPath) })
}

// usesPath reports whether a word of cmd expands a variable that holds the
// name of a sensitive file.
func (e *shellEnv) usesPath(cmd command) bool {
	return slices.ContainsFunc(cmd.words, func(word string) bool { return e.referencesPath(withoutSubstitutions(word)) })
}

// passesPathTo reports whether cmd hands a variable that holds the name of a
// sensitive file to a program that is not a reader, or redirects its output
// to such a file: sed -i s/a/b/ $files.
func (e *shellEnv) passesPathTo(cmd command, reader bool) bool {
	for _, redir := range cmd.redirects {
		if redir.writes() && e.referencesPath(withoutSubstitutions(redir.target)) {
			return true
		}
	}

	return !reader && !isInert(cmd) && e.usesPath(cmd)
}

func withoutSubstitutions(word string) string {
	stripped, _ := splitSubstitutions(word)

	return stripped
}

// scriptNamed returns the body of the here-document that was written to the
// file, if the file was one that this command line wrote.
func (e *shellEnv) scriptNamed(name string) (string, bool) {
	name = path.Clean(name)

	for scope := e; scope != nil; scope = scope.parent {
		if body, ok := scope.scripts[name]; ok {
			return body, true
		}
	}

	return "", false
}

// recordScripts remembers the here-document that cmd writes to a file, in
// case a later command runs the file: cat > run.sh <<EOF ... EOF, tee run.sh.
func (e *shellEnv) recordScripts(cmd command) {
	if len(cmd.heredocs) == 0 {
		return
	}

	body := cmd.heredocs[len(cmd.heredocs)-1].body

	var names []string

	for _, redir := range cmd.redirects {
		if redir.writes() {
			names = append(names, redir.target)
		}
	}

	if cmd.program == programTee {
		names = append(names, positional(cmd.args)...)
	}

	e.state.version++

	for _, name := range names {
		if e.scripts == nil {
			e.scripts = make(map[string]string)
		}

		e.scripts[path.Clean(name)] = body
	}
}

// printsDump reports whether the output of a captured dumper reaches
// stdout, or the shell shows it: xtrace is on, the command is the
// substitution, a here-string passes it to any program, or echo or printf
// print it or a variable that holds one.
func (e *shellEnv) printsDump(cmd command, dumps, redirDumps []bool) bool {
	switch {
	case e.tracesDump(cmd, dumps, redirDumps):
		return true
	case cmd.at < len(cmd.words) && dumps[cmd.at] && isSubstitution(cmd.words[cmd.at]):
		return true // "command not found: <the output>" goes to stderr
	case readsInput(cmd.program):
		return false // the variables that read fills are tracked by update
	}

	return e.hereStringLeaks(cmd, redirDumps) || (printsWords(cmd.program) && e.anyLeaks(cmd.words, dumps, cmd.at+1))
}

// tracesDump reports whether the shell prints a dumper's output for xtrace,
// whatever stdout does: bash writes each expanded command to stderr.
func (e *shellEnv) tracesDump(cmd command, dumps, redirDumps []bool) bool {
	return e.xtrace && (slices.Contains(dumps, true) || slices.Contains(redirDumps, true) ||
		e.anyLeaks(cmd.words, dumps, 0))
}

// hereStringLeaks reports whether the operand of a <<< here-string expands
// to credentials. Any program prints or stores what it is given.
func (e *shellEnv) hereStringLeaks(cmd command, redirDumps []bool) bool {
	for pos, redir := range cmd.redirects {
		if redir.op == opHereString && e.leaks(redir.target, redirDumps[pos]) {
			return true
		}
	}

	return false
}

// anyLeaks reports whether any word from index from on expands to
// credentials.
func (e *shellEnv) anyLeaks(words []string, dumps []bool, from int) bool {
	for pos := from; pos < len(words); pos++ {
		if e.leaks(words[pos], dumps[pos]) {
			return true
		}
	}

	return false
}

// leaks reports whether word, whose substitutions run a dumper when dumps
// is true, expands to credentials. A variable inside a substitution does
// not count: the command in it prints, or does not, on its own, as in
// $(GH_TOKEN=$T gh api user).
func (e *shellEnv) leaks(word string, dumps bool) bool {
	return dumps || e.referencesSecret(withoutSubstitutions(word))
}

// prefixSecrets returns the variables that the VAR=value words in front of
// the program set to the output of a dumper or to a secret: NAME=$(...),
// T="$t".
func (e *shellEnv) prefixSecrets(cmd command, dumps []bool) []string {
	var names []string

	for pos := range min(cmd.at, len(cmd.words)) {
		word := cmd.words[pos]

		name, _, ok := strings.Cut(word, "=")
		if ok && isAssignment(word) && (dumps[pos] || e.referencesSecret(withoutSubstitutions(word))) {
			names = append(names, strings.TrimSuffix(name, "+"))
		}
	}

	return names
}

// update records what a command leaves behind: xtrace, and the variables
// that hold a dumper's output or the name of a sensitive file.
func (e *shellEnv) update(cmd command, dumps, redirDumps []bool, input streams) {
	switch {
	case cmd.program == programSet && setsXtrace(cmd.args):
		e.xtrace = true
		e.state.version++
	case cmd.program == "for" && len(cmd.args) > 0:
		e.markLoopVariable(cmd, dumps)
	case readsInput(cmd.program):
		e.markRead(cmd, redirDumps, input)
	case storesInVariable(cmd.program):
		e.markAssigned(cmd, dumps)
	}
}

// markLoopVariable handles for NAME in WORDS: NAME holds each word.
func (e *shellEnv) markLoopVariable(cmd command, dumps []bool) {
	if slices.Contains(dumps, true) {
		e.mark(varSecret, cmd.args[0])
	}

	if slices.ContainsFunc(cmd.args[1:], namesSensitivePath) {
		e.mark(varPath, cmd.args[0])
	}
}

// markRead handles read, mapfile and readarray: the variables get the input,
// whose source is a here-string, a file or the stdin of the command.
func (e *shellEnv) markRead(cmd command, redirDumps []bool, input streams) {
	names := readTargets(cmd)

	if e.hereStringLeaks(cmd, redirDumps) {
		e.mark(varSecret, names...)
	}

	if input.namesIn {
		e.mark(varPath, names...)
	}
}

// markAssigned handles NAME=value words of the commands that set variables:
// the value is a dumper's output, a copy of a variable that holds one, or
// the name of a sensitive file.
func (e *shellEnv) markAssigned(cmd command, dumps []bool) {
	for pos, word := range cmd.words {
		name, _, ok := strings.Cut(word, "=")
		if !ok || !isAssignment(word) {
			continue
		}

		name = strings.TrimSuffix(name, "+")

		if dumps[pos] || e.referencesSecret(withoutSubstitutions(word)) {
			e.mark(varSecret, name)
		}

		if namesSensitivePath(word) || e.referencesPath(withoutSubstitutions(word)) {
			e.mark(varPath, name)
		}
	}
}

// readTargets returns the variables that read, mapfile or readarray fill:
// the names they are given, REPLY for read and MAPFILE for the others when
// there is none.
func readTargets(cmd command) []string {
	if cmd.program == "read" {
		return append(positional(cmd.args), "REPLY")
	}

	names := positionalAfterFlags(cmd.args, mapfileValueFlags)
	if len(names) == 0 {
		return []string{"MAPFILE"}
	}

	return names
}

// mapfileValueFlags are the options of mapfile and readarray that take the
// next word as their value.
const mapfileValueFlags = "dnOsCcu"

// setsXtrace reports whether the arguments of set turn xtrace on: -x in a
// flag cluster such as -euxo, or -o xtrace.
func setsXtrace(args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool {
		return arg == "xtrace" || isFlagCluster(arg, "x")
	})
}
