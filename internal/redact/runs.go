package redact

import (
	"slices"
	"strings"
)

// shellInvocation is what the arguments of a shell say it runs.
type shellInvocation struct {
	// script is the command line after -c, when hasScript.
	script    string
	hasScript bool
	// file is the script file, the first operand that is not a flag.
	file string
	// xtrace is true when -x or -o xtrace is on.
	xtrace bool
	// readsStdin is true when it reads commands from stdin: it has no -c and
	// no script file, or has -s.
	readsStdin bool
	// stdin is true after -s.
	stdin bool
}

// shellValueFlags are the short flags of a shell that take the next word as
// their value, besides -c.
const shellValueFlags = "oO"

// parseShellArgs reads the arguments that follow the name of a shell:
// bash -lc SCRIPT, sh -ex -c SCRIPT, bash -o xtrace -c SCRIPT, bash FILE.
func parseShellArgs(args []string) shellInvocation {
	var inv shellInvocation

	for pos := 0; pos < len(args); pos++ {
		arg := args[pos]

		switch {
		case arg == "--":
			if pos+1 < len(args) {
				inv.file = args[pos+1]
			}

			return inv.finish()
		case !isShellFlag(arg):
			inv.file = arg

			return inv.finish()
		}

		used, done := inv.flags(args, pos)
		if done {
			return inv.finish()
		}

		pos += used
	}

	return inv.finish()
}

// isShellFlag reports whether the argument of a shell is a flag, - or + and
// letters, rather than a script file.
func isShellFlag(arg string) bool {
	return len(arg) > 1 && (arg[0] == '-' || arg[0] == '+')
}

// flags reads the flag at args[pos]. It returns how many words after
// args[pos] it used, and whether it found the script.
func (inv *shellInvocation) flags(args []string, pos int) (int, bool) {
	arg := args[pos]
	if strings.HasPrefix(arg, "--") {
		return b2i(arg == "--rcfile" || arg == "--init-file"), false
	}

	// -x turns xtrace on and -s reads stdin.
	flags := arg[1:]
	inv.xtrace = inv.xtrace || (arg[0] == '-' && strings.Contains(flags, "x"))
	inv.stdin = inv.stdin || strings.Contains(flags, "s")

	return inv.takesValue(args, pos)
}

// takesValue reads the value of the cluster of short flags at args[pos]: -c
// takes the script, and -o and -O take an option name.
func (inv *shellInvocation) takesValue(args []string, pos int) (int, bool) {
	arg, flags := args[pos], args[pos][1:]

	switch {
	case pos+1 >= len(args):
	case strings.Contains(flags, "c"):
		inv.script, inv.hasScript = args[pos+1], true

		return 1, true
	case strings.ContainsAny(flags, shellValueFlags):
		inv.xtrace = inv.xtrace || (arg[0] == '-' && args[pos+1] == "xtrace")

		return 1, false
	}

	return 0, false
}

// finish returns the invocation, once its arguments are read.
func (inv *shellInvocation) finish() shellInvocation {
	inv.readsStdin = !inv.hasScript && (inv.file == "" || inv.stdin)

	return *inv
}

// script is a command line that a program runs.
type script struct {
	text string
	// file is set instead of text for a script that an earlier here-document
	// wrote to this file.
	file string
	// xtrace is true when it runs with -x.
	xtrace bool
	// live is true when the text came from a word of the command: the
	// expansions in it that no quote or backslash made literal were already
	// live in the shell that read the word, whatever quotes the script puts
	// around them.
	live bool
}

// scriptsOf returns the command lines that cmd runs from its own arguments:
//   - a shell word anywhere in them, with -c (op run -- sh -c SCRIPT) or with
//     a script file that an earlier here-document wrote;
//   - trap and eval, and the programs that take a command line through a
//     flag (su -c, flock -c, nix-shell --run);
//   - source and a script file named as the program (./run.sh).
func scriptsOf(cmd command, env *shellEnv) []script {
	scripts := builtinScripts(cmd, env)

	if !isShell(cmd.program) && !runsArgs(cmd) {
		return scripts
	}

	for pos := cmd.at; pos < len(cmd.words); pos++ {
		if !isShell(programName(cmd.words[pos])) {
			continue
		}

		inv := parseShellArgs(cmd.words[pos+1:])

		switch {
		case inv.hasScript:
			scripts = append(scripts, script{text: inv.script, file: "", xtrace: inv.xtrace, live: true})
		case inv.file != "":
			scripts = appendNamed(scripts, env, inv.file, inv.xtrace)
		}
	}

	return scripts
}

