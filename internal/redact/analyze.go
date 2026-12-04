package redact

import (
	"slices"
	"strings"
)

// maxShellDepth bounds how far analyzeCommand follows quoted sub-commands
// such as bash -c "cat .env", so hostile nesting cannot cost unbounded time.
// Past it, the text is not analyzed and the analysis fails closed (failClosed).
const maxShellDepth = 3

// commandFacts is what the rules need to know about a shell command.
type commandFacts struct {
	// namesSensitivePath: some word of the command is a sensitive path, so
	// its result may hold the file.
	namesSensitivePath bool
	// listsSensitivePath: the command prints or passes on the name of a
	// sensitive path: namesSensitivePath, or a here-document that lists one
	// for the command it is piped to. The name may then reach a program that
	// writes the file.
	listsSensitivePath bool
	// writesSensitivePath: a redirection, tee, or the destination of cp, mv,
	// install or dd is a sensitive path.
	writesSensitivePath bool
	// unreadSensitive: a program that is not a known reader (see isReader)
	// names a sensitive path, so it may write the secret into it.
	unreadSensitive bool
	// runsDumper: some simple command prints credentials.
	runsDumper bool
}

func (f *commandFacts) merge(other commandFacts) {
	f.namesSensitivePath = f.namesSensitivePath || other.namesSensitivePath
	f.listsSensitivePath = f.listsSensitivePath || other.listsSensitivePath
	f.writesSensitivePath = f.writesSensitivePath || other.writesSensitivePath
	f.unreadSensitive = f.unreadSensitive || other.unreadSensitive
	f.runsDumper = f.runsDumper || other.runsDumper
}

// failClosed records text that the analysis does not read, because it is
// nested deeper than maxShellDepth: it may print credentials, and it names a
// sensitive path if a word of it does.
func (f *commandFacts) failClosed(text string) {
	f.runsDumper = true

	if slices.ContainsFunc(strings.Fields(unescapeExpansions(text)), namesSensitivePath) {
		f.namesSensitivePath = true
		f.listsSensitivePath = true
		f.unreadSensitive = true
	}
}

// analyzeCommand collects the facts of cmd and of the commands nested in it,
// down to maxShellDepth levels. The work is bounded in proportion to the
// size of cmd: past it, the facts are those of exhaustedFacts.
func analyzeCommand(cmd string, depth int) commandFacts {
	// The marks must not occur in the text: see escapeMark and liveMark.
	cmd = strings.NewReplacer(string([]byte{escapeMark}), "?", string([]byte{liveMark}), "?").Replace(cmd)
	env := newShellEnv(len(cmd))
	facts := analyzeIn(cmd, depth, env)

	if env.state.exhausted() {
		facts.merge(exhaustedFacts())
	}

	return facts
}

// analyzeIn analyzes the commands of text one after the other, in env.
func analyzeIn(text string, depth int, env *shellEnv) commandFacts {
	var facts commandFacts

	if !env.state.charge(len(text)) {
		return exhaustedFacts()
	}

	cmds := parseAll(splitCommand(text))
	kinds := make([]feedKind, len(cmds))

	for pos, cmd := range cmds {
		kinds[pos] = stdinKind(cmd, 0, env.state)
	}

	feeds := stdoutFeeds(cmds, kinds)
	flow := newFlowTracker(cmds)

	for pos, cmd := range cmds {
		input := streams{
			feeds: feeds[pos].kind, reader: nil, namesIn: flow.stdinNames(pos, env), stdin: kinds[pos], scope: nil,
		}
		if feeds[pos].kind != feedNone {
			input.reader = &cmds[feeds[pos].reader]
		}

		part := analyzeSimple(cmd, input, depth, env)

		flow.after(pos, part, input.namesIn)
		facts.merge(part)

		if env.state.exhausted() {
			facts.merge(exhaustedFacts())

			break
		}
	}

	return facts
}

func parseAll(simples []simpleCommand) []command {
	cmds := make([]command, len(simples))
	for pos, simple := range simples {
		cmds[pos] = parseCommand(simple)
	}

	return cmds
}

// streams is what is known about the input and output of a simple command
// from the commands around it.
type streams struct {
	// feeds: its stdout goes through a pipe to a shell or an interpreter
	// that reads its program from stdin.
	feeds feedKind
	// reader is that shell or interpreter, when feeds is not feedNone.
	reader *command
	// namesIn: its stdin carries the name of a sensitive file.
	namesIn bool
	// stdin: what the command does with the text that it reads itself.
	stdin feedKind
	// scope is where the text that the command gives to a shell, or reads as
	// one, runs: the scope of the reader, which sees the variables that the
	// reader sets for itself and the secrets that a runner injects for it.
	scope *shellEnv
}

// readsShell reports whether the text that the command is given, in a
// here-document or a here-string, is run as shell commands.
func (in streams) readsShell() bool { return in.feeds == feedShell || in.stdin == feedShell }

// readsCode is readsShell for an interpreter.
func (in streams) readsCode() bool { return in.feeds == feedCode || in.stdin == feedCode }

// analyzeSimple collects the facts of one simple command and updates env
// with what it leaves behind.
func analyzeSimple(cmd command, input streams, depth int, env *shellEnv) commandFacts {
	var facts commandFacts

	input.namesIn = input.namesIn || redirectsNames(cmd)

	argvs, injected := remoteArgvs(cmd)
	dumps := facts.mergeWords(cmd, depth, env)

	// A variable set for this command alone holds a secret when its value
	// expands one, as in T="$t" sh -c 'echo $T'.
	prefix := env.prefixSecrets(cmd, dumps)
	isSecret := func(name string) bool { return env.isSecret(name) || slices.Contains(prefix, name) }

	input.scope = stdinScope(cmd, dumps, input, depth, env)
	redirDumps := facts.mergeInputs(cmd, input, depth, env)

	facts.merge(programFacts(cmd, input, depth, env))
	facts.runsDumper = facts.runsDumper || env.printsDump(cmd, dumps, redirDumps) ||
		runsSecretDumper(cmd.program, cmd.args, isSecret, env.injected, env.state) ||
		runsRemoteDumper(argvs, remoteJoins(cmd), injected || env.injected, isSecret, env.state)

	for _, doc := range cmd.heredocs {
		facts.mergeHeredoc(doc, cmd, input, depth, env)
	}

	facts.mergeRecorded(cmd, input, depth, env)
	facts.mergeRuns(cmd, dumps, input, depth, env)
	env.recordScripts(cmd)
	env.update(cmd, dumps, redirDumps, input)

	return facts
}

// stdinScope returns the scope of the text that cmd, or the shell at the end
// of its pipe, reads as commands from stdin, or nil when there is none.
func stdinScope(cmd command, dumps []bool, input streams, depth int, env *shellEnv) *shellEnv {
	switch {
	case input.stdin != feedNone:
		return env.runScope(cmd, dumps, depth)
	case input.feeds != feedNone && input.reader != nil:
		return env.runScope(*input.reader, nil, depth)
	}

	return nil
}

// mergeWords adds the facts of the commands that the words hold. The results
// are true at the words that hold a substitution that runs a dumper.
func (f *commandFacts) mergeWords(cmd command, depth int, env *shellEnv) []bool {
	// A shell reads its -c script by itself (scriptsOf); the other programs
	// below run a command line that they are given as one word.
	commandLines := roleOf(cmd.program)&roleCommandString != 0 || namesCommandLine(cmd)
	dumps := make([]bool, len(cmd.words))

	for pos, word := range cmd.words {
		dumps[pos] = f.mergeNested(word, depth, env, commandLines)
	}

	return dumps
}

// mergeInputs adds the facts of the text that cmd prints for a shell that
// reads it, and of the targets of its redirections. The result is true at
// the targets that hold a substitution that runs a dumper.
func (f *commandFacts) mergeInputs(cmd command, input streams, depth int, env *shellEnv) []bool {
	// What echo and printf print is the script of the program that they feed.
	if input.feeds != feedNone && printsWords(cmd.program) {
		text, within := printedText(cmd, env.state)

		switch {
		case !within:
			env.state.exhaust()
		case input.feeds == feedShell:
			f.mergeScriptText(text, depth, input.scope, true)
		case input.feeds == feedCode:
			f.mergeCode(text, env)
		case input.feeds == feedNone:
		}
	}

	return f.mergeRedirects(cmd, input, depth, env)
}