// builtinScripts returns the command lines that the program takes from its
// arguments by itself: trap, eval, source, a command flag, and a script file
// that is run by its name.
func builtinScripts(cmd command, env *shellEnv) []script {
	var scripts []script

	switch cmd.program {
	case "trap":
		if rest := positionalAfterFlags(cmd.args, ""); len(rest) > 0 && rest[0] != "-" {
			scripts = append(scripts, script{text: rest[0], file: "", xtrace: false, live: true})
		}
	case "eval":
		scripts = append(scripts, script{text: strings.Join(cmd.args, " "), file: "", xtrace: false, live: true})
	case "source", ".":
		if len(cmd.args) > 0 {
			scripts = appendNamed(scripts, env, cmd.args[0], false)
		}
	}

	if line, ok := commandFlagValue(cmd.program, cmd.args); ok {
		scripts = append(scripts, script{text: line, file: "", xtrace: false, live: true})
	}

	if cmd.program != "" {
		scripts = appendNamed(scripts, env, cmd.words[cmd.at], false)
	}

	return scripts
}

// appendNamed adds the here-document that an earlier command wrote to the
// file, if there was one.
func appendNamed(scripts []script, env *shellEnv, file string, xtrace bool) []script {
	if _, ok := env.scriptNamed(file); ok {
		return append(scripts, script{text: "", file: file, xtrace: xtrace, live: false})
	}

	return scripts
}

// feedKind says what reads the text that a command's stdout or here-document
// provides.
type feedKind uint8

const (
	// feedNone: nothing that runs it.
	feedNone feedKind = iota
	// feedShell: a shell that runs it as commands.
	feedShell
	// feedCode: an interpreter that runs it as a script.
	feedCode
)

// stdinKind reports what a command does with the text that it reads from
// stdin, from a pipe, a here-document or a here-string. Looking through the
// words of a runner costs work (see analysisState.charge): when the analysis
// is out of it, and for any launcher that names no shell, the answer is a
// shell, which fails closed.
func stdinKind(cmd command, depth int, state *analysisState) feedKind {
	if depth > maxShellDepth || state.exhausted() {
		return feedShell // fails closed, like the other nesting limits
	}

	role := roleOf(cmd.program)

	switch {
	case role&roleShell != 0:
		if parseShellArgs(cmd.args).readsStdin {
			return feedShell
		}

		return feedNone
	case role&roleInterpreter != 0:
		if operands := positionalAfterFlags(cmd.args, ""); len(operands) == 0 || operands[0] == "-" {
			return feedCode
		}

		return feedNone
	case startsLoginShell(cmd):
		return feedShell
	}

	return remoteStdinKind(cmd, depth, state)
}

// remoteStdinKind is stdinKind for a program that runs a command line
// elsewhere: what the first of its candidates does with the text, or else
// what its default does.
func remoteStdinKind(cmd command, depth int, state *analysisState) feedKind {
	argvs, _ := remoteArgvs(cmd)

	for _, argv := range argvs {
		if kind := argvStdinKind(argv, depth, state, remoteJoins(cmd)); kind != feedNone {
			return kind
		}
	}

	// A launcher with no shell among its candidates still runs its default,
	// which is one, or a program that may be: nsenter, chroot and script
	// start a shell when no command follows.
	if roleOf(cmd.program)&roleLauncher != 0 {
		return feedShell
	}

	return feedNone
}

// argvStdinKind is stdinKind for the command line that a program runs
// elsewhere (see remoteLine for join). The candidates of a program share
// most of their words, so what a line does is found once.
func argvStdinKind(argv []string, depth int, state *analysisState, join bool) feedKind {
	if len(argv) == 0 {
		return feedNone
	}

	key := remoteKeyOf(argv, join)
	if kind, found := state.stdin[key]; found {
		return kind
	}

	kind := lineStdinKind(argv, depth, state, join)

	if state.stdin == nil {
		state.stdin = make(map[remoteKey]feedKind)
	}

	state.stdin[key] = kind

	return kind
}

// lineStdinKind reads the command line that argvStdinKind asks about.
func lineStdinKind(argv []string, depth int, state *analysisState, join bool) feedKind {
	simples, ok := remoteLine(argv, join, state)
	if !ok {
		return feedShell
	}

	for _, simple := range simples {
		inner, ok := parseCharged(simple, state)
		if !ok {
			return feedShell
		}

		if kind := stdinKind(inner, depth+1, state); kind != feedNone {
			return kind
		}
	}

	return feedNone
}