// mergeRedirects adds the facts of the commands that the targets of the
// redirections hold, and returns for each target whether one of them runs a
// dumper. The operand of a here-string is the script of a shell or an
// interpreter that reads it.
func (f *commandFacts) mergeRedirects(cmd command, input streams, depth int, env *shellEnv) []bool {
	dumps := make([]bool, len(cmd.redirects))

	for pos, redir := range cmd.redirects {
		switch {
		case redir.op == opHeredoc:
			continue // the target is the delimiter
		case redir.op == opHereString && input.readsShell():
			dumps[pos] = f.mergeScript(redir.target, depth, input.scope, env)
		case redir.op == opHereString && input.readsCode():
			f.mergeCode(redir.target, env)

			fallthrough
		default:
			dumps[pos] = f.mergeNested(redir.target, depth, env, false)
		}
	}

	return dumps
}

// namesCommandLine reports whether the word that names the command is a
// command line itself, as in sudo "cd x; env".
func namesCommandLine(cmd command) bool {
	return cmd.at < len(cmd.words) && strings.ContainsAny(cmd.words[cmd.at], " \t\n")
}

// mergeNested adds the facts of the commands that word holds: those in its
// substitutions and, when commandLine is true and it has blanks outside
// them, the command line it spells, as in ssh host "cd x; env". A dumper
// inside a substitution is not merged, because its output goes to the word
// and not to stdout; the result says whether there was one, for the caller
// to place.
func (f *commandFacts) mergeNested(word string, depth int, env *shellEnv, commandLine bool) bool {
	stripped, dumps := f.mergeSubstitutions(word, depth, env)

	if commandLine && strings.ContainsAny(stripped, " \t\n") {
		f.mergeScriptText(word, depth, env.child(), true)
	}

	return dumps
}

// mergeScript is mergeNested for a word that is a whole script, such as the
// operand of a here-string that a shell reads, even when it has no blanks.
func (f *commandFacts) mergeScript(word string, depth int, scope, env *shellEnv) bool {
	dumps := f.mergeNested(word, depth, env, false)

	f.mergeScriptText(word, depth, scope, true)

	return dumps
}

// mergeScriptText adds the facts of text read as shell commands in scope.
// live is true for the text of a word: the expansions in it are live in the
// shell that read the word, so quotes in the script do not make them
// literal (see liveExpansions).
func (f *commandFacts) mergeScriptText(text string, depth int, scope *shellEnv, live bool) {
	if depth >= maxShellDepth {
		f.failClosed(text)

		return
	}

	// eval "$(cat <<'EOF' ... EOF)" runs the here-document.
	if body, ok := heredocOutput(text); ok {
		f.merge(analyzeIn(body, depth+1, scope))
	}

	if live {
		text = liveExpansions(text)
	}

	f.merge(analyzeIn(unescapeExpansions(text), depth+1, scope))
}

// mergeSubstitutions adds the facts of the commands in the substitutions of
// text, and returns text without them and whether one of them runs a dumper.
// A process substitution prints to whoever reads its file, so its dumper
// counts here.
func (f *commandFacts) mergeSubstitutions(text string, depth int, env *shellEnv) (string, bool) {
	stripped, subs := splitSubstitutions(text)
	dumps := false

	for _, sub := range subs {
		var inner commandFacts

		if depth >= maxShellDepth {
			inner.failClosed(sub.body)
		} else {
			inner = analyzeIn(sub.body, depth+1, env.child())
		}

		if sub.captured {
			dumps = dumps || inner.runsDumper
			inner.runsDumper = false
		}

		f.merge(inner)
	}

	return stripped, dumps
}

// mergeRuns adds the facts of the command lines that cmd runs from its own
// arguments (scriptsOf). dumps says which words hold a dumper, for the
// variables that cmd sets for them.
func (f *commandFacts) mergeRuns(cmd command, dumps []bool, input streams, depth int, env *shellEnv) {
	for _, script := range scriptsOf(cmd, env) {
		scope := env.runScope(cmd, dumps, depth)
		scope.xtrace = scope.xtrace || script.xtrace
		scope.stdinNames = input.namesIn

		if script.file != "" {
			f.mergeNamed(script.file, namedShell, scope, depth, env)

			continue
		}

		f.mergeScriptText(script.text, depth, scope, script.live)
	}
}

// mergeRecorded adds the facts of a script that an earlier here-document
// wrote to a file, when cmd takes it as its input: bash < run.sh,
// cat run.sh | bash, or as the script of an interpreter: python3 run.py,
// uv run run.py.
func (f *commandFacts) mergeRecorded(cmd command, input streams, depth int, env *shellEnv) {
	for _, name := range inputFiles(cmd) {
		switch {
		case input.readsShell():
			f.mergeNamed(name, namedShell, input.scope, depth, env)
		case input.readsCode():
			f.mergeNamed(name, namedCode, nil, depth, env)
		}
	}

	f.mergeInterpreted(cmd, depth, env, 0)
}

// inputFiles returns the files that cmd reads as its input: the targets of
// < and the operands of cat.
func inputFiles(cmd command) []string {
	var names []string

	for _, redir := range cmd.redirects {
		if redir.op == "<" {
			names = append(names, redir.target)
		}
	}

	if cmd.program == programCat {
		names = append(names, positionalAfterFlags(cmd.args, "")...)
	}

	return names
}

// mergeInterpreted adds the facts of the script that an earlier here-document
// wrote and that cmd runs as code: the operand of an interpreter, or the
// program of a runner that runs a script by its name. runners counts the
// runners that were looked through.
func (f *commandFacts) mergeInterpreted(cmd command, depth int, env *shellEnv, runners int) {
	if operands := positionalAfterFlags(cmd.args, ""); roleOf(cmd.program)&roleInterpreter != 0 && len(operands) > 0 {
		f.mergeNamed(operands[0], namedCode, nil, depth, env)
	}

	if runners > maxShellDepth {
		return
	}

	argvs, _ := remoteArgvs(cmd)

	for _, argv := range argvs {
		if !env.state.charge(len(argv)) {
			return
		}

		inner, ok := parseCharged(simpleCommand{words: argv, redirects: nil, heredocs: nil, piped: false}, env.state)
		if !ok {
			return
		}

		f.mergeNamed(inner.program, namedCode, nil, depth, env)
		f.mergeInterpreted(inner, depth, env, runners+1)
	}
}

// mergeInput adds the facts of text that the command reads as the program of
// a shell or an interpreter from a here-document. live is true when the
// shell that read the command already expanded it.
func (f *commandFacts) mergeInput(text string, input streams, depth int, env *shellEnv, live bool) {
	switch {
	case input.readsShell():
		f.mergeScriptText(text, depth, input.scope, live)
	case input.readsCode():
		f.mergeCode(text, env)
	}
}

// programFacts returns what the words and redirections of a simple command
// say about sensitive paths, judged by the program that runs them.
func programFacts(cmd command, input streams, depth int, env *shellEnv) commandFacts {
	reader := isReader(cmd) || cmd.program == ""

	facts := wordFacts(cmd, depth, reader)
	facts.merge(redirectFacts(cmd, input, depth, reader))

	facts.writesSensitivePath = facts.writesSensitivePath || programWritesSensitivePath(cmd.program, cmd.args)
	facts.unreadSensitive = facts.unreadSensitive || env.passesPathTo(cmd, reader) || consumesNames(cmd, input, reader)
	// A reader that gets its names from a pipe or a variable prints the files.
	facts.namesSensitivePath = facts.namesSensitivePath || readsNamedFiles(cmd, input, env)
	facts.listsSensitivePath = facts.namesSensitivePath

	return facts
}