// remoteLine returns the simple commands of a command line that a program
// runs elsewhere, and false when the analysis is out of work. A line that
// was given as one word, as in ssh host 'cd x && bash', is split into
// commands first.
//
// join is true for a program that joins all its words into the one line that
// a shell reads on the other side (see remoteJoins), so that a blank in any
// of them can start a command: ssh host 'cd x &&' env. For the candidates of
// a runner only the first word counts, because each word may start a command
// line of its own, so a blank word is the first of one.
func remoteLine(argv []string, join bool, state *analysisState) ([]simpleCommand, bool) {
	hasBlank := func(word string) bool { return strings.ContainsAny(word, " \t\n") }

	if (join && slices.ContainsFunc(argv, hasBlank)) || (!join && len(argv) > 0 && hasBlank(argv[0])) {
		line := strings.Join(argv, " ")
		if !state.charge(len(line)) {
			return nil, false
		}

		return splitCommand(line), true
	}

	return []simpleCommand{{words: argv, redirects: nil, heredocs: nil, piped: false}}, state.charge(len(argv))
}

// parseCharged parses a command line that a program runs elsewhere, and
// charges for the words that it read to find the program: the words in front
// of it and the program itself. Each word may start a window of its own, so
// the words in front of the program are read again for each, and the work
// that it costs is in proportion to their size. The result is false when the
// analysis is out of work.
func parseCharged(simple simpleCommand, state *analysisState) (command, bool) {
	cmd := parseCommand(simple)

	return cmd, state.charge(wordBytes(simple.words[:min(cmd.at+1, len(simple.words))]))
}

// startsLoginShell reports whether the command, run with no command line,
// starts a shell on the other side that reads its stdin: ssh host, su,
// oc rsh pod.
func startsLoginShell(cmd command) bool {
	switch {
	case cmd.program == programSSH:
		host, argv := sshCommand(cmd.args)

		return host && len(argv) == 0
	case cmd.program == "oc":
		rsh := slices.Index(cmd.args, "rsh")

		return rsh >= 0 && len(positionalAfterFlags(cmd.args[rsh+1:], ocValueFlags)) <= 1
	case roleOf(cmd.program)&roleLogin != 0:
		_, hasLine := commandFlagValue(cmd.program, cmd.args)

		return !hasLine
	}

	return false
}

// ocValueFlags are the short flags of oc rsh that take a value.
const ocValueFlags = "cn"

// sshValueFlags are the ssh options that take the next word as their value.
const sshValueFlags = "BbcDEeFIiJLlmOoPpQRSWw"

// sshCommand returns whether args name a host, and the command words that
// follow it. ssh reads options after the host as well, and -- ends them.
func sshCommand(args []string) (bool, []string) {
	host := false

	for pos := 0; pos < len(args); pos++ {
		switch word := args[pos]; {
		case word == "--":
		case strings.HasPrefix(word, "-"):
			pos += valueArgs(word, sshValueFlags)
		case !host:
			host = true
		default:
			return true, args[pos:]
		}
	}

	return host, nil
}

// maxCandidateWords bounds how many words of a command line that a program
// runs elsewhere are examined, so that a command line of many words costs a
// step per word.
const maxCandidateWords = 64

// remoteArgvs returns the command lines that cmd may run in another
// environment or on files, after its own arguments: ssh host CMD, docker
// exec ctr CMD, kubectl exec pod -- CMD, uv run CMD, op run -- CMD,
// find -exec CMD ';', nsenter -t 1 CMD. The container, launcher and runner
// forms have options with values, so each word that may start the command
// is a candidate. injected is true when the runner puts secrets into the
// environment of the command, as op run does (roleRunner). The command that
// any other program runs after -- is still a candidate for a dumper, but it
// holds only the environment it already had.
func remoteArgvs(cmd command) ([][]string, bool) {
	role := roleOf(cmd.program)

	switch {
	case cmd.program == programSSH:
		if _, argv := sshCommand(cmd.args); len(argv) > 0 {
			return [][]string{argv}, false
		}
	case cmd.program == programFind:
		return findCommands(cmd.args), false
	case role&(roleRemote|roleRunner) != 0:
		return runnerArgvs(cmd, role&roleRunner != 0)
	case role&roleLauncher != 0:
		return commandStarts(cmd.args, 0, 0), false
	case isUnknownRunner(cmd):
		return unknownRunnerArgvs(cmd.args)
	}

	return nil, false
}

// isUnknownRunner reports whether the program is none of the ones that
// remoteArgvs knows, and may run a command that it finds in its arguments.
func isUnknownRunner(cmd command) bool {
	return runsArgs(cmd) && !isShell(cmd.program) && !strings.Contains(fileCommands, " "+cmd.program+" ")
}

// remoteJoins reports whether the program joins the words of the command
// that it runs into one line for a shell on the other side: ssh does, and a
// program that is not known might, as in gcloud compute ssh vm -- CMD, so it
// fails closed. The others run their argv as it is: docker exec, kubectl
// exec, the runners, the launchers and find -exec.
func remoteJoins(cmd command) bool {
	if cmd.program == programSSH {
		return true
	}

	return cmd.program != programFind && roleOf(cmd.program)&(roleRemote|roleRunner|roleLauncher) == 0 &&
		isUnknownRunner(cmd)
}

// unknownRunnerArgvs returns the command that a program that is not known
// runs: the words after --, or from the first shell.
func unknownRunnerArgvs(args []string) ([][]string, bool) {
	if dashes := slices.Index(args, "--"); dashes >= 0 {
		return [][]string{args[dashes+1:]}, false
	}

	if shell := slices.IndexFunc(args, func(arg string) bool { return isShell(programName(arg)) }); shell >= 0 {
		return [][]string{args[shell:]}, false
	}

	return nil, false
}

// findCommands returns the commands that find runs: the words after -exec,
// -execdir, -ok or -okdir up to ; or +.
func findCommands(args []string) [][]string {
	var argvs [][]string

	for pos, arg := range args {
		if !slices.Contains([]string{"-exec", "-execdir", "-ok", "-okdir"}, arg) {
			continue
		}

		end := pos + 1
		for end < min(len(args), pos+1+maxCandidateWords) && args[end] != ";" && args[end] != "+" {
			end++
		}

		argvs = append(argvs, args[pos+1:end])
	}

	return argvs
}

// runnerArgvs returns the command lines of a container runner or a runner
// of a project environment, whose command follows -- or its exec, run or
// rsh word.
func runnerArgvs(cmd command, injected bool) ([][]string, bool) {
	if dashes := slices.Index(cmd.args, "--"); dashes >= 0 {
		return [][]string{cmd.args[dashes+1:]}, injected
	}

	sub := slices.IndexFunc(cmd.args, func(arg string) bool { return arg == "exec" || arg == "run" || arg == "rsh" })
	if sub < 0 {
		return nil, injected
	}

	skip := 1 // the container, pod, image or directory
	if injected && cmd.program != "direnv" {
		skip = 0
	}

	return commandStarts(cmd.args[sub+1:], 0, skip), injected
}

// commandStarts returns the command lines that start at each word of args,
// from the index from on, that is not a flag, skipping the first skip of
// them. Each is cut to maxCandidateWords words.
func commandStarts(args []string, from, skip int) [][]string {
	var argvs [][]string

	for pos := from; pos < len(args); pos++ {
		if strings.HasPrefix(args[pos], "-") {
			continue
		}

		if skip > 0 {
			skip--

			continue
		}

		argvs = append(argvs, args[pos:min(len(args), pos+maxCandidateWords)])
	}

	return argvs
}

// dumperSearch is the search of the commands that a command runs elsewhere
// for one that prints credentials.
type dumperSearch struct {
	isSecret func(string) bool
	state    *analysisState
	// seen holds the command lines that were looked at: the candidates of a
	// program share most of their words, and a line is read once for each way
	// that it can be reached.
	seen map[seenLine]struct{}
}

// seenLine is a command line that dumperSearch looked at.
type seenLine struct {
	line     remoteKey
	injected bool
}

// runsRemoteDumper reports whether one of the commands that cmd runs
// elsewhere prints credentials. join is remoteJoins of cmd.
func runsRemoteDumper(
	argvs [][]string, join, injected bool, isSecret func(string) bool, state *analysisState,
) bool {
	search := dumperSearch{isSecret: isSecret, state: state, seen: nil}

	return search.run(argvs, join, injected, 0)
}

// run is runsRemoteDumper for the runners nested depth deep.
func (search *dumperSearch) run(argvs [][]string, join, injected bool, depth int) bool {
	if len(argvs) > 0 && (depth > maxShellDepth || search.state.exhausted()) {
		return true // fails closed, like the other nesting limits
	}

	return slices.ContainsFunc(argvs, func(argv []string) bool {
		if len(argv) == 0 {
			return false
		}

		key := seenLine{line: remoteKeyOf(argv, join), injected: injected}
		if _, found := search.seen[key]; found {
			return false // read before, and it printed nothing
		}

		if search.seen == nil {
			search.seen = make(map[seenLine]struct{})
		}

		search.seen[key] = struct{}{}

		return search.line(argv, join, injected, depth)
	})
}

// line reports whether one command line prints credentials.
func (search *dumperSearch) line(argv []string, join, injected bool, depth int) bool {
	simples, ok := remoteLine(argv, join, search.state)
	if !ok {
		return true
	}

	return slices.ContainsFunc(simples, func(simple simpleCommand) bool {
		inner, ok := parseCharged(simple, search.state)
		if !ok || runsSecretDumper(inner.program, inner.args, search.isSecret, injected, search.state) {
			return true
		}

		next, nextInjected := remoteArgvs(inner)

		return search.run(next, remoteJoins(inner), injected || nextInjected, depth+1)
	})
}