// wordFacts returns what the words of a command say about sensitive paths.
// The pattern of a search names none, and the code of an interpreter names
// one only in a form that looks like a path.
func wordFacts(cmd command, depth int, reader bool) commandFacts {
	var facts commandFacts

	uses := wordUses(cmd)
	// A shell runs its -c script, which scriptsOf analyzes, and a program that
	// runs command lines does the same with a word that has blanks.
	commandLine := roleOf(cmd.program)&(roleCommandString|roleShell) != 0 || namesCommandLine(cmd)

	for pos, word := range cmd.words {
		switch uses[pos] {
		case usePattern:
		case useCode:
			facts.merge(codeFacts(word, reader))
		case usePath:
			facts.merge(pathFacts(word, depth, reader, commandLine))
		case useGlobFlag:
			// The glob is part of the word, and a flag name is no path.
			flags, _ := searchFlagsOf(cmd.program)
			facts.merge(pathFacts(flags.attachedPath(word), depth, reader, commandLine))
		}
	}

	return facts
}

// pathFacts returns what a word that the program takes as a file name says
// about sensitive paths.
func pathFacts(word string, depth int, reader, commandLine bool) commandFacts {
	var facts commandFacts

	facts.namesSensitivePath = namesSensitivePath(word)
	facts.unreadSensitive = !reader && namesPathItself(word, depth, commandLine)

	return facts
}

// codeFacts returns what the program text of an interpreter says about
// sensitive paths.
func codeFacts(code string, reader bool) commandFacts {
	var facts commandFacts

	if namesInCode(code) {
		facts.namesSensitivePath = true
		facts.unreadSensitive = !reader
	}

	return facts
}

// redirectFacts returns what the redirections of a command say about
// sensitive paths. A file that is written is a sensitive path whatever the
// program is.
func redirectFacts(cmd command, input streams, depth int, reader bool) commandFacts {
	var facts commandFacts

	for _, redir := range cmd.redirects {
		if redir.duplicates() {
			continue
		}

		facts.namesSensitivePath = facts.namesSensitivePath || namesSensitivePath(redir.target)
		facts.unreadSensitive = facts.unreadSensitive ||
			(!reader && namesPathItself(redir.target, depth, input.readsShell() && redir.op == opHereString))
		facts.writesSensitivePath = facts.writesSensitivePath || (redir.writes() && isSensitivePath(redir.target))
	}

	return facts
}

// namesPathItself reports whether the word names a sensitive path as an
// argument of its own command. When the program runs a command line that it
// is given as one word, as in bash -c "cat .env", analyzeCommand reads the
// word as commands and judges each by its own program, unless the depth
// limit stops it.
func namesPathItself(word string, depth int, commandLine bool) bool {
	stripped, _ := splitSubstitutions(word)

	if commandLine && depth < maxShellDepth && strings.ContainsAny(stripped, " \t\n") {
		return false
	}

	return namesSensitivePath(stripped)
}

// pathSeparators split a word into the pieces that may be paths, so that
// --env-file=.env, HEAD:.env and print(open('.env').read()) all name .env.
const pathSeparators = `'"()[]{},;=:`

// namesSensitivePath checks a word, without redirection characters
// (<.env), and each piece of it between pathSeparators. A word with blanks
// is a command line, so only its pieces are paths.
func namesSensitivePath(word string) bool {
	word = strings.Trim(word, "<>")
	separators := pathSeparators

	if strings.ContainsAny(word, " \t\n") {
		separators += " \t\n"
	} else if isSensitivePath(word) {
		return true
	}

	return slices.ContainsFunc(
		strings.FieldsFunc(word, func(char rune) bool { return strings.ContainsRune(separators, char) }),
		func(piece string) bool { return isSensitivePath(strings.Trim(piece, "<>")) },
	)
}

// programWritesSensitivePath covers the programs that name their output:
// tee and the last argument of cp, mv and install, and of= for dd.
func programWritesSensitivePath(program string, args []string) bool {
	switch program {
	case programTee:
		return slices.ContainsFunc(positional(args), isSensitivePath)
	case "cp", "mv", "install":
		names := positional(args)

		return len(names) > 0 && isSensitivePath(names[len(names)-1])
	case "dd":
		return slices.ContainsFunc(args, func(arg string) bool {
			target, found := strings.CutPrefix(arg, "of=")

			return found && isSensitivePath(target)
		})
	}

	return false
}
